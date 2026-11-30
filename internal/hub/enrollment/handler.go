// Package enrollment exposes only node registration, not remote tasks or config changes.
package enrollment

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"tinyprobe/internal/hub/capacity"
	"tinyprobe/internal/hub/storage"
)

type Target struct {
	ID      string `json:"id"`
	Address string `json:"address"`
}
type Options struct {
	MaxNodes        int
	PublicURL       string
	HubURL          string
	CAPEM           string
	ManagementToken string
	ReleaseDir      string
	StaticIDs       map[string]bool
	Targets         []Target
	V2              *Release
}
type Release struct{ HubURL, CAPEM, Directory, TrafficDirectory, RoutesDirectory string }
type Handler struct {
	Store     *storage.Store
	Options   Options
	Now       func() time.Time
	mu        sync.Mutex
	window    time.Time
	attempts  int
	downloads chan struct{}
}

func New(store *storage.Store, options Options) *Handler {
	return &Handler{Store: store, Options: options, Now: time.Now, downloads: make(chan struct{}, 2)}
}
func (h *Handler) currentTime() time.Time {
	if h.Now != nil {
		return h.Now().UTC()
	}
	return time.Now().UTC()
}
func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
func failure(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}
func decode(r *http.Request, out any) bool {
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || contentType != "application/json" {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 2049))
	if err != nil || len(body) > 2048 {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if decoder.Decode(out) != nil {
		return false
	}
	return errors.Is(decoder.Decode(new(any)), io.EOF)
}
func (h *Handler) admin(r *http.Request) bool {
	values := r.Header.Values("X-TinyProbe-Admin")
	if len(h.Options.ManagementToken) != 64 || len(values) != 1 || subtle.ConstantTimeCompare([]byte(values[0]), []byte(h.Options.ManagementToken)) != 1 {
		return false
	}
	if r.Method == http.MethodGet {
		return true
	}
	origins := r.Header.Values("Origin")
	return len(origins) == 1 && origins[0] == h.Options.PublicURL
}
func (h *Handler) redeemAllowed() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.currentTime()
	if now.Sub(h.window) >= time.Minute {
		h.window = now
		h.attempts = 0
	}
	if h.attempts >= 30 {
		return false
	}
	h.attempts++
	return true
}
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
	if strings.HasPrefix(r.URL.Path, "/api/admin/v1/") {
		if !h.admin(r) {
			failure(w, 403, "management authorization required")
			return
		}
		h.serveAdmin(w, r)
		return
	}
	if r.URL.Path == "/api/enroll/v1/redeem" || r.URL.Path == "/api/enroll/v2/redeem" && h.Options.V2 != nil {
		if r.Method != http.MethodPost {
			failure(w, 405, "POST required")
			return
		}
		if !h.redeemAllowed() {
			w.Header().Set("Retry-After", "60")
			failure(w, 429, "try again later")
			return
		}
		var claim struct {
			Code   string `json:"code"`
			Secret string `json:"secret"`
			Nonce  string `json:"nonce"`
		}
		if !decode(r, &claim) {
			failure(w, 400, "invalid enrollment request")
			return
		}
		reg, err := h.Store.RedeemInvitation(r.Context(), claim.Code, claim.Secret, claim.Nonce, h.Options.StaticIDs, h.Options.MaxNodes, h.currentTime())
		if errors.Is(err, storage.ErrEnrollmentCapacity) {
			failure(w, 409, "node capacity reached")
			return
		}
		if errors.Is(err, storage.ErrEnrollmentUnclaimed) {
			writeJSON(w, 403, map[string]string{"error": "code unavailable; installation has no registered identity", "reason": "unclaimed_installation"})
			return
		}
		if errors.Is(err, storage.ErrEnrollmentDenied) {
			failure(w, 403, "code invalid, expired, used by another installation, or revoked")
			return
		}
		if err != nil {
			failure(w, 503, "enrollment unavailable")
			return
		}
		hubURL, ca := h.Options.HubURL, h.Options.CAPEM
		if r.URL.Path == "/api/enroll/v2/redeem" {
			hubURL, ca = h.Options.V2.HubURL, h.Options.V2.CAPEM
		}
		writeJSON(w, 200, struct {
			AgentID    string     `json:"agent_id"`
			KeyID      string     `json:"key_id"`
			HubURL     string     `json:"hub_url"`
			CAPEM      string     `json:"ca_pem"`
			Targets    []Target   `json:"targets"`
			LastSeenAt *time.Time `json:"last_seen_at"`
		}{reg.AgentID, reg.KeyID, hubURL, ca, h.Options.Targets, reg.LastSeenAt})
		return
	}
	if r.URL.Path == "/install.sh" || r.URL.Path == "/install-v2.sh" || strings.HasPrefix(r.URL.Path, "/releases/") {
		h.serveRelease(w, r)
		return
	}
	http.NotFound(w, r)
}
func (h *Handler) serveAdmin(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/admin/v1/nodes":
		regs, err := h.Store.Registrations(r.Context())
		if err != nil {
			failure(w, 503, "nodes unavailable")
			return
		}
		limit, err := capacity.Resolve(h.Options.MaxNodes)
		if err != nil {
			failure(w, 503, "invalid node capacity configuration")
			return
		}
		writeJSON(w, 200, map[string]any{"nodes": regs, "static_count": h.staticCount(), "max_active": limit, "install_command": h.InstallCommand(), "rejoin_command": h.RejoinCommand()})
	case r.Method == http.MethodPost && r.URL.Path == "/api/admin/v1/invites":
		var request struct {
			Name string `json:"name"`
		}
		if !decode(r, &request) {
			failure(w, 400, "invalid request")
			return
		}
		invite, err := h.Store.CreateInvitation(r.Context(), request.Name, h.currentTime())
		if errors.Is(err, storage.ErrEnrollmentDenied) {
			failure(w, 400, "name must be 1-64 characters without surrounding whitespace or control characters")
			return
		}
		if errors.Is(err, storage.ErrEnrollmentCapacity) {
			failure(w, 409, "too many pending invitations; wait for expiry")
			return
		}
		if err != nil {
			failure(w, 503, "invitation unavailable")
			return
		}
		writeJSON(w, 201, invite)
	case r.Method == http.MethodPost && r.URL.Path == "/api/admin/v1/revoke":
		var request struct {
			AgentID string `json:"agent_id"`
		}
		if !decode(r, &request) {
			failure(w, 400, "invalid request")
			return
		}
		if _, reserved := h.Options.StaticIDs[request.AgentID]; reserved {
			failure(w, 403, "static nodes are managed in local configuration")
			return
		}
		err := h.Store.RevokeRegistration(r.Context(), request.AgentID, h.currentTime())
		if errors.Is(err, storage.ErrEnrollmentDenied) {
			failure(w, 404, "node not found")
			return
		}
		if err != nil {
			failure(w, 503, "revocation unavailable")
			return
		}
		writeJSON(w, 200, map[string]bool{"revoked": true})
	default:
		failure(w, 404, "endpoint not found")
	}
}
func (h *Handler) InstallCommand() string {
	// PublicURL is validated in config; no invitation or long-term secret in argv/history.
	path := "/install.sh"
	if h.Options.V2 != nil {
		path = "/install-v2.sh"
		if h.Options.V2.TrafficDirectory != "" {
			path = trafficReleasePrefix + "install.sh"
		}
		if h.Options.V2.RoutesDirectory != "" {
			path = routesReleasePrefix + "install.sh"
		}
	}
	install := `bash "$d/install.sh" '` + h.Options.PublicURL + `'`
	return `(d=$(mktemp -d) && trap 'rm -f "$d/install.sh"; rmdir "$d"' EXIT && curl --proto '=https' --tlsv1.2 -fsS --max-time 30 '` + h.Options.PublicURL + path + `' -o "$d/install.sh" && { if [ "$(id -u)" = 0 ]; then ` + install + `; elif command -v sudo >/dev/null 2>&1; then sudo ` + install + `; else echo '请以 root 登录后执行此命令。' >&2; exit 1; fi; })`
}

func (h *Handler) RejoinCommand() string {
	// The target origin is fixed by the Hub config; only the short-lived invite
	// code is entered interactively on the existing Agent.
	url := h.Options.PublicURL + "/agent-rejoin/v1/rejoin.sh"
	return `(set -o pipefail; curl --proto '=https' --tlsv1.2 -fsS --max-time 90 '` + url + `' | { if [ "$(id -u)" = 0 ]; then bash -s -- --new; elif command -v sudo >/dev/null 2>&1; then sudo bash -s -- --new; else echo '请以 root 登录后执行此命令。' >&2; exit 1; fi; })`
}
func (h *Handler) staticCount() int {
	count := 0
	for _, active := range h.Options.StaticIDs {
		if active {
			count++
		}
	}
	return count
}

const routesReleasePrefix = "/releases/v2/routes-20261128/"
const trafficReleasePrefix = "/releases/v2/traffic-20261128/"

func (h *Handler) serveRelease(w http.ResponseWriter, r *http.Request) {
	allowed := map[string]string{"/install.sh": "install.sh"}
	directory := h.Options.ReleaseDir
	prefix := "/releases/v1/"
	if h.Options.V2 != nil && (r.URL.Path == "/install-v2.sh" || strings.HasPrefix(r.URL.Path, "/releases/v2/")) {
		directory = h.Options.V2.Directory
		allowed = map[string]string{"/install-v2.sh": "install.sh"}
		prefix = "/releases/v2/"
		if strings.HasPrefix(r.URL.Path, trafficReleasePrefix) && h.Options.V2.TrafficDirectory != "" {
			directory = h.Options.V2.TrafficDirectory
			prefix = trafficReleasePrefix
			allowed = map[string]string{prefix + "install.sh": "install.sh"}
		} else if strings.HasPrefix(r.URL.Path, routesReleasePrefix) && h.Options.V2.RoutesDirectory != "" {
			directory = h.Options.V2.RoutesDirectory
			prefix = routesReleasePrefix
			allowed = map[string]string{prefix + "install.sh": "install.sh"}
		}
	}
	for _, name := range []string{"agent-linux-amd64", "agent-linux-arm64", "manifest.json", "install.py", "tinyprobe-agent.service", "THIRD_PARTY_NOTICES"} {
		allowed[prefix+name] = name
	}
	name, ok := allowed[r.URL.Path]
	if !ok || r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.NotFound(w, r)
		return
	}
	select {
	case h.downloads <- struct{}{}:
		defer func() { <-h.downloads }()
	default:
		failure(w, 429, "download busy; retry later")
		return
	}
	path := filepath.Join(directory, name)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(2 * time.Minute))
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeFile(w, r, path)
}
func (h *Handler) ValidateRegistry(ctx context.Context) error {
	limit, err := capacity.Resolve(h.Options.MaxNodes)
	if err != nil {
		return err
	}
	regs, err := h.Store.Registrations(ctx)
	if err != nil {
		return err
	}
	active := h.staticCount()
	for _, r := range regs {
		if _, collision := h.Options.StaticIDs[r.AgentID]; collision {
			return errors.New("static and registered node identity collision")
		}
		if !r.Revoked {
			active++
		}
	}
	if active > limit {
		return storage.ErrEnrollmentCapacity
	}
	return nil
}
