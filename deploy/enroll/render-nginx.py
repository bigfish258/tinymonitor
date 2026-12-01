#!/usr/bin/env python3
"""Generate opt-in enrollment proxy config. Never embed the management secret."""
from pathlib import Path
import argparse
import re

parser = argparse.ArgumentParser()
parser.add_argument('--output', required=True)
parser.add_argument('--domain')
parser.add_argument('--domain-only', action='store_true')
parser.add_argument('--speedtest', action='store_true')
parser.add_argument('--web-login', action='store_true')
parser.add_argument('--web-port', type=int, default=8443)
args = parser.parse_args()
if not 1 <= args.web_port <= 65535 or args.web_port in (80, 4312):
    parser.error('面板端口须在 1 至 65535 之间，并避开证书验证端口 80 和本机端口 4312。')
if args.domain_only and not args.domain:raise SystemExit('--domain-only requires --domain')
if args.web_login and not args.domain_only:raise SystemExit('--web-login requires --domain-only; enable Hub web_login before switching the proxy')
if args.domain and (len(args.domain)>253 or not re.fullmatch(r'[a-z0-9](?:[a-z0-9.-]*[a-z0-9])?',args.domain) or any(not label or len(label)>63 or label.startswith('-') or label.endswith('-') for label in args.domain.split('.'))):raise SystemExit('Invalid domain')
root=Path(__file__).resolve().parents[2]
listener = f'listen {args.web_port} ssl'
config = (root/'deploy/web/nginx.conf').read_text().replace('listen 8443 ssl', listener)
def location(match,public=False,admin=False,download=False):
    return '        location '+match+' {\n'+('            auth_basic off;\n' if public else '')+'            include /etc/tinyprobe-web/enrollment-proxy.conf;\n'+('            include /etc/tinyprobe-web/management-header.conf;\n' if admin else '            proxy_set_header X-TinyProbe-Admin "";\n')+('            proxy_read_timeout 120s;\n' if download else '            proxy_read_timeout 15s;\n')+'        }\n'
locations=location('^~ /api/admin/v1/',admin=True)+location('= /api/enroll/v1/redeem',public=True)+location('= /install.sh',public=True,download=True)+location('^~ /releases/v1/',public=True,download=True)
if args.domain:locations+=location('= /api/enroll/v2/redeem',public=True)+location('= /install-v2.sh',public=True,download=True)+location('^~ /releases/v2/',public=True,download=True)
if args.speedtest:
    # 只对固定测速接口放行；Mac/worker 在应用层使用独立的短期凭据或签名。
    for path in ('claim', 'mac', 'worker'):
        entry=location('= /api/speedtest/v1/'+path,public=True)
        if path=='mac':entry=entry.replace('            include /etc/tinyprobe-web/enrollment-proxy.conf;', '            include /etc/tinyprobe-web/speedtest-mac-proxy.conf;')
        locations+=entry.replace('            proxy_read_timeout 15s;', '            client_max_body_size 16k;\n            proxy_read_timeout 15s;')
    for name in ('run-mac.sh','tinyprobe-speedtest-darwin-arm64','tinyprobe-speedtest-darwin-amd64'):
        locations+=location('= /speedtest/v1/'+name,public=True,download=True)
config=config.replace('        location / {',locations+'        location / {\n            proxy_set_header X-TinyProbe-Admin "";')
if args.domain:
    prefix,server=config.split('    server {',1)
    server='    server {'+server.rsplit('\n}',1)[0]
    # Legacy IP remains a read-only dashboard plus its fixed v1 enrollment API.
    ip_server=server.replace(location('^~ /api/admin/v1/',admin=True),'        location ^~ /api/admin/v1/ { return 403; }\n')
    domain_server=server.replace('server_name _;','server_name '+args.domain+';').replace('/live/tinyprobe-dashboard/','/live/tinyprobe-domain/')
    if not args.domain_only:
        domain_server = ip_server + '\n' + domain_server.replace(listener + ' default_server;', listener + ';')
    config = prefix + domain_server + '\n}\n'
if args.web_login:
    config=config.replace('        auth_basic "tinymonitor private dashboard";', '        # Hub web_login checks all browser pages and APIs.')
    config=config.replace('proxy_set_header Cookie "";', 'proxy_set_header Cookie $http_cookie;')
    config=config.replace(location('^~ /api/admin/v1/',admin=True),location('^~ /api/admin/v1/',admin=True).replace('enrollment-proxy.conf','browser-proxy.conf'))
out=Path(args.output)
if out.exists(): raise SystemExit('Refusing to overwrite generated config directory')
out.mkdir(parents=True)
(out/'nginx.conf').write_text(config.replace('client_max_body_size 1k;','client_max_body_size 2k;'))
common='''proxy_pass http://127.0.0.1:4312;
proxy_set_header Host "127.0.0.1:4312";
proxy_set_header Authorization "";
proxy_set_header Cookie "";
proxy_set_header Forwarded "";
proxy_set_header X-Forwarded-For "";
proxy_set_header X-Forwarded-Host "";
proxy_set_header X-Forwarded-Proto "https";
proxy_set_header Connection "";
proxy_http_version 1.1;
proxy_cache off;
proxy_max_temp_file_size 0;
proxy_connect_timeout 3s;
proxy_send_timeout 10s;
proxy_hide_header Cache-Control;
proxy_hide_header X-Content-Type-Options;
proxy_hide_header X-Frame-Options;
proxy_hide_header Referrer-Policy;
'''
(out/'enrollment-proxy.conf').write_text(common)
if args.web_login:(out/'browser-proxy.conf').write_text(common.replace('proxy_set_header Cookie "";','proxy_set_header Cookie $http_cookie;'))
if args.speedtest:(out/'speedtest-mac-proxy.conf').write_text(common.replace('proxy_set_header Authorization "";','proxy_set_header Authorization $http_authorization;'))
print('Generated opt-in nginx configuration; management header must be provisioned separately.')
