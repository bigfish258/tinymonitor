#!/usr/bin/env python3
"""Real isolated Linux Hub/Agent/TLS. Service adapter targets ONLY child process.

No production registration, config writes, unit changes or external probes.
"""
import argparse
import http.client
import http.server
import json
import os
from pathlib import Path
import pwd
import secrets
import socket
import ssl
import subprocess
import sys
import tempfile
import threading
import time
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).parent))
import rejoin as r


def protected_times(paths):
    # 记录现有文件的 Linux ctime，重新接入测试只读取临时夹具的内容。
    return {path: path.lstat().st_ctime_ns for path in paths if os.path.lexists(path)}


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--hub-binary', required=True)
    parser.add_argument('--release', required=True)
    args = parser.parse_args()
    user, hubuser = pwd.getpwnam('tinyprobe'), pwd.getpwnam('tinyprobe-hub')
    protected = [Path(p) for p in ['/etc/tinyprobe/agent.json', '/etc/tinyprobe/hub.json',
                                  '/usr/local/bin/tinyprobe-agent', '/usr/local/bin/tinyprobe-hub',
                                  '/etc/tinyprobe-web/nginx.conf']]
    snapshot = protected_times(protected)
    def port():
        with socket.socket() as sock: sock.bind(('127.0.0.1', 0)); return sock.getsockname()[1]
    with tempfile.TemporaryDirectory(prefix='tinyprobe-rejoin-test-') as temp:
        root = Path(temp); root.chmod(0o751)
        cert, key = root/'cert.pem', root/'key.pem'
        subprocess.run(['openssl', 'req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-keyout', str(key),
                        '-out', str(cert), '-days', '1', '-subj', '/CN=127.0.0.1',
                        '-addext', 'subjectAltName=IP:127.0.0.1'], check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        cert.chmod(0o644); key.chmod(0o600); os.chown(key, hubuser.pw_uid, hubuser.pw_gid)
        management = secrets.token_hex(32)
        (root/'management.key').write_text(management); (root/'management.key').chmod(0o600)
        os.chown(root/'management.key', hubuser.pw_uid, hubuser.pw_gid)
        (root/'db').mkdir(mode=0o700); os.chown(root/'db', hubuser.pw_uid, hubuser.pw_gid)
        ingest_port, api_port = port(), port()
        class Proxy(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                data = self.rfile.read(int(self.headers.get('Content-Length', '0')))
                connection = http.client.HTTPConnection('127.0.0.1', api_port, timeout=5)
                try:
                    connection.request('POST', self.path, data, {'Content-Type': 'application/json'})
                    response = connection.getresponse(); body = response.read()
                    self.send_response(response.status); self.send_header('Content-Length', str(len(body)))
                    self.end_headers(); self.wfile.write(body)
                finally: connection.close()
            def log_message(self, *args): pass
        proxy = http.server.ThreadingHTTPServer(('127.0.0.1', 0), Proxy)
        context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER); context.load_cert_chain(cert, key)
        proxy.socket = context.wrap_socket(proxy.socket, server_side=True)
        target = 'https://127.0.0.1:' + str(proxy.server_port)
        enrollment = dict(public_url=target, hub_url='https://127.0.0.1:'+str(ingest_port),
                          ca_file=str(cert), management_token_file=str(root/'management.key'), release_dir=args.release)
        enrollment['v2'] = {name: enrollment[name] for name in ['hub_url', 'ca_file', 'release_dir']}
        config = dict(ingest_listen='127.0.0.1:'+str(ingest_port), dashboard_listen='127.0.0.1:'+str(api_port),
                      database_path=str(root/'db/hub.db'), tls_cert_file=str(cert), tls_key_file=str(key),
                      agents=[], enrollment=enrollment)
        (root/'hub.json').write_text(json.dumps(config)); (root/'hub.json').chmod(0o640)
        os.chown(root/'hub.json', 0, hubuser.pw_gid)
        directory = root/'agent'; directory.mkdir(mode=0o750); os.chown(directory, 0, user.pw_gid)
        state_dir = root/'state'; state_dir.mkdir(mode=0o700)
        old = {'agent_id':'previous-agent', 'targets':[{'id':'local-test','address':'127.0.0.1'}],
               'hub':{'url':'https://127.0.0.1:1','key_id':'previous-key','ca_file':str(cert),'secret_file':str(root/'old.key')}}
        (root/'old.key').write_text(secrets.token_hex(32)); (root/'old.key').chmod(0o600); os.chown(root/'old.key',user.pw_uid,user.pw_gid)
        (directory/'agent.json').write_text(json.dumps(old)); (directory/'agent.json').chmod(0o640); os.chown(directory/'agent.json',0,user.pw_gid)
        original = (directory/'agent.json').read_bytes()
        processes=[]; agent=None; server_thread=None
        def request(path, data=None):
            connection=http.client.HTTPConnection('127.0.0.1',api_port,timeout=5)
            headers={'X-TinyProbe-Admin':management,'Origin':target,'Content-Type':'application/json'}
            try:
                connection.request('POST' if data is not None else 'GET',path,json.dumps(data) if data is not None else None,headers)
                response=connection.getresponse(); return response.status,json.loads(response.read())
            finally: connection.close()
        with (root/'log').open('w+') as log:
            def stop_agent():
                nonlocal agent
                if agent is not None:
                    agent.terminate()
                    try: agent.wait(timeout=15)
                    except subprocess.TimeoutExpired: agent.kill(); agent.wait()
                    agent=None
            actual_command=r.command
            def command(argv):
                nonlocal agent
                if argv[0]=='/usr/sbin/runuser': return actual_command(argv)
                assert argv[0]=='/usr/bin/systemctl' and argv[-1]=='tinyprobe-agent'
                if argv[1]=='restart':
                    stop_agent()
                    agent=subprocess.Popen(['/usr/local/bin/tinyprobe-agent','run','--config',str(directory/'agent.json')],
                                           user=user.pw_uid,group=user.pw_gid,extra_groups=[],stdout=log,stderr=log,umask=0o077)
                elif argv[1]=='stop': stop_agent()
                elif argv[1]=='is-active': assert agent is not None and agent.poll() is None
                else: raise AssertionError('unexpected service action')
                return 'active'
            try:
                processes.append(subprocess.Popen([args.hub_binary,'serve','--config',str(root/'hub.json')],
                                                 user=hubuser.pw_uid,group=hubuser.pw_gid,extra_groups=[],stdout=log,stderr=log,umask=0o077))
                server_thread=threading.Thread(target=proxy.serve_forever,daemon=True); server_thread.start()
                for _ in range(60):
                    try:
                        status, body=request('/api/admin/v1/nodes')
                        if status==200: break
                    except OSError: pass
                    time.sleep(.1)
                else: raise RuntimeError('Hub not ready')
                status, invitation=request('/api/admin/v1/invites',{'name':'isolated-rejoin'}); assert status==201
                job=r.Rejoin(directory,state_dir,user); job.initialize(target,invitation['code'],False)
                identity=job.state['secret'],job.state['nonce']
                with patch.dict(os.environ, {'SSL_CERT_FILE':str(cert)}), patch.object(r,'command',side_effect=command):
                    job.execute(attempts=12,delay=2)
                    assert job.state['confirmed'] and job.state['phase']=='complete'
                    status, nodes=request('/api/admin/v1/nodes'); assert len(nodes['nodes'])==1
                    job.execute()  # Idempotent, no second registration.
                    job.rollback(); assert (directory/'agent.json').read_bytes()==original and agent is None
                    job.execute(attempts=12,delay=2)  # Same ID, must advance last_seen.
                    assert (job.state['secret'],job.state['nonce'])==identity
                    status,nodes=request('/api/admin/v1/nodes'); assert len(nodes['nodes'])==1
                    job.rollback(); assert (directory/'agent.json').read_bytes()==original and agent is None
                print('PASS real Linux unprivileged Agent -> TLS/HMAC -> isolated Hub; rejoin, rollback, fresh progress retry, one identity',flush=True)
            finally:
                stop_agent()
                for process in processes:
                    process.terminate()
                    try: process.wait(timeout=10)
                    except subprocess.TimeoutExpired: process.kill(); process.wait()
                if server_thread is not None: proxy.shutdown(); server_thread.join(timeout=5)
                proxy.server_close()
                log.seek(0); contents=log.read(); assert management not in contents
                if 'job' in locals():
                    for name in ['code','secret','nonce']: assert job.state[name] not in contents
        assert protected_times(protected) == snapshot
        print('PASS production configs/binaries/nginx unchanged; no production systemctl used; temporary children cleaned up',flush=True)

if __name__=='__main__': main()
