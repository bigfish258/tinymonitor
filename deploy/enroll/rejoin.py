#!/usr/bin/env python3
"""Explicit Agent identity replacement; never installs or changes a Hub.

install.py is bundled at a fixed hash to reuse its enrollment and durable I/O.
The one mutable application file is agent.json. Recovery lives outside it.
"""
import argparse
import base64
import copy
import datetime
import getpass
import json
import os
from pathlib import Path
import pwd
import re
import secrets
import signal
import stat
import subprocess
import sys
import time
import urllib.parse

import install as common

common.ENROLLMENT_VERSION = 'v2'
Error = common.InstallError


def origin(value):
    if not isinstance(value, str) or not re.fullmatch(r'https://[A-Za-z0-9.\-\[\]:]+', value):
        raise Error('请输入 HTTPS Hub 地址，不要带路径、密码或接入码。')
    parsed = urllib.parse.urlsplit(value)
    if not parsed.hostname or parsed.username or parsed.password or parsed.port == 0:
        raise Error('Hub 地址不合法。')
    return value


def seen(value):
    if value is None:
        return None
    try:
        result = datetime.datetime.fromisoformat(value.replace('Z', '+00:00'))
        if result.tzinfo is None:
            raise ValueError()
        return result
    except (ValueError, TypeError, AttributeError):
        raise Error('Hub 上报时间格式不合法。') from None


def command(args):
    try:
        result = subprocess.run(args, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                                text=True, timeout=45, check=False)
    except subprocess.TimeoutExpired:
        raise Error('本机服务操作超时；请检查 tinyprobe-agent 状态后重试。') from None
    if result.returncode:
        raise Error('Agent 校验或服务操作失败；请检查 journalctl -u tinyprobe-agent。')
    return result.stdout.strip()


class Rejoin:
    def __init__(self, config_dir, state_dir, user, root_uid=0):
        self.directory, self.state_dir, self.user = Path(config_dir), Path(state_dir), user
        self.root_uid = root_uid
        self.config = self.directory / 'agent.json'
        self.journal = self.state_dir / 'rejoin.json'
        self.state = None

    def regular(self, path, owner=None, mode=None):
        info = path.lstat()
        if (not stat.S_ISREG(info.st_mode) or info.st_nlink != 1
                or info.st_uid != (self.root_uid if owner is None else owner)
                or (stat.S_IMODE(info.st_mode) & 0o022)
                or (mode is not None and stat.S_IMODE(info.st_mode) != mode)):
            raise Error('文件类型、所有权或权限不安全，未覆盖任何配置。')
        return info

    def save(self):
        common.atomic_write(self.journal, json.dumps(self.state).encode(), uid=self.root_uid)

    def load(self):
        if self.journal.exists() or self.journal.is_symlink():
            self.regular(self.journal, mode=0o600)
            self.state = json.loads(self.journal.read_bytes())
            if (self.state.get('version') != 1 or not re.fullmatch('[a-f0-9]{32}', self.state['tx'])
                    or self.state['phase'] not in ['prepared', 'switching', 'rollback_pending', 'rolled_back', 'complete']):
                raise Error('重新接入恢复记录无效，已停止。')
            origin(self.state['origin'])
            for field in ['code', 'secret', 'nonce']:
                if not re.fullmatch('[a-f0-9]{64}', self.state[field]):
                    raise Error('恢复身份格式无效，已停止。')

    def bytes(self, field):
        return base64.b64decode(self.state[field], validate=True)

    def current(self):
        info = self.regular(self.config)
        if [info.st_uid, info.st_gid, stat.S_IMODE(info.st_mode)] != self.state['metadata']:
            raise Error('Agent 配置权限已被修改，拒绝覆盖；请先人工检查。')
        current = self.config.read_bytes()
        allowed = [self.bytes('before')]
        if self.state.get('candidate'):
            allowed.append(self.bytes('candidate'))
        if current not in allowed:
            raise Error('Agent 配置已被其他操作修改，拒绝覆盖；请先人工检查。')
        return current

    def initialize(self, target, code, active):
        origin(target)
        if not re.fullmatch('[a-f0-9]{64}', code):
            raise Error('接入码格式错误，尚未注册。')
        info = self.regular(self.config)
        before = self.config.read_bytes()
        config = json.loads(before)
        if not isinstance(config.get('hub'), dict) or not config.get('targets'):
            raise Error('现有 Agent 没有完整 Hub 配置，不能重新接入。')
        self.state = dict(version=1, tx=secrets.token_hex(16), phase='prepared',
                          origin=target, code=code, secret=secrets.token_hex(32), nonce=secrets.token_hex(32),
                          before=base64.b64encode(before).decode(), active=active,
                          metadata=[info.st_uid, info.st_gid, stat.S_IMODE(info.st_mode)], confirmed=False)
        self.save()  # Must precede ANY registration request.

    def archive(self):
        self.current()
        if not self.state['confirmed'] or self.state['phase'] not in ['complete', 'rolled_back']:
            raise Error('上一轮尚未确认完成，不能 --new；请先重试同一命令。')
        expected = self.bytes('candidate' if self.state['phase'] == 'complete' else 'before')
        if self.current() != expected:
            raise Error('当前配置不符合上一轮状态，不能新建接入。')
        common.write_owned(self.state_dir / ('rejoin-history-' + self.state['tx'] + '.json'),
                           self.journal.read_bytes(), uid=self.root_uid)

    def write_config(self, payload):
        uid, gid, mode = self.state['metadata']
        common.atomic_write(self.config, payload, mode, uid, gid)

    def rollback(self):
        current = self.current()
        needs_service = current != self.bytes('before') or self.state['phase'] in ['switching', 'rollback_pending']
        self.state['phase'] = 'rollback_pending'
        self.save()
        if current != self.bytes('before'):
            self.write_config(self.bytes('before'))
        if needs_service:
            command(['/usr/bin/systemctl', 'restart' if self.state['active'] else 'stop', 'tinyprobe-agent'])
        self.state['phase'] = 'rolled_back'
        self.save()

    def stage(self, data):
        folder = self.directory / ('rejoin-' + self.state['tx'])
        if not folder.exists() and not folder.is_symlink():
            folder.mkdir(mode=0o750)
            os.chown(folder, self.root_uid, self.user.pw_gid)
            folder.chmod(0o750)  # root commonly has umask 077; Agent must traverse.
        info = folder.lstat()
        if (not stat.S_ISDIR(info.st_mode) or info.st_uid != self.root_uid
                or info.st_gid != self.user.pw_gid or stat.S_IMODE(info.st_mode) != 0o750):
            raise Error('新凭据目录不安全，已停止。')
        for name, payload, mode, uid in [
            ('agent.key', (self.state['secret'] + '\n').encode(), 0o600, self.user.pw_uid),
            ('hub-ca.pem', data['ca_pem'].encode(), 0o644, self.root_uid),
        ]:
            path = folder / name
            if path.exists() or path.is_symlink():
                self.regular(path, uid, mode)
                if path.stat().st_gid != self.user.pw_gid:
                    raise Error('凭据组权限不匹配。')
            common.write_owned(path, payload, mode, uid, self.user.pw_gid)
        cfg = json.loads(self.bytes('before'))
        cfg['agent_id'] = data['agent_id']
        cfg['hub'] = dict(url=data['hub_url'], key_id=data['key_id'],
                          ca_file=str(folder / 'hub-ca.pem'), secret_file=str(folder / 'agent.key'))
        candidate = (json.dumps(cfg, indent=2) + '\n').encode()
        encoded = base64.b64encode(candidate).decode()
        if self.state.get('candidate') and self.state['candidate'] != encoded:
            raise Error('Hub 返回配置与上次不同，未覆盖已保存的候选配置。')
        common.write_owned(folder / 'agent.json', candidate, 0o640, self.root_uid, self.user.pw_gid)
        self.state['candidate'] = encoded
        self.state['agent_id'] = data['agent_id']
        self.save()
        command(['/usr/sbin/runuser', '-u', 'tinyprobe', '--', '/usr/local/bin/tinyprobe-agent',
                 'validate', '--config', str(folder / 'agent.json')])

    def execute(self, attempts=18, delay=5):
        self.current()
        if self.state['phase'] == 'complete':
            if self.current() != self.bytes('candidate'):
                raise Error('配置与已完成记录不一致，请人工检查。')
            print('本轮重新接入已完成（历史确认）。再次换 Hub 使用 --new；回滚使用 --rollback。')
            return
        if self.state['phase'] in ['switching', 'rollback_pending'] or self.current() != self.bytes('before'):
            self.rollback()  # Recover an interrupted switch before doing network I/O.
        try:
            data = common.claim_with_recovery(self.state['origin'], self.state, self.journal)
            self.stage(data)
            # Fetch baseline immediately before restart, including for resumed identities.
            baseline = seen(common.redeem(self.state['origin'], self.state).get('last_seen_at'))
            self.current()
            self.state['phase'] = 'switching'
            self.save()
            self.write_config(self.bytes('candidate'))
            command(['/usr/bin/systemctl', 'restart', 'tinyprobe-agent'])
            print('Agent 已切换，等待新 Hub 收到本次上报（通常 90 秒内；网络请求有独立超时）…')
            deadline = time.monotonic() + max(1, attempts * delay)
            for _ in range(attempts):
                time.sleep(delay)
                if time.monotonic() > deadline:
                    break
                try:
                    status = common.redeem(self.state['origin'], self.state)
                    latest = seen(status.get('last_seen_at'))
                except Error:
                    continue
                if status['agent_id'] != self.state['agent_id']:
                    raise Error('Hub 身份与本轮注册不一致。')
                if latest is not None and (baseline is None or latest > baseline):
                    if self.current() != self.bytes('candidate'):
                        raise Error('配置在等待上报期间被恢复，不能确认本轮成功。')
                    command(['/usr/bin/systemctl', 'is-active', 'tinyprobe-agent'])
                    self.state.update(phase='complete', confirmed=True)
                    self.save()
                    print('✅ 重新接入成功：新 Hub 已收到本次上报。节点 ID：' + self.state['agent_id'])
                    return
            raise Error('新 Hub 未确认本次上报，已进入回滚；恢复后请重试同一命令，不要重新创建节点。')
        except BaseException:
            try:
                self.rollback()
                print('已恢复原 Agent 配置与原运行状态；旧 Hub 是否仍能接收上报需另行确认。')
            except BaseException:
                raise Error('自动回滚未完成或配置被修改。恢复材料已保留；请执行 --rollback 并检查 Agent，勿删除恢复目录。') from None
            raise

    def run(self, target, *, new=False, rollback=False):
        target = origin(target)
        self.load()
        if self.state and self.state['origin'] != target and not new:
            raise Error('上次重新接入属于另一台 Hub。请用原 Hub 的命令恢复；上轮成功后可用新 Hub 的 --new 命令。')
        if rollback:
            if not self.state:
                raise Error('没有本轮回滚记录。')
            self.rollback()
            print('已恢复本轮之前的 Agent 配置；旧 Hub 可达性未验证。')
            return
        if new and self.state:
            self.archive()
        if self.state is None or new:
            active = command(['/usr/bin/systemctl', 'show', 'tinyprobe-agent', '-p', 'ActiveState', '--value'])
            if active not in ['active', 'inactive', 'failed']:
                raise Error('Agent 正在切换运行状态，请稍后重试。')
            print('目标 Hub：' + target)
            print('仅替换 Agent 身份和上报连接，保留探测目标、旧凭据和同机 Hub。')
            if input('确认重新接入此 Hub？[y/N] ').lower() != 'y':
                raise Error('已取消，未注册或修改配置。')
            code = getpass.getpass('新 Hub 一次性接入码（不回显）：').strip()
            self.initialize(target, code, active == 'active')
        else:
            print('复用本轮恢复身份，目标：' + target)
        self.execute()


def main():
    parser = argparse.ArgumentParser(description='已有 tinymonitor Agent 重新接入 Hub（不安装、不升级）')
    parser.add_argument('--origin', required=True, help='提供本脚本的 Hub HTTPS 地址')
    group = parser.add_mutually_exclusive_group()
    group.add_argument('--new', action='store_true', help='上一轮已完成后，再次更换 Hub')
    group.add_argument('--rollback', action='store_true', help='恢复本轮之前的 Agent 配置')
    args = parser.parse_args()
    if sys.platform != 'linux' or os.geteuid() != 0 or not Path('/run/systemd/system').is_dir():
        raise Error('需要 Linux root 和正在运行的 systemd。')
    distro = dict(line.split('=', 1) for line in Path('/etc/os-release').read_text().splitlines() if '=' in line)
    if distro.get('ID', '').strip('"') not in ['debian', 'ubuntu']:
        raise Error('仅支持 Debian/Ubuntu。')
    user = pwd.getpwnam('tinyprobe')
    if user.pw_uid == 0:
        raise Error('tinyprobe 用户不能是 root。')
    directory = Path('/etc/tinyprobe')
    info = directory.lstat()
    if not stat.S_ISDIR(info.st_mode) or info.st_uid != 0 or info.st_mode & 0o022:
        raise Error('现有配置目录不安全。')
    state_dir = Path('/etc/tinyprobe-install')
    common.secure_directory(state_dir)
    lock = common.acquire_lock(state_dir)
    try:
        job = Rejoin(directory, state_dir, user)
        job.regular(Path('/usr/local/bin/tinyprobe-agent'))
        old_state = state_dir / 'state.json'
        if old_state.exists() or old_state.is_symlink():
            job.regular(old_state, mode=0o600)
            if not json.loads(old_state.read_bytes()).get('complete'):
                raise Error('原安装尚未完成，请先恢复原安装，不能重新接入。')
        service_user = command(['/usr/bin/systemctl', 'show', 'tinyprobe-agent', '-p', 'User', '--value'])
        start = command(['/usr/bin/systemctl', 'show', 'tinyprobe-agent', '-p', 'ExecStart', '--value'])
        if service_user != 'tinyprobe' or 'argv[]=/usr/local/bin/tinyprobe-agent run --config /etc/tinyprobe/agent.json ;' not in start:
            raise Error('服务不是标准 tinymonitor Agent 配置，拒绝自动修改。')
        job.run(args.origin, new=args.new, rollback=args.rollback)
    finally:
        os.close(lock)


if __name__ == '__main__':
    def interrupted(_signum, _frame):
        raise KeyboardInterrupt()
    signal.signal(signal.SIGTERM, interrupted)
    signal.signal(signal.SIGHUP, interrupted)
    try:
        main()
    except (Exception, KeyboardInterrupt) as error:
        print(str(error) if isinstance(error, Error) else '操作中断或环境异常，恢复记录已保留；请重试同一命令。', file=sys.stderr)
        sys.exit(1)
