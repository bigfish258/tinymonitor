#!/usr/bin/env python3
"""Fresh Hub only. Preserves existing Agent and refuses existing Hub paths."""
import argparse
import contextlib
import fcntl
import getpass
import grp
import hashlib
import http.client
from http.cookies import SimpleCookie
import ipaddress
import json
import os
from pathlib import Path
import platform
import pwd
import re
import secrets
import signal
import shutil
import socket
import ssl
import stat
import struct
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlsplit
import downloads

CONFIG=Path('/etc/tinyprobe-hub')
WEB=Path('/etc/tinyprobe-web')
WEB_WORK=Path('/var/lib/tinyprobe-web')
WEB_LOGS=Path('/var/log/tinyprobe-web-acme')
STATE=Path('/var/lib/tinyprobe-hub-install')
PUBLIC=Path('/opt/tinyprobe-hub-installer/v2')
FILES=('install.py','downloads.py','hub-install.sh.in','agent-rejoin.py','agent-rejoin.sh.in','agent-install.py','agent-install.sh.in','tinyprobe-agent.service','tinyprobe-hub.service','tinyprobe-web.service','tinyprobe-web-renew.service','tinyprobe-web-renew.timer','sync-domain-certificate.py','verify-certificate.py','reload-certificate.sh','hub-linux-amd64','hub-linux-arm64','agent-linux-amd64','agent-linux-arm64','nginx.conf','enrollment-proxy.conf','browser-proxy.conf','LICENSE','THIRD_PARTY_NOTICES')
UNITS=('tinyprobe-hub.service','tinyprobe-web.service','tinyprobe-web-renew.service','tinyprobe-web-renew.timer')
HUB_ACCOUNT_NAMES=('tinyprobe-hub','tinyprobe-web')
HUB_BINARY=Path('/usr/local/bin/tinyprobe-hub')
OWNED_ROOTS=(CONFIG,WEB,STATE,Path('/var/lib/tinyprobe'),WEB_WORK,
             WEB_LOGS,Path('/opt/tinyprobe-releases'),PUBLIC.parent,
             downloads.REJOIN.parent)
RESERVED=(*OWNED_ROOTS,'/etc/tinyprobe/hub.json','/run/tinyprobe-web',HUB_BINARY,
          downloads.STATE,'/opt/tinyprobe-agent-upgrade','/var/lib/tinyprobe-upgrade-publish',
          '/var/lib/systemd/timers/stamp-tinyprobe-web-renew.timer')
PACKAGES={'/usr/sbin/nginx':'nginx','/usr/bin/htpasswd':'apache2-utils','/usr/bin/certbot':'certbot','/usr/sbin/ip':'iproute2','/usr/bin/openssl':'openssl'}
CERTBOT_VENV=Path('/opt/tinyprobe-hub-certbot')
CERTBOT_VERSION='5.10.0'
DEFAULT_WEB_PORT=8443
DEFAULT_INGEST_PORT=9443

class InstallError(Exception):pass

def run(argv,**kwargs):
    # Never include stderr in exceptions: dependency programs can echo secrets.
    timeout=kwargs.pop('timeout',300);data=kwargs.pop('input',None)
    process=subprocess.Popen(argv,stdin=subprocess.PIPE if data is not None else None,start_new_session=True,**kwargs)
    try:out,err=process.communicate(data,timeout=timeout)
    except BaseException:
        try:os.killpg(process.pid,signal.SIGTERM)
        except ProcessLookupError:pass
        try:process.communicate(timeout=5)
        except subprocess.TimeoutExpired:
            try:os.killpg(process.pid,signal.SIGKILL)
            except ProcessLookupError:pass
            process.communicate()
        raise
    if process.returncode:raise subprocess.CalledProcessError(process.returncode,argv)
    return subprocess.CompletedProcess(argv,process.returncode,out,err)

def domain_name(value):
    value=value.strip().lower()
    if len(value)>253 or '.' not in value or not re.fullmatch(r'[a-z0-9.-]+',value) or any(not p or len(p)>63 or p.startswith('-') or p.endswith('-') for p in value.split('.')):raise InstallError('请输入纯域名，不含 https://、端口或路径。')
    try:ipaddress.ip_address(value)
    except ValueError:return value
    raise InstallError('请输入域名或本机公网 IPv4。')

def public_host(value):
    value=value.strip()
    if not re.fullmatch(r'[0-9.]+',value):
        return domain_name(value)
    try:address=ipaddress.IPv4Address(value)
    except ipaddress.AddressValueError:
        raise InstallError('请输入有效的公网 IPv4，不含端口。') from None
    if not address.is_global or address.is_multicast:
        raise InstallError('仅支持本机公网 IPv4 地址。')
    return str(address)

def is_ipv4(host):
    return re.fullmatch(r'[0-9.]+',host) is not None

def safe_parents(path):
    for parent in reversed(Path(path).parents):
        if not parent.exists() and not parent.is_symlink():continue
        info=parent.lstat()
        if not stat.S_ISDIR(info.st_mode) or info.st_uid!=0 or info.st_mode&0o022:raise InstallError('系统目标父目录不安全：'+str(parent))

def preflight(web_port, ingest_port):
    if os.geteuid()!=0 or platform.system()!='Linux' or sys.version_info<(3,11) or not Path('/run/systemd/system').is_dir():raise InstallError('需要 root、Linux systemd、Python 3.11+。')
    release=dict(line.split('=',1) for line in Path('/etc/os-release').read_text().splitlines() if '=' in line)
    system=release.get('ID','').strip('"');version=release.get('VERSION_ID','').strip('"')
    if (system,version) not in {('debian','12'),('debian','13'),('ubuntu','24.04')}:raise InstallError('仅支持 Debian 12/13 或 Ubuntu 24.04。')
    arch={'x86_64':'amd64','aarch64':'arm64'}.get(platform.machine())
    if not arch:raise InstallError('仅支持 amd64/arm64。')
    for name in [*RESERVED,*('/etc/systemd/system/'+n for n in UNITS)]:
        p=Path(name);safe_parents(p)
        if p.exists() or p.is_symlink():raise InstallError('检测到已有 Hub 或安装现场，拒绝覆盖：'+name)
    for name in UNITS:
        result=subprocess.run(['systemctl','show',name,'--property=LoadState','--value'],capture_output=True,text=True,timeout=10)
        if result.returncode or result.stdout.strip()!='not-found':raise InstallError('存在同名系统服务：'+name)
    for name in HUB_ACCOUNT_NAMES:
        for lookup in (pwd.getpwnam,grp.getgrnam):
            try:lookup(name)
            except KeyError:continue
            raise InstallError('存在同名账户或组，先检查旧安装：'+name)
    check_ports(web_port, ingest_port)
    for path in ['/opt','/var/lib']:
        if shutil.disk_usage(path).free<512*1024**2:raise InstallError('至少需要 512 MiB 可用磁盘。')
    return arch

def check_ports(web_port=DEFAULT_WEB_PORT, ingest_port=DEFAULT_INGEST_PORT):
    if not all(1 <= port <= 65535 for port in (web_port, ingest_port)):
        raise InstallError('端口必须介于 1 和 65535。')
    if len({80, 4312, web_port, ingest_port}) != 4:
        raise InstallError('面板与上报端口必须不同，且不能占用证书验证端口 80 或本机面板端口 4312。')
    try:
        minimum = int(Path('/proc/sys/net/ipv4/ip_unprivileged_port_start').read_text())
    except FileNotFoundError:
        minimum = 1024
    if min(web_port, ingest_port) < minimum:
        raise InstallError(f'当前系统允许服务绑定的非特权端口从 {minimum} 开始，请选择更高的端口。')
    for port in (80, web_port, ingest_port, 4312):
        with socket.socket(socket.AF_INET,socket.SOCK_STREAM) as sock:
            try:sock.bind(('0.0.0.0',port))
            except OSError:raise InstallError('端口被占用，未停止其他服务：'+str(port)) from None

def verify_bundle(directory):
    info=directory.lstat()
    if not stat.S_ISDIR(info.st_mode) or info.st_uid!=os.geteuid() or info.st_mode&0o022:raise InstallError('安装包目录必须属于当前执行用户且不可被其他用户写入。')
    raw=(directory/'manifest.json').read_bytes()
    if len(raw)>65536:raise InstallError('发行清单过大。')
    manifest=json.loads(raw)
    if manifest.get('version')!='hub-v2' or set(manifest.get('files',{}))!=set(FILES):raise InstallError('发行清单不匹配。')
    for name in FILES:
        path=directory/name;info=path.lstat();entry=manifest['files'][name]
        if not stat.S_ISREG(info.st_mode) or info.st_uid!=os.geteuid() or info.st_mode&0o022 or info.st_size>64*1024**2 or info.st_size!=entry['size']:raise InstallError('发行文件无效。')
        with path.open('rb') as source:digest=hashlib.file_digest(source,'sha256').hexdigest()
        if digest!=entry['sha256']:raise InstallError('发行文件校验失败。')
    return hashlib.sha256(raw).hexdigest()

@contextlib.contextmanager
def package_start_guard():
    path=Path('/usr/sbin/policy-rc.d');marker=Path('/usr/sbin/policy-rc.d.tinyprobe-hub')
    body=('#!/bin/sh\n# TinyProbe Hub temporary guard '+secrets.token_hex(16)+'\nexit 101\n').encode()
    if path.exists() or path.is_symlink() or marker.exists() or marker.is_symlink():raise InstallError('存在包启动策略或上次中断标记；请先检查，不覆盖已有策略。')
    write(marker,body)
    try:fd=os.open(path,os.O_WRONLY|os.O_CREAT|os.O_EXCL|os.O_NOFOLLOW,0o755)
    except FileExistsError:
        marker.unlink();raise InstallError('存在包启动策略；请先自行安装所列依赖再重试，不覆盖该策略。') from None
    with os.fdopen(fd,'wb') as out:out.write(body);out.flush();os.fsync(out.fileno());identity=os.fstat(out.fileno())
    try:yield
    finally:
        try:
            current=path.lstat()
            if current.st_ino==identity.st_ino and current.st_dev==identity.st_dev and path.read_bytes()==body:
                path.unlink();marker.unlink()
        except FileNotFoundError:pass

def package_requirements(ip_install=False):
    packages=PACKAGES.copy()
    if ip_install:del packages['/usr/bin/certbot']
    packages['/etc/ssl/certs/ca-certificates.crt']='ca-certificates'
    return packages

def missing_packages(ip_install=False):
    packages=package_requirements(ip_install)
    missing={package for path,package in packages.items() if not Path(path).is_file()}
    if ip_install and not venv_available():
        missing.add('python3-venv')
    return packages,missing

def venv_available():
    try:
        # Debian can show venv help even when it lacks the pip bootstrap used by Certbot.
        result=subprocess.run(['/usr/bin/python3','-I','-B','-c','import venv, ensurepip; ensurepip.version()'],stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL,timeout=10)
        return result.returncode==0
    except (OSError,subprocess.TimeoutExpired):
        return False

def dependencies(ip_install=False):
    packages,missing=missing_packages(ip_install)
    if not missing:return
    print('安装依赖：'+' '.join(sorted(missing)),flush=True)
    fresh_nginx='nginx' in missing
    if fresh_nginx:
        state=subprocess.check_output(['systemctl','show','nginx.service','--property=LoadState','--value'],text=True,timeout=10).strip()
        if state!='not-found':raise InstallError('存在自定义 nginx 服务但缺少发行版二进制，请先人工检查依赖。')
    try:
        with package_start_guard():
            run(['/usr/bin/apt-get','update'],timeout=600)
            run(['/usr/bin/apt-get','install','-y','--no-install-recommends','--no-upgrade',*sorted(missing),'ca-certificates'],timeout=600)
    finally:
        # Newly installed nginx is not our standalone service. Prevent its new
        # default site from starting at reboot; never touch a pre-existing unit.
        if fresh_nginx and Path('/usr/sbin/nginx').is_file():run(['systemctl','disable','--now','nginx.service'],stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)
    if any(not Path(p).is_file() for p in packages) or (ip_install and not venv_available()):raise InstallError('依赖未完整安装。')

def local_ipv4_addresses():
    try:
        interfaces=json.loads(subprocess.check_output(['/usr/sbin/ip','-j','-4','address','show','scope','global'],timeout=10))
        return {ipaddress.IPv4Address(a['local']) for i in interfaces for a in i.get('addr_info',[]) if a.get('family')=='inet'}
    except (FileNotFoundError,subprocess.CalledProcessError,OSError):
        # The base image may not have iproute2 yet. Keep auto detection useful
        # before dependency installation by reading interface addresses directly.
        import fcntl
        result=set()
        for _,name in socket.if_nameindex():
            try:
                fd=socket.socket(socket.AF_INET,socket.SOCK_DGRAM)
                try:
                    value=fcntl.ioctl(fd.fileno(),0x8915,struct.pack('256s',name.encode()[:15]))[20:24]
                finally:fd.close()
                result.add(ipaddress.IPv4Address(value))
            except (OSError,ValueError):pass
        return result

def gce_external_ipv4():
    path='/computeMetadata/v1/instance/network-interfaces/0/access-configs/0/external-ip'
    try:
        with contextlib.closing(http.client.HTTPConnection('169.254.169.254', timeout=2)) as metadata:
            metadata.request('GET', path, headers={'Metadata-Flavor': 'Google'})
            with metadata.getresponse() as response:
                if response.status!=200 or response.getheader('Metadata-Flavor')!='Google':return None
                value=ipaddress.IPv4Address(response.read(32).strip().decode('ascii'))
                return value if value.is_global and not value.is_multicast else None
    except (OSError,http.client.HTTPException,ipaddress.AddressValueError):
        return None

def check_dns(domain):
    addresses={ipaddress.ip_address(item[4][0]) for item in socket.getaddrinfo(domain,None,type=socket.SOCK_STREAM)}
    if not addresses or any(a.version!=4 or not a.is_global or a.is_multicast for a in addresses) or not addresses.issubset(local_ipv4_addresses()):raise InstallError('域名必须仅解析到本机公网 IPv4。请关闭 DNS 代理并移除 AAAA。')

def gce_ipv4_matches(address):
    return gce_external_ipv4()==ipaddress.IPv4Address(address)

def auto_public_host():
    local={address for address in local_ipv4_addresses() if address.is_global and not address.is_multicast}
    if len(local)==1:return str(next(iter(local)))
    metadata=gce_external_ipv4()
    if metadata:return str(metadata)
    candidates=', '.join(sorted(map(str,local))) or '无'
    raise InstallError('无法自动确定本机公网 IPv4；候选地址：'+candidates+'。请使用 --address <公网 IPv4 或域名>。')

def resolve_public_host(value):
    value=value.strip()
    return auto_public_host() if value.lower()=='auto' else public_host(value)

def check_ipv4(address):
    address=ipaddress.IPv4Address(address)
    if address not in local_ipv4_addresses() and not gce_ipv4_matches(address):
        raise InstallError('无法确认该公网 IPv4 属于本机。请填写网卡公网 IPv4 或 Compute Engine 主网卡的外部 IPv4。')

def directory(path,mode=0o700,uid=0,gid=0):
    path.mkdir(mode=mode);os.chown(path,uid,gid);os.chmod(path,mode)

def write(path,data,mode=0o600,uid=0,gid=0):
    if isinstance(data,str):data=data.encode()
    fd=os.open(path,os.O_WRONLY|os.O_CREAT|os.O_EXCL|os.O_NOFOLLOW,mode)
    with os.fdopen(fd,'wb') as out:os.fchown(out.fileno(),uid,gid);os.fchmod(out.fileno(),mode);out.write(data);out.flush();os.fsync(out.fileno())

def save_state(stage,domain,ownership=None):
    state={'stage':stage,'domain':domain}
    if ownership is not None:state['ownership']=ownership
    temporary=STATE/'state.new';write(temporary,json.dumps(state))
    os.replace(temporary,STATE/'state.json')
    fd=os.open(STATE,os.O_RDONLY|os.O_DIRECTORY|os.O_NOFOLLOW)
    try:os.fsync(fd)
    finally:os.close(fd)

def uninstall_ownership(ip_install):
    paths=[*OWNED_ROOTS,HUB_BINARY]
    if ip_install:paths.append(CERTBOT_VENV)
    def identity(path):
        info=path.lstat()
        return [info.st_dev,info.st_ino]
    accounts=[pwd.getpwnam(name) for name in HUB_ACCOUNT_NAMES]
    units={name:hashlib.sha256((Path('/etc/systemd/system')/name).read_bytes()).hexdigest() for name in UNITS}
    return {'version':1,'paths':{str(path):identity(path) for path in paths},
            'accounts':{account.pw_name:[account.pw_uid,account.pw_gid] for account in accounts},
            'units':units,'nginx':hashlib.sha256((WEB/'nginx.conf').read_bytes()).hexdigest()}

def certbot_binary(host):
    return str(CERTBOT_VENV/'bin/certbot') if is_ipv4(host) else '/usr/bin/certbot'

def prepare_ip_certbot():
    run(['/usr/bin/python3','-m','venv',str(CERTBOT_VENV)])
    run([str(CERTBOT_VENV/'bin/python'),'-m','pip','--isolated','install','--disable-pip-version-check',
         '--no-input','--no-cache-dir','--index-url','https://pypi.org/simple','certbot=='+CERTBOT_VERSION],timeout=600)

def issue_certificate(host, logs):
    identifier=['--ip-address',host,'--required-profile','shortlived'] if is_ipv4(host) else ['-d',host]
    run([certbot_binary(host),'certonly','--standalone','--http-01-address','0.0.0.0','--non-interactive',
         '--agree-tos','--register-unsafely-without-email','--cert-name','tinyprobe-domain',*identifier,
         '--config-dir',str(WEB/'acme'),'--work-dir',str(WEB_WORK/'acme'),
         '--logs-dir',str(logs)],timeout=300)


def clear_certificate_preparation(owned):
    if not owned:
        return
    if not shutil.rmtree.avoids_symlink_attacks:
        raise InstallError('当前 Python 无法安全清理证书准备目录，已保留现场。')
    for line in Path('/proc/self/mountinfo').read_text().splitlines():
        mount=Path(re.sub(r'\\([0-7]{3})',lambda m:chr(int(m[1],8)),line.split()[4]))
        if any(mount.is_relative_to(path) for path in owned):
            raise InstallError('证书准备目录内发现挂载，已保留现场：'+str(mount))
    for path, fd in owned.items():
        safe_parents(path)
        current=path.lstat();original=os.fstat(fd)
        if ((current.st_dev,current.st_ino)!=(original.st_dev,original.st_ino)
                or not stat.S_ISDIR(current.st_mode) or current.st_uid!=os.geteuid()
                or stat.S_IMODE(current.st_mode)!=0o700):
            raise InstallError('证书准备目录归属已变化，已保留现场：'+str(path))
    for path in reversed(owned):
        shutil.rmtree(path)


def prepare_certificate(host):
    # Keep ACME paths fixed for renewal. Until issuance succeeds only this
    # attempt can write these private, exclusively created directories.
    roots=(WEB,WEB_WORK,CERTBOT_VENV) if is_ipv4(host) else (WEB,WEB_WORK)
    owned={}
    logs=None
    with contextlib.ExitStack() as handles:
        try:
            for path in roots:
                safe_parents(path)
                path.mkdir(mode=0o700)
                fd=os.open(path,os.O_RDONLY|os.O_DIRECTORY|os.O_NOFOLLOW)
                handles.callback(os.close,fd)
                owned[path]=fd
            (WEB_WORK/'acme').mkdir(mode=0o700)
            logs=Path(tempfile.mkdtemp(prefix='tinyprobe-acme-'))
            if is_ipv4(host):
                prepare_ip_certbot()
            issue_certificate(host,logs)
            shutil.rmtree(logs)
        except BaseException:
            if logs is not None and logs.is_dir():
                print(f'本次证书日志保留在 {logs}/letsencrypt.log。',file=sys.stderr)
            clear_certificate_preparation(owned)
            print('证书准备未完成，已清理本次准备目录。若 HTTP-01 连接失败，请放行公网 TCP 80 后重跑原安装命令。',file=sys.stderr)
            raise

def render(source,host):
    return (source.replace('fresh.example.invalid',host).replace('/etc/tinyprobe/','/etc/tinyprobe-hub/')
            .replace('ReadOnlyPaths=/etc/tinyprobe\n','ReadOnlyPaths=/etc/tinyprobe-hub\n')
            .replace('/opt/tinyprobe-certbot/bin/certbot',certbot_binary(host)))

def public_locations():
    return downloads.locations(FILES,hub=PUBLIC,rejoin=downloads.REJOIN)

def make_config(domain, web_port=DEFAULT_WEB_PORT, ingest_port=DEFAULT_INGEST_PORT):
    origin = f'https://{domain}' if web_port == 443 else f'https://{domain}:{web_port}'
    tls=str(CONFIG/'domain-tls/current');ca=str(CONFIG/'domain-roots.pem')
    enrollment={'public_url':origin,'hub_url':f'https://{domain}:{ingest_port}','ca_file':ca,'management_token_file':str(CONFIG/'enrollment-management.key'),'release_dir':'/opt/tinyprobe-releases/v2'}
    enrollment['v2']={k:enrollment[k] for k in ['hub_url','ca_file','release_dir']}
    config={'ingest_listen':f'0.0.0.0:{ingest_port}','dashboard_listen':'127.0.0.1:4312','database_path':'/var/lib/tinyprobe/tinyprobe.db','tls_cert_file':tls+'/fullchain.pem','tls_key_file':tls+'/privkey.pem','agents':[],'enrollment':enrollment,'ip_lookup_enabled':True,'alerts':{'cpu':{'threshold_percent':10,'window_minutes':10},'targets':[{'target_id':name,'p95_ms':250,'loss_percent':5,'trigger_minutes':3,'recovery_minutes':3} for name in ['chongqing-unicom','public-dns']],'offline_minutes':3,'recovery_minutes':3,'cooldown_minutes':60,'route_change':False},'telegram':{'enabled':False},'web_login':{'password_file':str(CONFIG/'dashboard.htpasswd')}}
    if not is_ipv4(domain):
        config['domain_tls']={'server_name':domain,'cert_file':config['tls_cert_file'],'key_file':config['tls_key_file']}
    return config

def configure(bundle,arch,domain,password,web_port=DEFAULT_WEB_PORT,ingest_port=DEFAULT_INGEST_PORT):
    config=make_config(domain, web_port, ingest_port)
    origin=downloads.configured_origin(config,domain)
    nginx=render((bundle/'nginx.conf').read_text(),domain)
    nginx=nginx.replace(f'        listen {DEFAULT_WEB_PORT} ssl default_server;\n',
                        f'        listen {web_port} ssl default_server;\n', 1)
    downloads.check_web_origin(nginx,origin)
    for name in HUB_ACCOUNT_NAMES:run(['useradd','--system','--user-group','--no-create-home','--home-dir','/nonexistent','--shell','/usr/sbin/nologin',name])
    hub=pwd.getpwnam('tinyprobe-hub');web=pwd.getpwnam('tinyprobe-web')
    directory(CONFIG,0o750,0,hub.pw_gid);os.chown(WEB,0,web.pw_gid);os.chmod(WEB,0o750)
    directory(Path('/var/lib/tinyprobe'),0o700,hub.pw_uid,hub.pw_gid)
    directory(WEB_LOGS)
    write(WEB/'domain-certificate.json',json.dumps({'name':domain,'ingest_port':ingest_port}))
    write(WEB/'certificate-endpoints.json',json.dumps([{'name':domain,'port':web_port,'cert_file':str(WEB/'acme/live/tinyprobe-domain/cert.pem')}]))
    for name in ['sync-domain-certificate.py','verify-certificate.py','reload-certificate.sh']:write(WEB/name,render((bundle/name).read_text(),domain),0o750 if name.endswith('.sh') else 0o644)
    run(['python3',str(WEB/'sync-domain-certificate.py'),'--prepare-only'])
    roots=b''.join((Path('/usr/share/ca-certificates/mozilla')/(n+'.crt')).read_bytes() for n in ['ISRG_Root_X1','ISRG_Root_X2'])
    write(CONFIG/'domain-roots.pem',roots,0o644)
    token=secrets.token_hex(32);write(CONFIG/'enrollment-management.key',token,uid=hub.pw_uid,gid=hub.pw_gid)
    write(WEB/'management-header.conf','proxy_set_header X-TinyProbe-Admin "'+token+'";\n')
    hashed=run(['/usr/bin/htpasswd','-niBC','10','dashboard'],input=(password+'\n').encode(),stdout=subprocess.PIPE,stderr=subprocess.DEVNULL).stdout
    if not re.fullmatch(rb'dashboard:\$2[aby]\$10\$[./A-Za-z0-9]{53}\n\n?',hashed):raise InstallError('密码哈希生成失败。')
    write(CONFIG/'dashboard.htpasswd',hashed,0o640,gid=hub.pw_gid)
    directory(Path('/opt/tinyprobe-releases'),0o755);release=Path('/opt/tinyprobe-releases/v2');directory(release,0o755)
    for name,source in [('install.py','agent-install.py'),('tinyprobe-agent.service','tinyprobe-agent.service'),('agent-linux-amd64','agent-linux-amd64'),('agent-linux-arm64','agent-linux-arm64'),('THIRD_PARTY_NOTICES','THIRD_PARTY_NOTICES')]:
        data=(bundle/source).read_bytes()
        if name=='install.py':data=data.replace(b"ENROLLMENT_VERSION = 'v1'",b"ENROLLMENT_VERSION = 'v2'")
        write(release/name,data,0o644)
    write(release/'install.sh',(bundle/'agent-install.sh.in').read_text().replace('@@PUBLIC_URL@@',origin).replace('@@VERSION@@','v2'),0o644)
    files={p.name:{'size':p.stat().st_size,'sha256':hashlib.sha256(p.read_bytes()).hexdigest()} for p in release.iterdir()}
    write(release/'manifest.json',json.dumps({'version':'v2','files':files}),0o644)
    hub_files,rejoin_files=downloads.render_files(bundle,origin,FILES)
    for dest,values in [(PUBLIC,hub_files),(downloads.REJOIN,rejoin_files)]:
        directory(dest.parent,0o755);directory(dest,0o755)
        for name,data in values.items():write(dest/name,data,0o644)
    nginx=nginx.replace('        location / {',public_locations()+'        location / {')
    write(WEB/'nginx.conf',nginx,0o644)
    for name in ['enrollment-proxy.conf','browser-proxy.conf']:write(WEB/name,(bundle/name).read_bytes(),0o644)
    write(CONFIG/'hub.json',json.dumps(config,indent=2),0o640,gid=hub.pw_gid)
    write(HUB_BINARY,(bundle/('hub-linux-'+arch)).read_bytes(),0o755)
    for name in UNITS:write(Path('/etc/systemd/system')/name,render((bundle/name).read_text(),domain),0o644)
    save_state('configured',domain)
    run(['systemctl','daemon-reload']);run(['runuser','-u','tinyprobe-hub','--','/usr/local/bin/tinyprobe-hub','validate','--config',str(CONFIG/'hub.json')])
    # nginx's config test needs its private runtime path before first service start.
    run(['systemctl','start','tinyprobe-hub','tinyprobe-web'])
    return origin

class LocalTLS(http.client.HTTPSConnection):
    def connect(self):self.sock=self._context.wrap_socket(socket.create_connection(('127.0.0.1',self.port),timeout=5),server_hostname=self.host)

def acceptance(origin,password):
    endpoint=urlsplit(origin)
    def request(path,method='GET',data=None,cookie=None,same_origin=False):
        time.sleep(.6);c=LocalTLS(endpoint.hostname,endpoint.port or 443,context=ssl.create_default_context());headers={}
        if cookie:headers['Cookie']=cookie
        if same_origin:headers['Origin']=origin
        if data is not None:headers['Content-Type']='application/json'
        try:c.request(method,path,body=data,headers=headers);response=c.getresponse();return response.status,response.read(),response.headers
        finally:c.close()
    for attempt in range(30):
        try:
            status,_,headers=request('/')
            if status==303 and (headers.get('Location') or '').startswith('/login?'):break
        except OSError:pass
        time.sleep(.5)
    else:raise InstallError('HTTPS 服务未就绪。')
    if request('/login')[0]!=200 or request('/api/admin/v1/nodes')[0]!=401:
        raise InstallError('网页登录入口或匿名访问校验失败。')
    status,_,headers=request('/api/auth/login','POST',json.dumps({'username':'dashboard','password':password}),same_origin=True)
    cookies=SimpleCookie(headers.get('Set-Cookie',''))
    if status!=204 or not cookies or not all(item['secure'] and item['httponly'] for item in cookies.values()):
        raise InstallError('网页登录验收失败。')
    cookie='; '.join(item.key+'='+item.coded_value for item in cookies.values())
    if request('/',cookie=cookie)[0]!=200:raise InstallError('登录后面板访问失败。')
    status,body,_=request('/api/ui/v1/summary',cookie=cookie)
    if status!=200 or json.loads(body)['nodes']:raise InstallError('新 Hub 空节点验收失败。')
    status,body,_=request('/api/admin/v1/nodes',cookie=cookie)
    if status!=200 or origin+'/install-v2.sh' not in json.loads(body)['install_command']:raise InstallError('管理入口验收失败。')
    if request('/api/admin/v1/invites','POST',b'{"name":"blocked"}',cookie=cookie)[0]!=403:raise InstallError('Origin 边界验收失败。')
    if request('/releases/v2/secret')[0]!=404:raise InstallError('发行文件白名单验收失败。')
    for name in ['install.py','tinyprobe-agent.service','agent-linux-amd64','agent-linux-arm64','THIRD_PARTY_NOTICES']:
        status,data,_=request('/releases/v2/'+name)
        if status!=200 or data!=(Path('/opt/tinyprobe-releases/v2')/name).read_bytes():raise InstallError('Agent 发行验收失败。')
    downloads.verify(origin,{name:(PUBLIC/name).read_bytes() for name in ['install.sh','update-downloads.sh','manifest.json',*FILES]},
                     {name:(downloads.REJOIN/name).read_bytes() for name in downloads.REJOIN_NAMES})
    run([str(WEB/'reload-certificate.sh')])
    run(['systemctl','start','tinyprobe-web-renew.service'],timeout=600)
    run(['systemctl','enable','tinyprobe-hub','tinyprobe-web','tinyprobe-web-renew.timer'])
    run(['systemctl','start','tinyprobe-web-renew.timer'])

def stop_partial_install():
    failed=[]
    for argv in [
        ['systemctl','disable','--now','tinyprobe-web-renew.timer'],
        ['systemctl','stop','tinyprobe-web-renew.service'],
        ['systemctl','disable','--now','tinyprobe-web'],
        ['systemctl','disable','--now','tinyprobe-hub'],
    ]:
        try:
            result=subprocess.run(argv,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL,timeout=40)
            if result.returncode:failed.append(argv[-1])
        except (OSError,subprocess.TimeoutExpired):failed.append(argv[-1])
    if failed:print('以下服务停止状态需人工核实：'+', '.join(failed),file=sys.stderr)

def main():
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--bundle-dir',required=True)
    parser.add_argument('--address',metavar='ADDRESS',help='域名、公网 IPv4，或 auto 自动识别本机公网 IPv4。')
    parser.add_argument('--web-port', type=int, default=DEFAULT_WEB_PORT, help='面板、下载和注册的 HTTPS 端口，默认 %(default)s。')
    parser.add_argument('--ingest-port', type=int, default=DEFAULT_INGEST_PORT, help='Agent 上报的 HTTPS 端口，默认 %(default)s。')
    parser.add_argument('--accept-acme-terms',action='store_true',help='明确同意 Let’s Encrypt 条款和自动续期。')
    parser.add_argument('--dry-run',action='store_true',help='只检查环境、地址、端口和依赖，不安装、不写入、不申请证书。')
    args=parser.parse_args()
    os.umask(0o077);bundle=Path(args.bundle_dir).resolve();verify_bundle(bundle)
    # Lock a root-owned system directory without adding a shared /tmp lock file.
    lock=os.open('/var/lib',os.O_RDONLY|os.O_DIRECTORY|os.O_NOFOLLOW)
    try:fcntl.flock(lock,fcntl.LOCK_EX|fcntl.LOCK_NB)
    except BlockingIOError:raise InstallError('另一个 Hub 安装正在运行。') from None
    try:
        arch=preflight(args.web_port, args.ingest_port)
        public_ports=f'80/{args.web_port}/{args.ingest_port}'
        raw_address=args.address if args.address is not None else input('新 Hub 域名或公网 IPv4（不含端口）：')
        domain=resolve_public_host(raw_address)
        ip_install=is_ipv4(domain)
        if ip_install:
            print(f'确认填写的是本机公网 IPv4，且 {public_ports} 可入站。Compute Engine 请填主网卡的外部 IPv4。')
            safe_parents(CERTBOT_VENV)
            if CERTBOT_VENV.exists() or CERTBOT_VENV.is_symlink():raise InstallError('检测到已有 Hub Certbot 环境，拒绝覆盖。')
        else:
            print(f'请将域名 A 记录设为本机公网 IPv4，关闭 DNS 代理、删除 AAAA，并确认 {public_ports} 可入站。若复用旧域名，改 DNS 会切断旧入口。')
        if args.dry_run:
            (check_ipv4 if ip_install else check_dns)(domain)
            _,missing=missing_packages(ip_install)
            if missing:raise InstallError('dry-run 未通过；缺少依赖（未自动安装）：'+', '.join(sorted(missing)))
            print(f'dry-run 通过：地址 {domain}；外部 TCP {public_ports}；4312 仅本机回环。未安装依赖、未创建用户、未写配置、未申请证书。')
            if not args.accept_acme_terms:print('提示：正式安装仍需 --accept-acme-terms 或交互确认 Let’s Encrypt 条款。')
            return
        if input('地址和入站端口已准备好？输入 yes：').strip()!='yes':raise InstallError('已取消，未安装 Hub。')
        password=getpass.getpass('设置独立面板密码（至少 16 字符）：')
        if len(password)<16 or len(password.encode())>72 or any(ord(c)<32 or ord(c)==127 for c in password):raise InstallError('密码需至少 16 字符、最多 72 UTF-8 字节，不能包含控制字符。')
        if getpass.getpass('再输入一次：')!=password:raise InstallError('两次密码不同。')
        identity='公网 IPv4' if ip_install else '域名'
        print('将为该'+identity+'申请 Let’s Encrypt 证书和自动续期。地址会进入公开证书记录。条款 https://letsencrypt.org/repository/')
        if not args.accept_acme_terms and input('同意条款并授权申请、续期？输入 yes：').strip()!='yes':raise InstallError('未授权证书申请。')
        dependencies(ip_install)
        (check_ipv4 if ip_install else check_dns)(domain)
        check_ports(args.web_port, args.ingest_port)
        prepare_certificate(domain)
        directory(STATE);save_state('started',domain)
        ownership=None
        try:
            origin=configure(bundle,arch,domain,password,args.web_port,args.ingest_port)
            ownership=uninstall_ownership(ip_install)
            acceptance(origin,password);save_state('complete',domain,ownership)
        except BaseException:
            stop_partial_install()
            save_state('failed',domain,ownership)
            print('安装未完成，本次 Hub/web 已尝试停用。保留现场在 /var/lib/tinyprobe-hub-install；不会自动覆盖重装，也不会删除 Agent。',file=sys.stderr)
            raise
        print('tinymonitor Hub 安装完成：'+origin+'\n用户名：dashboard；密码为刚才输入的独立密码。\n打开页面 → 新增节点。新 Hub 初始 0 节点；原 Agent 未迁入且不会被覆盖。Telegram 未启用。')
    finally:os.close(lock)

if __name__=='__main__':
    def interrupted(signum,frame):raise KeyboardInterrupt()
    for sig in (signal.SIGTERM,signal.SIGHUP):signal.signal(sig,interrupted)
    try:main()
    except (Exception,KeyboardInterrupt) as error:
        print(str(error) if isinstance(error,(InstallError,downloads.Error)) else '安装失败；检查系统依赖、DNS、证书申请和专用服务日志。未覆盖旧 Hub/Agent。',file=sys.stderr);sys.exit(1)
