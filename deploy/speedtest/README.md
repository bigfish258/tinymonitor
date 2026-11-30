# tinymonitor 本机实测

需要测量 VPS 到当前 Mac 的实际接收吞吐时，可单独配置测速 worker、Hub 测速接口和 Mac 客户端。Hub 首装包只提供监控服务，打开「本机实测」本身不会发起流量测试。

测速页创建按需任务，页面显示协议、目标速率和预计流量。随后在 Mac 上按提示执行该 Hub 提供的命令，输入本机网卡和一次性接入码。当前页面创建单流反向 TCP 测试，结果取自 Mac 接收端。

- [Mac 客户端打包器](build-release.py) 用显式的 `--origin` 和新的 `--output` 目录构建两种 Mac 架构的下载文件。管理员需要在对应 Hub 配置并提供这些文件。
- [iperf3 安装脚本](install-iperf3.sh) 供测速 VPS 构建带认证支持的 iperf3 3.21。Mac 也需要可用的相同版本。脚本只安装工具，worker 需另行配置。
- [worker 的 systemd 单元](../systemd/tinyprobe-speedtest.service) 使用专用用户，从本机的 `/etc/tinyprobe-speedtest/worker.json` 加载配置。[测速程序](../../cmd/tinyprobe-speedtest/main.go) 提供 `worker` 和 `mac` 两种入口。

`v0.1.0` 的纯 IP 公网验收覆盖 Hub 安装、HTTPS 登录和同机 Agent 首报。此前也实测过证书续期。独立测速组件尚未纳入这些验收。
