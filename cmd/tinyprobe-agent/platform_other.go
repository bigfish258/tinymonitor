//go:build !linux

package main

import (
	"context"
	"errors"
	"io"
	"time"

	agentconfig "tinyprobe/internal/agent/config"
)

func uninstallAgent(context.Context, io.Writer, bool) error {
	return errors.New("请在安装了 Agent 的 Linux systemd 节点上执行。")
}

func addAgentTarget(context.Context, string, agentconfig.Target) (bool, error) {
	return false, errors.New("请在安装了 Agent 的 Linux systemd 节点上添加目标")
}

func platformDependencies() dependencies {
	return dependencies{now: time.Now}
}
