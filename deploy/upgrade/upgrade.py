#!/usr/bin/env python3
"""只更新本机 Agent 程序；配置和节点身份保持原样。"""
import argparse
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import platform
import pwd
import re
import signal
import stat
import subprocess
import sys
import time

_common = Path(__file__).with_name('common.py')
if not _common.exists():
    _common = Path(__file__).resolve().parents[1] / 'enroll/install.py'
_spec = importlib.util.spec_from_file_location('upgrade_common', _common)
common = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(common)

VERSION = '20261201-v0-1-1'
FILES = {'upgrade.py', 'common.py', 'THIRD_PARTY_NOTICES', 'agent-linux-amd64', 'agent-linux-arm64'}
BINARY = Path('/usr/local/bin/tinyprobe-agent')
CONFIG = Path('/etc/tinyprobe/agent.json')
STATE = Path('/etc/tinyprobe-upgrade') / VERSION
UNIT = 'tinyprobe-agent'


class Error(Exception):
    pass


def digest(data):
    return hashlib.sha256(data).hexdigest()


def regular(path, owner=None):
    info = path.lstat()
    if (not stat.S_ISREG(info.st_mode) or info.st_nlink != 1 or info.st_mode & 0o022
            or (owner is not None and info.st_uid != owner)):
        raise Error('文件类型、所有者或权限不安全，未自动覆盖。')
    return info


def safe_parents(path):
    for parent in path.parents:
        info = parent.lstat()
        if not stat.S_ISDIR(info.st_mode) or info.st_uid != 0 or info.st_mode & 0o022:
            raise Error('目标目录不安全，未自动覆盖。')


def signature(path):
    info = regular(path)
    return [info.st_uid, info.st_gid, stat.S_IMODE(info.st_mode), digest(path.read_bytes())]


def verify_bundle(bundle, arch):
    regular(bundle / 'manifest.json')
    manifest = json.loads((bundle / 'manifest.json').read_bytes())
    if manifest.get('version') != VERSION or set(manifest.get('files', {})) != FILES:
        raise Error('不是此命令对应的固定升级发行包。')
    for name in ['upgrade.py', 'common.py', 'THIRD_PARTY_NOTICES', 'agent-linux-' + arch]:
        info = regular(bundle / name)
        expected = manifest['files'][name]
        if (info.st_size > 64 * 1024 * 1024 or info.st_size != expected['size']
                or digest((bundle / name).read_bytes()) != expected['sha256']):
            raise Error('升级包校验失败，未停止 Agent。')


def command(argv):
    try:
        return subprocess.run(argv, check=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                              timeout=45).stdout.decode().strip()
    except (OSError, subprocess.SubprocessError):
        raise Error('本机校验或服务操作失败，请检查 tinyprobe-agent 日志。') from None


def service():
    keys = ['User', 'Group', 'ActiveState', 'MainPID', 'InvocationID', 'FragmentPath',
            'DropInPaths', 'ExecStart', 'ExecStartPre', 'EnvironmentFiles']
    raw = command(['/usr/bin/systemctl', 'show', UNIT, *['-p' + key for key in keys]])
    return dict(line.split('=', 1) for line in raw.splitlines() if '=' in line)


def service_signature(info):
    stable = {key: value for key, value in info.items()
              if key not in ['ActiveState', 'MainPID', 'InvocationID']}
    for key in ['ExecStart', 'ExecStartPre']:
        if key in stable:
            stable[key] = re.sub(r' ; start_time=.*?(?= \})', '', stable[key])
    return digest(json.dumps(stable, sort_keys=True).encode())


class Upgrade:
    def __init__(self, bundle, binary=BINARY, config=CONFIG, state_dir=STATE):
        self.bundle, self.binary, self.config, self.directory = bundle, binary, config, state_dir
        self.journal, self.backup = state_dir / 'state.json', state_dir / 'previous-agent'
        self.candidate = binary.with_name('.tinyprobe-agent-upgrade-' + VERSION)
        self.state = None

    def save(self, phase):
        self.state['phase'] = phase
        common.atomic_write(self.journal, json.dumps(self.state).encode())

    def unchanged(self):
        for name, expected in self.state['protected'].items():
            if signature(Path(name)) != expected:
                raise Error('配置、凭据或服务文件已被其他操作修改，拒绝自动覆盖。')
        if service_signature(service()) != self.state['service']:
            raise Error('服务参数发生变化，拒绝自动覆盖。')

    def running(self, expected):
        info = service()
        pid, invocation = info.get('MainPID', ''), info.get('InvocationID', '')
        if (info.get('ActiveState') != 'active' or not pid.isdigit() or int(pid) <= 1
                or not re.fullmatch('[a-f0-9]{32}', invocation)):
            raise Error('Agent 未保持运行。')
        try:
            actual = digest(Path('/proc', pid, 'exe').read_bytes())
        except OSError:
            raise Error('无法核对运行中的 Agent 程序。') from None
        if actual != expected:
            raise Error('运行中的 Agent 与磁盘版本不一致。')
        return pid, invocation

    def confirm(self, expected, timeout=75):
        identity = self.wait_running(expected)
        deadline = time.monotonic() + timeout
        while True:
            if self.running(expected) != identity:
                raise Error('验收期间 Agent 发生重启，不能确认新版稳定上报。')
            logs = command(['/usr/bin/journalctl', '-u', UNIT, '--no-pager', '-o', 'json', '-n', '200',
                            '_SYSTEMD_INVOCATION_ID=' + identity[1], '_PID=' + identity[0]])
            for line in logs.splitlines():
                try:
                    record = json.loads(line)
                    event = json.loads(record.get('MESSAGE', ''))
                except (ValueError, TypeError):
                    continue
                if (record.get('_SYSTEMD_INVOCATION_ID') == identity[1] and record.get('_PID') == identity[0]
                        and isinstance(event, dict) and event.get('component') == 'agent'
                        and event.get('event') == 'first_upload_accepted'
                        and isinstance(event.get('batch_id'), str) and event['batch_id']):
                    if self.running(expected) != identity:
                        raise Error('确认回执时 Agent 已更换进程。')
                    return
            if time.monotonic() >= deadline:
                raise Error('未在期限内确认本次进程收到 Hub 接收回执。')
            time.sleep(3)

    def wait_running(self, expected):
        # Type=simple 的 restart 返回时，子进程可能尚未 exec 到 Agent。
        deadline = time.monotonic() + 10
        while True:
            try:
                return self.running(expected)
            except Error:
                if time.monotonic() >= deadline:
                    raise
                time.sleep(.25)

    def rollback(self):
        self.unchanged()
        if signature(self.backup)[3] != self.state['before'][3]:
            raise Error('旧程序备份不匹配，拒绝自动恢复。')
        if signature(self.binary)[3] not in [self.state['before'][3], self.state['target']]:
            raise Error('程序被其他操作修改，拒绝自动恢复。')
        self.save('rollback_pending')
        uid, gid, mode, _ = self.state['before']
        common.atomic_write(self.binary, self.backup.read_bytes(), mode, uid, gid)
        command(['/usr/bin/systemctl', 'restart', UNIT])
        self.wait_running(self.state['before'][3])
        self.save('rolled_back')

    def execute(self, arch, protected, info):
        payload = (self.bundle / ('agent-linux-' + arch)).read_bytes()
        target = digest(payload)
        if self.journal.exists() or self.journal.is_symlink():
            if stat.S_IMODE(regular(self.journal, 0).st_mode) != 0o600:
                raise Error('升级恢复记录权限不安全。')
            self.state = json.loads(self.journal.read_bytes())
            if self.state.get('version') != VERSION or self.state.get('target') != target:
                raise Error('已有不同升级事务，拒绝接管。')
            self.unchanged()
            if self.state['phase'] in ['switching', 'rollback_pending']:
                self.rollback()
                info = service()
            elif self.state['phase'] not in ['prepared', 'rolled_back', 'complete']:
                raise Error('未知升级恢复阶段，保留材料等待检查。')
        current = signature(self.binary)
        if current[3] == target:
            self.confirm(target)
            if self.state:
                self.unchanged()
            common.persist_agent_notice(self.bundle)
            if self.state:
                self.save('complete')
            print('✅ 当前已是固定版本 ' + VERSION + '；已确认本进程上报，未重启。')
            return
        if info.get('ActiveState') != 'active':
            raise Error('只升级正在运行的 Agent；请先修复原服务，不自动接管失败安装。')
        if self.state is None:
            if self.backup.exists() or self.backup.is_symlink():
                raise Error('存在无对应记录的备份，拒绝覆盖。')
            common.atomic_write(self.backup, self.binary.read_bytes())
            self.state = dict(version=VERSION, target=target, before=current,
                              protected=protected, service=service_signature(info))
            self.save('prepared')
        elif current != self.state['before']:
            raise Error('原程序与升级记录不匹配。')
        if self.candidate.exists() or self.candidate.is_symlink():
            if signature(self.candidate) != [0, 0, 0o755, target]:
                raise Error('候选程序路径冲突，拒绝覆盖。')
        else:
            common.atomic_write(self.candidate, payload, 0o755)
        try:
            command(['/usr/sbin/runuser', '-u', 'tinyprobe', '--', str(self.candidate),
                     'validate', '--config', str(self.config)])
            self.unchanged()
            self.save('switching')
            common.atomic_write(self.binary, payload, current[2], current[0], current[1])
            command(['/usr/bin/systemctl', 'restart', UNIT])
            print('新版已启动，等待本次进程的 Hub 接收回执（最多 75 秒）…', flush=True)
            self.confirm(target)
            self.unchanged()
            common.persist_agent_notice(self.bundle)
            self.save('complete')
        except BaseException as error:
            if self.state['phase'] == 'switching':
                try:
                    self.rollback()
                except BaseException:
                    raise Error('升级未完成且自动回退未完成；请重试同一命令恢复，勿删除恢复目录。') from None
                reason = ' 原因：' + str(error) if isinstance(error, Error) else ''
                raise Error('升级未通过验收，已恢复旧程序并重新启动；请检查 Agent 日志。' + reason) from None
            raise
        finally:
            if self.candidate.exists() and signature(self.candidate) == [0, 0, 0o755, target]:
                self.candidate.unlink()
        print('✅ 升级完成：' + VERSION + '，Hub 已确认新进程上报；节点身份和配置未变。')


def main():
    parser = argparse.ArgumentParser(description='保留节点身份的固定版本 Agent 升级')
    parser.add_argument('--bundle-dir', required=True)
    args = parser.parse_args()
    if os.geteuid() != 0 or sys.platform != 'linux' or not Path('/run/systemd/system').is_dir():
        raise Error('需要 Debian／Ubuntu systemd 上的 root。')
    distro = dict(line.split('=', 1) for line in Path('/etc/os-release').read_text().splitlines() if '=' in line)
    if distro.get('ID', '').strip('"') not in ['debian', 'ubuntu']:
        raise Error('仅支持 Debian／Ubuntu。')
    arch = {'x86_64': 'amd64', 'aarch64': 'arm64', 'arm64': 'arm64'}.get(platform.machine())
    if arch is None:
        raise Error('不支持此 CPU 架构。')
    bundle = Path(args.bundle_dir).resolve()
    verify_bundle(bundle, arch)
    for path in [BINARY, CONFIG, STATE.parent, Path('/etc/tinyprobe-install')]:
        safe_parents(path)
    common.secure_directory(Path('/etc/tinyprobe-install'))
    lock = common.acquire_lock(Path('/etc/tinyprobe-install'))
    try:
        common.secure_directory(STATE.parent)
        safe_parents(STATE)
        common.secure_directory(STATE)
        info = service()
        if (info.get('User') != 'tinyprobe' or info.get('Group') != 'tinyprobe'
                or 'path=/usr/local/bin/tinyprobe-agent ;' not in info.get('ExecStart', '')
                or 'argv[]=/usr/local/bin/tinyprobe-agent run --config /etc/tinyprobe/agent.json' not in info.get('ExecStart', '')):
            raise Error('不是标准的专用非 root Agent 服务，拒绝自动升级。')
        user = pwd.getpwnam('tinyprobe')
        if user.pw_uid == 0:
            raise Error('Agent 用户不能是 root。')
        regular(BINARY, 0)
        regular(CONFIG, 0)
        cfg = json.loads(CONFIG.read_bytes())
        paths = [CONFIG, Path(cfg['hub']['secret_file']), Path(cfg['hub']['ca_file']),
                 Path(info['FragmentPath']), *map(Path, info.get('DropInPaths', '').split())]
        for path in paths:
            safe_parents(path)
        protected = {str(path): signature(path) for path in paths}
        Upgrade(bundle).execute(arch, protected, info)
    finally:
        os.close(lock)


if __name__ == '__main__':
    def interrupted(*_):
        raise KeyboardInterrupt()
    for sig in [signal.SIGTERM, signal.SIGHUP]:
        signal.signal(sig, interrupted)
    try:
        main()
    except (Exception, KeyboardInterrupt) as error:
        print(str(error) if isinstance(error, (Error, common.InstallError))
              else '环境或恢复状态异常，已停止；请重试同一命令检查恢复，勿删除恢复材料。', file=sys.stderr)
        sys.exit(1)
