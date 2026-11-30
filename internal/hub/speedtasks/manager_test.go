package speedtasks

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tinyprobe/internal/speedtest"
)

func setup(t *testing.T) (*Manager, speedtest.TaskView, speedtest.ClaimReply) {
	t.Helper()
	m := New([]Node{{ID: "node", DisplayName: "测试节点", Address: "127.0.0.1", Port: 5209, Secret: strings.Repeat("a", 64)}})
	if _, err := m.Worker(speedtest.WorkerRequest{NodeID: "node", Event: "poll"}); err != nil {
		t.Fatal(err)
	}
	task, code, err := m.Create("node")
	if err != nil {
		t.Fatal(err)
	}
	run, _ := RandomToken()
	claim, err := m.Claim(speedtest.ClaimRequest{Code: code, RunID: run})
	if err != nil {
		t.Fatal(err)
	}
	again, err := m.Claim(speedtest.ClaimRequest{Code: code, RunID: run})
	if err != nil || again != claim {
		t.Fatal("领取重传不幂等")
	}
	other, _ := RandomToken()
	if _, err := m.Claim(speedtest.ClaimRequest{Code: code, RunID: other}); err == nil {
		t.Fatal("允许第二执行者领取")
	}
	if _, err := m.Mac(claim.Token, speedtest.MacRequest{TaskID: task.ID, Event: "start", Interface: "lo0"}); err != nil {
		t.Fatal(err)
	}
	return m, task, claim
}

func TestTCPOnlySelectedRate(t *testing.T) {
	m := New([]Node{{ID: "node", Address: "127.0.0.1", Port: 5209}})
	m.Worker(speedtest.WorkerRequest{NodeID: "node", Event: "poll"})
	for _, rate := range []int{0, -1, 501} {
		if _, _, err := m.Create("node", TaskOptions{TargetMbps: rate, TCPOnly: true}); err == nil {
			t.Fatal("接受越界速率")
		}
	}
	task, code, err := m.Create("node", TaskOptions{TargetMbps: 500, TCPOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	run, _ := RandomToken()
	claim, err := m.Claim(speedtest.ClaimRequest{Code: code, RunID: run})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = m.Mac(claim.Token, speedtest.MacRequest{TaskID: task.ID, Event: "start", Interface: "en0"}); err != nil {
		t.Fatal(err)
	}
	phase := ready(t, m, task.ID, "TCP")
	if phase.TargetMbps != 500 {
		t.Fatal("任务速率未派发")
	}
	result := sample("TCP", phase)
	rate := 500.0
	result.TargetMbps = &rate
	result.ReceivedBytes = 625000000
	result.ReceivedMbps = 500
	if _, err = m.Mac(claim.Token, speedtest.MacRequest{TaskID: task.ID, Protocol: "TCP", Event: "result", Result: result}); err != nil {
		t.Fatal(err)
	}
	if _, err = m.Worker(speedtest.WorkerRequest{NodeID: "node", TaskID: task.ID, Protocol: "TCP", Event: "finished"}); err != nil {
		t.Fatal(err)
	}
	view, err := m.Get(task.ID)
	if err != nil || view.State != "complete" || view.UDP.State != "skipped" {
		t.Fatal("TCP 任务仍等待 UDP", view.State)
	}
	reply, err := m.Worker(speedtest.WorkerRequest{NodeID: "node", Event: "poll"})
	if err != nil || reply.Phase != nil {
		t.Fatal("TCP 完成后启动了 UDP")
	}
}
func ready(t *testing.T, m *Manager, id, protocol string) speedtest.Phase {
	t.Helper()
	reply, err := m.Worker(speedtest.WorkerRequest{NodeID: "node", TaskID: id, Event: "poll"})
	if err != nil || reply.Phase == nil {
		t.Fatalf("阶段未派发: %v", err)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKIXPublicKey(&key.PublicKey)
	pub := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	if _, err := m.Worker(speedtest.WorkerRequest{NodeID: "node", TaskID: id, Protocol: protocol, Event: "ready", PublicKey: pub}); err != nil {
		t.Fatal(err)
	}
	return *reply.Phase
}
func sample(protocol string, phase speedtest.Phase) *speedtest.Result {
	rate := 10.0
	when := time.Now().UTC()
	result := &speedtest.Result{Protocol: protocol, Peer: phase.Address, Port: phase.Port, ObservedAt: &when, ConfiguredSeconds: 10, DurationSeconds: 10, TargetMbps: &rate, ReceivedMbps: 9.6, ReceivedBytes: 12000000, ClientVersion: "iperf 3.21", ServerVersion: "iperf 3.21"}
	if protocol == "UDP" {
		packets, lost := int64(10000), int64(0)
		loss, jitter := 0.0, 2.0
		result.Packets = &packets
		result.LostPackets = &lost
		result.LossPercent = &loss
		result.JitterMS = &jitter
	}
	return result
}
func TestTaskBoundariesAndLostWorkerResponse(t *testing.T) {
	m, task, claim := setup(t)
	phase := ready(t, m, task.ID, "TCP")
	if _, err := m.Mac(strings.Repeat("f", 64), speedtest.MacRequest{TaskID: task.ID, Event: "status"}); err == nil {
		t.Fatal("接受跨任务凭据")
	}
	req := speedtest.MacRequest{TaskID: task.ID, Protocol: "TCP", Event: "result", Result: sample("TCP", phase)}
	if _, err := m.Mac(claim.Token, req); err != nil {
		t.Fatal(err)
	}
	finished := speedtest.WorkerRequest{NodeID: "node", TaskID: task.ID, Protocol: "TCP", Event: "finished"}
	if _, err := m.Worker(finished); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Worker(finished); err != nil {
		t.Fatal("响应丢失后旧阶段无法确认", err)
	}
	if _, err := m.Mac(claim.Token, req); err != nil {
		t.Fatal("结果重传失败", err)
	}
	changed := *req.Result
	count := int64(123)
	changed.Retransmits = &count
	req.Result = &changed
	if _, err := m.Mac(claim.Token, req); err == nil {
		t.Fatal("不一致摘要被接受")
	}
	view, _ := m.Get(task.ID)
	if view.Protocol != "UDP" || view.TCP.Result.Peer != "" || view.TCP.Result.Port != 0 {
		t.Fatal("阶段推进或公开字段错误")
	}
	if _, _, err := m.Create("node"); err == nil {
		t.Fatal("允许冷却中创建")
	}
}
func TestFailedTCPAllowsUDPAndCancellationWaitsForCleanup(t *testing.T) {
	m, task, claim := setup(t)
	m.Worker(speedtest.WorkerRequest{NodeID: "node", TaskID: task.ID, Event: "poll"})
	fail := speedtest.WorkerRequest{NodeID: "node", TaskID: task.ID, Protocol: "TCP", Event: "failed", Error: "endpoint_failed"}
	if _, err := m.Worker(fail); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Worker(fail); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Mac(claim.Token, speedtest.MacRequest{TaskID: task.ID, Protocol: "TCP", Event: "fail", Error: "client_failed"}); err != nil {
		t.Fatal(err)
	}
	phase := ready(t, m, task.ID, "UDP")
	req := speedtest.MacRequest{TaskID: task.ID, Protocol: "UDP", Event: "result", Result: sample("UDP", phase)}
	if _, err := m.Mac(claim.Token, req); err != nil {
		t.Fatal(err)
	}
	view, _ := m.Get(task.ID)
	if terminal(view.State) {
		t.Fatal("未清理便声称完成")
	}
	if _, err := m.Worker(speedtest.WorkerRequest{NodeID: "node", TaskID: task.ID, Protocol: "UDP", Event: "finished"}); err != nil {
		t.Fatal(err)
	}
	view, _ = m.Get(task.ID)
	if view.State != "partial" {
		t.Fatal(view.State)
	}
	if _, err := m.Mac(claim.Token, req); err != nil {
		t.Fatal("最终结果响应丢失无法重传", err)
	}
	m, task, _ = setup(t)
	ready(t, m, task.ID, "TCP")
	view, _ = m.Cancel(task.ID)
	if view.State != "cancelling" {
		t.Fatal("未等待节点清理")
	}
	m.Worker(speedtest.WorkerRequest{NodeID: "node", TaskID: task.ID, Protocol: "TCP", Event: "finished", Error: "endpoint_failed"})
	view, _ = m.Get(task.ID)
	if view.State != "cancelled" {
		t.Fatal(view.State)
	}
}
func TestHTTPAuthorizationAndReplay(t *testing.T) {
	m := New([]Node{{ID: "node", Secret: strings.Repeat("a", 64)}})
	h := NewHandler(m, "https://probe.example", strings.Repeat("b", 64), "")
	admin := httptest.NewRequest("POST", "https://probe.example/api/admin/v1/speedtest/tasks", strings.NewReader(`{"node_id":"node"}`))
	admin.Header.Set("Content-Type", "application/json")
	admin.Header.Set("X-TinyProbe-Admin", h.AdminToken)
	admin.Header.Set("Origin", "https://other.example")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, admin)
	if rec.Code != 403 {
		t.Fatal("跨站管理写入未阻止")
	}
	data, _ := json.Marshal(speedtest.WorkerRequest{NodeID: "node", Event: "poll"})
	stamp := strconv.FormatInt(time.Now().Unix(), 10)
	nonce, _ := RandomToken()
	request := func() int {
		r := httptest.NewRequest("POST", speedtest.WorkerPath, bytes.NewReader(data))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-TinyProbe-Time", stamp)
		r.Header.Set("X-TinyProbe-Nonce", nonce)
		r.Header.Set("X-TinyProbe-Signature", speedtest.WorkerSignature(m.Nodes[0].Secret, stamp, nonce, data))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if request() != 200 || request() != 403 {
		t.Fatal("worker 签名或重放保护失败")
	}
	m.Active = func(string) bool { return false }
	nonce, _ = RandomToken()
	if request() != 403 {
		t.Fatal("撤销节点仍可轮询")
	}
}
func TestRealHTTPSWorkerMacTaskChain(t *testing.T) {
	if os.Getenv("TINYPROBE_IPERF_INTEGRATION") != "1" {
		t.Skip("显式开启真实 loopback iperf 验证")
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	root := t.TempDir()
	workerTemp := filepath.Join(root, "worker")
	macTemp := filepath.Join(root, "mac")
	os.Mkdir(workerTemp, 0700)
	os.Mkdir(macTemp, 0700)
	secret := strings.Repeat("a", 64)
	m := New([]Node{{ID: "node", DisplayName: "隔离测速节点", Address: "127.0.0.1", Port: port, Secret: secret}})
	h := NewHandler(m, "", strings.Repeat("b", 64), "")
	var dropped atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 模拟服务端已处理 finished，但执行者没收到应答。
		if r.URL.Path == speedtest.WorkerPath {
			b, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(b))
			var req speedtest.WorkerRequest
			json.Unmarshal(b, &req)
			if req.Event == "finished" && req.Protocol == "TCP" && !dropped.Swap(true) {
				record := httptest.NewRecorder()
				h.ServeHTTP(record, r)
				if record.Code != 200 {
					t.Errorf("丢包注入前处理失败 %d", record.Code)
				}
				panic(http.ErrAbortHandler)
			}
		}
		h.ServeHTTP(w, r)
	}))
	defer server.Close()
	h.Origin = server.URL
	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- speedtest.RunWorker(ctx, speedtest.WorkerConfig{Hub: server.URL, NodeID: "node", Secret: secret, Executable: "/opt/homebrew/bin/iperf3", Address: "127.0.0.1", Port: port, StateFile: filepath.Join(root, "state.json"), TempRoot: workerTemp, HTTPClient: server.Client()})
	}()
	var task speedtest.TaskView
	var code string
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		task, code, err = m.Create("node")
		if err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatal("worker 未上线", err)
	}
	device := "lo"
	if runtime.GOOS == "darwin" {
		device = "lo0"
	}
	result, err := speedtest.RunMac(ctx, speedtest.MacConfig{Hub: server.URL, Executable: "/opt/homebrew/bin/iperf3", TempRoot: macTemp, HTTPClient: server.Client(), PhaseError: func(protocol string, err error) { t.Logf("%s执行失败（固定错误）: %v", protocol, err) }}, code, device)
	if err != nil {
		view, _ := m.Get(task.ID)
		t.Fatalf("真实链路失败 %v，state=%s TCP=%s/%s UDP=%s/%s", err, view.State, view.TCP.State, view.TCP.Error, view.UDP.State, view.UDP.Error)
	}
	if result.State != "complete" || result.TCP.Result == nil || result.UDP.Result == nil {
		t.Fatalf("没有真实双协议结果: %+v", result)
	}
	t.Logf("HTTPS任务链通过：TCP %.2f Mbps / %d bytes；UDP %.2f Mbps / %d bytes；finished 响应丢失=%t", result.TCP.Result.ReceivedMbps, result.TCP.Result.ReceivedBytes, result.UDP.Result.ReceivedMbps, result.UDP.Result.ReceivedBytes, dropped.Load())
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("worker未退出")
	}
	for _, dir := range []string{workerTemp, macTemp} {
		entries, _ := os.ReadDir(dir)
		if len(entries) != 0 {
			t.Fatal("临时凭据残留")
		}
	}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second)
	if err == nil {
		conn.Close()
		t.Fatal("TCP监听残留")
	}
	udp, err := net.ListenPacket("udp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal("UDP端口未释放", err)
	}
	udp.Close()
}
