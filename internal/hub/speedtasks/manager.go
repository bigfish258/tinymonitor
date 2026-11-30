// Package speedtasks 管理固定的短期测速任务，不接受远程命令。
package speedtasks

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math"
	"regexp"
	"sync"
	"time"

	"tinyprobe/internal/speedtest"
)

var ErrDenied = errors.New("任务不存在、已过期或凭据无效")
var ErrConflict = errors.New("任务状态不允许此操作，或节点正在冷却")
var ErrInvalid = errors.New("测速数据或参数无效")
var safeInterface = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_.-]{0,31}$`)

type Node struct {
	ID, DisplayName, Address, Secret string
	Port                             int
}
type NodeView struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	Enabled     bool   `json:"enabled"`
	Online      bool   `json:"online"`
}
type phaseState struct {
	speedtest.PhaseView
	password, key            string
	started                  time.Time
	dispatched, cleaned      bool
	workerEvent, workerError string
}
type task struct {
	view         speedtest.TaskView
	codeHash     [32]byte
	runID, token string
	tcp, udp     phaseState
	cancelled    bool
}
type Manager struct {
	mu       sync.Mutex
	Nodes    []Node
	Active   func(string) bool
	Now      func() time.Time
	tasks    map[string]*task
	seen     map[string]time.Time
	cooldown map[string]time.Time
}

func New(nodes []Node) *Manager {
	return &Manager{Nodes: nodes, Now: time.Now, tasks: map[string]*task{}, seen: map[string]time.Time{}, cooldown: map[string]time.Time{}}
}
func RandomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
func (m *Manager) now() time.Time         { return m.Now().UTC() }
func (m *Manager) enabled(id string) bool { return m.Active == nil || m.Active(id) }
func (m *Manager) node(id string) (Node, bool) {
	for _, n := range m.Nodes {
		if n.ID == id {
			return n, true
		}
	}
	return Node{}, false
}
func terminal(state string) bool {
	switch state {
	case "complete", "partial", "failed", "cancelled", "expired":
		return true
	}
	return false
}
func (t *task) phase() *phaseState {
	if t.view.Protocol == "UDP" {
		return &t.udp
	}
	return &t.tcp
}
func (m *Manager) sweep() {
	now := m.now()
	for id, t := range m.tasks {
		if now.Sub(t.view.CreatedAt) > 30*time.Minute && terminal(t.view.State) {
			delete(m.tasks, id)
			continue
		}
		if terminal(t.view.State) {
			continue
		}
		if !m.enabled(t.view.NodeID) {
			t.cancelled = true
			t.view.State = "cancelling"
		}
		if !now.Before(t.view.ExpiresAt) {
			t.view.State = "expired"
			t.cancelled = true
			continue
		}
		p := t.phase()
		if !p.started.IsZero() && now.Sub(p.started) > speedtest.EndpointLifetime+10*time.Second {
			p.State = "failed"
			p.Error = "worker_timeout"
			t.view.State = "failed"
			t.cancelled = true
		}
	}
}
func snapshot(t *task) speedtest.TaskView {
	v := t.view
	v.TCP = t.tcp.PhaseView
	v.UDP = t.udp.PhaseView
	return v
}
func (m *Manager) NodeViews() []NodeView {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sweep()
	views := make([]NodeView, 0, len(m.Nodes))
	now := m.now()
	for _, n := range m.Nodes {
		views = append(views, NodeView{n.ID, n.DisplayName, m.enabled(n.ID), now.Sub(m.seen[n.ID]) < 15*time.Second})
	}
	return views
}

type TaskOptions struct {
	TargetMbps int
	TCPOnly    bool
}

func (m *Manager) Create(nodeID string, options ...TaskOptions) (speedtest.TaskView, string, error) {
	option := TaskOptions{TargetMbps: 10}
	if len(options) > 0 {
		option = options[0]
	}
	if option.TargetMbps < 1 || option.TargetMbps > 500 || (!option.TCPOnly && option.TargetMbps != 10) {
		return speedtest.TaskView{}, "", ErrInvalid
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sweep()
	node, ok := m.node(nodeID)
	now := m.now()
	if !ok || !m.enabled(nodeID) || now.Sub(m.seen[nodeID]) >= 15*time.Second {
		return speedtest.TaskView{}, "", ErrDenied
	}
	if now.Before(m.cooldown[nodeID]) || len(m.tasks) >= 32 {
		return speedtest.TaskView{}, "", ErrConflict
	}
	for _, t := range m.tasks {
		if !terminal(t.view.State) {
			return speedtest.TaskView{}, "", ErrConflict
		}
	}
	id, err := RandomToken()
	if err != nil {
		return speedtest.TaskView{}, "", err
	}
	code, err := RandomToken()
	if err != nil {
		return speedtest.TaskView{}, "", err
	}
	t := &task{view: speedtest.TaskView{ID: id, NodeID: nodeID, DisplayName: node.DisplayName, State: "waiting_mac", Protocol: "TCP", CreatedAt: now, ExpiresAt: now.Add(5 * time.Minute)}, codeHash: sha256.Sum256([]byte(code)), tcp: phaseState{PhaseView: speedtest.PhaseView{State: "pending"}}, udp: phaseState{PhaseView: speedtest.PhaseView{State: "pending"}}}
	m.tasks[id] = t
	t.view.TargetMbps, t.view.TCPOnly = option.TargetMbps, option.TCPOnly
	return snapshot(t), code, nil
}
func (m *Manager) Get(id string) (speedtest.TaskView, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sweep()
	t := m.tasks[id]
	if t == nil {
		return speedtest.TaskView{}, ErrDenied
	}
	return snapshot(t), nil
}
func (m *Manager) Cancel(id string) (speedtest.TaskView, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sweep()
	t := m.tasks[id]
	if t == nil {
		return speedtest.TaskView{}, ErrDenied
	}
	if terminal(t.view.State) {
		return snapshot(t), nil
	}
	t.cancelled = true
	if !t.phase().dispatched || t.phase().cleaned {
		t.view.State = "cancelled"
	} else {
		t.view.State = "cancelling"
	}
	return snapshot(t), nil
}
func validToken(v string) bool { b, err := hex.DecodeString(v); return err == nil && len(b) == 32 }
func clientError(v string) bool {
	return v == "client_failed" || v == "client_timeout" || v == "invalid_result"
}
func (m *Manager) Claim(req speedtest.ClaimRequest) (speedtest.ClaimReply, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sweep()
	if !validToken(req.Code) || !validToken(req.RunID) {
		return speedtest.ClaimReply{}, ErrDenied
	}
	hash := sha256.Sum256([]byte(req.Code))
	for _, t := range m.tasks {
		if terminal(t.view.State) || t.cancelled || subtle.ConstantTimeCompare(hash[:], t.codeHash[:]) != 1 {
			continue
		}
		if t.runID != "" && t.runID != req.RunID {
			return speedtest.ClaimReply{}, ErrDenied
		}
		if t.token == "" {
			token, err := RandomToken()
			if err != nil {
				return speedtest.ClaimReply{}, err
			}
			t.token = token
			t.runID = req.RunID
		}
		return speedtest.ClaimReply{TaskID: t.view.ID, Token: t.token}, nil
	}
	return speedtest.ClaimReply{}, ErrDenied
}
func (m *Manager) Mac(token string, req speedtest.MacRequest) (speedtest.MacReply, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sweep()
	t := m.tasks[req.TaskID]
	if t == nil || !validToken(token) || subtle.ConstantTimeCompare([]byte(token), []byte(t.token)) != 1 {
		return speedtest.MacReply{}, ErrDenied
	}
	if req.Event == "status" {
		return m.macReply(t), nil
	}
	if terminal(t.view.State) || t.cancelled {
		old := &t.tcp
		if req.Protocol == "UDP" {
			old = &t.udp
		}
		if req.Event == "result" && old.State == "complete" && sameResult(old.Result, req.Result) {
			return m.macReply(t), nil
		}
		if old.State == "failed" && req.Event == "fail" && clientError(req.Error) {
			return m.macReply(t), nil
		}
		return speedtest.MacReply{}, ErrConflict
	}
	p := t.phase()
	switch req.Event {
	case "running":
		if req.Protocol != t.view.Protocol || p.State != "ready" && p.State != "running" {
			return speedtest.MacReply{}, ErrConflict
		}
		p.State = "running"
	case "start":
		if !safeInterface.MatchString(req.Interface) {
			return speedtest.MacReply{}, ErrInvalid
		}
		if t.view.State == "waiting_mac" {
			t.view.Interface = req.Interface
			t.view.State = "preparing"
			p.State = "preparing"
		}
		if t.view.Interface != req.Interface {
			return speedtest.MacReply{}, ErrConflict
		}
	case "result", "fail":
		if req.Protocol != t.view.Protocol { // 相同摘要可重传，但不会再次产生测试流量。
			old := &t.tcp
			if req.Protocol == "UDP" {
				old = &t.udp
			}
			if old.State == "complete" && req.Event == "result" && sameResult(old.Result, req.Result) {
				return m.macReply(t), nil
			}
			if old.State == "failed" && req.Error != "cleanup_failed" {
				if req.Event == "fail" && clientError(req.Error) {
					return m.macReply(t), nil
				}
				node, _ := m.node(t.view.NodeID)
				if req.Event == "result" && validResult(req.Result, node, req.Protocol, old.started, m.now(), t.view.TargetMbps) {
					return m.macReply(t), nil
				}
			}
			return speedtest.MacReply{}, ErrConflict
		}
		if p.State != "ready" && p.State != "running" && p.State != "reported" && p.State != "failed" {
			return speedtest.MacReply{}, ErrConflict
		}
		if req.Event == "result" {
			node, _ := m.node(t.view.NodeID)
			if !validResult(req.Result, node, req.Protocol, p.started, m.now(), t.view.TargetMbps) {
				return speedtest.MacReply{}, ErrInvalid
			}
			if p.Result != nil && !sameResult(p.Result, req.Result) {
				return speedtest.MacReply{}, ErrConflict
			}
			result := *req.Result
			result.Peer = ""
			result.Port = 0
			result.Warnings = nil
			p.Result = &result
			p.Error = ""
			p.State = "reported"
		} else {
			if !clientError(req.Error) && req.Error != "cleanup_failed" {
				return speedtest.MacReply{}, ErrInvalid
			}
			if p.Result != nil {
				return speedtest.MacReply{}, ErrConflict
			}
			p.Error = req.Error
			p.State = "failed"
			if req.Error == "cleanup_failed" {
				t.cancelled = true
				t.view.State = "cancelling"
			}
		}
		m.advance(t)
	default:
		return speedtest.MacReply{}, ErrInvalid
	}
	return m.macReply(t), nil
}
func sameResult(a, b *speedtest.Result) bool {
	if a == nil || b == nil {
		return false
	}
	x, y := *a, *b
	x.Peer = ""
	x.Port = 0
	y.Peer = ""
	y.Port = 0
	if len(x.Warnings) == 0 {
		x.Warnings = nil
	}
	if len(y.Warnings) == 0 {
		y.Warnings = nil
	}
	left, _ := json.Marshal(x)
	right, _ := json.Marshal(y)
	return bytes.Equal(left, right)
}
func (m *Manager) macReply(t *task) speedtest.MacReply {
	reply := speedtest.MacReply{Task: snapshot(t)}
	p := t.phase()
	node, _ := m.node(t.view.NodeID)
	if !terminal(t.view.State) && !t.cancelled && p.State == "ready" {
		reply.Phase = &speedtest.Phase{TargetMbps: t.view.TargetMbps, TaskID: t.view.ID, Protocol: t.view.Protocol, Address: node.Address, Port: node.Port, Password: p.password, PublicKey: p.key, ExpiresAt: p.started.Add(speedtest.EndpointLifetime)}
	}
	return reply
}
func (m *Manager) Worker(req speedtest.WorkerRequest) (speedtest.WorkerReply, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sweep()
	node, ok := m.node(req.NodeID)
	if !ok || !m.enabled(req.NodeID) {
		return speedtest.WorkerReply{Cancel: true}, ErrDenied
	}
	m.seen[req.NodeID] = m.now()
	var t *task
	if req.TaskID != "" {
		t = m.tasks[req.TaskID]
		if t == nil || t.view.NodeID != req.NodeID {
			return speedtest.WorkerReply{Cancel: true}, nil
		}
	} else {
		for _, candidate := range m.tasks {
			if candidate.view.NodeID == req.NodeID && !terminal(candidate.view.State) {
				t = candidate
				break
			}
		}
	}
	if t == nil {
		return speedtest.WorkerReply{}, nil
	}
	p := t.phase()
	if req.Event != "poll" {
		old := &t.tcp
		if req.Protocol == "UDP" {
			old = &t.udp
		}
		if (req.Protocol == "TCP" || req.Protocol == "UDP") && old.workerEvent == req.Event && old.workerError == req.Error && (req.Event == "finished" || req.Event == "failed") {
			return speedtest.WorkerReply{Cancel: t.cancelled || terminal(t.view.State)}, nil
		}
		if req.Protocol != t.view.Protocol || !p.dispatched {
			return speedtest.WorkerReply{}, ErrConflict
		}
		switch req.Event {
		case "ready":
			if !validPublicKey(req.PublicKey) {
				return speedtest.WorkerReply{}, ErrInvalid
			}
			if !t.cancelled && !terminal(t.view.State) && p.State == "preparing" {
				p.key = req.PublicKey
				p.State = "ready"
				t.view.State = "running"
			}
		case "finished", "failed":
			if req.Error != "" && req.Error != "endpoint_failed" && req.Error != "cleanup_failed" {
				return speedtest.WorkerReply{}, ErrInvalid
			}
			if req.Event == "failed" && req.Error == "" {
				return speedtest.WorkerReply{}, ErrInvalid
			}
			p.workerEvent = req.Event
			p.workerError = req.Error
			p.cleaned = req.Error != "cleanup_failed"
			if req.Error != "" {
				p.Error = req.Error
				p.State = "failed"
				p.Result = nil
			}
			if req.Event == "failed" && req.Error == "" {
				return speedtest.WorkerReply{}, ErrInvalid
			}
			if t.cancelled {
				if p.cleaned && t.view.State == "cancelling" {
					t.view.State = "cancelled"
				}
			} else if req.Error == "cleanup_failed" {
				t.view.State = "failed"
				t.cancelled = true
			} else {
				m.advance(t)
			}
		default:
			return speedtest.WorkerReply{}, ErrInvalid
		}
	}
	if t.cancelled || terminal(t.view.State) {
		return speedtest.WorkerReply{Cancel: true}, nil
	}
	p = t.phase()
	if req.Event == "poll" && p.State == "preparing" {
		if !p.dispatched {
			password, err := RandomToken()
			if err != nil {
				return speedtest.WorkerReply{}, err
			}
			p.password = password
			p.started = m.now()
			p.dispatched = true
			m.cooldown[node.ID] = m.now().Add(5 * time.Minute)
		}
		return speedtest.WorkerReply{Phase: &speedtest.Phase{TargetMbps: t.view.TargetMbps, TaskID: t.view.ID, Protocol: t.view.Protocol, Address: node.Address, Port: node.Port, Password: p.password, ExpiresAt: p.started.Add(speedtest.EndpointLifetime)}}, nil
	}
	return speedtest.WorkerReply{}, nil
}
func (m *Manager) advance(t *task) {
	p := t.phase()
	if !p.cleaned || (p.Result == nil && p.Error == "") {
		return
	}
	if p.Result != nil {
		p.State = "complete"
	} else {
		p.State = "failed"
	}
	p.password = ""
	p.key = ""
	if t.view.Protocol == "TCP" {
		if t.view.TCPOnly {
			t.udp.State = "skipped"
			t.view.State = p.State
			return
		}
		t.view.Protocol = "UDP"
		t.udp.State = "preparing"
		t.view.State = "preparing"
		return
	}
	if t.tcp.Result != nil && t.udp.Result != nil {
		t.view.State = "complete"
	} else if t.tcp.Result != nil || t.udp.Result != nil {
		t.view.State = "partial"
	} else {
		t.view.State = "failed"
	}
}
func validPublicKey(value string) bool {
	if len(value) > 4096 {
		return false
	}
	block, rest := pem.Decode([]byte(value))
	if block == nil || len(rest) != 0 {
		return false
	}
	key, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return false
	}
	rsaKey, ok := key.(*rsa.PublicKey)
	return ok && rsaKey.N.BitLen() >= 2048 && rsaKey.N.BitLen() <= 4096
}
func validResult(r *speedtest.Result, n Node, protocol string, start, end time.Time, rates ...int) bool {
	rate := 10
	if len(rates) > 0 {
		rate = speedtest.TargetRate(rates[0])
	}
	versionOK := func(v string) bool { return v == "iperf 3.21" || v == "3.21" }
	if r == nil || r.Protocol != protocol || r.Peer != n.Address || r.Port != n.Port || !versionOK(r.ClientVersion) || !versionOK(r.ServerVersion) || r.ConfiguredSeconds != 10 || r.TargetMbps == nil || *r.TargetMbps != float64(rate) || r.DurationSeconds < 9.5 || r.DurationSeconds > 12 || r.ReceivedBytes <= 0 || r.ReceivedBytes > int64(rate)*1_800_000 || r.ObservedAt == nil || r.ObservedAt.Before(start.Add(-2*time.Second)) || r.ObservedAt.After(end.Add(2*time.Second)) {
		return false
	}
	receivedRate := float64(r.ReceivedBytes) * 8 / r.DurationSeconds / 1e6
	if math.IsNaN(r.ReceivedMbps) || math.IsInf(r.ReceivedMbps, 0) || math.Abs(receivedRate-r.ReceivedMbps) > 0.01 || len(r.Warnings) > 0 {
		return false
	}
	if protocol == "TCP" {
		return r.LossPercent == nil && r.LostPackets == nil && r.Packets == nil && r.JitterMS == nil && (r.Retransmits == nil || *r.Retransmits >= 0)
	}
	if r.Packets == nil || r.LostPackets == nil || r.LossPercent == nil || r.JitterMS == nil || *r.Packets <= 0 || *r.Packets > 50000 || *r.LostPackets < 0 || *r.LostPackets >= *r.Packets || r.ReceivedBytes != (*r.Packets-*r.LostPackets)*1200 || *r.JitterMS < 0 || math.IsNaN(*r.JitterMS) || math.IsInf(*r.JitterMS, 0) {
		return false
	}
	loss := float64(*r.LostPackets) * 100 / float64(*r.Packets)
	return math.Abs(loss-*r.LossPercent) < 0.001 && r.Retransmits == nil
}
