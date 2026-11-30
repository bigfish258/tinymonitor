# 新建 tinymonitor Hub

首次安装从版本固定的 GitHub Release 下载压缩包，验证 SHA256，随后在交互终端启动安装器。安装后，节点从你自己的 Hub 接入。一键安装命令和首台机器的操作步骤见 [tinymonitor 项目首页](../../README.md)。

## 安装前

- 需要 root、systemd、`curl` 和系统信任的 HTTPS 根证书。安装器可通过系统包管理器补齐依赖。支持 Debian 12/13 或 Ubuntu 24.04、amd64 或 arm64。`/opt` 与 `/var/lib` 所在分区分别至少有 512 MiB 可用空间。
- 纯 IPv4 模式使用本机网卡的公网地址。在 Compute Engine 上，也可使用主网卡的外部 IPv4，安装器会与该实例的元数据核对。域名模式要求 A 记录只指向本机网卡的公网 IPv4，关闭代理并移除 AAAA。
- 公网 TCP 80 用于 Let's Encrypt 的 HTTP-01 校验，续期时也要能入站。面板与 Agent 接入默认使用 TCP 8443，Agent 上报默认使用 TCP 9443。使用自选端口时，在防火墙放行 80 和实际选用的两个端口。4312 仅供本机网页后端使用。
- 纯 IP 模式使用独立 Python 环境从 PyPI 安装固定版本的 Certbot，以申请短期 IP 证书。安装时由操作者确认签发及续期。若已有同名服务、安装目录或端口被占用，请先查看提示和冲突来源。

安装选项如下。

- `--address auto`：优先使用唯一的公网网卡 IPv4；在 Compute Engine 上也会读取并核对实例元数据中的外部 IPv4。没有唯一候选时停止，不会调用第三方公网 IP 查询服务。
- `--web-port 18443` 指定面板、下载和节点注册端口。省略时使用 8443。
- `--ingest-port 19443` 指定 Agent 上报端口。省略时使用 9443。
- `--accept-acme-terms`：明确跳过证书条款的再次询问；它只代表同意 Let’s Encrypt 签发和自动续期，不会跳过系统、地址或端口检查。
- `--dry-run`：只做检查，不安装依赖、不创建用户、不写配置、不申请证书。缺少 `python3` 时，引导脚本会在下载发行包前提示并退出。正式安装仍需提供密码，并在未带 `--accept-acme-terms` 时确认条款。

面板与上报应选两个不同的空闲端口，避开 80 和 4312。安装器会检查系统允许服务绑定的端口范围，面板生成的命令和换证检查都会使用所选端口。

可用以下 `v0.1.0` 命令预检自选端口。

```bash
bash -o pipefail -c 'curl --proto "=https" --proto-redir "=https" --tlsv1.2 -fsSL https://github.com/bigfish258/tinymonitor/releases/download/v0.1.0/install.sh | bash -s -- --address auto --web-port 18443 --ingest-port 19443 --dry-run'
```

<a id="retry-first-certificate"></a>

## 首装失败后重试

若终端提示「证书准备未完成，已清理本次准备目录」，先查看它给出的 `letsencrypt.log`。HTTP-01 连不上时，在云防火墙和这台 VPS 的系统防火墙放行公网 TCP 80。域名模式还需确认 A 记录指向本机公网 IPv4。然后在原机重跑同一条首装命令，沿用原地址和端口，按提示重新确认并输入两次面板密码。同机 Agent 无需重新安装或注册。

如果旧版留下安装记录，或报错显示已有文件、归属变化或安装现场，这条命令会保留现场。请先核对冲突路径和日志。完成签证后其他阶段的失败，按该阶段的终端提示处理。

## 安装后如何核对

打开安装器打印的 HTTPS 地址，用 `dashboard` 和安装时设置的密码登录。通过「节点接入」安装首个 Agent，并在网页上观察最后上报时间是否继续更新。[接入步骤](../enroll/README.md)

纯 IP 证书更换时，Hub 会重启以载入新证书。如果网页提示登录已失效，重新登录即可。已接入的 Agent 会用原身份和原上报端口继续上报。

在 Hub 上运行以下命令可查看服务状态和下一次计划续期时间。

```bash
systemctl is-active tinyprobe-hub tinyprobe-web tinyprobe-web-renew.timer
systemctl list-timers tinyprobe-web-renew.timer --all
```

Hub 配置位于 `/etc/tinyprobe-hub/hub.json`，SQLite 数据库位于 `/var/lib/tinyprobe/tinyprobe.db`。

## 完全卸载 Hub

先预览本机的清理路径。预览和执行使用同一套归属检查。安装目录里有共享证书、挂载目录或自定义服务时，命令会指出冲突。

```bash
sudo /usr/local/bin/tinyprobe-hub uninstall
# 也可以显式使用 --dry-run
```

确认无需保留本机监控历史、节点接入记录和认证数据后，执行以下命令。这会永久删除 Hub 数据库、管理凭据和本机证书私钥。

```bash
sudo /usr/local/bin/tinyprobe-hub uninstall --apply
```

该命令适用于本安装器生成过归属记录的 Hub。它停止并移除 Hub、Web、专用证书续期服务和定时器，清理配置、程序、下载站、专用账户和安装状态。系统共享软件包、系统日志和其他证书由各自的管理工具维护。备份到其他位置的文件仍可使用。同机 Agent 继续按原配置运行。用原首装命令重装后面板为空，旧 Agent 的身份在新 Hub 上需要重新接入。

如果清理中断，可重试同一命令。若已执行到最后阶段且程序已移除，从同一份已校验的发行压缩包提取对应架构的 `hub-linux-amd64` 或 `hub-linux-arm64`，给它执行权限，再用该程序执行 `uninstall --apply` 清理安装记录。

## 维护者构建 Release 附件

在源码根目录使用 Go 1.26 和 Python 3.11 或更新版本。输出目录须是新路径。以下命令在本地构建 `v0.1.0` 的三个 Release 附件。

```bash
python3 deploy/hub/build-release.py --github-repo bigfish258/tinymonitor --tag v0.1.0 --output dist/hub-v0.1.0
```

- `install.sh` 固定指向指定仓库、标签和 `tinyprobe-hub.tar.gz`，并含有压缩包的 SHA256。
- `tinyprobe-hub.tar.gz` 内含安装器、Agent 首装与重新接入模板、systemd 单元、证书和 Web 配置工具、两种架构的 Hub 与 Agent 程序，以及包内文件清单。
- 压缩包根目录同时提供项目 [LICENSE](../../LICENSE) 与 [THIRD_PARTY_NOTICES](../../THIRD_PARTY_NOTICES)。打包器会在随包的声明末尾附上项目 MIT 全文，Agent 单独安装或升级时也能收到。可用 `tar -xOzf tinyprobe-hub.tar.gz LICENSE` 查看项目许可。更新 Go 或依赖版本时请按新二进制重新核对第三方声明。
- `SHA256SUMS` 记录前两个附件的摘要。在输出目录运行 `sha256sum -c SHA256SUMS` 核对，并确认下载地址与项目首页一致。
