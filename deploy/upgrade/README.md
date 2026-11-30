# tinymonitor Agent 升级

已有节点使用自己 Hub 提供的通用升级命令。这个入口需先由管理员为该 Hub 构建并启用；安装新 Hub 时会直接备好首次接入和重新接入的下载文件。

## 管理员准备升级包

在具备 Go 构建环境和源码的机器上运行构建器。默认从 `/etc/tinyprobe-hub/hub.json` 的 `enrollment.public_url` 读取 HTTPS 入口。也可用 `--hub-config` 指向配置文件，或用 `--public-url` 显式给出目标 Hub 的公开入口。构建只输出固定版本的文件，选择一个尚不存在的输出目录。

```bash
python3 deploy/upgrade/build-release.py --output dist/agent-upgrade
```

将这个目录和发布器源码准备在对应 Hub 上。在该 Hub 执行以下命令前，确认 `tinyprobe-web` 和 `tinyprobe-hub` 正在运行。发布器按本机配置核对包来源、摘要和 Web 配置，重载 Web 并验证固定下载入口。

```bash
sudo python3 deploy/upgrade/publish.py --bundle-dir dist/agent-upgrade
```

## 在节点执行

管理员用 `v0.1.0` 的发布器启用 `/agent-upgrade/20261130-r3/upgrade.sh` 后，把发布器打印的命令交给要升级的节点。命令中的主机和端口应属于自己的 Hub。旧节点在服务运行时升级，可继续沿用原身份和配置。升级后如需退役，运行 `sudo /usr/local/bin/tinyprobe-agent uninstall` 可先看完整清单，加 `--apply` 即可卸载并清除本机身份。[节点卸载说明](../enroll/README.md#uninstall-agent)

标准 Debian/Ubuntu systemd Agent 以 root 升级，保留节点身份、探测目标和已有配置。升级时会重启该 Agent，并在 75 秒内检查新进程是否获得 Hub 的上报回执。验收失败会尝试恢复旧程序，中断时保留恢复记录，重试同一固定版本命令。

升级命令会下载并校验随包[第三方声明](../../THIRD_PARTY_NOTICES)，其中附有项目的 [MIT 许可证](../../LICENSE)。若当前运行的 Agent 与包内程序逐字节相同，命令核对上报后直接补齐声明。两种情况下都可用 `cat /usr/local/share/doc/tinyprobe-agent/THIRD_PARTY_NOTICES` 查看。
