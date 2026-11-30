package main

import (
	"context"
	_ "embed"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"time"
)

//go:embed uninstall.py
var uninstallScript string

func runUninstall(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if runtime.GOOS != "linux" {
		fmt.Fprintln(stderr, "Hub 卸载需要 Linux systemd。")
		return 1
	}
	// Use the same system Python the installer requires. Isolated mode
	// excludes caller-controlled Python paths from this root operation.
	cmd := exec.CommandContext(ctx, "/usr/bin/python3", append([]string{"-I", "-B", "-c", uninstallScript}, args...)...)
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 15 * time.Second
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C.UTF-8"}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Run(); err != nil {
		if status, ok := err.(*exec.ExitError); ok && status.ExitCode() > 0 {
			return status.ExitCode()
		}
		fmt.Fprintln(stderr, "Hub 卸载命令未完成，请检查当前状态并重试。")
		return 1
	}
	return 0
}
