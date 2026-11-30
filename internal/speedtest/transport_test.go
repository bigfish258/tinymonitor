package speedtest

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestTransportRestrictsOriginAndRedirect(t *testing.T) {
	for _, origin := range []string{"http://localhost", "https://user:pass@example.org", "https://example.org/api", "https://example.org?token=x", "https://example.org#x"} {
		if _, err := newTransport(origin, nil); err == nil {
			t.Fatalf("接受了不安全入口 %q", origin)
		}
	}
	targetCalls := 0
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { targetCalls++; w.Write([]byte(`{}`)) }))
	defer target.Close()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	transport, err := newTransport(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	var reply WorkerReply
	if err := transport.post(context.Background(), WorkerPath, WorkerRequest{Event: "poll"}, &reply, "", strings.Repeat("a", 64)); err == nil {
		t.Fatal("接受了重定向")
	}
	if targetCalls != 0 {
		t.Fatal("请求泄露到重定向地址")
	}
}

// TCP 服务启动失败后仍完成一次真实 UDP；仅本机 loopback，显式开启。
func TestRealMacContinuesUDPAfterTCPFailure(t *testing.T) {
	if os.Getenv("TINYPROBE_IPERF_INTEGRATION") != "1" {
		t.Skip("显式开启本机 iperf 验收")
	}
	executable := os.Getenv("TINYPROBE_IPERF_PATH")
	if executable == "" {
		t.Fatal("请指定 TINYPROBE_IPERF_PATH")
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	endpoint, err := NewEndpoint(ctx, EndpointConfig{Executable: executable, Address: "127.0.0.1", Port: port, TempRoot: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	password := strings.Repeat("a", 64)
	session, err := endpoint.Start(ctx, password)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Stop()
	var mu sync.Mutex
	complete := false
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == ClaimPath {
			json.NewEncoder(w).Encode(ClaimReply{TaskID: "task", Token: "token"})
			return
		}
		var request MacRequest
		if json.NewDecoder(r.Body).Decode(&request) != nil {
			http.Error(w, "bad", 400)
			return
		}
		if request.Event == "result" {
			if request.Protocol != "UDP" || request.Result == nil || request.Result.Protocol != "UDP" || request.Result.ReceivedBytes <= 0 {
				t.Error("未回传真实 UDP 结果")
			}
			complete = true
		}
		if request.Event == "fail" {
			t.Error("UDP 实测失败")
		}
		reply := MacReply{Task: TaskView{ID: "task", State: "running", Protocol: "UDP", TCP: PhaseView{State: "failed"}}}
		if complete {
			reply.Task.State = "partial"
		} else if request.Event != "start" {
			reply.Phase = &Phase{TaskID: "task", Protocol: "UDP", Address: "127.0.0.1", Port: port, Password: password, PublicKey: session.PublicKey, ExpiresAt: time.Now().Add(25 * time.Second)}
		}
		json.NewEncoder(w).Encode(reply)
	}))
	defer server.Close()
	view, err := RunMac(ctx, MacConfig{Hub: server.URL, Executable: executable, TempRoot: t.TempDir(), HTTPClient: server.Client()}, "code", "lo0")
	if err != nil || view.State != "partial" {
		t.Fatalf("没有完成部分成功：%v，%s", err, view.State)
	}
	if err := session.Wait(); err != nil {
		t.Fatal(err)
	}
}

func TestWorkerTransportSignsExactBodyAndPath(t *testing.T) {
	secret := strings.Repeat("a", 64)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method != "POST" || r.URL.Path != WorkerPath {
			t.Error("签名路径不固定")
		}
		stamp, nonce := r.Header.Get("X-TinyProbe-Time"), r.Header.Get("X-TinyProbe-Nonce")
		if stamp == "" || len(nonce) != 64 || r.Header.Get("X-TinyProbe-Signature") != WorkerSignature(secret, stamp, nonce, body) {
			t.Error("签名不匹配实际请求")
		}
		w.Write([]byte(`{"cancel":true}`))
	}))
	defer server.Close()
	transport, err := newTransport(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	var reply WorkerReply
	if err := transport.post(context.Background(), WorkerPath, WorkerRequest{NodeID: "node", Event: "poll"}, &reply, "", secret); err != nil {
		t.Fatal(err)
	}
	if !reply.Cancel {
		t.Fatal("取消信号丢失")
	}
}

func TestTransportLimitsResponse(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(strings.Repeat(" ", 65537) + `{}`)) }))
	defer server.Close()
	transport, _ := newTransport(server.URL, server.Client())
	var reply MacReply
	if err := transport.post(context.Background(), MacPath, MacRequest{}, &reply, "token", ""); err == nil {
		t.Fatal("接受超限响应")
	}
}

func TestWorkerStatePersistsCooldownAndReplayMarkers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	state := workerState{StartedAt: time.Now().UTC(), TaskID: "one", Phases: map[string]bool{"one:TCP": true}}
	if err := saveWorkerState(path, state); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("状态不是 0600")
	}
	data, _ := os.ReadFile(path)
	var recovered workerState
	if json.Unmarshal(data, &recovered) != nil || recovered.TaskID != "one" || !recovered.Phases["one:TCP"] || !recovered.StartedAt.Equal(state.StartedAt) {
		t.Fatal("冷却或阶段去重未持久化")
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Fatal("状态更新遗留临时文件")
	}
}

func TestWorkerRejectsReplayAndHubOverrides(t *testing.T) {
	now := time.Now()
	config := WorkerConfig{Address: "192.0.2.1", Port: 5209}
	state := workerState{StartedAt: now, TaskID: "one", Phases: map[string]bool{"one:TCP": true}}
	phase := Phase{TaskID: "one", Protocol: "UDP", Address: config.Address, Port: config.Port, ExpiresAt: now.Add(30 * time.Second)}
	if !allowedWorkerPhase(config, state, "one", phase, now) {
		t.Fatal("阻止了同任务的第二阶段")
	}
	for name, mutate := range map[string]func(*Phase){
		"重放":     func(p *Phase) { p.Protocol = "TCP" },
		"更换目标":   func(p *Phase) { p.Address = "192.0.2.2" },
		"更换端口":   func(p *Phase) { p.Port = 5210 },
		"过期":     func(p *Phase) { p.ExpiresAt = now },
		"延长监听":   func(p *Phase) { p.ExpiresAt = now.Add(time.Minute) },
		"冷却期新任务": func(p *Phase) { p.TaskID = "two" },
	} {
		t.Run(name, func(t *testing.T) {
			changed := phase
			mutate(&changed)
			if allowedWorkerPhase(config, state, "one", changed, now) {
				t.Fatal("接受了禁止的阶段")
			}
		})
	}
	if allowedWorkerPhase(config, state, "", phase, now) {
		t.Fatal("重启后没有保守冷却")
	}
}
