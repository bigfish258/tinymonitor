# tinymonitor

在自己的 VPS 上运行 Hub，用网页查看各节点的延迟、ICMP 未响应比例、逐跳线路、资源占用和每日流量。每台被观测的 VPS 运行一个 Agent，向你的 Hub 上报。只有一台 VPS 时，可以让它同时承担两种角色。

`v0.1.0` 的发行包、程序、服务、系统账户和配置路径沿用 `tinyprobe` 标识，操作时请按文中的名称执行。

## 安装 Hub

准备一台空白 Linux VPS，使用 root 交互终端。支持使用 systemd 的 Debian 12、Debian 13 和 Ubuntu 24.04，提供 amd64、arm64 二进制。执行前需要 `curl` 和系统信任的 HTTPS 根证书。`/opt` 与 `/var/lib` 各自所在分区至少留 512 MiB 可用空间。

准备好公网 IPv4 或域名，在云防火墙和系统防火墙允许以下 TCP 入站。

| 端口 | 谁需要连接 | 用途 |
| --- | --- | --- |
| 80 | 公网证书颁发机构 | HTTP-01 首次签发与后续续期 |
| 8443（默认） | 你的浏览器和 Agent | 面板登录、下载 Agent 和注册，可用 `--web-port` 修改 |
| 9443（默认） | Agent | 向 Hub 上报，可用 `--ingest-port` 修改 |

在 Hub VPS 上执行以下 `v0.1.0` 安装命令。

```bash
bash -o pipefail -c 'curl --proto "=https" --proto-redir "=https" --tlsv1.2 -fsSL https://github.com/bigfish258/tinymonitor/releases/download/v0.1.0/install.sh | bash -s -- --address auto --accept-acme-terms'
```

`--address auto` 自动识别公网 IPv4，也支持 Compute Engine 的外部 IPv4。需要手动指定时，给 `--address` 传入公网 IPv4 或域名，端口用 `--web-port` 和 `--ingest-port` 单独指定。`--accept-acme-terms` 表示同意 Let’s Encrypt 的签发和续期条款。证书签发后，地址会出现在公开证书记录中。受限端口、域名和 `--dry-run` 的配置见[安装选项](deploy/hub/README.md#安装前)。

1. 核对安装器显示的地址和端口，输入 `yes`，再输入两次独立的面板密码，至少 16 个字符。
2. 打开安装完成时显示的 HTTPS 地址，以 `dashboard` 和刚设置的密码登录。初始面板有 0 个节点。
3. 在「节点接入」填写名称，复制页面生成的命令，在要观测的 VPS 上执行，并按终端提示输入一次性接入码。同机安装时另开一个终端即可。回到「节点总览」看到该节点在线且最后上报时间更新，就能开始看数据。

如果首次申请证书失败，终端会给出日志位置。若日志显示 HTTP-01 连不上，请放行公网 TCP 80，确认后重跑原安装命令，再输入面板密码。[首装失败后重试](deploy/hub/README.md#retry-first-certificate)

`v0.1.0` 的公开附件已通过匿名下载与 SHA256 校验。在空白 Debian 13 amd64 VPS 上，已按本页命令验证公网 IPv4 安装、HTTPS 登录和同机 Agent 首报。此前的实机验收也验证了手动触发证书续期及换证后继续上报。跨 VPS 上报和定时器自动触发续期仍待验证。Agent 遇到上报地址重定向会停止本次上报，本地已验证正常入库及 307、308 两种跳转。构建附件、域名要求和服务检查见 [Hub 安装说明](deploy/hub/README.md)。

## 默认会发出哪些请求

- 新注册的 Agent 默认对三个重庆联通公共参考地址和一个公共 DNS 地址做 ICMP 探测，采样间隔为 5 秒，启动后采集一次逐跳快照。这些观测反映 VPS 到公共目标的质量。部署前确认目标适合你测量，并检查服务商的探测使用约定。
- **Hub 的 IP 归属查询**在新安装时默认开启。登录后即使只打开首页「节点总览」，页面在后台预加载节点详情时也可能触发查询。Hub 会按需将该节点的公网出口 IP、所选线路上的公网跳点 IP 逐个发给 `ipwho.is`，查询 ASN 和地区。
- **Linux Agent 的公网出口查询**独立运行。Agent 每次启动（包括服务重启）都会尝试访问一次 `api.ipify.org`，获取该服务看到的出口 IPv4。将 Hub 的 `ip_lookup_enabled` 设为 `false` 只会关闭 Hub 对 `ipwho.is` 的查询，Agent 仍会在启动时查询自己的出口。
- 监控数据保存在你自己的 Hub。Telegram 推送和 VPS 到 Mac 的按需测速均须另外配置。

已有 Agent 更换 Hub 见[重新接入说明](deploy/enroll/README.md)。保留身份和探测目标、只更新 Agent 程序见[通用升级说明](deploy/upgrade/README.md)。按需测速的独立组件见[测速说明](deploy/speedtest/README.md)。

## 许可证

tinymonitor 采用 [MIT](LICENSE)。随包程序使用的第三方组件、版权署名和许可原文见 [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES)。只安装或升级 Agent 的节点可在 `/usr/local/share/doc/tinyprobe-agent/THIRD_PARTY_NOTICES` 查看第三方声明和附录中的项目许可证。

## 卸载一台 VPS 的 Agent

在要退役的 VPS 上运行 `sudo /usr/local/bin/tinyprobe-agent uninstall --apply`，即可停止上报，清除本机的 Agent 程序、服务、配置、密钥和安装记录。想先看清单，可省略 `--apply`。Hub 上的历史仍可查看。以后重新接入这台 VPS 时，从「节点接入」生成新的接入码。[完整清理范围](deploy/enroll/README.md#uninstall-agent)

## 完全卸载 Hub

在 Hub 主机运行 `sudo /usr/local/bin/tinyprobe-hub uninstall` 预览。确认可以清空本机历史、节点接入记录和证书私钥后，使用 `sudo /usr/local/bin/tinyprobe-hub uninstall --apply`。同机 Agent 仍按原配置运行，重装的 Hub 从空数据库开始。[卸载范围和中断恢复](deploy/hub/README.md#完全卸载-hub)
