package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"tinyprobe/internal/speedtest"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		if errors.Is(err, speedtest.ErrCleanupFailed) {
			os.Exit(78)
		}
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("用法：tinyprobe-speedtest mac --hub HTTPS地址，或 worker --config 配置文件")
	}
	switch args[0] {
	case "worker":
		flags := flag.NewFlagSet("worker", flag.ContinueOnError)
		configPath := flags.String("config", "/etc/tinyprobe-speedtest/worker.json", "独立 worker 配置")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if flags.NArg() != 0 {
			return errors.New("不支持额外参数")
		}
		if os.Geteuid() == 0 {
			return errors.New("测速 worker 请使用专用非 root 用户运行")
		}
		config, err := loadConfig(*configPath)
		if err != nil {
			return err
		}
		return speedtest.RunWorker(ctx, config)
	case "mac":
		if runtime.GOOS != "darwin" {
			return errors.New("本机命令当前仅支持 Mac")
		}
		flags := flag.NewFlagSet("mac", flag.ContinueOnError)
		hub := flags.String("hub", "", "Hub HTTPS 根地址")
		iperf := flags.String("iperf", "/opt/homebrew/bin/iperf3", "iperf3 3.21 的绝对路径")
		device := flags.String("interface", "", "本机物理网卡，如 en0")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if flags.NArg() != 0 {
			return errors.New("接入码只通过交互输入")
		}
		reader := bufio.NewReader(os.Stdin)
		if *device == "" {
			fmt.Print("本机网卡（如 en0）：")
			value, err := readLine(ctx, reader)
			if err != nil {
				return errors.New("读取网卡失败")
			}
			*device = strings.TrimSpace(value)
		}
		code, err := readCode(ctx, reader)
		if err != nil {
			return err
		}
		fmt.Println("开始 VPS → 本机测试，速率和协议以页面创建的任务为准；结果自动回传。")
		task, err := speedtest.RunMac(ctx, speedtest.MacConfig{Hub: *hub, Executable: *iperf}, code, *device)
		if err != nil {
			return err
		}
		fmt.Printf("测试状态：%s。请返回面板查看详细结果。\n", task.State)
		return nil
	default:
		return errors.New("只支持 mac 或 worker")
	}
}

func readCode(ctx context.Context, reader *bufio.Reader) (string, error) {
	info, err := os.Stdin.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return "", errors.New("请在终端交互输入接入码")
	}
	path, err := exec.LookPath("stty")
	if err != nil {
		return "", errors.New("无法关闭终端回显")
	}
	cmd := exec.Command(path, "-echo")
	cmd.Stdin = os.Stdin
	if err := cmd.Run(); err != nil {
		return "", errors.New("无法关闭终端回显")
	}
	defer func() {
		restore := exec.Command(path, "echo")
		restore.Stdin = os.Stdin
		_ = restore.Run()
		fmt.Println()
	}()
	fmt.Print("一次性接入码（输入不显示）：")
	value, err := readLine(ctx, reader)
	if err != nil {
		return "", errors.New("读取接入码失败")
	}
	return strings.TrimSpace(value), nil
}

func readLine(ctx context.Context, reader *bufio.Reader) (string, error) {
	type response struct {
		value string
		err   error
	}
	result := make(chan response, 1)
	go func() { value, err := reader.ReadString('\n'); result <- response{value, err} }()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case reply := <-result:
		return reply.value, reply.err
	}
}

func loadConfig(path string) (speedtest.WorkerConfig, error) {
	var config speedtest.WorkerConfig
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return config, errors.New("配置必须使用绝对路径")
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return config, errors.New("配置必须是权限 0600 的普通文件")
	}
	f, err := os.Open(path)
	if err != nil {
		return config, errors.New("无法读取 worker 配置")
	}
	defer f.Close()
	decoder := json.NewDecoder(io.LimitReader(f, 65537))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&config); err != nil {
		return config, errors.New("worker 配置格式无效")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return config, errors.New("worker 配置包含多余内容")
	}
	return config, nil
}
