# tinymonitor Agent 升级

已经接入的 VPS，可用自己的 Hub 提供的命令更新 Agent，并保留节点身份、探测目标和配置。Hub 首装会准备节点首装与重接入的下载文件。通用升级包由管理员另行构建、启用。

## 管理员准备升级包

在有源码和 Go 构建环境的机器上选择一个尚不存在的输出目录，运行构建器。默认使用 `/etc/tinyprobe-hub/hub.json` 中的 `enrollment.public_url`。配置在别处时可传入 `--hub-config`，也可以用 `--public-url` 指定目标 Hub 的 HTTPS 入口。

```bash
python3 deploy/upgrade/build-release.py --output dist/agent-upgrade
```

把输出目录和发布器源码放到对应 Hub。确认 `tinyprobe-web` 和 `tinyprobe-hub` 正在运行后，在该机上启用下载入口。发布器会核对包来源、摘要和 Web 配置，重载 Web，然后验证入口可用。

```bash
sudo python3 deploy/upgrade/publish.py --bundle-dir dist/agent-upgrade
```

## 在节点执行

1. 使用管理员在自己的 Hub 上启用升级包后打印的命令。执行前核对命令中的主机和端口。
2. 在标准 Debian 或 Ubuntu systemd 节点上，以 root 权限执行。若程序有更新，脚本会重启 Agent，在 75 秒内核对新进程的上报回执。
3. 回到面板，确认原节点的最后上报时间更新。若验收失败，升级器会尝试恢复旧程序。遇到中断时，重跑同一条固定版本命令即可使用已保存的恢复记录。

从 `v0.1.1` 源码构建的通用升级包使用 `/agent-upgrade/20261201-v0-1-1/upgrade.sh`。管理员需在自己的 Hub 构建并启用入口，让运行中的 `v0.1.0` Agent 保留身份和配置直接升级。已有固定版本入口会继续提供原包。

运行 `v0.1.0` 的 Hub 也可以提供这条 Agent 升级入口。面板与 Telegram 文字由 Hub 程序提供。Agent 升级沿用已有 systemd 单元，所以旧节点的 `systemctl status` 可能仍显示原描述。

升级会下载并校验随包 [第三方声明](../../THIRD_PARTY_NOTICES)，其中附有项目 [MIT 许可证](../../LICENSE)。若当前程序已与包内程序一致，升级器会在核对上报后补齐声明。可用 `cat /usr/local/share/doc/tinyprobe-agent/THIRD_PARTY_NOTICES` 查看。

要退役节点时，按 [Agent 卸载指南](../enroll/README.md#uninstall-agent) 先预览，再执行卸载。
