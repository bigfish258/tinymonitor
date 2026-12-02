package dashboard

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"tinyprobe/internal/hub/storage"
	"tinyprobe/internal/hub/webauth"
	"tinyprobe/internal/protocol"
)

func TestTrafficAPIIsIndependentOfTargetsAndKeepsMissingValues(t *testing.T) {
	store, err := storage.Open(filepath.Join(t.TempDir(), "traffic.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Date(2026, 10, 21, 4, 0, 0, 0, time.UTC)
	for index, id := range []string{"current", "legacy"} {
		for sample := 0; sample < 2; sample++ {
			at := now.Add(time.Duration(sample-1) * 15 * time.Second)
			value := protocol.SystemSample{ObservedAt: at, MemoryTotalBytes: 1024, DiskTotalBytes: 1024}
			if index == 0 {
				value.Traffic = &protocol.TrafficObservation{Status: "ok", Interface: "eth0", IfIndex: 2, BootID: "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", RXBytes: uint64(100 + sample*300), TXBytes: uint64(500 + sample*600)}
			}
			batch := protocol.Batch{SchemaVersion: protocol.SchemaVersion, AgentID: id, BatchID: id + at.Format("150405"), GeneratedAt: at, AgentVersion: "test", ConfigDigest: strings.Repeat("a", 64), SystemSamples: []protocol.SystemSample{value}}
			if _, err := store.AcceptBatch(context.Background(), batch, at); err != nil {
				t.Fatal(err)
			}
		}
	}
	handler := NewHandler(store, func() time.Time { return now })
	for _, target := range []string{"chongqing-unicom", "public-dns"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/ui/v1/nodes/current/traffic?days=7&target="+target, nil))
		if rec.Code != 200 {
			t.Fatalf("%d %s", rec.Code, rec.Body.String())
		}
		var report storage.TrafficReport
		if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil {
			t.Fatal(err)
		}
		if len(report.Days) != 7 || report.Timezone != "Asia/Shanghai" || report.Interface != "eth0" {
			t.Fatalf("unexpected report: %+v", report)
		}
		day := report.Days[6]
		if day.RXBytes == nil || day.TXBytes == nil || *day.RXBytes != 300 || *day.TXBytes != 600 {
			t.Fatalf("wrong daily count: %+v", day)
		}
		if report.Days[0].RXBytes != nil || report.Days[0].TXBytes != nil {
			t.Fatal("missing history became zero")
		}
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/ui/v1/traffic?days=1", nil))
	var result struct {
		Nodes []storage.TrafficReport `json:"nodes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || rec.Code != 200 || len(result.Nodes) != 2 {
		t.Fatalf("overview: %d %s %v", rec.Code, rec.Body.String(), err)
	}
	for _, report := range result.Nodes {
		if report.NodeID == "legacy" && report.Status != "upgrade_required" {
			t.Fatalf("legacy status: %+v", report)
		}
	}
	for _, item := range []struct {
		path   string
		status int
	}{
		{"/api/ui/v1/traffic?days=7", 400}, {"/api/ui/v1/nodes/current/traffic?days=2", 400}, {"/api/ui/v1/nodes/missing/traffic?days=7", 404}, {"/api/ui/v1/nodes/bad!/traffic?days=7", 400},
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, item.path, nil))
		if rec.Code != item.status {
			t.Errorf("%s: %d %s", item.path, rec.Code, rec.Body.String())
		}
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, "/api/ui/v1/traffic?days=1", nil))
	if rec.Code != 200 || rec.Body.Len() != 0 {
		t.Fatal("HEAD should be bodyless")
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/ui/v1/traffic?days=1", nil))
	if rec.Code != 405 {
		t.Fatal("traffic API accepted a mutation")
	}
}

func TestTrafficCycleRequiresSessionAndSameOrigin(t *testing.T) {
	dir := t.TempDir()
	database := filepath.Join(dir, "traffic.db")
	store, err := storage.Open(database)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Date(2026, 12, 2, 5, 0, 0, 0, time.UTC)
	for _, id := range []string{"example-a", "example-b"} {
		batch := protocol.Batch{SchemaVersion: protocol.SchemaVersion, AgentID: id, BatchID: "seed", GeneratedAt: now,
			AgentVersion: "test", ConfigDigest: strings.Repeat("a", 64),
			SystemSamples: []protocol.SystemSample{{ObservedAt: now, MemoryTotalBytes: 1, DiskTotalBytes: 1}}}
		if _, err := store.AcceptBatch(context.Background(), batch, now); err != nil {
			t.Fatal(err)
		}
	}
	hash, err := bcrypt.GenerateFromPassword([]byte("example-local"), 10)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "password")
	if err := os.WriteFile(file, append([]byte("example:"), hash...), 0o600); err != nil {
		t.Fatal(err)
	}
	const origin = "https://panel.example"
	auth, err := webauth.New(origin, file)
	if err != nil {
		t.Fatal(err)
	}
	const path = "/api/admin/v1/traffic-cycle/"
	const overviewPath = "/api/ui/v1/traffic?days=1"
	mux := http.NewServeMux()
	dashboard := NewHandler(store, func() time.Time { return now })
	mux.HandleFunc(path, dashboard.ServeTrafficCycle)
	mux.HandleFunc("/api/ui/v1/traffic", dashboard.ServeOverviewTrafficWithCycles)
	handler := auth.Wrap(mux)
	call := func(method, url, requestOrigin, body string, cookie *http.Cookie, status int) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, url, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if requestOrigin != "" {
			req.Header.Set("Origin", requestOrigin)
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		handler.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("%s %s returned %d, want %d (%s)", method, url, rec.Code, status, rec.Body)
		}
		return rec
	}
	const body = `{"reset_day":31,"reset_time":"06:17","direction":"tx","quota":{"value":"1.5","unit":"TB"}}`
	call(http.MethodGet, path+"example-a", "", "", nil, http.StatusUnauthorized)
	call(http.MethodGet, overviewPath, "", "", nil, http.StatusUnauthorized)
	call(http.MethodPut, path+"example-a", origin, body, nil, http.StatusUnauthorized)
	login := call(http.MethodPost, "/api/auth/login", origin, `{"username":"example","password":"example-local"}`, nil, http.StatusNoContent)
	cookie := login.Result().Cookies()[0]
	call(http.MethodPut, path+"example-a", "https://elsewhere.example", body, cookie, http.StatusForbidden)
	call(http.MethodPut, path+"example-a", origin, strings.Replace(body, `"tx"`, `"no"`, 1), cookie, http.StatusBadRequest)
	call(http.MethodPut, path+"example-a", origin, body+` {}`, cookie, http.StatusBadRequest)
	read := func(node string) storage.TrafficCycleReport {
		t.Helper()
		rec := call(http.MethodGet, path+node, "", "", cookie, http.StatusOK)
		var report storage.TrafficCycleReport
		if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil {
			t.Fatal(err)
		}
		return report
	}
	if report := read("example-a"); report.State != "unconfigured" {
		t.Fatalf("failed writes saved settings: %+v", report)
	}
	call(http.MethodPut, path+"example-a", origin, body, cookie, http.StatusOK)
	if report := read("example-a"); report.State != "waiting" || report.UsedBytes != nil || report.RemainingBytes != nil ||
		report.Settings == nil || report.Settings.Quota == nil || report.Settings.Quota.Value != "1.5" ||
		report.ResetAt == nil || report.ResetAt.Format(time.RFC3339) != "2026-12-31T06:17:00+08:00" {
		t.Fatalf("did not read settings back: %+v", report)
	}
	if report := read("example-b"); report.State != "unconfigured" {
		t.Fatalf("wrote to wrong node: %+v", report)
	}

	ctx := context.Background()
	addCounters := func(id string, at time.Time, rx, tx uint64) {
		t.Helper()
		batch := protocol.Batch{SchemaVersion: protocol.SchemaVersion, AgentID: id, BatchID: at.Format("20060102T150405"), GeneratedAt: at,
			AgentVersion: "test", ConfigDigest: strings.Repeat("a", 64),
			SystemSamples: []protocol.SystemSample{{ObservedAt: at, MemoryTotalBytes: 1, DiskTotalBytes: 1,
				Traffic: &protocol.TrafficObservation{Status: "ok", Interface: "eth0", IfIndex: 2,
					BootID: "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", RXBytes: rx, TXBytes: tx}}}}
		if _, err := store.AcceptBatch(ctx, batch, at); err != nil {
			t.Fatal(err)
		}
	}
	addCounters("example-a", now.Add(15*time.Second), 100, 200)
	addCounters("example-a", now.Add(30*time.Second), 300, 600)
	beforeReset := now.Add(-15 * time.Second)
	addCounters("example-complete", beforeReset, 0, 0)
	full := storage.TrafficCycleSettings{ResetDay: 2, ResetTime: "13:00", Direction: "both",
		Quota: &storage.TrafficCycleQuota{Value: "1", Unit: "GB"}}
	if _, err := store.SaveTrafficCycle(ctx, "example-complete", beforeReset, full); err != nil {
		t.Fatal(err)
	}
	addCounters("example-complete", now.Add(15*time.Second), 1000, 2000)
	addCounters("example-revoked", now.Add(15*time.Second), 0, 0)
	now = now.Add(45 * time.Second)
	db, err := sql.Open("sqlite", database)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO registered_agents VALUES('example-revoked','revoked-key','example-revoked','test','nonce',1,2)`); err != nil {
		t.Fatal(err)
	}

	readOverview := func(rec *httptest.ResponseRecorder) map[string]storage.TrafficCycleReport {
		t.Helper()
		var result struct {
			GeneratedAt time.Time                             `json:"generated_at"`
			Nodes       []storage.TrafficReport               `json:"nodes"`
			Cycles      map[string]storage.TrafficCycleReport `json:"cycles"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || !result.GeneratedAt.Equal(now) || len(result.Nodes) != 3 ||
			result.Nodes[0].NodeID != "example-a" || len(result.Nodes[0].Days) != 1 ||
			result.Nodes[0].Days[0].TXBytes == nil || *result.Nodes[0].Days[0].TXBytes != 400 {
			t.Fatalf("overview daily data: %+v (%v)", result, err)
		}
		return result.Cycles
	}
	cycles := readOverview(call(http.MethodGet, overviewPath, "", "", cookie, http.StatusOK))
	if len(cycles) != 3 {
		t.Fatalf("expected current nodes, got %v", cycles)
	}
	for _, id := range []string{"example-a", "example-b", "example-complete"} {
		if cycle, ok := cycles[id]; !ok || !reflect.DeepEqual(cycle, read(id)) {
			t.Fatalf("%s differs between overview and detail", id)
		}
	}
	if partial := cycles["example-a"]; partial.State != "partial" || partial.UsedBytes == nil || *partial.UsedBytes != 400 || partial.RemainingBytes != nil {
		t.Fatalf("partial overview misreported: %+v", partial)
	}
	if complete := cycles["example-complete"]; complete.State != "complete" || complete.UsedBytes == nil || *complete.UsedBytes != 1500 ||
		complete.RemainingBytes == nil || *complete.RemainingBytes != 999_998_500 {
		t.Fatalf("complete overview misreported: %+v", complete)
	}
	full.Quota = nil
	if _, err := store.SaveTrafficCycle(ctx, "example-complete", now, full); err != nil {
		t.Fatal(err)
	}
	noQuota := readOverview(call(http.MethodGet, overviewPath, "", "", cookie, http.StatusOK))["example-complete"]
	if noQuota.State != "complete" || noQuota.UsedBytes == nil || *noQuota.UsedBytes != 1500 || noQuota.RemainingBytes != nil {
		t.Fatalf("overview without quota misreported: %+v", noQuota)
	}
	legacy := httptest.NewRecorder()
	dashboard.ServeHTTP(legacy, httptest.NewRequest(http.MethodGet, overviewPath, nil))
	if legacy.Code != http.StatusOK || readOverview(legacy) != nil {
		t.Fatal("legacy dashboard exposed cycle plans")
	}
	if _, err := db.Exec(`UPDATE traffic_cycle_settings SET settings_json='invalid' WHERE node_id='example-a'`); err != nil {
		t.Fatal(err)
	}
	if cycles := readOverview(call(http.MethodGet, overviewPath, "", "", cookie, http.StatusOK)); cycles != nil {
		t.Fatalf("unreadable plan returned misleading partial batch: %v", cycles)
	}
}
