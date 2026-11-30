#!/usr/bin/env python3
"""Isolated IP TLS, nginx and empty Hub. No system units or production data edits."""
import argparse
import hashlib
import http.client
from http.cookies import SimpleCookie
import importlib.util
import json
import os
from pathlib import Path
import platform
import pwd
import secrets
import socket
import ssl
import subprocess
import sys
import tempfile
import time

def main():
    parser=argparse.ArgumentParser();parser.add_argument('--bundle-dir',required=True);args=parser.parse_args();bundle=Path(args.bundle_dir).resolve()
    sys.path.insert(0,str(bundle))
    spec=importlib.util.spec_from_file_location('installer',bundle/'install.py');m=importlib.util.module_from_spec(spec);spec.loader.exec_module(m);m.verify_bundle(bundle)
    hub=pwd.getpwnam('tinyprobe-hub');name='192.0.2.44'
    def free_port():
        with socket.socket() as sock:sock.bind(('127.0.0.1',0));return sock.getsockname()[1]
    ingest_port=free_port();api_port=free_port();web_port=free_port()
    origin=f'https://{name}:{web_port}';ingest=f'https://{name}:{ingest_port}'
    with tempfile.TemporaryDirectory(prefix='tinyprobe-fresh-smoke-') as temporary:
        root=Path(temporary);root.chmod(0o751);cert=root/'cert';key=root/'key';password=secrets.token_urlsafe(24);token=secrets.token_hex(32)
        subprocess.run(['openssl','req','-x509','-newkey','rsa:2048','-nodes','-keyout',str(key),'-out',str(cert),'-days','7','-subj','/CN=TinyProbe test','-addext','subjectAltName=IP:'+name],check=True,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)
        key.chmod(0o600);os.chown(key,hub.pw_uid,hub.pw_gid)
        (root/'management.key').write_text(token);(root/'management.key').chmod(0o600);os.chown(root/'management.key',hub.pw_uid,hub.pw_gid)
        (root/'db').mkdir(mode=0o700);os.chown(root/'db',hub.pw_uid,hub.pw_gid)
        release=root/'release';release.mkdir(mode=0o755)
        for filename,source in [('install.py','agent-install.py'),('install.sh','agent-install.sh.in'),('tinyprobe-agent.service','tinyprobe-agent.service'),('agent-linux-amd64','agent-linux-amd64'),('agent-linux-arm64','agent-linux-arm64'),('THIRD_PARTY_NOTICES','THIRD_PARTY_NOTICES')]:
            data=(bundle/source).read_bytes()
            if filename=='install.py':data=data.replace(b"ENROLLMENT_VERSION = 'v1'",b"ENROLLMENT_VERSION = 'v2'")
            if filename=='install.sh':data=data.replace(b'@@PUBLIC_URL@@',origin.encode()).replace(b'@@VERSION@@',b'v2')
            (release/filename).write_bytes(data);(release/filename).chmod(0o644)
        manifest={'version':'v2','files':{p.name:{'size':p.stat().st_size,'sha256':hashlib.sha256(p.read_bytes()).hexdigest()} for p in release.iterdir()}}
        (release/'manifest.json').write_text(json.dumps(manifest))
        config=m.make_config(name);config.update(ingest_listen='127.0.0.1:'+str(ingest_port),dashboard_listen='127.0.0.1:'+str(api_port),database_path=str(root/'db/hub.db'),tls_cert_file=str(cert),tls_key_file=str(key),alerts=None,telegram=None,ip_lookup_enabled=False)
        config['web_login']['password_file']=str(root/'htpasswd')
        config['enrollment'].update(public_url=origin,hub_url=ingest,ca_file=str(cert),management_token_file=str(root/'management.key'),release_dir=str(release));config['enrollment']['v2'].update(hub_url=ingest,ca_file=str(cert),release_dir=str(release))
        (root/'hub.json').write_text(json.dumps(config));(root/'hub.json').chmod(0o640);os.chown(root/'hub.json',0,hub.pw_gid)
        auth=subprocess.run(['htpasswd','-niBC','10','dashboard'],input=(password+'\n').encode(),check=True,capture_output=True).stdout
        (root/'htpasswd').write_bytes(auth);(root/'htpasswd').chmod(0o640);os.chown(root/'htpasswd',0,hub.pw_gid)
        (root/'header').write_text('proxy_set_header X-TinyProbe-Admin "'+token+'";\n');(root/'header').chmod(0o600)
        hub_files,rejoin_files=m.downloads.render_files(bundle,origin,m.FILES)
        for folder,files in [('hub-downloads',hub_files),('rejoin-downloads',rejoin_files)]:
            (root/folder).mkdir(mode=0o755)
            for filename,body in files.items():
                (root/folder/filename).write_bytes(body);(root/folder/filename).chmod(0o644)
        locations=m.downloads.locations(m.FILES,hub=root/'hub-downloads',rejoin=root/'rejoin-downloads')
        nginx=m.render((bundle/'nginx.conf').read_text(),name).replace('        location / {',locations+'        location / {').replace('listen 8443 ssl','listen 127.0.0.1:'+str(web_port)+' ssl').replace('/run/tinyprobe-web',str(root/'runtime')).replace('127.0.0.1:4312','127.0.0.1:'+str(api_port)).replace('/etc/tinyprobe-web/management-header.conf',str(root/'header')).replace('/etc/tinyprobe-web/acme/live/tinyprobe-domain/fullchain.pem',str(cert)).replace('/etc/tinyprobe-web/acme/live/tinyprobe-domain/privkey.pem',str(key))
        for filename in ('enrollment-proxy.conf','browser-proxy.conf'):
            (root/filename).write_text((bundle/filename).read_text().replace('127.0.0.1:4312','127.0.0.1:'+str(api_port)))
            nginx=nginx.replace('/etc/tinyprobe-web/'+filename,str(root/filename))
        (root/'runtime').mkdir(mode=0o755);(root/'nginx.conf').write_text(nginx)
        subprocess.run(['nginx','-t','-c',str(root/'nginx.conf')],check=True)
        arch={'x86_64':'amd64','aarch64':'arm64'}[platform.machine()]
        binary=bundle/('hub-linux-'+arch)
        subprocess.run(['runuser','-u','tinyprobe-hub','--',str(binary),'validate','--config',str(root/'hub.json')],check=True)
        class LocalTLS(http.client.HTTPSConnection):
            def connect(self):self.sock=self._context.wrap_socket(socket.create_connection(('127.0.0.1',web_port),timeout=5),server_hostname=self.host)
        context=ssl.create_default_context(cafile=str(cert))
        def request(path,expected,cookie='',data=None,same_origin=False):
            time.sleep(.6);connection=LocalTLS(name,web_port,context=context);headers={}
            if cookie:headers['Cookie']=cookie
            if same_origin:headers['Origin']=origin
            if data is not None:headers['Content-Type']='application/json';data=json.dumps(data)
            try:
                connection.request('POST' if data is not None else 'GET',path,data,headers)
                response=connection.getresponse();body=response.read()
                assert response.status==expected,(path,response.status)
                return response.headers,body
            finally:connection.close()
        processes=[]
        with (root/'log').open('w+') as log:
            try:
                processes.append(subprocess.Popen(['runuser','-u','tinyprobe-hub','--',str(binary),'serve','--config',str(root/'hub.json')],stdout=log,stderr=log,umask=0o077))
                processes.append(subprocess.Popen(['nginx','-c',str(root/'nginx.conf'),'-g','daemon off;'],stdout=log,stderr=log))
                for _ in range(40):
                    try:
                        with socket.create_connection(('127.0.0.1',web_port),timeout=1):break
                    except OSError:time.sleep(.25)
                assert request('/',303)[0]['Location'].startswith('/login?')
                request('/login',200)
                request('/api/admin/v1/nodes',401)
                headers,_=request('/api/auth/login',204,data={'username':'dashboard','password':password},same_origin=True)
                session,=SimpleCookie(headers['Set-Cookie']).values()
                assert session['secure'] and session['httponly']
                cookie=session.key+'='+session.coded_value
                request('/',200,cookie)
                assert json.loads(request('/api/ui/v1/summary',200,cookie)[1])['nodes']==[]
                assert origin+'/install-v2.sh' in json.loads(request('/api/admin/v1/nodes',200,cookie)[1])['install_command']
                request('/api/admin/v1/invites',403,cookie,{'name':'blocked'})
                invitation=json.loads(request('/api/admin/v1/invites',201,cookie,{'name':'isolated-fresh-node'},True)[1])
                claim=json.loads(request('/api/enroll/v2/redeem',200,data={'code':invitation['code'],'nonce':secrets.token_hex(32),'secret':secrets.token_hex(32)})[1])
                assert claim['hub_url']==ingest
                for filename in ['install.py','tinyprobe-agent.service','agent-linux-amd64','agent-linux-arm64','THIRD_PARTY_NOTICES']:
                    assert request('/releases/v2/'+filename,200)[1]==(release/filename).read_bytes()
                for prefix,files in [('/hub-install/v2/',hub_files),('/agent-rejoin/v1/',rejoin_files)]:
                    for filename,data in files.items():
                        assert request(prefix+filename,200)[1]==data
                    request(prefix+'state.json',401)
                with socket.create_connection(('127.0.0.1',ingest_port),timeout=5) as raw:
                    with context.wrap_socket(raw,server_hostname=name):pass
                print('PASS Linux IP TLS on nginx and Hub, web login, enrollment and exact public files',flush=True)
            finally:
                for process in reversed(processes):
                    process.terminate()
                    try:process.wait(timeout=10)
                    except subprocess.TimeoutExpired:process.kill();process.wait()
                log.seek(0);logs=log.read();assert token not in logs and password not in logs

if __name__=='__main__':main()
