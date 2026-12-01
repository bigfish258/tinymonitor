#!/usr/bin/env python3
"""Local-only installer. No remote execution/config endpoint is created.

Recovery material stays in a root-only directory. No secret in argv or logs.
"""
import argparse
import atexit
import fcntl
import getpass
import grp
import hashlib
import json
import os
from pathlib import Path
import pwd
import re
import secrets
import shutil
import ssl
import stat
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

ENROLLMENT_VERSION = 'v1'
AGENT_NOTICE = Path('/usr/local/share/doc/tinyprobe-agent/THIRD_PARTY_NOTICES')


class InstallError(Exception):
    pass


class UnclaimedInstallation(InstallError):
    pass


def acquire_lock(state_dir):
    fd=os.open(state_dir/'install.lock',os.O_WRONLY|os.O_CREAT|os.O_NOFOLLOW,0o600)
    try:
        info=os.fstat(fd)
        if not stat.S_ISREG(info.st_mode) or info.st_uid!=os.geteuid() or stat.S_IMODE(info.st_mode)!=0o600:
            raise InstallError('安装锁文件权限不安全。')
        try: fcntl.flock(fd,fcntl.LOCK_EX|fcntl.LOCK_NB)
        except BlockingIOError: raise InstallError('另一个 tinymonitor 安装正在运行，请等待它结束。') from None
        return fd
    except BaseException:
        os.close(fd)
        raise


def secure_directory(path):
    if path.exists() or path.is_symlink():
        info=path.lstat()
        if not stat.S_ISDIR(info.st_mode) or info.st_uid!=0 or stat.S_IMODE(info.st_mode)&0o077:
            raise InstallError('安装目录必须为 root 专用目录，拒绝复用不安全路径。')
    else:
        path.mkdir(mode=0o700)


def atomic_write(path,payload,mode=0o600,uid=0,gid=0):
    if path.is_symlink():
        raise InstallError('拒绝覆盖符号链接。')
    temporary=path.with_name(path.name+'.new-'+secrets.token_hex(8))
    fd=os.open(temporary,os.O_WRONLY|os.O_CREAT|os.O_EXCL,mode)
    try:
        with os.fdopen(fd,'wb') as output:
            output.write(payload);output.flush();os.fchmod(output.fileno(),mode);os.fchown(output.fileno(),uid,gid);os.fsync(output.fileno())
        os.replace(temporary,path)
        directory_fd=os.open(path.parent,os.O_RDONLY|os.O_DIRECTORY)
        try: os.fsync(directory_fd)
        finally: os.close(directory_fd)
    finally:
        if temporary.exists(): temporary.unlink()


def write_owned(path,payload,mode=0o600,uid=0,gid=0):
    if path.exists() or path.is_symlink():
        info=path.lstat()
        if not stat.S_ISREG(info.st_mode) or info.st_uid!=uid or stat.S_IMODE(info.st_mode)!=mode or path.read_bytes()!=payload:
            raise InstallError('发现已有或被修改的安装文件，已停止，未覆盖。')
        return
    atomic_write(path,payload,mode,uid,gid)


def persist_agent_notice(bundle):
    data = (bundle / AGENT_NOTICE.name).read_bytes()
    for parent in reversed(AGENT_NOTICE.parents):
        try:
            info = parent.lstat()
        except FileNotFoundError:
            parent.mkdir(mode=0o755)
            parent.chmod(0o755)
            continue
        if not stat.S_ISDIR(info.st_mode) or info.st_uid != 0 or info.st_mode & 0o022:
            raise InstallError('Agent 文档目录权限不安全。')
    if AGENT_NOTICE.exists() or AGENT_NOTICE.is_symlink():
        info = AGENT_NOTICE.lstat()
        if not stat.S_ISREG(info.st_mode) or info.st_uid != 0 or info.st_mode & 0o022:
            raise InstallError('Agent 声明文件类型或权限不安全。')
        if stat.S_IMODE(info.st_mode) == 0o644 and AGENT_NOTICE.read_bytes() == data:
            return
    atomic_write(AGENT_NOTICE, data, 0o644)


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self,*args,**kwargs):
        raise InstallError('Hub 返回重定向，已停止，未发送到其他地址。')


def redeem(origin,state):
    payload=json.dumps({key:state[key] for key in ['code','secret','nonce']}).encode()
    request=urllib.request.Request(origin+'/api/enroll/'+ENROLLMENT_VERSION+'/redeem',data=payload,headers={'Content-Type':'application/json'})
    opener=urllib.request.build_opener(urllib.request.ProxyHandler({}),NoRedirect(),urllib.request.HTTPSHandler(context=ssl.create_default_context()))
    try:
        with opener.open(request,timeout=15) as response:
            raw=response.read(32769)
            if len(raw)>32768: raise InstallError('Hub 响应过大。')
            data=json.loads(raw)
    except urllib.error.HTTPError as error:
        if error.code==403:
            try: reason=json.loads(error.read(2048)).get('reason')
            except (ValueError,AttributeError): reason=None
            if reason=='unclaimed_installation':
                raise UnclaimedInstallation('接入码不可用；Hub 确认本地身份尚未注册，可安全更换接入码。') from None
        messages={403:'接入码无效、已过期、已用于其他安装或节点已撤销。',409:'Hub 节点容量已满，请先撤销不用的自助节点。',429:'接入请求限流，请稍后重试同一命令。'}
        raise InstallError(messages.get(error.code,'Hub 暂不可用，请重试同一命令。')) from None
    except (urllib.error.URLError,TimeoutError,ValueError):
        raise InstallError('网络、证书或响应验证失败；恢复材料已保留，请重试同一命令，不要重新创建节点。') from None
    if not re.fullmatch(r'self-[a-f0-9]{32}',data.get('agent_id','')) or data.get('key_id')!='key-'+data['agent_id']:
        raise InstallError('Hub 身份格式不合法。')
    hub=urllib.parse.urlsplit(data.get('hub_url',''))
    if hub.scheme!='https' or hub.username or hub.password or not hub.hostname or hub.path or hub.query or hub.fragment:
        raise InstallError('Hub 上报地址不合法。')
    ca=data.get('ca_pem','')
    if not isinstance(ca,str) or len(ca)>16384: raise InstallError('Hub CA 不合法。')
    try: ssl.create_default_context(cadata=ca)
    except ssl.SSLError: raise InstallError('Hub CA 无法验证。') from None
    if not isinstance(data.get('targets'),list) or not 1<=len(data['targets'])<=16:
        raise InstallError('Hub 目标列表不合法。')
    return data


def run(args):
    result=subprocess.run(args,check=False)
    if result.returncode: raise InstallError('本机安装步骤失败；未自动删除已有文件，请查看上一条命令输出并重试。')


def claim_with_recovery(origin,state,state_path):
    try: return redeem(origin,state)
    except UnclaimedInstallation as error:
        print(str(error))
        if input('是否输入面板新生成的接入码？[y/N] ').lower()!='y': raise
        code=getpass.getpass('新接入码（不回显）：').strip()
        if not re.fullmatch('[a-f0-9]{64}',code): raise InstallError('新接入码格式错误，原恢复材料未变。')
        backup=state_path.with_name('state.before-code-'+secrets.token_hex(8)+'.json')
        atomic_write(backup,state_path.read_bytes())
        # Preserve secret/nonce: the server refuses binding them to two identities.
        state['code']=code
        atomic_write(state_path,json.dumps(state).encode())
        return redeem(origin,state)


def main():
    parser=argparse.ArgumentParser();parser.add_argument('--bundle-dir',required=True);parser.add_argument('--hub-origin',required=True);parser.add_argument('--arch',choices=['amd64','arm64'],required=True);args=parser.parse_args()
    if os.geteuid()!=0 or sys.platform!='linux': raise InstallError('需要 Linux root 权限。')
    distro={line.split('=',1)[0]:line.split('=',1)[1].strip().strip('"') for line in Path('/etc/os-release').read_text().splitlines() if '=' in line}
    if distro.get('ID') not in ['debian','ubuntu'] or not Path('/run/systemd/system').is_dir(): raise InstallError('仅支持 Debian/Ubuntu + 正在运行的 systemd。')
    origin=urllib.parse.urlsplit(args.hub_origin)
    if origin.scheme!='https' or origin.username or origin.password or not origin.hostname or origin.path or origin.query or origin.fragment: raise InstallError('安装来源必须是 HTTPS origin。')
    bundle=Path(args.bundle_dir);binary=(bundle/('agent-linux-'+args.arch)).read_bytes();binary_hash=hashlib.sha256(binary).hexdigest()
    state_dir=Path('/etc/tinyprobe-install');state_path=state_dir/'state.json';config_dir=Path('/etc/tinyprobe');binary_path=Path('/usr/local/bin/tinyprobe-agent');service_path=Path('/etc/systemd/system/tinyprobe-agent.service')
    secure_directory(state_dir)
    lock_fd=acquire_lock(state_dir)
    atexit.register(os.close,lock_fd)
    if not state_path.exists():
        if config_dir.exists() or config_dir.is_symlink() or binary_path.exists() or binary_path.is_symlink() or service_path.exists() or service_path.is_symlink(): raise InstallError('已有 tinymonitor 安装或同名文件；此命令仅接入新机器，不覆盖现有安装。')
        try: pwd.getpwnam('tinyprobe')
        except KeyError: pass
        else: raise InstallError('已有 tinyprobe 用户，拒绝接管不明用户。')
        try: grp.getgrnam('tinyprobe')
        except KeyError: pass
        else: raise InstallError('已有 tinyprobe 组，拒绝接管不明组。')
        secure_directory(state_dir)
        code=getpass.getpass('粘贴一次性接入码（不回显）：').strip()
        if not re.fullmatch('[a-f0-9]{64}',code): raise InstallError('接入码格式错误，尚未注册。')
        state={'code':code,'secret':secrets.token_hex(32),'nonce':secrets.token_hex(32),'origin':args.hub_origin,'binary_hash':binary_hash,'creating_user':False,'complete':False}
        atomic_write(state_path,json.dumps(state).encode())
    else:
        secure_directory(state_dir);info=state_path.lstat()
        if not stat.S_ISREG(info.st_mode) or info.st_uid!=0 or stat.S_IMODE(info.st_mode)!=0o600: raise InstallError('恢复材料权限不安全。')
        state=json.loads(state_path.read_text())
        if state['origin']!=args.hub_origin or state['binary_hash']!=binary_hash: raise InstallError('恢复材料属于不同 Hub 或安装版本，拒绝覆盖。')
        if state.get('complete'):
            if not os.path.lexists(binary_path) and not os.path.lexists(service_path):
                raise InstallError('本机保留了节点身份和安装记录，Agent 程序和服务已移除。首装命令不会恢复服务或重复注册。')
            if binary_path.is_file() and hashlib.sha256(binary_path.read_bytes()).hexdigest()==binary_hash:
                persist_agent_notice(bundle)
            print('此节点已安装，本命令不会重复注册或自动升级。');run(['/usr/bin/systemctl','is-active','tinyprobe-agent']);return
        print('继续上次安装，复用同一身份，不重复创建节点。')
    # Durable recovery keys were published before the first network request.
    data=claim_with_recovery(args.hub_origin,state,state_path)
    try: user=pwd.getpwnam('tinyprobe')
    except KeyError:
        state['creating_user']=True;atomic_write(state_path,json.dumps(state).encode())
        run(['/usr/sbin/useradd','--system','--user-group','--no-create-home','--home-dir','/nonexistent','--shell','/usr/sbin/nologin','tinyprobe']);user=pwd.getpwnam('tinyprobe')
    else:
        if not state.get('creating_user'): raise InstallError('tinyprobe 用户来源不匹配。')
    if user.pw_uid==0 or user.pw_dir!='/nonexistent' or user.pw_shell!='/usr/sbin/nologin': raise InstallError('tinyprobe 用户权限或属性不匹配。')
    config_dir.mkdir(mode=0o750,exist_ok=True)
    info=config_dir.lstat()
    if not stat.S_ISDIR(info.st_mode) or info.st_uid!=0 or stat.S_IMODE(info.st_mode)&0o027: raise InstallError('配置目录权限不安全。')
    os.chown(config_dir,0,user.pw_gid);os.chmod(config_dir,0o750)
    persist_agent_notice(bundle)
    write_owned(binary_path,binary,0o755)
    write_owned(config_dir/'agent.key',state['secret'].encode()+b'\n',0o600,user.pw_uid,user.pw_gid)
    write_owned(config_dir/'hub-ca.pem',data['ca_pem'].encode(),0o644)
    cfg={'agent_id':data['agent_id'],'targets':data['targets'],'hub':{'url':data['hub_url'],'ca_file':str(config_dir/'hub-ca.pem'),'key_id':data['key_id'],'secret_file':str(config_dir/'agent.key')}}
    write_owned(config_dir/'agent.json',(json.dumps(cfg,indent=2)+'\n').encode(),0o640,0,user.pw_gid)
    run(['/usr/sbin/runuser','-u','tinyprobe','--',str(binary_path),'validate','--config',str(config_dir/'agent.json')])
    ping_range=Path('/proc/sys/net/ipv4/ping_group_range');low,high=map(int,ping_range.read_text().split())
    if not low<=user.pw_gid<=high:
        print('当前 ICMP 权限不包含 tinyprobe GID '+str(user.pw_gid)+'；将保存原值，并仅在原有范围无效时授权此 GID。')
        if low<=high: raise InstallError('已有有效 ICMP 组范围不含本用户，不能自动缩小/扩大其他用户权限；请管理员明确调整后重试。')
        if input('授权 tinyprobe 使用无特权 ICMP？[y/N] ').lower()!='y': raise InstallError('未修改 ICMP 权限，安装暂停；稍后可重试。')
        write_owned(state_dir/'ping-group-range.before',ping_range.read_bytes())
        sysctl=Path('/etc/sysctl.d/90-tinyprobe-ping.conf');write_owned(sysctl,('net.ipv4.ping_group_range = '+str(user.pw_gid)+' '+str(user.pw_gid)+'\n').encode(),0o644)
        run(['/usr/sbin/sysctl','-p',str(sysctl)])
    write_owned(service_path,(bundle/'tinyprobe-agent.service').read_bytes(),0o644)
    run(['/usr/bin/systemctl','daemon-reload']);run(['/usr/bin/systemctl','enable','--now','tinyprobe-agent']);run(['/usr/bin/systemctl','is-active','tinyprobe-agent'])
    state['complete']=True;state['agent_id']=data['agent_id'];atomic_write(state_path,json.dumps(state).encode())
    print('本机安装完成，等待 Hub 接受首次上报（最多 45 秒）…')
    for _ in range(9):
        time.sleep(5)
        try: status=redeem(args.hub_origin,state)
        except InstallError: continue
        if status.get('last_seen_at'):
            print('接入成功：Hub 已收到该节点上报。节点 ID：'+data['agent_id']);return
    print('服务已启动，但尚未确认 Hub 收到上报。请在面板查看接入状态或检查本机 journalctl -u tinyprobe-agent；不要重复创建节点。')


if __name__=='__main__':
    try: main()
    except (InstallError,OSError,KeyError,ValueError) as error:
        # Arbitrary exception text may include paths or request data. Only our fixed
        # InstallError messages are shown; never dump state or a traceback.
        print(str(error) if isinstance(error,InstallError) else '本机环境或恢复状态异常，已停止且保留恢复材料。',file=sys.stderr)
        sys.exit(1)
