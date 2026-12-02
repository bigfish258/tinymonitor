# tinymonitor

tinymonitor 是一套自托管的 VPS 监控工具。在每台要监控的 VPS 上运行一个 Agent，由它向 Hub 上报。打开 Hub 面板，可以看节点在线状态、延迟、ICMP 未响应比例、逐跳线路、资源占用和每日流量。手头只有一台 VPS 时，Hub 和 Agent 可以装在同一台上。

**[在线体验](https://bigfish258.github.io/tinymonitor/)** · 使用模拟数据，无需安装或登录。

在「节点总览」可切换自动、标准和紧凑布局。自动模式在 900px 及以下使用紧凑布局，更宽的窗口显示标准卡片。点 `nosla-lax` 的今天流量，可查看模拟的今昨用量。地区线路页可对照重庆联通的三个参考点，告警页可切换 24 小时、7 天和 30 天。

在首页「同目标 · 同指标比较」选 24 小时，只选 `datawave-sg` 和 `nosla-lax`，用「测试点」切换重庆联通原参考点和 V5。可以查看同一分钟的延迟或丢包。选 V5 后，把图下方的对照滑块移到最右，再点一次「前一分钟」，即可看到「缺采样」和「无回包」。

发行包、程序、服务、系统账户和配置路径使用 `tinyprobe` 标识。复制命令时请保留这些名称。

## 安装 Hub

准备一台空白 VPS，系统为使用 systemd 的 Debian 12、Debian 13 或 Ubuntu 24.04，架构为 amd64 或 arm64。安装要用 root 交互终端、`curl` 和系统信任的 HTTPS 根证书。`/opt` 与 `/var/lib` 所在分区各需至少 512 MiB 可用空间。

### 开放入站端口

准备一个公网 IPv4 或域名，在云防火墙和系统防火墙允许以下 TCP 入站。

| 端口 | 谁需要连接 | 用途 |
| --- | --- | --- |
| 80 | Let’s Encrypt | HTTP-01 验证，用于首次签发和续期 |
| 8443（默认） | 浏览器和 Agent | 登录面板、下载和注册 Agent，可用 `--web-port` 修改 |
| 9443（默认） | Agent | 上报监控数据，可用 `--ingest-port` 修改 |

### 运行一键安装

在空白 VPS 的 root 终端执行 `v0.1.7` 首装命令。

```bash
bash -o pipefail -c 'curl -q --proto "=https" --proto-redir "=https" --tlsv1.2 -fsSL https://github.com/bigfish258/tinymonitor/releases/download/v0.1.7/install.sh | bash -s -- --address auto --accept-acme-terms'
```

`--address auto` 自动识别公网 IPv4，也支持 Compute Engine 的外部 IPv4。用域名或手动指定 IPv4 时，把 `auto` 换成对应地址。`--accept-acme-terms` 表示同意 Let’s Encrypt 的签发和续期条款。证书签发后，地址会出现在公开证书记录中。自选端口、域名和预检的用法见 [Hub 安装选项](deploy/hub/README.md#安装前)。

1. 核对安装器显示的地址和端口，输入 `yes`。再输入两次独立的面板密码，至少 16 个字符。
2. 打开安装器打印的 HTTPS 地址，用 `dashboard` 和刚设置的密码登录。新 Hub 初始有 0 个节点。
3. 在「节点接入」填写节点名称。将生成的命令复制到要监控的 VPS，在终端按提示输入一次性接入码。同机安装时，另开一个终端即可。
4. 回到「节点总览」。节点显示在线，且最后上报时间更新，就可以开始看数据。

首次签发失败时，先查看安装器给出的日志。若 HTTP-01 连不上，放行公网 TCP 80，再在同一台 VPS 上重跑原命令。[首装失败后重试](deploy/hub/README.md#retry-first-certificate)

首装器会保护已有安装。已有 Hub 请使用下方更新命令。

## 更新已有 Hub

在**运行 Hub 的 VPS** 上执行 `v0.1.7` 更新命令。适用于按本项目标准路径安装并已启用网页登录的 amd64 或 arm64 Hub。使用 root 或有 sudo 权限的账号。

```bash
bash -o pipefail -c 'curl -q --proto "=https" --proto-redir "=https" --tlsv1.2 -fsSL https://github.com/bigfish258/tinymonitor/releases/download/v0.1.7/update-hub.sh | bash'
```

脚本下载并校验更新包，备份现有 SQLite 和旧程序，只短暂重启 Hub。若新版登录入口健康检查失败，脚本会尝试回退旧程序。成功后用原账号重新登录。已有节点和历史保留，Agent 继续上报。[更新与回退说明](deploy/hub/README.md#原地更新-hub)

## 设置网页外观

点页头右侧的月亮开启深海夜色，点太阳回到上次使用的浅色。当前浏览器会记住这项选择，切页、刷新和重新登录后仍可用。

登录后点顶部「外观」，可以改站名和站点默认配色。点「保存」后，新站名会更新到登录页、导航和浏览器标签，使用站点配色的设备刷新后可看到新主题。站名留空时显示 `tinymonitor`，站点默认配色为暖白。[外观说明](deploy/hub/README.md#网页外观)

`v0.1.3` 在本地 Debian 13 arm64 用测试证书验证过首装、Agent 接入及 15 个目标的上报。`v0.1.2` 在 Debian 13 amd64 VPS 验过公网 IPv4 首装与同机首报，Hub 原地更新流程在 Debian 13 amd64 和 arm64 环境验过。[Hub 安装与服务检查](deploy/hub/README.md)

## 默认观测范围

从 `v0.1.3` 起，Hub 为新接入的 Agent 提供 15 个默认探测目标。「地区线路参考」中的重庆、北京、上海、广州各有电信、联通、移动三个目标。重庆联通格使用 V5 参考点，另外两个重庆联通地址用于对照，公共 DNS 可在首页选择。[完整目标表](deploy/enroll/README.md#默认探测目标)

## 默认会发出哪些请求

- **Agent 探测。** 每 5 秒对配置中的各目标做 ICMP 探测，启动后采集一轮逐跳快照。这些数据描述 VPS 到公共目标的线路。部署前请核对目标用途和服务商的探测约定。
- **Hub 查询 ASN 和地区。** 新装默认开启。打开「节点总览」时，后台预加载节点详情也可能触发查询。Hub 会按需将节点的公网出口 IP 和选中线路的公网跳点 IP 逐个发给 `ipwho.is`。把 Hub 的 `ip_lookup_enabled` 设为 `false` 可关闭这项查询。
- **Linux Agent 查询公网出口。** Agent 每次启动或重启时，都会单独尝试访问一次 `api.ipify.org`，读取该服务看到的出口 IPv4。Hub 的 `ip_lookup_enabled` 只管上一项。
- **Agent 上报。** 监控数据写入自己的 Hub。遇到上报地址重定向时，Agent 会终止本次请求。本地已核对正常上报入库，以及收到 307 和 308 后不向重定向地址发送监控数据。

Telegram 推送和 VPS 到 Mac 的按需测速均需另行配置。

## 日常维护

| 任务 | 操作指南 |
| --- | --- |
| 接入一台 VPS，或把已有 Agent 接到新 Hub | [节点接入](deploy/enroll/README.md) |
| 给一台已接入的 VPS 添加探测地址 | [自定义探测目标](deploy/enroll/README.md#custom-target) |
| 保留节点身份和配置，只更新 Agent 程序 | [Agent 通用升级](deploy/upgrade/README.md) |
| 测 VPS 到当前 Mac 的接收吞吐 | [本机实测](deploy/speedtest/README.md) |

## 许可证

tinymonitor 采用 [MIT](LICENSE)。随包程序使用的第三方组件、版权署名和许可原文见 [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES)。只安装或升级 Agent 的节点可在 `/usr/local/share/doc/tinyprobe-agent/THIRD_PARTY_NOTICES` 查看第三方声明和附录中的项目许可证。

## 卸载一台 VPS 的 Agent

在要退役的 VPS 上运行 `sudo /usr/local/bin/tinyprobe-agent uninstall` 查看清理范围。确认后加上 `--apply`，停止上报并移除本机的 Agent。历史保存在 Hub 上。下次接入这台 VPS 时，从「节点接入」生成新的接入码。[完整清理范围](deploy/enroll/README.md#uninstall-agent)

## 完全卸载 Hub

在 Hub 主机运行 `sudo /usr/local/bin/tinyprobe-hub uninstall` 预览。确认可清空监控历史、节点接入记录和证书私钥后，运行 `sudo /usr/local/bin/tinyprobe-hub uninstall --apply`。重装的 Hub 从空数据库开始。[卸载范围和中断恢复](deploy/hub/README.md#完全卸载-hub)
