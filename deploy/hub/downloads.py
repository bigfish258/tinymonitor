#!/usr/bin/env python3
"""Self-contained public downloads. Updating these never upgrades a running Hub."""
import argparse
import base64
import fcntl
import hashlib
import http.client
import importlib.util
import json
import os
from pathlib import Path
import re
import secrets
import signal
import socket
import ssl
import stat
import subprocess
import sys
import time
from urllib.parse import urlsplit

VERSION = 'v2'
HUB = Path('/opt/tinyprobe-hub-installer/v2')
REJOIN = Path('/opt/tinyprobe-agent-rejoin/v1')
WEB = Path('/etc/tinyprobe-web/nginx.conf')
STATE = Path('/var/lib/tinyprobe-downloads-update')
REJOIN_NAMES = ('rejoin.py', 'install.py', 'rejoin.sh', 'manifest.json')
WEB_LOGIN_MARKERS = ('# Hub web_login checks all browser pages and APIs.',
                     '# Browser authentication is handled by Hub web_login.')


class Error(Exception): pass


def configured_origin(config, certificate_name):
    try:
        origin = config['enrollment']['public_url']
        if (not isinstance(origin, str)
                or not re.fullmatch(r'https://(?i:' + re.escape(certificate_name) + r')(?::[0-9]{1,5})?', origin, re.ASCII)
                or urlsplit(origin).port == 0):
            raise ValueError()
    except (KeyError, TypeError, ValueError):
        raise Error('Hub 配置 enrollment.public_url 必须是与当前证书匹配的 HTTPS 地址。') from None
    return origin


def check_web_origin(nginx, origin):
    endpoint = urlsplit(origin)
    port = str(endpoint.port or 443)
    if (len(re.findall(r'^[ \t]*server_name[ \t]+' + re.escape(endpoint.hostname) + r';[ \t]*$', nginx, re.I | re.M)) != 1
            or not re.search(r'^[ \t]*listen[ \t]+(?:(?:127\.0\.0\.1|0\.0\.0\.0|\*):)?' + port
                             + r'[ \t]+ssl(?:[ \t]+default_server)?;[ \t]*$', nginx, re.M)):
        raise Error('Hub 的 enrollment.public_url 与 Nginx 的地址或 HTTPS 监听端口不匹配。')


def bootstrap(template, origin, raw, files, update=False):
    return (template.replace('@@PUBLIC_URL@@', origin).replace('@@FILES@@', ' '.join(files))
            .replace('@@MANIFEST_SHA@@', hashlib.sha256(raw).hexdigest())
            .replace('@@HUB_VERSION@@', VERSION).replace('@@MODE@@', 'downloads' if update else 'install')
            .replace('@@ENTRYPOINT@@', 'downloads.py' if update else 'install.py'))


def render_files(bundle, origin, files):
    raw = (bundle / 'manifest.json').read_bytes()
    hub = {name: (bundle / name).read_bytes() for name in ['manifest.json', *files]}
    for name, update in [('install.sh', False), ('update-downloads.sh', True)]:
        hub[name] = bootstrap((bundle / 'hub-install.sh.in').read_text(), origin, raw, files, update).encode()
    rejoin = {'install.py': (bundle / 'agent-install.py').read_bytes(),
              'rejoin.py': (bundle / 'agent-rejoin.py').read_bytes()}
    script = (bundle / 'agent-rejoin.sh.in').read_text().replace('@@SOURCE@@', origin + '/agent-rejoin/v1')
    for name, marker in [('rejoin.py', '@@REJOIN_SHA@@'), ('install.py', '@@INSTALL_SHA@@')]:
        script = script.replace(marker, hashlib.sha256(rejoin[name]).hexdigest())
    rejoin['rejoin.sh'] = script.encode()
    rejoin['manifest.json'] = (json.dumps({'version': 'rejoin-v1', 'files': {
        name: {'size': len(data), 'sha256': hashlib.sha256(data).hexdigest()} for name, data in rejoin.items()
    }}, indent=2) + '\n').encode()
    return hub, rejoin


def locations(files, hub=None, rejoin=None):
    hub = HUB if hub is None else hub
    rejoin = REJOIN if rejoin is None else rejoin
    result = '        # TinyProbe self-contained downloads v2\n'
    for prefix, directory, names in [('/hub-install/v2/', hub, ['install.sh', 'update-downloads.sh', 'manifest.json', *files]),
                                      ('/agent-rejoin/v1/', rejoin, REJOIN_NAMES)]:
        for name in names:
            result += ('        location = ' + prefix + name + ' { auth_basic off; alias ' + str(directory / name)
                       + '; default_type application/octet-stream; limit_except GET { deny all; } }\n')
    return result


def regular(path, mode=None):
    info = path.lstat()
    if (not stat.S_ISREG(info.st_mode) or info.st_nlink != 1 or info.st_uid != os.geteuid()
            or info.st_mode & 0o022 or (mode is not None and stat.S_IMODE(info.st_mode) != mode)):
        raise Error('文件权限或类型不安全：' + str(path))
    return info


def directory(path, mode=0o755):
    if path.exists() or path.is_symlink():
        info = path.lstat()
        if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.geteuid() or stat.S_IMODE(info.st_mode) != mode:
            raise Error('目录不匹配：' + str(path))
    else:
        path.mkdir(mode=mode); path.chmod(mode)


def atomic(path, data, mode=0o600, uid=0, gid=0):
    if path.is_symlink(): raise Error('拒绝替换符号链接。')
    tmp = path.with_name(path.name + '.new-' + secrets.token_hex(8))
    fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_EXCL, mode)
    try:
        with os.fdopen(fd, 'wb') as out:
            os.fchown(out.fileno(), uid, gid); os.fchmod(out.fileno(), mode)
            out.write(data); out.flush(); os.fsync(out.fileno())
        os.replace(tmp, path)
        fd = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY)
        try: os.fsync(fd)
        finally: os.close(fd)
    finally:
        if tmp.exists(): tmp.unlink()


def publish_files(directory_path, values):
    directory(directory_path.parent); directory(directory_path)
    for name, data in values.items():
        path = directory_path / name
        if path.exists() or path.is_symlink():
            regular(path, 0o644)
            if path.read_bytes() != data: raise Error('固定发行文件冲突，拒绝覆盖：' + str(path))
        else: atomic(path, data, 0o644)


def uses_web_login(text):
    return any(marker in text for marker in WEB_LOGIN_MARKERS)


def augment(original, origin, files):
    text = original.decode()
    check_web_origin(text, origin)
    if uses_web_login(text):
        browser_include = 'include ' + str(WEB.parent / 'browser-proxy.conf') + ';'
        authenticates = browser_include in text and 'proxy_set_header Cookie $http_cookie;' in text
    else:
        authenticates = 'auth_basic_user_file ' + str(WEB.parent / 'dashboard.htpasswd') + ';' in text
    if (text.count('    server {') != 1 or text.count('        location / {') != 1
            or not authenticates
            or 'include ' + str(WEB.parent / 'management-header.conf') + ';' not in text
            or '/agent-rejoin/' in text or '/hub-install/v2/' in text):
        raise Error('无法识别当前 nginx 配置，或下载路由已存在。')
    return text.replace('        location / {', locations(files) + '        location / {').encode()


def run(args):
    try:
        return subprocess.run(args, check=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=40).stdout.decode().strip()
    except (OSError, subprocess.SubprocessError): raise Error('Web 校验或重载失败，请检查 tinyprobe-web 日志。') from None


def already_installed(original, origin, files, hub_files, rejoin_files):
    if b'/hub-install/v2/' not in original and b'/agent-rejoin/' not in original: return False
    block = locations(files).encode()
    if original.count(block) != 1 or augment(original.replace(block, b'', 1), origin, files) != original:
        raise Error('已有下载路由不完全匹配固定版本，拒绝接管。')
    for destination, values in [(HUB, hub_files), (REJOIN, rejoin_files)]:
        for name, data in values.items():
            regular(destination / name, 0o644)
            if (destination / name).read_bytes() != data: raise Error('已有下载文件与本次发行不一致。')
    return True


def verify(origin, hub_files, rejoin_files):
    endpoint = urlsplit(origin)
    web_login = uses_web_login(WEB.read_text())

    class LocalTLS(http.client.HTTPSConnection):
        def connect(self):
            self.sock = self._context.wrap_socket(socket.create_connection(('127.0.0.1', self.port), timeout=8), server_hostname=self.host)

    protected = ['/', '/api/admin/v1/nodes', '/agent-rejoin/v1/state.json', '/hub-install/v2/state.json']
    checks = [(path, 401, None) for path in protected]
    if web_login:
        checks[0] = ('/', 303, None)
        checks.append(('/login', 200, None))
    checks.extend(('/hub-install/v2/' + name, 200, data) for name, data in hub_files.items())
    checks.extend(('/agent-rejoin/v1/' + name, 200, data) for name, data in rejoin_files.items())
    for path, status, data in checks:
        time.sleep(.6)  # Existing nginx rate limit remains unchanged.
        c = LocalTLS(endpoint.hostname, endpoint.port or 443, context=ssl.create_default_context())
        try:
            c.request('GET', path); response = c.getresponse(); body = response.read((len(data) if data is not None else 4096) + 1)
            if (response.status != status or (data is not None and body != data)
                    or (web_login and response.getheader('WWW-Authenticate') is not None)
                    or (status == 303 and not (response.getheader('Location') or '').startswith('/login?'))):
                raise Error('下载内容或认证边界验收失败。')
        finally: c.close()


def apply_update(bundle, origin, files, digest):
    journal = STATE / 'state.json'
    hub_files, rejoin_files = render_files(bundle, origin, files)
    info = regular(WEB); metadata = [info.st_uid, info.st_gid, stat.S_IMODE(info.st_mode)]
    if journal.exists() or journal.is_symlink():
        regular(journal, 0o600); state = json.loads(journal.read_bytes())
        # 旧记录只保存域名，当时下载站固定监听 8443。
        recorded_origin = state['origin'] if 'origin' in state else 'https://' + state['domain'] + ':8443'
        if state['digest'] != digest or recorded_origin != origin or state['metadata'] != metadata:
            raise Error('已有不同的更新恢复记录，拒绝覆盖。')
    else:
        original = WEB.read_bytes()
        if already_installed(original, origin, files, hub_files, rejoin_files):
            verify(origin, hub_files, rejoin_files); return
        state = dict(digest=digest, origin=origin, metadata=metadata, phase='prepared',
                     before=base64.b64encode(original).decode(), candidate=base64.b64encode(augment(original, origin, files)).decode())
        atomic(journal, json.dumps(state).encode())
    before = base64.b64decode(state['before'], validate=True); candidate = base64.b64decode(state['candidate'], validate=True)
    if augment(before, origin, files) != candidate:
        raise Error('下载站恢复记录与当前 Hub 配置不匹配。')
    def save(phase):
        state['phase'] = phase; atomic(journal, json.dumps(state).encode())
    def check():
        current_info = regular(WEB)
        if [current_info.st_uid, current_info.st_gid, stat.S_IMODE(current_info.st_mode)] != metadata or WEB.read_bytes() not in [before, candidate]:
            raise Error('nginx 已被其他操作修改，拒绝自动覆盖；保留恢复记录。')
    def replace(data): atomic(WEB, data, metadata[2], metadata[0], metadata[1])
    def rollback():
        check(); save('rollback_pending'); replace(before)
        run(['systemctl', 'reload', 'tinyprobe-web']); save('prepared')
    check()
    if state['phase'] in ['switched', 'rollback_pending']: rollback()
    elif state['phase'] not in ['prepared', 'complete']: raise Error('未知恢复阶段。')
    if state['phase'] == 'complete':
        if WEB.read_bytes() != candidate: raise Error('已完成状态与当前配置不匹配。')
        verify(origin, hub_files, rejoin_files); return
    publish_files(HUB, hub_files); publish_files(REJOIN, rejoin_files)
    atomic(STATE / 'candidate.conf', candidate, 0o600)
    run(['/usr/sbin/nginx', '-t', '-c', str(STATE / 'candidate.conf')])
    try:
        check(); save('switched'); replace(candidate)
        run(['systemctl', 'reload', 'tinyprobe-web'])
        verify(origin, hub_files, rejoin_files)
        check()
        if WEB.read_bytes() != candidate: raise Error('验收期间配置发生变化。')
        save('complete')
    except BaseException:
        try: rollback()
        except BaseException: raise Error('下载站更新未完成，自动回滚也未完成；请重试同一命令完成恢复，勿删除状态目录。') from None
        raise


def main():
    parser = argparse.ArgumentParser(description='仅补齐本机 Hub 的下载站')
    parser.add_argument('--bundle-dir', required=True); args = parser.parse_args()
    if os.geteuid() != 0 or sys.platform != 'linux' or not Path('/run/systemd/system').is_dir(): raise Error('需要 Linux systemd root。')
    fd = os.open('/var/lib', os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        try: fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError: raise Error('另一 Hub 安装、更新或卸载正在运行。') from None
        update_downloads(args)
    finally: os.close(fd)


def update_downloads(args):
    bundle = Path(args.bundle_dir).resolve()
    spec = importlib.util.spec_from_file_location('hub_installer_downloads', bundle / 'install.py')
    installer = importlib.util.module_from_spec(spec); spec.loader.exec_module(installer)
    digest = installer.verify_bundle(bundle)
    config_path = Path('/etc/tinyprobe-hub/hub.json')
    certificate_path = WEB.with_name('domain-certificate.json')
    for p in [WEB, STATE, HUB, REJOIN, config_path, certificate_path]: installer.safe_parents(p)
    regular(config_path); regular(certificate_path); regular(WEB)
    certificate_name = installer.public_host(json.loads(certificate_path.read_bytes())['name'])
    origin = configured_origin(json.loads(config_path.read_bytes()), certificate_name)
    check_web_origin(WEB.read_text(), origin)
    if '-c /etc/tinyprobe-web/nginx.conf ' not in run(['systemctl', 'show', 'tinyprobe-web', '-p', 'ExecStart', '--value']):
        raise Error('Web 服务不是标准配置，拒绝更新。')
    run(['systemctl', 'is-active', 'tinyprobe-web', 'tinyprobe-hub'])
    # Check all existing destination directories before writing the update journal.
    for p, mode in [(STATE, 0o700), (HUB.parent, 0o755), (HUB, 0o755), (REJOIN.parent, 0o755), (REJOIN, 0o755)]:
        if p.exists() or p.is_symlink():
            info = p.lstat()
            if not stat.S_ISDIR(info.st_mode) or info.st_uid != 0 or stat.S_IMODE(info.st_mode) != mode: raise Error('更新目标目录不安全。')
    rendered = render_files(bundle, origin, installer.FILES)
    if not (STATE / 'state.json').exists():
        if already_installed(WEB.read_bytes(), origin, installer.FILES, *rendered):
            verify(origin, *rendered)
            print('✅ 当前 Hub 的下载站完整，校验通过。'); return
        augment(WEB.read_bytes(), origin, installer.FILES)
    for dest, values in zip([HUB, REJOIN], rendered):
        for name, data in values.items():
            p = dest / name
            if p.exists() or p.is_symlink():
                regular(p, 0o644)
                if p.read_bytes() != data: raise Error('固定下载文件冲突，拒绝覆盖。')
    print('将为 ' + origin + ' 补齐下载站。')
    if input('继续？[y/N] ').lower() != 'y': raise Error('已取消，未修改。')
    directory(STATE, 0o700)
    fd = os.open(STATE, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        try: fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError: raise Error('另一下载站更新正在运行。') from None
        apply_update(bundle, origin, installer.FILES, digest)
    finally: os.close(fd)
    print('✅ 下载站已补齐并验证：' + origin)


if __name__ == '__main__':
    def interrupted(*_): raise KeyboardInterrupt()
    for sig in [signal.SIGTERM, signal.SIGHUP]: signal.signal(sig, interrupted)
    try: main()
    except (Exception, KeyboardInterrupt) as error:
        print(str(error) if isinstance(error, Error) else '更新中断或环境异常。未重装应用，请检查恢复状态后重试。', file=sys.stderr); sys.exit(1)
