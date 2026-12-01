# 新建 tinymonitor Hub

Hub 由一台 VPS 负责，节点从你自己的 Hub 下载 Agent 并注册。首装命令固定使用一个 GitHub Release，校验压缩包的 SHA256 后进入交互安装。先从项目首页复制已发布版本的命令。[首次安装步骤](../../README.md#安装-hub)

## 安装前

- 在 Debian 12、Debian 13 或 Ubuntu 24.04 上使用 root 交互终端。系统需运行 systemd，架构为 amd64 或 arm64。`/opt` 与 `/var/lib` 所在分区各需至少 512 MiB 可用空间。
- 先备好 `curl` 和系统信任的 HTTPS 根证书。正式安装可以通过 APT 补齐 `python3` 及其他依赖。
- 纯 IPv4 模式使用本机网卡的公网地址。在 Compute Engine 上，也可使用主网卡的外部 IPv4，安装器会与该实例的元数据核对。域名模式要求 A 记录只指向本机网卡的公网 IPv4，关闭代理并移除 AAAA。
- 让公网 TCP 80 能入站，供 Let’s Encrypt 签发和续期。面板与 Agent 接入默认使用 TCP 8443，Agent 上报默认使用 TCP 9443。自选端口时，放行 80 及实际使用的两个端口。4312 是本机回环端口。
- 纯 IP 模式使用独立 Python 环境从 PyPI 安装固定版本的 Certbot，以申请短期 IP 证书。安装时由操作者确认签发及续期。若已有同名服务、安装目录或端口被占用，请先查看提示和冲突来源。

### 安装选项

| 选项 | 作用 |
| --- | --- |
| `--address auto` | 自动使用唯一的公网网卡 IPv4，或从 Compute Engine 实例元数据核对其外部 IPv4。这是本机识别。无法唯一确定时，改用 `--address <公网 IPv4 或域名>`。 |
| `--web-port 18443` | 指定面板、下载和注册端口，默认 8443。 |
| `--ingest-port 19443` | 指定 Agent 上报端口，默认 9443。 |
| `--accept-acme-terms` | 同意 Let’s Encrypt 的签发和自动续期条款。系统、地址及端口仍需通过预检。 |
| `--dry-run` | 只读检查系统、地址、端口和依赖。若缺少 `python3`，会在下载前提示。正式安装还须输入密码，并通过参数或终端确认条款。 |

面板和上报各用一个空闲端口，避开 80 和 4312。安装器会检查服务能否绑定所选端口。生成的 Agent 命令和换证检查也使用这些端口。

可用以下 `v0.1.6` 命令预检自选端口。

```bash
bash -o pipefail -c 'curl -q --proto "=https" --proto-redir "=https" --tlsv1.2 -fsSL https://github.com/bigfish258/tinymonitor/releases/download/v0.1.6/install.sh | bash -s -- --address auto --web-port 18443 --ingest-port 19443 --dry-run'
```

<a id="retry-first-certificate"></a>

## 首装失败后重试

若终端提示「证书准备未完成，已清理本次准备目录」，先查看它给出的 `letsencrypt.log`。HTTP-01 连不上时，在云防火墙和本机防火墙放行公网 TCP 80。用域名时，也要确认 A 记录指向本机公网 IPv4。

修正后，在原机重跑同一条首装命令，使用原地址和端口。按提示确认，再输入两次面板密码。同机 Agent 使用原来的安装和身份。

若报错提示已有安装现场、文件或归属变化，先核对提示里的路径和日志。证书签发后的其他错误按对应阶段的终端提示处理。

## 安装后如何核对

打开安装器打印的 HTTPS 地址，以 `dashboard` 和安装时设置的密码登录。通过「节点接入」安装首个 Agent，然后到「节点总览」确认最后上报时间持续更新。[接入步骤](../enroll/README.md)

纯 IP 证书更换时，Hub 会重启以载入新证书。如果网页提示登录已失效，重新登录即可。已接入的 Agent 会用原身份和原上报端口继续上报。

在 Hub 上查看 Hub、Web 和续期定时器的状态，以及下一次计划续期时间。

```bash
systemctl is-active tinyprobe-hub tinyprobe-web tinyprobe-web-renew.timer
systemctl list-timers tinyprobe-web-renew.timer --all
```

Hub 配置位于 `/etc/tinyprobe-hub/hub.json`，SQLite 数据库位于 `/var/lib/tinyprobe/tinyprobe.db`。

## 原地更新 Hub

运行标准安装 Hub 的 VPS 可直接使用项目首页的更新命令。确认已启用网页登录，原服务正在运行，备份所在分区有足够可用空间。[一键更新命令](../../README.md#更新已有-hub)

脚本校验发行归档和当前架构的 Hub 程序，用现有服务账号验证配置，把原程序与 SQLite 备份写到终端显示的私有目录，然后短暂重启 Hub。若新版登录入口健康检查失败，脚本会尝试恢复旧程序并重启。成功后打开原地址重新登录。Agent 沿用现有配置和身份。

主机意外断电后，若 Hub 无法启动，先确认当前更新进程已退出。根据终端记录定位备份目录，用其中的 `hub.old` 恢复 Hub。将命令最后的参数换成实际备份目录。

```bash
sudo bash -e -c '
  test -s "$1/hub.old"
  exec 9</var/lib
  flock -n 9
  systemctl stop tinyprobe-hub
  cat -- "$1/hub.old" > /usr/local/bin/tinyprobe-hub
  sync -f /usr/local/bin/tinyprobe-hub
  systemctl reset-failed tinyprobe-hub
  systemctl start tinyprobe-hub
' _ /var/backups/ACTUAL_BACKUP_DIR
```

## 网页外观

装有外观功能的 Hub 可以在顶部「外观」中更改站名，或选择暖白、海盐青、莓果紫和深海夜色。修改时会在当前页面预览，点「保存」才会写入 Hub。其他设备刷新后会看到新站名，使用站点配色的浏览器也会看到新主题。

页头右侧的月亮和太阳按钮用于当前浏览器。点月亮进入深海夜色，点太阳回到先前的浅色。没有浅色记录时优先使用站点的浅色配色，深色站点则回到暖白。切页、刷新和重新登录会沿用这个选择。「外观」里未保存的改动离开页面即撤销，点击页头开关可暂停配色预览，表单内容仍可保存。

站名最多 40 个字符，留空时显示 `tinymonitor`。站名也显示在登录前的页面。点击「恢复默认」再保存，会恢复原站名和暖白主题。

设置写在数据库旁的 `appearance.json`。标准安装里是 `/var/lib/tinyprobe/appearance.json`。需要在另一台机器保留外观时，可与 Hub 数据一起备份此文件。SQLite 的 `tinyprobe-hub backup` 命令保存的是数据库。

## 完全卸载 Hub

先预览本机的清理路径。预览和执行使用同一套归属检查。安装目录里有共享证书、挂载目录或自定义服务时，命令会指出冲突。

```bash
sudo /usr/local/bin/tinyprobe-hub uninstall
# 也可以显式使用 --dry-run
```

确认无需保留本机监控历史、节点接入记录、外观和认证数据后，执行以下命令。这会永久删除 Hub 数据库、外观设置、管理凭据和本机证书私钥。

```bash
sudo /usr/local/bin/tinyprobe-hub uninstall --apply
```

该命令适用于此安装器生成过归属记录的 Hub。清理范围包括 Hub 和 Web 服务、专用证书续期服务和定时器、配置、程序、下载站、专用账户和安装状态。系统共享软件包、系统日志及其他证书由各自的工具管理。同机 Agent 继续使用原配置，备份到其他位置的文件仍可使用。

重装后，面板从空数据库开始。要让原 VPS 加入新 Hub，请从新面板走[重新接入流程](../enroll/README.md#已有-agent-换到另一台-hub)。

如果卸载中断，优先重试同一命令。若程序已经移除，从同一份已校验的发行压缩包提取对应架构的 `hub-linux-amd64` 或 `hub-linux-arm64`，给它执行权限，再用这个文件执行 `uninstall --apply` 完成清理。

## 维护者构建 Release 附件

在源码根目录准备 Go 1.26 和 Python 3.11 或更新版本，选一个尚不存在的输出目录。以下以 `v0.1.6` 为例，构建指定标签的首装和更新附件。

```bash
python3 deploy/hub/build-release.py --github-repo bigfish258/tinymonitor --tag v0.1.6 --output dist/hub-v0.1.6
```

| 附件 | 内容 |
| --- | --- |
| `install.sh` | 指定仓库、标签和压缩包下载地址，并内置压缩包的 SHA256。 |
| `tinyprobe-hub.tar.gz` | 安装器、Agent 首装与重接入模板、systemd 单元、证书和 Web 工具、两种架构的程序，以及包内文件清单。 |
| `update-hub.sh` | 下载并校验对应版本的 Hub 更新包，再执行包内的维护脚本。 |
| `tinymonitor-hub-update.tar.gz` | 两种架构的 Hub 程序、原地更新脚本、包内 SHA256 清单和许可文件。 |
| `SHA256SUMS` | 记录以上四件附件的 SHA256。下载到同一目录后运行 `sha256sum -c SHA256SUMS`。 |

首装包和 Hub 更新包的根目录都包含 [LICENSE](../../LICENSE) 和 [THIRD_PARTY_NOTICES](../../THIRD_PARTY_NOTICES)。用 `tar -xOzf tinymonitor-hub-update.tar.gz LICENSE` 可直接查看更新包的项目许可。打包器把项目 MIT 全文附在随包声明末尾，Agent 单独安装和升级也能收到。更新 Go 或依赖版本时，按新二进制重新核对第三方声明。
