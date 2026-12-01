#!/usr/bin/env python3
"""构建不可变的公开升级包，不复制配置或凭据。"""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from hub_address import add_origin_arguments, resolve_origin

VERSION = '20261201-v0-1-1'


def main():
    parser = argparse.ArgumentParser()
    add_origin_arguments(parser)
    parser.add_argument('--output', required=True)
    args = parser.parse_args()
    origin = resolve_origin(args)
    agent_version = 'agent-upgrade-' + VERSION
    if not re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9._-]{0,31}', agent_version):
        raise SystemExit('Agent 上报版本标识不符合协议，停止构建。')
    root = Path(__file__).resolve().parents[2]
    out = Path(args.output).resolve()
    if out.exists():
        raise SystemExit('固定发行目录已存在，拒绝覆盖。')
    out.mkdir(parents=True)
    for arch in ['amd64', 'arm64']:
        subprocess.run(['go', 'build', '-trimpath', '-ldflags=-s -w -X=main.agentVersion=' + agent_version,
                        '-o', str(out / ('agent-linux-' + arch)), './cmd/tinyprobe-agent'],
                       cwd=root, env=dict(os.environ, CGO_ENABLED='0', GOOS='linux', GOARCH=arch), check=True)
    shutil.copyfile(root / 'deploy/upgrade/upgrade.py', out / 'upgrade.py')
    shutil.copyfile(root / 'deploy/enroll/install.py', out / 'common.py')
    (out / 'THIRD_PARTY_NOTICES').write_bytes(
        (root / 'THIRD_PARTY_NOTICES').read_bytes()
        + b'\ntinymonitor project license (MIT)\n\n' + (root / 'LICENSE').read_bytes()
    )
    files = {p.name: dict(size=p.stat().st_size, sha256=hashlib.sha256(p.read_bytes()).hexdigest())
             for p in sorted(out.iterdir())}
    raw = (json.dumps(dict(version=VERSION, files=files), indent=2) + '\n').encode()
    (out / 'manifest.json').write_bytes(raw)
    script = (root / 'deploy/upgrade/upgrade.sh.in').read_text()
    (out / 'upgrade.sh').write_text(script.replace('@@PUBLIC_URL@@', origin)
                                  .replace('@@MANIFEST_SHA@@', hashlib.sha256(raw).hexdigest()))
    print('升级包已构建。发布后可在已有节点执行以下命令。')
    print(f"""bash -o pipefail -c 'curl --proto "=https" --tlsv1.2 -fsS {origin}/agent-upgrade/{VERSION}/upgrade.sh | bash'""")


if __name__ == '__main__':
    main()
