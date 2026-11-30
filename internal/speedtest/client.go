package speedtest

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"time"
)

var interfacePattern = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_.-]{0,31}$`)
var ErrInvalidResult = errors.New("测速接收统计无效")

type ClientConfig struct {
	TargetMbps int
	Executable string
	Address    string
	Port       int
	Protocol   string
	Interface  string
	PublicKey  string
	Password   string
	TempRoot   string
}

// RunClient executes exactly one reverse, single-stream test. It never invokes a
// shell, installs dependencies, changes routing or falls back to another device.
// Selecting the physical interface remains a local user decision; it cannot prove
// the ISP or that the home router does not proxy traffic.
func RunClient(parent context.Context, config ClientConfig) (result Result, runErr error) {
	if err := validateClient(config); err != nil {
		return Result{}, err
	}
	if err := CheckExecutable(parent, config.Executable); err != nil {
		return Result{}, err
	}
	ctx, cancel := context.WithTimeout(parent, 25*time.Second)
	defer cancel()
	directory, err := os.MkdirTemp(config.TempRoot, "tinyprobe-speedtest-client-")
	if err != nil {
		return Result{}, errors.New("speedtest client temporary directory unavailable")
	}
	defer func() {
		if err := removeTemporary(directory, os.RemoveAll); err != nil {
			result = Result{}
			runErr = errors.Join(runErr, err)
		}
	}()
	publicPath := filepath.Join(directory, "public.pem")
	if os.WriteFile(publicPath, []byte(config.PublicKey), 0600) != nil {
		return Result{}, errors.New("speedtest client key unavailable")
	}
	cmd := exec.CommandContext(ctx, config.Executable, clientArgs(config, publicPath)...)
	cmd.Env = []string{"LANG=C", "LC_ALL=C", "IPERF3_PASSWORD=" + config.Password}
	cmd.WaitDelay = time.Second
	output := &boundedOutput{limit: maxProcessOutput, cancel: cancel}
	cmd.Stdout, cmd.Stderr = output, output
	startedAt := time.Now()
	err = cmd.Run()
	if output.exceeded {
		return Result{}, ErrOutputLimit
	}
	if ctx.Err() != nil {
		return Result{}, ctx.Err()
	}
	if err != nil {
		return Result{}, ErrProcessFailed
	}
	result, err = ParseResult(output.bytes(), config.Protocol)
	if err != nil {
		return Result{}, fmt.Errorf("%w: %v", ErrInvalidResult, err)
	}
	if err := bindResult(result, config, startedAt, time.Now()); err != nil {
		return Result{}, fmt.Errorf("%w: %v", ErrInvalidResult, err)
	}
	// Only normalized receiver evidence leaves this function, never raw JSON,
	// local addresses, authentication fields, or the iperf cookie.
	return result, nil
}

func bindResult(result Result, config ClientConfig, startedAt, finishedAt time.Time) error {
	if result.Protocol != config.Protocol || result.Peer != config.Address || result.Port != config.Port || result.ConfiguredSeconds != TestSeconds || result.TargetMbps == nil || *result.TargetMbps != float64(TargetRate(config.TargetMbps)) || result.ObservedAt == nil || result.ObservedAt.Before(startedAt.Add(-2*time.Second)) || result.ObservedAt.After(finishedAt) {
		return errors.New("speedtest result does not match this execution")
	}
	if config.Protocol == "UDP" && (result.Packets == nil || result.LostPackets == nil || *result.Packets <= *result.LostPackets || result.ReceivedBytes%1200 != 0 || *result.Packets-*result.LostPackets != result.ReceivedBytes/1200) {
		return errors.New("speedtest UDP payload and receiver counts disagree")
	}
	return nil
}

func validateClient(config ClientConfig) error {
	if !ValidRate(config.TargetMbps) {
		return errors.New("测速速率必须为 1–500 Mbps")
	}
	address, err := netip.ParseAddr(config.Address)
	if err != nil || !address.Is4() || address.IsUnspecified() || address.IsMulticast() || address.Zone() != "" {
		return errors.New("speedtest client requires a literal IPv4 target")
	}
	if config.Port < 1024 || config.Port > 65535 || (config.Protocol != "TCP" && config.Protocol != "UDP") {
		return errors.New("invalid speedtest protocol or port")
	}
	if !interfacePattern.MatchString(config.Interface) {
		return errors.New("an explicit local network interface is required")
	}
	password, err := hex.DecodeString(config.Password)
	if err != nil || len(password) != 32 {
		return errors.New("invalid speedtest phase credential")
	}
	if len(config.PublicKey) > 8192 {
		return errors.New("invalid speedtest public key")
	}
	block, rest := pem.Decode([]byte(config.PublicKey))
	if block == nil || block.Type != "PUBLIC KEY" || len(rest) != 0 {
		return errors.New("invalid speedtest public key")
	}
	parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
	key, ok := parsed.(*rsa.PublicKey)
	if err != nil || !ok || key.N.BitLen() != 2048 || key.E != 65537 {
		return errors.New("invalid speedtest RSA key")
	}
	if config.TempRoot != "" && (!filepath.IsAbs(config.TempRoot) || filepath.Clean(config.TempRoot) != config.TempRoot) {
		return errors.New("invalid speedtest client temporary root")
	}
	return nil
}

func clientArgs(config ClientConfig, publicPath string) []string {
	args := []string{"-4", "-c", config.Address, "-p", strconv.Itoa(config.Port), "--bind-dev", config.Interface, "-R", "-b", strconv.Itoa(TargetRate(config.TargetMbps)) + "M", "-t", "10", "-P", "1", "--connect-timeout", "5000", "--rcv-timeout", "5000", "-J", "--get-server-output", "--username", IPerfUsername, "--rsa-public-key-path", publicPath}
	if config.Protocol == "UDP" {
		args = append(args, "-u", "-l", "1200")
	}
	return args
}
