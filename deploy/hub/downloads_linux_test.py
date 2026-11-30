#!/usr/bin/env python3
"""Exercise download update against real private nginx, never production units."""
import argparse
import http.client
import importlib.util
import json
import os
from pathlib import Path
import pwd
import secrets
import signal
import socket
import ssl
import subprocess
import sys
import tempfile
import time
from unittest.mock import patch


def protected_times(paths):
    # Linux 的 ctime 会随写入或权限变更而更新。空白测试机可以没有这些文件。
    return {path: path.lstat().st_ctime_ns for path in paths if os.path.lexists(path)}


def main():
    parser=argparse.ArgumentParser();parser.add_argument('--bundle',required=True);args=parser.parse_args()
    bundle=Path(args.bundle).resolve();sys.path.insert(0,str(bundle))
    import downloads as d
    spec=importlib.util.spec_from_file_location('tested_hub_installer',bundle/'install.py')
    m=importlib.util.module_from_spec(spec);spec.loader.exec_module(m);digest=m.verify_bundle(bundle)
    protected=[Path(p) for p in ['/etc/tinyprobe/agent.json','/etc/tinyprobe/hub.json','/etc/tinyprobe-web/nginx.conf','/usr/local/bin/tinyprobe-hub','/usr/local/bin/tinyprobe-agent']]
    before=protected_times(protected)
    domain='downloads.example.invalid';web=pwd.getpwnam('tinyprobe-web')
    with socket.socket() as sock:sock.bind(('127.0.0.1',0));port=sock.getsockname()[1]
    origin=f'https://{domain}:{port}'
    with tempfile.TemporaryDirectory(prefix='tinyprobe-downloads-test-') as temporary:
        root=Path(temporary);root.chmod(0o751)
        cert,key=root/'cert',root/'key'
        subprocess.run(['openssl','req','-x509','-newkey','rsa:2048','-nodes','-keyout',str(key),'-out',str(cert),'-days','1','-subj','/CN='+domain,'-addext','subjectAltName=DNS:'+domain],check=True,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)
        cert.chmod(0o644);key.chmod(0o600)
        password=secrets.token_urlsafe(24);token=secrets.token_hex(32)
        auth=subprocess.run(['htpasswd','-niBC','10','dashboard'],input=(password+'\n').encode(),check=True,capture_output=True).stdout
        (root/'dashboard.htpasswd').write_bytes(auth);(root/'dashboard.htpasswd').chmod(0o640);os.chown(root/'dashboard.htpasswd',0,web.pw_gid)
        (root/'management-header.conf').write_text('proxy_set_header X-TinyProbe-Admin "'+token+'";\n');(root/'management-header.conf').chmod(0o600)
        (root/'common').write_bytes((bundle/'enrollment-proxy.conf').read_bytes())
        (root/'runtime').mkdir(mode=0o755)
        # 这个用例在没有 Hub 进程的情况下模拟已有的 Basic 站点。
        template=(bundle/'nginx.conf').read_text().replace(
            '# Hub web_login checks all browser pages and APIs.', 'auth_basic "TinyProbe private dashboard";'
        ).replace('/etc/tinyprobe-web/browser-proxy.conf', '/etc/tinyprobe-web/enrollment-proxy.conf')
        original=m.render(template,domain).replace('listen 8443 ssl','listen 127.0.0.1:'+str(port)+' ssl').replace('/run/tinyprobe-web',str(root/'runtime')).replace('/etc/tinyprobe-web/dashboard.htpasswd',str(root/'dashboard.htpasswd')).replace('/etc/tinyprobe-web/management-header.conf',str(root/'management-header.conf')).replace('/etc/tinyprobe-web/enrollment-proxy.conf',str(root/'common')).replace('/etc/tinyprobe-web/acme/live/tinyprobe-domain/fullchain.pem',str(cert)).replace('/etc/tinyprobe-web/acme/live/tinyprobe-domain/privkey.pem',str(key))
        config=root/'nginx.conf';config.write_text(original);config.chmod(0o644)
        (root/'state').mkdir(mode=0o700)
        # A legacy release sentinel is outside all update targets and must stay byte-identical.
        (root/'hub-v1').mkdir();(root/'hub-v1/install.sh').write_bytes(b'legacy-fixed-release')
        subprocess.run(['/usr/sbin/nginx','-t','-c',str(config)],check=True)
        with (root/'log').open('w+') as log:
            process=subprocess.Popen(['/usr/sbin/nginx','-c',str(config),'-g','daemon off;'],stdout=log,stderr=log)
            try:
                for _ in range(40):
                    try:
                        with socket.create_connection(('127.0.0.1',port),timeout=1):break
                    except OSError:time.sleep(.1)
                real_run=d.run
                def run(argv):
                    if argv==['systemctl','reload','tinyprobe-web']:
                        os.kill(process.pid,signal.SIGHUP);time.sleep(.3);return ''
                    assert argv[:2]==['/usr/sbin/nginx','-t']
                    return real_run(argv)
                with patch.multiple(d,WEB=config,STATE=root/'state',HUB=root/'hub/v2',REJOIN=root/'rejoin/v1'),patch.object(d,'run',side_effect=run),patch.dict(os.environ,{'SSL_CERT_FILE':str(cert)}):
                    d.apply_update(bundle,origin,m.FILES,digest)
                    current=config.read_bytes()
                    assert current.replace(d.locations(m.FILES).encode(),b'')==original.encode()
                    d.apply_update(bundle,origin,m.FILES,digest)
                    assert config.read_bytes()==current
                    hub,rejoin=d.render_files(bundle,origin,m.FILES)
                    for data in [hub['install.sh'],hub['update-downloads.sh'],rejoin['rejoin.sh']]:
                        assert origin.encode() in data
                    assert rejoin['rejoin.py'] == (bundle/'agent-rejoin.py').read_bytes()
                    # Simulate completed rollback, then fail acceptance after the next real reload.
                    state=json.loads((root/'state/state.json').read_bytes());state['phase']='switched'
                    d.atomic(root/'state/state.json',json.dumps(state).encode())
                    with patch.object(d,'verify',side_effect=d.Error('injected acceptance failure')):
                        try:d.apply_update(bundle,origin,m.FILES,digest)
                        except d.Error:pass
                        else:raise AssertionError('expected rollback')
                    assert config.read_bytes()==original.encode()
                    assert json.loads((root/'state/state.json').read_bytes())['phase']=='prepared'
                    assert (root/'hub-v1/install.sh').read_bytes()==b'legacy-fixed-release'
                assert process.poll() is None
                print('PASS real nginx TLS/download bytes/401 boundaries, repeat, interrupted recovery + rollback; old release preserved',flush=True)
            finally:
                process.send_signal(signal.SIGQUIT)
                try:process.wait(timeout=15)
                except subprocess.TimeoutExpired:process.kill();process.wait()
                log.seek(0);text=log.read();assert password not in text and token not in text
        assert protected_times(protected)==before
        print('PASS production untouched; no systemctl invoked; isolated listener/process cleaned up',flush=True)

if __name__=='__main__':main()
