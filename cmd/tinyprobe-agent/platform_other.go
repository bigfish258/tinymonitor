//go:build !linux

package main

import (
	"context"
	"errors"
	"io"
	"time"
)

func uninstallAgent(context.Context, io.Writer, bool) error {
	return errors.New("请在安装了 Agent 的 Linux systemd 节点上执行。")
}

func platformDependencies() dependencies {
	return dependencies{now: time.Now}
}
