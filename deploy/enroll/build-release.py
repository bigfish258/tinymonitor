#!/usr/bin/env python3
"""Build a fixed self-service release; the output is public, contains no secrets."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from hub_address import add_origin_arguments, resolve_origin

parser = argparse.ArgumentParser()
add_origin_arguments(parser)
parser.add_argument('--output', required=True)
parser.add_argument('--version', choices=['v1', 'v2', 'traffic-20261128', 'routes-20261128'], default='v1')
args = parser.parse_args()
origin = resolve_origin(args)
root=Path(__file__).resolve().parents[2];out=Path(args.output).resolve()
if out.exists(): raise SystemExit('Refusing to overwrite a fixed release directory')
out.mkdir(parents=True)
api_version = 'v1' if args.version == 'v1' else 'v2'
release_path = 'v2/' + args.version if args.version != api_version else api_version
for arch in ['amd64','arm64']:
    env=dict(os.environ,GOOS='linux',GOARCH=arch,CGO_ENABLED='0')
    subprocess.run(['go','build','-trimpath','-ldflags=-s -w -X=main.agentVersion=self-service-'+args.version,'-o',str(out/('agent-linux-'+arch)),'./cmd/tinyprobe-agent'],cwd=root,env=env,check=True)
(out/'install.py').write_text((root/'deploy/enroll/install.py').read_text().replace("ENROLLMENT_VERSION = 'v1'","ENROLLMENT_VERSION = '"+api_version+"'"))
shutil.copyfile(root/'deploy/systemd/tinyprobe-agent.service',out/'tinyprobe-agent.service')
(out/'THIRD_PARTY_NOTICES').write_bytes(
    (root/'THIRD_PARTY_NOTICES').read_bytes()
    + b'\ntinymonitor project license (MIT)\n\n' + (root/'LICENSE').read_bytes()
)
(out/'install.sh').write_text((root/'deploy/enroll/install.sh.in').read_text().replace('@@PUBLIC_URL@@',origin).replace('@@VERSION@@',release_path))
files={path.name:{'sha256':hashlib.sha256(path.read_bytes()).hexdigest(),'size':path.stat().st_size} for path in out.iterdir() if path.is_file()}
(out/'manifest.json').write_text(json.dumps({'version':args.version,'files':files},indent=2)+'\n')
entry = {'v1': '/install.sh', 'v2': '/install-v2.sh'}.get(args.version, '/releases/' + release_path + '/install.sh')
print('固定首装包已构建，启用后可从节点接入页复制命令。下载地址 ' + origin + entry)
