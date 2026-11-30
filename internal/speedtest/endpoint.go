// Package speedtest contains the bounded primitives for one-off local-network tests.
// It is deliberately not a remote command runner. Hub/worker integration is opt-in
// and must supply a locally configured address, port and trusted executable.
package speedtest

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	TestSeconds      = 10
	TestBitrate      = 10_000_000
	EndpointLifetime = 40 * time.Second
	maxProcessOutput = 2 << 20
	IPerfUsername    = "tinyprobe"
	SupportedVersion = "3.21"
)

// 旧任务仍使用 10 Mbps；新任务只接受管理员允许的整数档位。
func TargetRate(mbps int) int {
	if mbps == 0 {
		return 10
	}
	return mbps
}
func ValidRate(mbps int) bool { return mbps >= 0 && mbps <= 500 }

var (
	ErrEndpointBusy  = errors.New("speedtest endpoint is busy")
	ErrProcessFailed = errors.New("speedtest process failed")
	ErrOutputLimit   = errors.New("speedtest process output limit exceeded")
	ErrCleanupFailed = errors.New("speedtest temporary material cleanup failed")
	versionPattern   = regexp.MustCompile(`^iperf 3\.21(?:\s|$)`)
)

// EndpointConfig is supplied by the node administrator, never by a Hub task.
// Loopback is useful for isolated acceptance; deployment must separately require
// an explicitly selected public address and high port.
type EndpointConfig struct {
	Executable string
	Address    string
	Port       int
	TempRoot   string
}

type Endpoint struct {
	config EndpointConfig
	mu     sync.Mutex
	busy   bool
}

// CheckExecutable refuses older/untested versions and builds without auth.
// Future versions require another compatibility/security review, not a silent
// downgrade to PKCS1 or an automatic package installation.
func CheckExecutable(ctx context.Context, path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return errors.New("iperf executable must be a clean absolute path")
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return errors.New("iperf executable unavailable")
	}
	for _, arg := range []string{"--version", "--help"} {
		checkCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		cmd := exec.CommandContext(checkCtx, path, arg)
		cmd.Env = []string{"LANG=C", "LC_ALL=C"}
		output := &boundedOutput{limit: 64 << 10, cancel: cancel}
		cmd.Stdout, cmd.Stderr = output, output
		err := cmd.Run()
		cancel()
		if err != nil || output.exceeded {
			return errors.New("iperf capability check failed")
		}
		text := string(output.bytes())
		if arg == "--version" {
			if !versionPattern.MatchString(text) || !strings.Contains(text, "authentication") {
				return errors.New("iperf 3.21 with authentication support required")
			}
		} else {
			for _, flag := range []string{"--server-max-duration", "--server-bitrate-limit", "--rsa-private-key-path", "--rsa-public-key-path", "--authorized-users-path", "--idle-timeout"} {
				if !strings.Contains(text, flag) {
					return errors.New("iperf required safety option missing")
				}
			}
		}
	}
	return nil
}

func NewEndpoint(ctx context.Context, config EndpointConfig) (*Endpoint, error) {
	address, err := netip.ParseAddr(config.Address)
	if err != nil || address.Zone() != "" || address.IsUnspecified() || address.IsMulticast() || !address.Is4() {
		return nil, errors.New("speedtest requires a literal IPv4 bind address")
	}
	if config.Port < 1024 || config.Port > 65535 {
		return nil, errors.New("speedtest requires a locally configured high port")
	}
	if config.TempRoot != "" && (!filepath.IsAbs(config.TempRoot) || filepath.Clean(config.TempRoot) != config.TempRoot) {
		return nil, errors.New("invalid speedtest temporary root")
	}
	if err := CheckExecutable(ctx, config.Executable); err != nil {
		return nil, err
	}
	return &Endpoint{config: config}, nil
}

// Session owns one OS process and its temporary credential directory.
// Start means the process was spawned, not that a listener was independently
// verified. A client connection is the actual readiness/authorization check.
type Session struct {
	PublicKey string
	cancel    context.CancelFunc
	done      chan struct{}
	err       error
}

func (session *Session) Wait() error { <-session.done; return session.err }
func (session *Session) Stop() error { session.cancel(); return session.Wait() }

// Start exposes one authenticated iperf server, not a strict protocol sandbox:
// an authorized client can propose modes beyond our normal reverse/single-stream
// client. Server-side time/bitrate caps and worker OS limits remain essential.
func (endpoint *Endpoint) Start(parent context.Context, password string) (session *Session, startErr error) {
	return endpoint.StartRate(parent, password, 10)
}

func (endpoint *Endpoint) StartRate(parent context.Context, password string, mbps int) (session *Session, startErr error) {
	if !ValidRate(mbps) {
		return nil, errors.New("测速速率必须为 1–500 Mbps")
	}
	decoded, err := hex.DecodeString(password)
	if err != nil || len(decoded) != 32 {
		return nil, errors.New("speedtest requires a random 256-bit phase credential")
	}
	if err := parent.Err(); err != nil {
		return nil, err
	}
	endpoint.mu.Lock()
	if endpoint.busy {
		endpoint.mu.Unlock()
		return nil, ErrEndpointBusy
	}
	endpoint.busy = true
	endpoint.mu.Unlock()
	release := func() { endpoint.mu.Lock(); endpoint.busy = false; endpoint.mu.Unlock() }
	started := false
	defer func() {
		if !started {
			release()
		}
	}()
	ctx, cancel := context.WithTimeout(parent, EndpointLifetime)
	directory, err := os.MkdirTemp(endpoint.config.TempRoot, "tinyprobe-speedtest-")
	if err != nil {
		cancel()
		return nil, errors.New("speedtest temporary directory unavailable")
	}
	cleanup := func() error { cancel(); return removeTemporary(directory, os.RemoveAll) }
	defer func() {
		if !started {
			startErr = errors.Join(startErr, cleanup())
		}
	}()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, errors.New("speedtest key generation failed")
	}
	public, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return nil, errors.New("speedtest public key encoding failed")
	}
	privatePath, usersPath := filepath.Join(directory, "private.pem"), filepath.Join(directory, "users.csv")
	private := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	digest := sha256.Sum256([]byte("{" + IPerfUsername + "}" + password))
	users := IPerfUsername + "," + hex.EncodeToString(digest[:]) + "\n"
	if os.WriteFile(privatePath, private, 0600) != nil || os.WriteFile(usersPath, []byte(users), 0600) != nil {
		return nil, errors.New("speedtest credential files unavailable")
	}
	cmd := exec.CommandContext(ctx, endpoint.config.Executable, endpoint.args(privatePath, usersPath, TargetRate(mbps))...)
	cmd.Env = []string{"LANG=C", "LC_ALL=C"}
	cmd.WaitDelay = time.Second
	output := &boundedOutput{limit: maxProcessOutput, cancel: cancel}
	cmd.Stdout, cmd.Stderr = output, output
	if cmd.Start() != nil {
		return nil, errors.New("speedtest process could not start")
	}
	session = &Session{PublicKey: string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: public})), cancel: cancel, done: make(chan struct{})}
	started = true
	go func() {
		err := cmd.Wait()
		switch {
		case output.exceeded:
			session.err = ErrOutputLimit
		case ctx.Err() != nil:
			session.err = ctx.Err()
		case err != nil:
			session.err = ErrProcessFailed
		default:
			var report struct {
				Error json.RawMessage `json:"error"`
			}
			if json.Unmarshal(output.bytes(), &report) != nil || len(report.Error) > 0 && string(report.Error) != "null" {
				session.err = ErrProcessFailed
			}
		}
		session.err = errors.Join(session.err, cleanup())
		release()
		close(session.done)
	}()
	return session, nil
}

// Isolated to test cleanup-failure semantics without weakening filesystem
// permissions or exposing an injection hook on the public executor API.
func removeTemporary(directory string, remove func(string) error) error {
	if remove(directory) != nil {
		return ErrCleanupFailed
	}
	return nil
}

func (endpoint *Endpoint) args(privatePath, usersPath string, rates ...int) []string {
	rate := 10
	if len(rates) > 0 {
		rate = TargetRate(rates[0])
	}
	limit := strconv.Itoa((rate*12+9)/10) + "M/5"
	return []string{"-s", "-1", "-4", "-B", endpoint.config.Address, "-p", strconv.Itoa(endpoint.config.Port), "-J", "--forceflush", "--idle-timeout", "20", "--server-max-duration", "10", "--server-bitrate-limit", limit, "--rcv-timeout", "5000", "--rsa-private-key-path", privatePath, "--authorized-users-path", usersPath}
}

// Shared stdout/stderr writer: cap allocation and stop a runaway child without
// surfacing raw stderr (which may contain addresses or other sensitive data).
type boundedOutput struct {
	mu       sync.Mutex
	data     []byte
	limit    int
	exceeded bool
	cancel   context.CancelFunc
}

var _ io.Writer = (*boundedOutput)(nil)

func (output *boundedOutput) Write(data []byte) (int, error) {
	output.mu.Lock()
	defer output.mu.Unlock()
	left := output.limit - len(output.data)
	if len(data) > left {
		output.data = append(output.data, data[:left]...)
		output.exceeded = true
		output.cancel()
	} else {
		output.data = append(output.data, data...)
	}
	return len(data), nil
}
func (output *boundedOutput) bytes() []byte {
	output.mu.Lock()
	defer output.mu.Unlock()
	return append([]byte(nil), output.data...)
}
