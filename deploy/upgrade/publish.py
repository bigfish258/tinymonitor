#!/usr/bin/env python3
"""只发布固定 Agent 升级包；保留现有应用和网页登录。"""
import argparse
import base64
import fcntl
import hashlib
import http.client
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

RELEASE = '20261201-v0-1-1'
NAMES = ('upgrade.sh', 'upgrade.py', 'common.py', 'manifest.json', 'THIRD_PARTY_NOTICES', 'agent-linux-amd64', 'agent-linux-arm64')
DEST = Path('/opt/tinyprobe-agent-upgrade') / RELEASE
STATE = Path('/var/lib/tinyprobe-upgrade-publish') / RELEASE
WEB = Path('/etc/tinyprobe-web/nginx.conf')
PREFIX = '/agent-upgrade/' + RELEASE + '/'
HUB_CONFIG = Path('/etc/tinyprobe-hub/hub.json')
# 此发布器独立上传。固定同版本 upgrade.sh.in，替换实例地址和 manifest 摘要后核对整个入口。
BOOTSTRAP_TEMPLATE_SHA256 = 'bb20a7c4bac4f986f6a1726f32c3a96d3510064bca1b85f0fa0804dc182e0d4c'


class Error(Exception):
    pass


def regular(path):
    info = path.lstat()
    if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1 or info.st_uid != os.geteuid() or info.st_mode & 0o022:
        raise Error('文件类型或权限不安全：' + str(path))
    return info


def read_public_origin(path):
    regular(path)
    try:
        value = json.loads(path.read_bytes())['enrollment']['public_url']
        if not isinstance(value, str) or not re.fullmatch(r'https://(?:[a-zA-Z0-9.-]+|\[[a-fA-F0-9:]+\])(?::[0-9]+)?', value):
            raise ValueError
        endpoint = urlsplit(value)
        if not endpoint.hostname or endpoint.port == 0:
            raise ValueError
    except (KeyError, TypeError, ValueError):
        raise Error('Hub 配置缺少有效的 enrollment.public_url，需要 HTTPS 地址。') from None
    return endpoint


def ensure_directory(path, mode):
    try:
        path.mkdir(mode=mode)
    except FileExistsError:
        pass
    else:
        path.chmod(mode)
    info = path.lstat()
    if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.geteuid() or stat.S_IMODE(info.st_mode) != mode:
        raise Error('目录类型或权限不匹配：' + str(path))


def atomic(path, data, mode=0o600, uid=None, gid=None):
    if path.is_symlink():
        raise Error('拒绝替换符号链接。')
    temporary = path.with_name(path.name + '.new-' + secrets.token_hex(8))
    fd = os.open(temporary, os.O_WRONLY | os.O_CREAT | os.O_EXCL, mode)
    try:
        with os.fdopen(fd, 'wb') as out:
            os.fchmod(out.fileno(), mode)
            if uid is not None:
                os.fchown(out.fileno(), uid, gid)
            out.write(data); out.flush(); os.fsync(out.fileno())
        os.replace(temporary, path)
        parent = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY)
        try: os.fsync(parent)
        finally: os.close(parent)
    finally:
        if temporary.exists(): temporary.unlink()


def bundle_files(bundle, endpoint):
    if set(p.name for p in bundle.iterdir()) != set(NAMES):
        raise Error('升级包文件清单不匹配。')
    for name in NAMES:
        regular(bundle / name)
    values = {name: (bundle / name).read_bytes() for name in NAMES}
    manifest = json.loads(values['manifest.json'])
    if manifest.get('version') != RELEASE or set(manifest.get('files', {})) != set(NAMES) - {'manifest.json', 'upgrade.sh'}:
        raise Error('升级包版本或 manifest 清单不匹配。')
    for name, expected in manifest['files'].items():
        if expected != {'size': len(values[name]), 'sha256': hashlib.sha256(values[name]).hexdigest()}:
            raise Error('升级包校验失败：' + name)
    digest = hashlib.sha256(values['manifest.json']).hexdigest()
    origin = endpoint.geturl().encode()
    script = values['upgrade.sh']
    template = script.replace(origin, b'@@PUBLIC_URL@@').replace(digest.encode(), b'@@MANIFEST_SHA@@')
    if (script.count(origin) != 1 or script.count(digest.encode()) != 1
            or hashlib.sha256(template).hexdigest() != BOOTSTRAP_TEMPLATE_SHA256):
        raise Error('升级入口与本 Hub 地址、固定模板或 manifest 摘要不匹配。')
    return values, digest


def block():
    result = '        # TinyProbe fixed agent upgrade ' + RELEASE + '\n'
    for name in NAMES:
        result += ('        location = ' + PREFIX + name + ' { auth_basic off; alias ' + str(DEST / name)
                   + '; default_type application/octet-stream; limit_except GET { deny all; } }\n')
    return result.encode()


def augment(before, endpoint):
    login_markers = (b'# Hub web_login checks all browser pages and APIs.',
                     b'# Browser authentication is handled by Hub web_login.')
    if (before.count(b'    server {') != 1 or before.count(b'        location / {') != 1
            or not re.search(rb'(?im)^[ \t]*server_name\s+' + re.escape(endpoint.hostname.encode()) + rb';[ \t]*$', before)
            or not re.search(rb'(?m)^[ \t]*listen[ \t]+(?:[^\s;]+:)?' + str(endpoint.port or 443).encode()
                             + rb'[ \t]+ssl(?:[ \t]+[^;\n]+)?;', before)
            or not any(marker in before for marker in login_markers)
            or b'proxy_set_header Cookie $http_cookie;' not in before or PREFIX.encode() in before):
        raise Error('当前不是预期的网页登录配置，或已有不同升级路由；拒绝覆盖。')
    return before.replace(b'        location / {', block() + b'        location / {')


def run(argv):
    try:
        return subprocess.run(argv, check=True, capture_output=True, timeout=40).stdout.decode().strip()
    except (OSError, subprocess.SubprocessError):
        raise Error('Web 校验或重载失败。') from None


def verify(values, endpoint):
    class LocalTLS(http.client.HTTPSConnection):
        def connect(self):
            self.sock = self._context.wrap_socket(socket.create_connection(('127.0.0.1', self.port), timeout=8), server_hostname=self.host)
    checks = [('GET', PREFIX + name, 200, data) for name, data in values.items()]
    checks += [('HEAD', PREFIX + name, 200, b'') for name in values]
    checks += [('GET', '/', 303, None), ('GET', '/login', 200, None),
               ('GET', '/api/auth/session', 401, None), ('GET', PREFIX + 'state.json', 401, None),
               ('POST', PREFIX + 'upgrade.sh', 403, None)]
    for index, (method, path, status, data) in enumerate(checks):
        time.sleep(.15)
        ready_deadline = time.monotonic() + 10
        while True:
            connection = LocalTLS(endpoint.hostname, endpoint.port or 443, context=ssl.create_default_context())
            try:
                connection.request(method, path)
                response = connection.getresponse()
                body = response.read(len(data) + 1 if data is not None else 16384)
                # reload 返回时旧 worker 仍可能接到首个请求，先等精确下载路由就绪。
                if index == 0 and response.status == 401 and time.monotonic() < ready_deadline:
                    time.sleep(.25)
                    continue
                if (response.status != status or (data is not None and body != data)
                        or (method == 'HEAD' and response.getheader('Content-Length') != str(len(values[path.removeprefix(PREFIX)])))
                        or response.getheader('WWW-Authenticate') is not None
                        or (path == '/' and not (response.getheader('Location') or '').startswith('/login?'))):
                    raise Error('公开下载或网页登录边界验收失败：' + method + ' ' + path
                                + '，HTTP ' + str(response.status) + '。')
                break
            finally:
                connection.close()


def publish(values, digest, endpoint):
    record = STATE / 'state.json'
    info = regular(WEB)
    metadata = [info.st_uid, info.st_gid, stat.S_IMODE(info.st_mode)]
    if record.exists() or record.is_symlink():
        if stat.S_IMODE(regular(record).st_mode) != 0o600:
            raise Error('发布记录必须仅 root 可读写。')
        state = json.loads(record.read_bytes())
        if state['digest'] != digest or state['metadata'] != metadata:
            raise Error('已有不同发行或权限的发布记录，拒绝覆盖。')
    else:
        before = WEB.read_bytes()
        if before.count(block()) == 1:
            if augment(before.replace(block(), b'', 1), endpoint) != before:
                raise Error('已有路由不匹配。')
            for name, data in values.items():
                if stat.S_IMODE(regular(DEST / name).st_mode) != 0o644 or (DEST / name).read_bytes() != data:
                    raise Error('固定下载文件冲突。')
            verify(values, endpoint)
            return
        state = {'digest': digest, 'metadata': metadata, 'phase': 'prepared',
                 'before': base64.b64encode(before).decode(), 'candidate': base64.b64encode(augment(before, endpoint)).decode()}
        atomic(record, json.dumps(state).encode())
    before = base64.b64decode(state['before'], validate=True)
    candidate = base64.b64decode(state['candidate'], validate=True)
    if augment(before, endpoint) != candidate:
        raise Error('发布恢复记录不匹配固定路由。')

    def save(phase):
        state['phase'] = phase
        atomic(record, json.dumps(state).encode())

    def check():
        current = regular(WEB)
        if [current.st_uid, current.st_gid, stat.S_IMODE(current.st_mode)] != metadata or WEB.read_bytes() not in (before, candidate):
            raise Error('Web 配置已被其他操作修改；保留恢复记录，不覆盖。')

    def replace(data):
        atomic(WEB, data, metadata[2], metadata[0], metadata[1])

    def rollback():
        check(); save('rollback_pending'); replace(before)
        run(['systemctl', 'reload', 'tinyprobe-web']); save('prepared')

    check()
    if state['phase'] in ('switching', 'rollback_pending'):
        rollback()
    if state['phase'] == 'complete':
        if WEB.read_bytes() != candidate:
            raise Error('已发布状态与当前配置不符。')
    elif state['phase'] == 'prepared':
        for name, data in values.items():
            path = DEST / name
            if path.exists() or path.is_symlink():
                existing = regular(path)
                if stat.S_IMODE(existing.st_mode) != 0o644 or path.read_bytes() != data:
                    raise Error('固定发行文件冲突，拒绝覆盖：' + name)
            else:
                atomic(path, data, 0o644)
        atomic(STATE / 'candidate.conf', candidate)
        run(['/usr/sbin/nginx', '-t', '-c', str(STATE / 'candidate.conf')])
        try:
            check(); save('switching'); replace(candidate)
            run(['systemctl', 'reload', 'tinyprobe-web'])
            verify(values, endpoint); check()
            if WEB.read_bytes() != candidate:
                raise Error('验收期间 Web 配置已变化。')
            save('complete')
        except BaseException:
            try: rollback()
            except BaseException:
                raise Error('发布与自动回退未完成；请重试同一命令，勿删除恢复目录。') from None
            raise
        return
    else:
        raise Error('未知发布阶段。')
    for name, data in values.items():
        if stat.S_IMODE(regular(DEST / name).st_mode) != 0o644 or (DEST / name).read_bytes() != data:
            raise Error('已发布文件与固定发行不符。')
    verify(values, endpoint)


def main():
    parser = argparse.ArgumentParser(description='发布固定 Agent 升级入口，不升级应用')
    parser.add_argument('--bundle-dir', required=True)
    parser.add_argument('--hub-config', type=Path, default=HUB_CONFIG)
    args = parser.parse_args()
    if os.geteuid() != 0 or sys.platform != 'linux' or not Path('/run/systemd/system').is_dir():
        raise Error('需要 Linux systemd root。')
    fd = os.open('/var/lib', os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        try: fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError: raise Error('另一 Hub 安装、更新或卸载正在运行。') from None
        publish_bundle(args)
    finally:
        os.close(fd)


def publish_bundle(args):
    endpoint = read_public_origin(args.hub_config)
    values, digest = bundle_files(Path(args.bundle_dir), endpoint)
    # 每一级父目录都拒绝符号链接和非 root 可写目录。
    for target, mode in ((DEST, 0o755), (STATE, 0o700)):
        for parent in reversed(target.parent.parents):
            info = parent.lstat()
            if not stat.S_ISDIR(info.st_mode) or info.st_uid != 0 or info.st_mode & 0o022:
                raise Error('发布父目录不安全。')
        ensure_directory(target.parent, mode)
        ensure_directory(target, mode)
    for parent in WEB.parents:
        info = parent.lstat()
        if not stat.S_ISDIR(info.st_mode) or info.st_uid != 0 or info.st_mode & 0o022:
            raise Error('Web 父目录不安全。')
    fd = os.open(STATE, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        try: fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError: raise Error('另一升级包发布正在运行。') from None
        run(['systemctl', 'is-active', 'tinyprobe-web', 'tinyprobe-hub'])
        publish(values, digest, endpoint)
    finally:
        os.close(fd)
    print('固定升级入口已通过验证。在目标 VPS 上执行以下命令。')
    print(f"""bash -o pipefail -c 'curl --proto "=https" --tlsv1.2 -fsS {endpoint.geturl()}{PREFIX}upgrade.sh | bash'""")


if __name__ == '__main__':
    def interrupted(*_): raise KeyboardInterrupt()
    for sig in (signal.SIGTERM, signal.SIGHUP): signal.signal(sig, interrupted)
    try: main()
    except (Exception, KeyboardInterrupt) as error:
        print(str(error) if isinstance(error, Error) else '发布中断或环境异常；保留恢复记录，请核查后重试。', file=sys.stderr)
        sys.exit(1)
