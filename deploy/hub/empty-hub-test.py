#!/usr/bin/env python3
"""Black-box empty Hub -> invitation -> redemption; only loopback test listeners."""
import argparse
import hashlib
import http.client
import json
import os
from pathlib import Path
import secrets
import socket
import ssl
import subprocess
import tempfile
import time

def main():
    parser=argparse.ArgumentParser();parser.add_argument('--hub-binary',required=True);parser.add_argument('--release',required=True);args=parser.parse_args()
    with tempfile.TemporaryDirectory(prefix='tinyprobe-empty-hub-') as temp:
        root=Path(temp);root.chmod(0o700);cert=root/'cert.pem';key=root/'key.pem';token=secrets.token_hex(32)
        subprocess.run(['openssl','req','-x509','-newkey','rsa:2048','-nodes','-keyout',str(key),'-out',str(cert),'-days','1','-subj','/CN=probe.example.com','-addext','subjectAltName=DNS:probe.example.com'],check=True,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)
        key.chmod(0o600);(root/'management.key').write_text(token);(root/'management.key').chmod(0o600)
        def port():
            with socket.socket() as sock:sock.bind(('127.0.0.1',0));return sock.getsockname()[1]
        http_port=port();tls_port=port();origin='https://probe.example.com:8443'
        enrollment={'public_url':origin,'hub_url':'https://probe.example.com:'+str(tls_port),'ca_file':str(cert),'management_token_file':str(root/'management.key'),'release_dir':str(Path(args.release).resolve())}
        enrollment['v2']={k:enrollment[k] for k in ['hub_url','ca_file','release_dir']}
        config={'ingest_listen':'127.0.0.1:'+str(tls_port),'dashboard_listen':'127.0.0.1:'+str(http_port),'database_path':str(root/'hub.db'),'tls_cert_file':str(cert),'tls_key_file':str(key),'agents':[],'enrollment':enrollment}
        (root/'hub.json').write_text(json.dumps(config));(root/'hub.json').chmod(0o600)
        def request(path,data=None,admin=False,with_origin=False):
            headers={}
            if admin:headers['X-TinyProbe-Admin']=token
            if with_origin:headers['Origin']=origin
            if data is not None:headers['Content-Type']='application/json';data=json.dumps(data)
            connection=http.client.HTTPConnection('127.0.0.1',http_port,timeout=5)
            try:connection.request('POST' if data is not None else 'GET',path,data,headers);response=connection.getresponse();return response.status,json.loads(response.read())
            finally:connection.close()
        with (root/'log').open('w+') as log:
            process=subprocess.Popen([args.hub_binary,'serve','--config',str(root/'hub.json')],stdout=log,stderr=log,umask=0o077)
            try:
                for attempt in range(50):
                    try:
                        code,summary=request('/api/ui/v1/summary');break
                    except OSError:time.sleep(.1)
                else:raise RuntimeError('empty Hub not ready')
                assert code==200 and summary['nodes']==[]
                assert request('/api/admin/v1/nodes')[0]==403
                assert request('/api/admin/v1/invites',{'name':'isolated-node'},True)[0]==403
                code,invitation=request('/api/admin/v1/invites',{'name':'isolated-node'},True,True);assert code==201
                code,registration=request('/api/enroll/v2/redeem',{'code':invitation['code'],'secret':secrets.token_hex(32),'nonce':secrets.token_hex(32)});assert code==200
                assert registration['hub_url']==enrollment['hub_url'] and registration['ca_pem']==cert.read_text()
                with socket.create_connection(('127.0.0.1',tls_port),timeout=5) as raw:
                    with ssl.create_default_context(cafile=str(cert)).wrap_socket(raw,server_hostname='probe.example.com'):pass
                print('PASS real empty-Hub startup, TLS, zero nodes, admin/Origin rejection, invitation and v2 redemption')
            finally:
                process.terminate()
                try:process.wait(timeout=10)
                except subprocess.TimeoutExpired:process.kill();process.wait()
                log.seek(0);assert token not in log.read()

if __name__=='__main__':main()
