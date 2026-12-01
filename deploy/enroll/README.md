# tinymonitor 节点接入

每台要监控的 VPS 运行一个 Agent，由它向你的 Hub 上报。也可以在 Hub 所在的 VPS 上接入一个 Agent。

## 首次接入

1. 登录自己的 Hub，打开「节点接入」。填一个好认的节点名称，点击「生成安装命令与接入码」。
2. 在要监控的 Debian 或 Ubuntu VPS 上打开交互终端，以 root 或 sudo 权限执行页面生成的命令。安装器会从当前 Hub 下载首装包并校验摘要。
3. 按提示输入一次性接入码。Agent 会以专用系统用户运行。ICMP 权限不足时，按安装器的提示处理。
4. 回到「节点总览」，确认节点显示在线，最后上报时间持续更新。

首装脚本使用 Hub 的 `enrollment.public_url` 下载和注册。注册后，Agent 使用 Hub 返回的上报地址。下载、注册和上报所用的端口都已包含在这些地址里。

安装器最多等待 45 秒确认首报。超过这段时间还未收到时，先在 VPS 上查看 `systemctl status tinyprobe-agent` 和 `journalctl -u tinyprobe-agent -n 30`。首装中断后，在同一台 VPS 重跑原命令，即可沿用本机保存的安装进度。

首装包附带 [第三方声明](../../THIRD_PARTY_NOTICES) 和项目 [MIT 许可证](../../LICENSE)。安装器会下载并校验这份声明。安装后在 VPS 上运行 `cat /usr/local/share/doc/tinyprobe-agent/THIRD_PARTY_NOTICES` 即可查看。

## 默认探测目标

`v0.1.3` Hub 在 Agent 首次接入时提供这 12 个地区参考目标。地区页收到采样后会分别展示各格的数据。

| 城市 | 电信 | 联通 | 移动 |
| --- | --- | --- | --- |
| 重庆 | `chongqing-telecom` · `119.84.169.10` | `chongqing-unicom-v5` · `113.207.71.132` | `chongqing-mobile` · `218.201.4.3` |
| 北京 | `beijing-telecom` · `106.37.71.253` | `beijing-unicom` · `123.124.147.249` | `beijing-mobile` · `221.179.155.161` |
| 上海 | `shanghai-telecom` · `202.96.209.133` | `shanghai-unicom` · `220.196.190.1` | `shanghai-mobile` · `211.136.112.200` |
| 广州 | `guangzhou-telecom` · `202.96.128.86` | `guangzhou-unicom` · `58.254.137.226` | `guangzhou-mobile` · `120.196.165.24` |

另外保留两个重庆联通对照点 `chongqing-unicom`（`221.5.203.98`）、`chongqing-unicom-alt`（`221.7.92.98`）和公共 DNS `public-dns`（`1.1.1.1`），共 15 个目标。从 `v0.1.0` 到已发布的 `v0.1.2`，默认清单为重庆联通 V5 加上这三个地址。

「未接入」表示当前 VPS 还没有该格对应的目标。「暂无数据」表示目标已有配置，当前指标还没有数值。窗口内已有采样但每次都没有收到回包时，热力图显示 100% 未响应。

<a id="custom-target"></a>

## 调整单台 VPS 的探测目标

每台已接入的 VPS 都可以用自己的目标列表。配置保存在本机的 `/etc/tinyprobe/agent.json`。

### 从面板生成命令

1. 在「节点总览」打开对应 VPS 的「节点详情」，展开「添加探测目标」。
2. 输入目标 ID 和你有权探测的 IP 或域名，点击「生成命令」，再复制到这台 VPS 的 Termius 或其他 root 终端执行。
3. 等待新采样上报，在「节点总览」的「统一观测目标」选中该 ID，从对应节点打开详情查看趋势。

表单从 `v0.1.1` Hub 起提供，命令需要支持 `targets add` 的 Agent。使用 `v0.1.0` Agent 时，可按下方步骤手动添加，也可以先从自己的 Hub [升级 Agent](../upgrade/README.md)。

命令绑定面板所选的节点 ID。重复添加相同的 ID 和地址会直接结束，原配置和服务保持不变。已有 ID 对应其他地址时，请换用新 ID。操作中断时，重跑刚才复制的同一条命令。

### 手动编辑配置

在该 VPS 的 root 终端先备份并打开配置。

```bash
backup=$(mktemp /root/tinyprobe-agent-config.XXXXXXXX) &&
  cp -a -- /etc/tinyprobe/agent.json "$backup" &&
  editor /etc/tinyprobe/agent.json
```

在现有的 `targets` 数组末尾加一个对象，用逗号与上一项分隔。下面的地址只供示例，使用时换成你有权探测的 IP 或域名。

```json
{
  "id": "my-icmp-target",
  "address": "198.51.100.28"
}
```

目标 ID 由 1–64 个字母、数字、下划线或连字符组成，第一个字符须是字母或数字，同一配置中须唯一。保留原有的 `agent_id`、`hub` 和旧目标。更换地址时使用新 ID，可以让两段历史各自保留。多台 VPS 要在首页比较同一个目标时，应统一目标 ID 和地址。

保存后以 Agent 的服务账号校验，校验通过才重启。

```bash
runuser -u tinyprobe -- /usr/local/bin/tinyprobe-agent validate --config /etc/tinyprobe/agent.json &&
  systemctl restart tinyprobe-agent &&
  systemctl is-active tinyprobe-agent
```

等下一批数据到 Hub，在「节点总览」的「统一观测目标」选择该 ID，再点这台 VPS 的「节点详情」看趋势。也可以从「地区线路参考」的目标选择器看摘要。矩阵的 12 个格子使用固定的城市和运营商 ID。

需要还原时，在刚才的 root 终端用 `cp -a -- "$backup" /etc/tinyprobe/agent.json` 恢复备份，再重启本机 Agent。

## 已有 Agent 换到另一台 Hub

在新 Hub 的「节点接入」生成接入码，复制「已有 Agent 换到本 Hub」的命令。生成的命令已包含当前 Hub 的 HTTPS 地址和 `--new`。

```bash
(set -o pipefail; curl --proto '=https' --tlsv1.2 -fsS 'https://your-hub.example:8443/agent-rejoin/v1/rejoin.sh' | bash -s -- --new)
```

上面是命令示例。实际操作以自己面板生成的命令为准，然后输入同一页面上的一次性接入码。

工具会检查本机已有的 Agent 安装。核对它显示的新 Hub 地址并确认后，脚本会保留探测目标，为本机换用新 Hub 分配的身份，并等待首报。原历史留在旧 Hub。中断后可以重试同一条命令。要保留现有节点身份并更新程序，请看 [Agent 通用升级](../upgrade/README.md)。

<a id="uninstall-agent"></a>

## 卸载本机 Agent

在要退役的 VPS 上，先预览将清理的文件和服务。预览期间 Agent 正常运行。省略 `--dry-run` 时也是预览。

```bash
sudo /usr/local/bin/tinyprobe-agent uninstall --dry-run
```

确认退役后，在同一台 VPS 上执行卸载。

```bash
sudo /usr/local/bin/tinyprobe-agent uninstall --apply
```

卸载会停止采样和上报，并清理以下项目。

- 开机启动项、systemd 服务和 Agent 程序。
- 节点配置、身份密钥、Hub CA 副本、重新接入记录与旧密钥。
- 地区补点工具生成的配置备份、安装记录、升级回退副本和 Agent 的第三方声明。
- 安装器创建的 `tinyprobe` 用户和组，以及有记录的专用 ICMP 权限。

同机 Hub、Web、测速服务继续运行，监控历史保存在 Hub。系统日志、软件包和管理员自建文件由各自的工具管理。遇到自定义服务或归属不明的文件时，卸载器会列出需要核对的项目。

可在「节点接入」撤销原节点。以后要重新监控这台 VPS，使用新生成的命令和接入码注册。旧版 Agent 若没有卸载命令，请先在服务运行时按 [通用升级](../upgrade/README.md) 更新。
