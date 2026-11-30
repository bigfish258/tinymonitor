package speedtest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestFixedArgumentsAndValidation(t *testing.T) {
	endpoint := &Endpoint{config: EndpointConfig{Address: "192.0.2.10", Port: 5209}}
	args := endpoint.args("/private.pem", "/users.csv")
	for _, pair := range [][2]string{{"--server-max-duration", "10"}, {"--server-bitrate-limit", "12M/5"}, {"--idle-timeout", "20"}, {"--rsa-private-key-path", "/private.pem"}, {"--authorized-users-path", "/users.csv"}} {
		if !strings.Contains(strings.Join(args, " "), strings.Join(pair[:], " ")) {
			t.Fatalf("missing cap %s", pair[0])
		}
	}
	for _, forbidden := range []string{"--use-pkcs1-padding", "--daemon", "-D", "--file", "--logfile"} {
		for _, arg := range args {
			if arg == forbidden {
				t.Fatal("unsafe argument")
			}
		}
	}
	config := ClientConfig{Address: "192.0.2.10", Port: 5209, Interface: "en0", Protocol: "UDP"}
	want := []string{"-u", "-l", "1200"}
	client := clientArgs(config, "/public.pem")
	if !reflect.DeepEqual(client[len(client)-3:], want) {
		t.Fatal("UDP payload arguments")
	}
	if !strings.Contains(strings.Join(client, " "), "-R -b 10M -t 10 -P 1") {
		t.Fatal("client limits")
	}
	for _, address := range []string{"0.0.0.0", "224.0.0.1", "::1", "example.com", "127.0.0.1;sh"} {
		if _, err := NewEndpoint(context.Background(), EndpointConfig{Address: address, Port: 5209, Executable: "/missing"}); err == nil {
			t.Fatal("accepted address")
		}
	}
	if _, err := endpoint.Start(context.Background(), "bad"); err == nil {
		t.Fatal("accepted weak credential")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := endpoint.Start(ctx, strings.Repeat("a", 64)); !errors.Is(err, context.Canceled) {
		t.Fatal("accepted canceled job")
	}
}

func TestSelectedRateArguments(t *testing.T) {
	endpoint := &Endpoint{config: EndpointConfig{Address: "192.0.2.10", Port: 5209}}
	for _, item := range []struct {
		rate  int
		limit string
	}{{50, "60M/5"}, {100, "120M/5"}, {200, "240M/5"}, {500, "600M/5"}, {17, "21M/5"}} {
		if !strings.Contains(strings.Join(endpoint.args("/private.pem", "/users.csv", item.rate), " "), "--server-bitrate-limit "+item.limit) {
			t.Fatal("服务端限额与目标速率不一致")
		}
		if !strings.Contains(strings.Join(clientArgs(ClientConfig{TargetMbps: item.rate}, "/public.pem"), " "), "-b "+strconv.Itoa(item.rate)+"M -t 10 -P 1") {
			t.Fatal("客户端未使用任务速率")
		}
	}
	for _, rate := range []int{-1, 501} {
		if _, err := endpoint.StartRate(context.Background(), strings.Repeat("a", 64), rate); err == nil {
			t.Fatal("接受越界速率")
		}
	}
}

func TestOutputIsBounded(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	output := &boundedOutput{limit: 10, cancel: cancel}
	_, _ = output.Write([]byte("12345678"))
	_, _ = output.Write([]byte("abcdefgh"))
	_, _ = output.Write([]byte("more"))
	if string(output.bytes()) != "12345678ab" || !output.exceeded || ctx.Err() == nil {
		t.Fatal("output did not stop at limit")
	}
}

// Explicit opt-in: real iperf processes, loopback only, no VPS or Internet traffic.
func TestRealAuthenticatedEndpoint(t *testing.T) {
	if os.Getenv("TINYPROBE_IPERF_INTEGRATION") != "1" {
		t.Skip("set TINYPROBE_IPERF_INTEGRATION=1 for loopback process acceptance")
	}
	path := os.Getenv("TINYPROBE_IPERF_PATH")
	if path == "" {
		var err error
		path, err = exec.LookPath("iperf3")
		if err != nil {
			t.Fatal(err)
		}
	}
	path, _ = filepath.Abs(path)
	device := "lo"
	if runtime.GOOS == "darwin" {
		device = "lo0"
	}
	for _, name := range []string{"TCP", "UDP", "wrong_password", "no_auth", "over_bitrate", "over_duration", "cancel", "deadline", "idle"} {
		t.Run(name, func(t *testing.T) {
			listener, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			port := listener.Addr().(*net.TCPAddr).Port
			_ = listener.Close()
			root := t.TempDir()
			endpoint, err := NewEndpoint(context.Background(), EndpointConfig{Executable: path, Address: "127.0.0.1", Port: port, TempRoot: root})
			if err != nil {
				t.Fatal(err)
			}
			passwordBytes := make([]byte, 32)
			if _, err := rand.Read(passwordBytes); err != nil {
				t.Fatal(err)
			}
			password := hex.EncodeToString(passwordBytes)
			ctx := context.Background()
			if name == "deadline" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, time.Second)
				defer cancel()
			}
			session, err := endpoint.Start(ctx, password)
			if err != nil {
				t.Fatal(err)
			}
			defer session.Stop()
			if _, err := endpoint.Start(context.Background(), password); !errors.Is(err, ErrEndpointBusy) {
				t.Fatal("concurrent listener accepted")
			}
			entries, _ := os.ReadDir(root)
			if len(entries) != 1 {
				t.Fatal("unexpected credential directories")
			}
			for _, filename := range []string{"private.pem", "users.csv"} {
				info, err := os.Stat(filepath.Join(root, entries[0].Name(), filename))
				if err != nil || info.Mode().Perm() != 0600 {
					t.Fatal("credential permission failure")
				}
			}
			// A TCP readiness probe would consume --one-off. Let the real client be
			// the first connection; this delay is not recorded as listener evidence.
			time.Sleep(150 * time.Millisecond)
			config := ClientConfig{Executable: path, Address: "127.0.0.1", Port: port, Interface: device, Protocol: "TCP", PublicKey: session.PublicKey, Password: password, TempRoot: root}
			switch name {
			case "cancel":
				if err := session.Stop(); !errors.Is(err, context.Canceled) {
					t.Fatalf("cancel error %v", err)
				}
			case "deadline":
				if err := session.Wait(); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("deadline error %v", err)
				}
			case "idle":
				waitAt := time.Now()
				_ = session.Wait()
				if time.Since(waitAt) > 25*time.Second {
					t.Fatal("native idle timeout did not stop the server")
				}
			case "TCP", "UDP":
				config.Protocol = name
				result, err := RunClient(context.Background(), config)
				if err != nil {
					t.Fatal(err)
				}
				if result.ReceivedBytes < 8_000_000 || result.DurationSeconds < 9.5 || result.Protocol != name || result.TargetMbps == nil || *result.TargetMbps != 10 {
					t.Fatal("missing successful receiver evidence")
				}
				if err := session.Wait(); err != nil {
					t.Fatal(err)
				}
				t.Logf("%s authenticated reverse test and parser: received_bytes=%d duration=%.2f", name, result.ReceivedBytes, result.DurationSeconds)
			default:
				keyPath := filepath.Join(t.TempDir(), "public.pem")
				if os.WriteFile(keyPath, []byte(session.PublicKey), 0600) != nil {
					t.Fatal("test public key")
				}
				args := clientArgs(config, keyPath)
				env := []string{"LANG=C", "LC_ALL=C", "IPERF3_PASSWORD=" + password}
				switch name {
				case "wrong_password":
					env = []string{"LANG=C", "LC_ALL=C", "IPERF3_PASSWORD=" + strings.Repeat("0", 64)}
				case "no_auth":
					args = args[:len(args)-4]
					env = []string{"LANG=C", "LC_ALL=C"}
				case "over_bitrate":
					for i := range args {
						if args[i] == "10M" {
							args[i] = "20M"
						}
					}
				case "over_duration":
					for i := range args {
						if i > 0 && args[i-1] == "-t" {
							args[i] = "11"
						}
					}
				}
				ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, path, args...)
				cmd.Env = env
				data, _ := cmd.Output()
				var result struct {
					Error string `json:"error"`
				}
				if json.Unmarshal(data, &result) != nil || result.Error == "" || ctx.Err() != nil {
					t.Fatal("unsafe request was not explicitly rejected")
				}
				// Refusal may leave a one-off service waiting: Stop is still mandatory.
				_ = session.Stop()
			}
			entries, _ = os.ReadDir(root)
			if len(entries) != 0 {
				t.Fatal("temporary credentials left behind")
			}
			conn, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", strconvPort(port)), 100*time.Millisecond)
			if err == nil {
				conn.Close()
				t.Fatal("TCP listener left behind")
			}
			udp, err := net.ListenPacket("udp4", net.JoinHostPort("127.0.0.1", strconvPort(port)))
			if err != nil {
				t.Fatal("UDP port left occupied")
			}
			udp.Close()
		})
	}
}

func strconvPort(port int) string { return strconv.Itoa(port) }

func TestCleanupFailureIsNotSuccess(t *testing.T) {
	removeErr := errors.New("sensitive local path")
	err := errors.Join(context.Canceled, removeTemporary("private-temp", func(string) error { return removeErr }))
	if !errors.Is(err, ErrCleanupFailed) || !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "sensitive") {
		t.Fatal("cleanup failure hidden, leaked, or overwrote cancellation")
	}
}

func TestResultBoundToExactExecution(t *testing.T) {
	for _, protocol := range []string{"TCP", "UDP"} {
		result := parseIperfFixture(t, iperfFixture(protocol), protocol)
		config := ClientConfig{Address: "192.0.2.1", Port: 53971, Protocol: protocol}
		started := result.ObservedAt.Add(-time.Second)
		finished := started.Add(12 * time.Second)
		if bindResult(result, config, started, finished) != nil {
			t.Fatal("valid fixture rejected")
		}
		for _, mutate := range []func(*Result){
			func(r *Result) { r.Peer = "192.0.2.3" },
			func(r *Result) { r.Port++ },
			func(r *Result) { r.ConfiguredSeconds = 60 },
			func(r *Result) { v := 100.0; r.TargetMbps = &v },
			func(r *Result) { r.ObservedAt = nil },
			func(r *Result) { v := started.Add(-time.Minute); r.ObservedAt = &v },
			func(r *Result) { v := finished.Add(time.Second); r.ObservedAt = &v },
		} {
			copy := result
			mutate(&copy)
			if bindResult(copy, config, started, finished) == nil {
				t.Fatal("mismatched execution accepted")
			}
		}
		if protocol == "UDP" {
			result.ReceivedBytes++
			if bindResult(result, config, started, finished) == nil {
				t.Fatal("incorrect UDP payload accepted")
			}
		}
	}
}
