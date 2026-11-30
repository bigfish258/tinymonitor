#!/usr/bin/env python3
"""Immutable standalone rejoin release; no binary, private config or secrets."""
import argparse
import hashlib
import json
from pathlib import Path
import re
import shutil
import sys

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from hub_address import DEFAULT_CONFIG, read_public_url, validate_origin

def main():
    parser=argparse.ArgumentParser()
    source_args=parser.add_mutually_exclusive_group()
    source_args.add_argument('--hub-config', type=Path, default=DEFAULT_CONFIG, help='Hub 配置文件')
    source_args.add_argument('--source', help='离线构建时显式指定的 HTTPS 发行目录')
    parser.add_argument('--output', required=True)
    args=parser.parse_args()
    try:
        if args.source is None:
            source = read_public_url(args.hub_config) + '/agent-rejoin/v1'
        else:
            parts = re.fullmatch(r'(https://[^/]+)(/[A-Za-z0-9_-]+(?:/[A-Za-z0-9_-]+)*)/?', args.source)
            if not parts:
                raise ValueError('需要固定的 HTTPS 发行目录。')
            source = validate_origin(parts[1]) + parts[2]
    except ValueError as exc:
        parser.error(str(exc))
    out=Path(args.output)
    out.mkdir(parents=True, exist_ok=False)
    here=Path(__file__).resolve().parent
    for name in ['rejoin.py', 'install.py']:
        shutil.copyfile(here/name, out/name)
    digest=lambda name: hashlib.sha256((out/name).read_bytes()).hexdigest()
    bootstrap=(here/'rejoin.sh.in').read_text().replace('@@SOURCE@@', source)
    bootstrap=bootstrap.replace('@@REJOIN_SHA@@',digest('rejoin.py')).replace('@@INSTALL_SHA@@',digest('install.py'))
    (out/'rejoin.sh').write_text(bootstrap)
    (out/'manifest.json').write_text(json.dumps({'version':'rejoin-v1', 'files':{
        name:{'sha256':digest(name),'size':(out/name).stat().st_size}
        for name in ['rejoin.sh','rejoin.py','install.py']}},indent=2)+'\n')
    print(f"curl --proto '=https' --tlsv1.2 -fsS '{source}/rejoin.sh' | bash -s -- --new")

if __name__=='__main__': main()
