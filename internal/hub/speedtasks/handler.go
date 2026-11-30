package speedtasks

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"tinyprobe/internal/speedtest"
)

type Handler struct {
	Manager                        *Manager
	Origin, AdminToken, ReleaseDir string
	mu                             sync.Mutex
	nonces                         map[string]time.Time
	attempts                       int
	window                         time.Time
}

func NewHandler(manager *Manager, origin, token, releaseDir string) *Handler {
	return &Handler{Manager: manager, Origin: origin, AdminToken: token, ReleaseDir: releaseDir, nonces: map[string]time.Time{}}
}
func write(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
func failure(w http.ResponseWriter, err error) {
	status := http.StatusBadRequest
	if errors.Is(err, ErrDenied) {
		status = 403
	} else if errors.Is(err, ErrConflict) {
		status = 409
	}
	write(w, status, map[string]string{"error": err.Error()})
}
func body(r *http.Request, out any) ([]byte, error) {
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || contentType != "application/json" {
		return nil, ErrInvalid
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, 16385))
	if err != nil || len(b) > 16384 {
		return nil, ErrInvalid
	}
	decoder := json.NewDecoder(bytes.NewReader(b))
	decoder.DisallowUnknownFields()
	if decoder.Decode(out) != nil || decoder.Decode(new(any)) != io.EOF {
		return nil, ErrInvalid
	}
	return b, nil
}
func (h *Handler) admin(r *http.Request) bool {
	tokens := r.Header.Values("X-TinyProbe-Admin")
	if len(tokens) != 1 || !validToken(h.AdminToken) || subtle.ConstantTimeCompare([]byte(tokens[0]), []byte(h.AdminToken)) != 1 {
		return false
	}
	return r.Method == "GET" || len(r.Header.Values("Origin")) == 1 && r.Header.Get("Origin") == h.Origin
}
func (h *Handler) workerAuth(r *http.Request, req speedtest.WorkerRequest, b []byte) bool {
	node, ok := h.Manager.node(req.NodeID)
	if !ok {
		return false
	}
	for _, name := range []string{"X-TinyProbe-Time", "X-TinyProbe-Nonce", "X-TinyProbe-Signature"} {
		if len(r.Header.Values(name)) != 1 {
			return false
		}
	}
	stamp := r.Header.Get("X-TinyProbe-Time")
	nonce := r.Header.Get("X-TinyProbe-Nonce")
	sig := r.Header.Get("X-TinyProbe-Signature")
	unix, err := strconv.ParseInt(stamp, 10, 64)
	now := h.Manager.now()
	if err != nil || now.Sub(time.Unix(unix, 0)) > 30*time.Second || time.Unix(unix, 0).Sub(now) > 30*time.Second || !validToken(nonce) || !validToken(sig) {
		return false
	}
	expected := speedtest.WorkerSignature(node.Secret, stamp, nonce, b)
	if subtle.ConstantTimeCompare([]byte(sig), []byte(expected)) != 1 {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for key, until := range h.nonces {
		if !now.Before(until) {
			delete(h.nonces, key)
		}
	}
	key := node.ID + ":" + nonce
	if _, ok := h.nonces[key]; ok || len(h.nonces) >= 4096 {
		return false
	}
	h.nonces[key] = now.Add(time.Minute)
	return true
}
func (h *Handler) claimAllowed() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.Manager.now()
	if now.Sub(h.window) >= time.Minute {
		h.window = now
		h.attempts = 0
	}
	h.attempts++
	return h.attempts <= 30
}
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
	if strings.HasPrefix(r.URL.Path, "/speedtest/v1/") {
		h.download(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/admin/v1/speedtest/") {
		if !h.admin(r) {
			failure(w, ErrDenied)
			return
		}
		h.serveAdmin(w, r)
		return
	}
	if r.Method != "POST" {
		w.WriteHeader(405)
		return
	}
	switch r.URL.Path {
	case speedtest.ClaimPath:
		if r.Header.Get("Origin") != "" {
			failure(w, ErrDenied)
			return
		}
		if !h.claimAllowed() {
			write(w, 429, map[string]string{"error": "接入请求过多，请稍后再试"})
			return
		}
		var req speedtest.ClaimRequest
		if _, err := body(r, &req); err != nil {
			failure(w, err)
			return
		}
		reply, err := h.Manager.Claim(req)
		if err != nil {
			failure(w, err)
			return
		}
		write(w, 200, reply)
	case speedtest.MacPath:
		auth := r.Header.Values("Authorization")
		if len(auth) != 1 || !strings.HasPrefix(auth[0], "Bearer ") || r.Header.Get("Origin") != "" {
			failure(w, ErrDenied)
			return
		}
		var req speedtest.MacRequest
		if _, err := body(r, &req); err != nil {
			failure(w, err)
			return
		}
		reply, err := h.Manager.Mac(strings.TrimPrefix(auth[0], "Bearer "), req)
		if err != nil {
			failure(w, err)
			return
		}
		write(w, 200, reply)
	case speedtest.WorkerPath:
		var req speedtest.WorkerRequest
		b, err := body(r, &req)
		if err != nil {
			failure(w, err)
			return
		}
		if !h.workerAuth(r, req, b) {
			failure(w, ErrDenied)
			return
		}
		reply, err := h.Manager.Worker(req)
		if err != nil {
			failure(w, err)
			return
		}
		write(w, 200, reply)
	default:
		http.NotFound(w, r)
	}
}
func (h *Handler) serveAdmin(w http.ResponseWriter, r *http.Request) {
	const prefix = "/api/admin/v1/speedtest/"
	tail := strings.TrimPrefix(r.URL.Path, prefix)
	switch {
	case r.Method == "GET" && tail == "nodes":
		write(w, 200, map[string]any{"nodes": h.Manager.NodeViews()})
	case r.Method == "POST" && tail == "tasks":
		var req struct {
			NodeID     string `json:"node_id"`
			TargetMbps int    `json:"target_mbps"`
			TCPOnly    bool   `json:"tcp_only"`
		}
		if _, err := body(r, &req); err != nil {
			failure(w, err)
			return
		}
		option := TaskOptions{TargetMbps: req.TargetMbps, TCPOnly: req.TCPOnly}
		if option.TargetMbps == 0 && !option.TCPOnly {
			option.TargetMbps = 10
		}
		view, code, err := h.Manager.Create(req.NodeID, option)
		if err != nil {
			failure(w, err)
			return
		}
		command := "curl --proto '=https' --tlsv1.2 -fsS " + h.Origin + "/speedtest/v1/run-mac.sh | bash"
		write(w, 200, map[string]any{"task": view, "code": code, "command": command})
	case strings.HasPrefix(tail, "tasks/"):
		parts := strings.Split(strings.TrimPrefix(tail, "tasks/"), "/")
		var view speedtest.TaskView
		var err error
		if len(parts) == 1 && r.Method == "GET" {
			view, err = h.Manager.Get(parts[0])
		} else if len(parts) == 2 && parts[1] == "cancel" && r.Method == "POST" {
			var req struct{}
			if _, err = body(r, &req); err != nil {
				failure(w, err)
				return
			}
			view, err = h.Manager.Cancel(parts[0])
		} else {
			http.NotFound(w, r)
			return
		}
		if errors.Is(err, ErrDenied) {
			write(w, 404, map[string]string{"error": "任务已失效，Hub 可能已重启；请返回重新创建"})
			return
		}
		if err != nil {
			failure(w, err)
			return
		}
		write(w, 200, view)
	default:
		http.NotFound(w, r)
	}
}
func (h *Handler) download(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/speedtest/v1/")
	switch name {
	case "run-mac.sh", "tinyprobe-speedtest-darwin-arm64", "tinyprobe-speedtest-darwin-amd64":
	default:
		http.NotFound(w, r)
		return
	}
	if r.Method != "GET" && r.Method != "HEAD" {
		w.WriteHeader(405)
		return
	}
	path := filepath.Join(h.ReleaseDir, name)
	info, err := os.Lstat(path)
	if h.ReleaseDir == "" || err != nil || !info.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	http.ServeFile(w, r, path)
}
