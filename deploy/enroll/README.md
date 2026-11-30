# tinymonitor 节点接入

## 首次接入

1. 登录自己的 Hub，在「节点接入」填一个便于识别的名称，点「生成安装命令与接入码」。
2. 在要观测的 Debian 或 Ubuntu VPS 上打开交互终端，执行页面显示的命令。需有 root 或 sudo 权限。命令会从当前 Hub 下载首装包并核对摘要。
3. 按提示输入一次性接入码。Agent 使用独立系统用户运行。若系统的 ICMP 权限不足，安装器会提示管理员处理。
4. 在「节点总览」核对名称、在线状态和最后上报时间。安装器在 45 秒内未看到首报时，可先看 `systemctl status tinyprobe-agent` 和 `journalctl -u tinyprobe-agent -n 30`。首装中断后，在同一 VPS 重试同一条命令，复用已保存的安装进度。

首装脚本使用 Hub 配置的 `enrollment.public_url` 下载和注册。注册成功后，Agent 自动使用 Hub 返回的上报地址。两个端口由 Hub 安装时的配置决定，新增节点时无需填写。

只安装 Agent 也会下载并校验随包[第三方声明](../../THIRD_PARTY_NOTICES)，其中附有项目的 [MIT 许可证](../../LICENSE)。安装后可在节点运行 `cat /usr/local/share/doc/tinyprobe-agent/THIRD_PARTY_NOTICES` 查看。

## 已有 Agent 换到另一台 Hub

在新 Hub 的「节点接入」生成接入码后，选择“已有 Agent 换到本 Hub”命令。面板会固定当前 Hub 的 HTTPS 地址并带上 `--new`，不再要求在 VPS 上输入 Hub IP、域名或端口。

```bash
(set -o pipefail; curl --proto '=https' --tlsv1.2 -fsS 'https://your-hub.example:8443/agent-rejoin/v1/rejoin.sh' | bash -s -- --new)
```

实际使用时请直接复制面板生成的命令，不要手动替换地址。命令执行后，在终端输入同一页面显示的一次性接入码。

工具检查本机标准 Agent 服务及已有安装状态，显示目标 Hub 并要求确认。它保留探测目标，更新本机身份和上报连接，等待新 Hub 收到该节点的上报。新 Hub 会分配新身份，旧历史留在原 Hub。若中断，可重试同一命令。保留节点身份并更新程序另见[通用升级](../upgrade/README.md)。

<a id="uninstall-agent"></a>

## 卸载本机 Agent

在要退役的 VPS 上预览清单，预览期间 Agent 继续运行。省略 `--dry-run` 也会预览。

```bash
sudo /usr/local/bin/tinyprobe-agent uninstall --dry-run
```

确认退役后，在这台 VPS 运行一条命令即可完全卸载 Agent。

```bash
sudo /usr/local/bin/tinyprobe-agent uninstall --apply
```

命令会停止采样和上报，移除开机启动项、systemd 服务和 Agent 程序。清理范围还包括节点配置、身份密钥和 Hub CA 副本、重新接入记录与旧密钥、地区补点脚本生成的配置备份、安装记录、升级回退副本、Agent 的第三方声明及安装器创建的 `tinyprobe` 用户和组。若安装时专门为 Agent 设置了 ICMP 权限，卸载会依据安装记录撤销这项配置。

同机的 Hub、Web、测速服务以及 Hub 里的节点历史继续可用。系统日志、系统软件包和管理员自行放入的文件由各自的管理工具维护。命令发现自定义服务配置或无法确认归属的文件时，会列出需要核对的项目。

原节点的接入资格可在面板撤销。以后要再次监控这台 VPS，在「节点接入」生成新的安装命令和接入码，按首装步骤注册新身份。较早的 Agent 请先在服务运行时使用[通用升级](../upgrade/README.md)，再执行本节命令。
