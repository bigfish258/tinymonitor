#!/usr/bin/env python3
"""构建固定的 Mac 下载包；不上传，不读取 VPS 凭据。"""
import argparse
import hashlib
import json
import os
from pathlib import Path
import subprocess
from urllib.parse import urlsplit

parser = argparse.ArgumentParser()
parser.add_argument('--origin', required=True)
parser.add_argument('--output', required=True)
args = parser.parse_args()
url = urlsplit(args.origin)
if url.scheme != 'https' or not url.hostname or url.username or url.password or url.path or url.query or url.fragment or any(c in args.origin for c in "'\"`$\\\r\n\t "):
    raise SystemExit('需要无路径、无凭据的 HTTPS 域名入口')
output = Path(args.output).resolve()
output.mkdir(exist_ok=False, parents=True)
root = Path(__file__).resolve().parents[2]
files = {}
for arch in ('arm64', 'amd64'):
    name = 'tinyprobe-speedtest-darwin-' + arch
    env = dict(os.environ, GOOS='darwin', GOARCH=arch, CGO_ENABLED='0')
    subprocess.run(['go', 'build', '-trimpath', '-o', str(output/name), './cmd/tinyprobe-speedtest'], cwd=root, env=env, check=True)
    files[name] = hashlib.sha256((output/name).read_bytes()).hexdigest()
script = '''#!/bin/bash
set -eu
case "$(uname -s):$(uname -m)" in
  Darwin:arm64) arch=arm64; expected=ARM64_SHA ;;
  Darwin:x86_64) arch=amd64; expected=AMD64_SHA ;;
  *) echo "请在 Mac 终端执行此命令。" >&2; exit 1 ;;
esac
test -r /dev/tty || { echo "需要可交互的 Mac 终端。" >&2; exit 1; }
command -v iperf3 >/dev/null || { echo "请先准备支持认证的 iperf3 3.21，再运行此命令。" >&2; exit 1; }
task_dir=$(mktemp -d -t tinyprobe-speedtest)
trap 'rm -f "$task_dir/runner"; rmdir "$task_dir"' EXIT
curl --proto '=https' --tlsv1.2 -fsS --connect-timeout 10 --max-time 120 'ORIGIN/speedtest/v1/tinyprobe-speedtest-darwin-'"$arch" -o "$task_dir/runner"
actual=$(shasum -a 256 "$task_dir/runner" | cut -d ' ' -f1)
test "$actual" = "$expected" || { echo "测速程序校验失败。" >&2; exit 1; }
chmod 700 "$task_dir/runner"
echo "按页面所选协议和目标速率测试，每项 10 秒；请确认页面预计流量。"
"$task_dir/runner" mac --hub 'ORIGIN' --iperf "$(command -v iperf3)" </dev/tty
'''.replace('ARM64_SHA', files['tinyprobe-speedtest-darwin-arm64']).replace('AMD64_SHA', files['tinyprobe-speedtest-darwin-amd64']).replace('ORIGIN', args.origin)
(output/'run-mac.sh').write_text(script)
files['run-mac.sh'] = hashlib.sha256(script.encode()).hexdigest()
(output/'release.json').write_text(json.dumps({'origin': args.origin, 'files': files}, indent=2)+'\n')
print('Mac 固定下载包已生成：', output)
