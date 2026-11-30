#!/usr/bin/env bash
# 独立安装已验证版本，不注册服务或启动监听。
set -euo pipefail
export PATH=/usr/sbin:/usr/bin:/sbin:/bin
[[ $(id -u) == 0 && $(uname -s) == Linux ]] || { echo '请在 VPS 的 root 终端执行。' >&2; exit 1; }
prefix=/opt/tinyprobe-iperf3/3.21
[[ ! -e "$prefix" && ! -L "$prefix" ]] || { echo "已有目录，先检查，不覆盖：$prefix" >&2; exit 1; }
command -v curl >/dev/null || { echo '缺少 curl，请先安装。' >&2; exit 1; }
task_dir=$(mktemp -d /tmp/tinyprobe-iperf-build.XXXXXXXX)
echo "构建文件保留在：$task_dir"
cd "$task_dir"
curl --proto '=https' --tlsv1.2 -fsS --connect-timeout 10 --max-time 120 \
  https://downloads.es.net/pub/iperf/iperf-3.21.tar.gz -o iperf-3.21.tar.gz
echo '656e4405ebd620121de7ceca3eaf43a88f79ea1b857d041a6a0b1314801acdd8  iperf-3.21.tar.gz' | sha256sum -c -
apt-get update
DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends build-essential pkg-config libssl-dev ca-certificates
tar --no-same-owner -xzf iperf-3.21.tar.gz
cd iperf-3.21
./configure --prefix="$prefix" --with-openssl=/usr --disable-shared
nice -n 10 make -j1
version=$(./src/iperf3 --version 2>&1)
case "$version" in 'iperf 3.21'*) ;; *) echo '版本核对失败，未安装。' >&2; exit 1;; esac
case "$version" in *authentication*) ;; *) echo '缺少认证支持，未安装。' >&2; exit 1;; esac
help=$(./src/iperf3 --help 2>&1)
for flag in --server-max-duration --server-bitrate-limit --rsa-private-key-path --rsa-public-key-path --authorized-users-path --idle-timeout; do
  case "$help" in *"$flag"*) ;; *) echo "缺少必要能力：$flag；未安装。" >&2; exit 1;; esac
done
make install
"$prefix/bin/iperf3" --version
echo "工具已安装：$prefix/bin/iperf3；未启动监听、未注册服务。"
