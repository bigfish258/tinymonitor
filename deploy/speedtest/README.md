# tinymonitor 本机实测

「本机实测」用于测 VPS 到当前 Mac 的接收吞吐。Hub 首装提供监控功能。要用测速，请先配置 VPS 上的测速 worker、Hub 的测速接口和 Mac 客户端。

## 发起测试

1. 在「本机实测」中选 VPS、确认目标速率，查看协议和预计流量，再创建任务。
2. 在 Mac 终端执行 Hub 提供的命令，按提示输入本机网卡和一次性接入码。
3. 测完回到面板看结果。当前页面创建单流反向 TCP 测试，由 VPS 发送，吞吐以 Mac 接收到的数据为准。

## 准备测速组件

- [Mac 客户端打包器](build-release.py) 用显式的 `--origin` 和新的 `--output` 目录构建两种 Mac 架构的下载文件。管理员需要在对应 Hub 配置并提供这些文件。
- [iperf3 安装脚本](install-iperf3.sh) 在测速 VPS 上构建带认证支持的 iperf3 3.21。Mac 也需要可用的相同版本。
- [worker 的 systemd 单元](../systemd/tinyprobe-speedtest.service) 以专用用户运行，从 VPS 的 `/etc/tinyprobe-speedtest/worker.json` 读配置。[测速程序](../../cmd/tinyprobe-speedtest/main.go) 的两个入口是 `worker` 和 `mac`。

`v0.1.0` 纯 IP 公网验收覆盖 Hub 首装、HTTPS 登录和同机 Agent 首报，此前也做过证书续期实测。独立测速组件仍需单独验收。
