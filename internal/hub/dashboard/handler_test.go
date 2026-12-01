package dashboard

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	hubalert "tinyprobe/internal/hub/alert"
	"tinyprobe/internal/hub/ipinfo"
	"tinyprobe/internal/hub/storage"
	"tinyprobe/internal/protocol"
)

type recordedLookup struct{ ips []string }

func (r *recordedLookup) Lookup(ip string) ipinfo.Info {
	r.ips = append(r.ips, ip)
	return ipinfo.Info{Status: "ready", ASN: 13335}
}

func TestSelectedTargetIsConsistentAcrossHistoryRouteAndLookup(t *testing.T) {
	store, err := storage.Open(filepath.Join(t.TempDir(), "routes.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now().UTC().Truncate(time.Minute)
	batch := protocol.Batch{SchemaVersion: protocol.SchemaVersion, AgentID: "node", BatchID: "targets", GeneratedAt: now, AgentVersion: "test", ConfigDigest: strings.Repeat("a", 64)}
	for i, target := range []string{"chongqing-unicom", "public-dns"} {
		rtt := float64(i+1) * 100
		address := []string{"221.5.203.98", "1.1.1.1"}[i]
		batch.ProbeSamples = append(batch.ProbeSamples, protocol.ProbeSample{TargetID: target, ObservedAt: now.Add(-time.Minute), Method: "icmp", Success: true, RTTMS: &rtt})
		batch.Routes = append(batch.Routes, protocol.RouteSnapshot{TargetID: target, ObservedAt: now, Visibility: "visible", Method: "udp", ResolvedAddress: address, Hops: []protocol.RouteHop{{Number: 1, Address: address, RTTMS: &rtt}}})
	}
	if _, err := store.AcceptBatch(context.Background(), batch, now); err != nil {
		t.Fatal(err)
	}
	if err := store.RollupMinute(context.Background(), now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	clock := now
	handler := NewHandler(store, func() time.Time { return clock })
	lookup := &recordedLookup{}
	handler.IPInfo = lookup
	for _, delay := range []time.Duration{0, 10 * time.Minute} {
		clock = now.Add(delay)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest("GET", "/api/ui/v1/nodes/node?range=1h&target=public-dns", nil))
		var result struct {
			Primary string `json:"primary_target_id"`
			Route   storage.RouteSummary
			History []storage.HistoryPoint
			Node    storage.Summary
			Info    map[string]ipinfo.Info `json:"ip_info"`
		}
		if rec.Code != 200 {
			t.Fatalf("API %d %s", rec.Code, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if result.Primary != "public-dns" || result.Route.TargetID != "public-dns" || len(result.History) != 1 || *result.History[0].CurrentRTTMS != 200 || result.Info["1.1.1.1"].ASN != 13335 {
			t.Fatalf("mixed target data: %+v", result)
		}
		if delay > 0 && (len(result.Node.Targets) != 0 || len(result.Node.KnownTargets) != 2) {
			t.Fatal("offline historical targets unavailable")
		}
	}
	for _, ip := range lookup.ips {
		if ip != "1.1.1.1" {
			t.Fatal("unselected route leaked to lookup")
		}
	}
	lookup.ips = nil
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest("GET", "/api/ui/v1/nodes/node?range=1h&target=8.8.8.8", nil))
	if rec.Code != 404 || len(lookup.ips) > 0 {
		t.Fatal("arbitrary target lookup allowed")
	}
}

func TestDashboardBackgroundRefresh(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js is required to execute the embedded dashboard regression test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if output, err := exec.CommandContext(ctx, node, "refresh_test.mjs").CombinedOutput(); err != nil {
		t.Fatalf("dashboard refresh regression: %v\n%s", err, output)
	}
}

func TestHandlerExposesOneNodeThroughReadOnlySummaryAPI(t *testing.T) {
	t.Parallel()

	store, err := storage.Open(filepath.Join(t.TempDir(), "tinyprobe.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Date(2026, 9, 2, 0, 5, 0, 0, time.UTC)
	rtt := 42.5
	batch := protocol.Batch{
		SchemaVersion: protocol.SchemaVersion,
		AgentID:       "tokyo-01", BatchID: "batch-0001", GeneratedAt: now,
		AgentVersion: "dev", ConfigDigest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		SystemSamples: []protocol.SystemSample{{
			ObservedAt: now, CPUPercent: 4.5, MemoryUsedBytes: 512, MemoryTotalBytes: 1024,
			DiskUsedBytes: 100, DiskTotalBytes: 1000,
		}},
		ProbeSamples: []protocol.ProbeSample{{
			TargetID: "return-path", ObservedAt: now, Method: "icmp", RTTMS: &rtt, Success: true,
		}},
	}
	if _, err := store.AcceptBatch(context.Background(), batch, now); err != nil {
		t.Fatalf("accept batch: %v", err)
	}
	handler := NewHandler(store, func() time.Time { return now })

	request := httptest.NewRequest(http.MethodGet, "/api/ui/v1/summary", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("summary status = %d, body %s", response.Code, response.Body.String())
	}
	for _, expected := range []string{`"node_id":"tokyo-01"`, `"online":true`, `"p95_ms":42.5`} {
		if !strings.Contains(response.Body.String(), expected) {
			t.Fatalf("summary body = %s, want %s", response.Body.String(), expected)
		}
	}

	pageRequest := httptest.NewRequest(http.MethodGet, "/", nil)
	pageResponse := httptest.NewRecorder()
	handler.ServeHTTP(pageResponse, pageRequest)
	if pageResponse.Code != http.StatusOK || !strings.Contains(pageResponse.Body.String(), "<title>tinymonitor</title>") || !strings.Contains(pageResponse.Body.String(), "/assets/app.js") {
		t.Fatalf("page response = %d %s", pageResponse.Code, pageResponse.Body.String())
	}
	assetRequest := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	assetResponse := httptest.NewRecorder()
	handler.ServeHTTP(assetResponse, assetRequest)
	for _, expected := range []string{"数据已过期", "Swap", "磁盘", "RX 累计", "TX 累计", "pointermove", "对照分钟", "告警记录", "notification_failed", "TELEGRAM DEEP LINK"} {
		if !strings.Contains(assetResponse.Body.String(), expected) {
			t.Fatalf("Dashboard JavaScript missing %q", expected)
		}
	}
}

func TestHandlerExposesAlertFiltersAndActiveSummaryCount(t *testing.T) {
	t.Parallel()
	store, err := storage.Open(filepath.Join(t.TempDir(), "tinyprobe.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	batch := protocol.Batch{
		SchemaVersion: protocol.SchemaVersion, AgentID: "tokyo-01", BatchID: "alert-api", GeneratedAt: now,
		AgentVersion: "dev", ConfigDigest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		SystemSamples: []protocol.SystemSample{{ObservedAt: now, MemoryTotalBytes: 1024, DiskTotalBytes: 1024}},
	}
	if _, err := store.AcceptBatchWithMetadata(context.Background(), batch, now, storage.NodeMetadata{DisplayName: "东京主节点", RegionLabel: "JP · Tokyo"}); err != nil {
		t.Fatalf("accept batch: %v", err)
	}
	transition, err := store.ApplyAlertEvaluation(context.Background(), storage.AlertEvaluation{
		RuleKey: "offline:tokyo-01", RuleType: "offline", NodeID: "tokyo-01",
		Condition: hubalert.ConditionFiring, Value: 4, Threshold: 3,
		ObservedAt: now, ConditionAt: now.Add(-4 * time.Minute), Notify: true,
	})
	if err != nil || transition.Event == nil {
		t.Fatalf("apply alert = %#v, error %v", transition, err)
	}
	handler := NewHandler(store, func() time.Time { return now })

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/ui/v1/alerts?state=active&range=24h&node=tokyo-01", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("alerts status = %d, body %s", response.Code, response.Body.String())
	}
	for _, expected := range []string{`"state":"active"`, `"node_id":"tokyo-01"`, `"display_name":"东京主节点"`, `"rule_type":"offline"`, `"trigger_notification_status":"pending"`} {
		if !strings.Contains(response.Body.String(), expected) {
			t.Fatalf("alerts body = %s, want %s", response.Body.String(), expected)
		}
	}
	exact := httptest.NewRecorder()
	handler.ServeHTTP(exact, httptest.NewRequest(http.MethodGet, "/api/ui/v1/alerts/"+fmt.Sprint(transition.Event.ID), nil))
	if exact.Code != http.StatusOK || !strings.Contains(exact.Body.String(), `"rule_type":"offline"`) {
		t.Fatalf("exact alert response = %d %s", exact.Code, exact.Body.String())
	}
	// Alert retention outlives raw and rollup samples. Its target remains readable.
	_, err = store.ApplyAlertEvaluation(context.Background(), storage.AlertEvaluation{RuleKey: "p95:tokyo-01:retired", RuleType: "p95", NodeID: "tokyo-01", TargetID: "retired", Condition: hubalert.ConditionFiring, Value: 300, Threshold: 250, ObservedAt: now, ConditionAt: now.Add(-time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	history := httptest.NewRecorder()
	handler.ServeHTTP(history, httptest.NewRequest(http.MethodGet, "/api/ui/v1/nodes/tokyo-01?range=30d&target=retired", nil))
	if history.Code != 200 || !strings.Contains(history.Body.String(), `"route":null`) || !strings.Contains(history.Body.String(), `"history":[]`) {
		t.Fatalf("expired alert target inaccessible: %d %s", history.Code, history.Body.String())
	}

	summary := httptest.NewRecorder()
	handler.ServeHTTP(summary, httptest.NewRequest(http.MethodGet, "/api/ui/v1/summary", nil))
	if !strings.Contains(summary.Body.String(), `"active_alerts":2`) {
		t.Fatalf("summary body = %s, want active alert count", summary.Body.String())
	}

	for _, path := range []string{
		"/api/ui/v1/alerts?state=unknown&range=24h",
		"/api/ui/v1/alerts?state=all&range=1h",
		"/api/ui/v1/alerts?state=all&range=24h&node=bad%2Fid",
		"/api/ui/v1/alerts/not-a-number",
	} {
		invalid := httptest.NewRecorder()
		handler.ServeHTTP(invalid, httptest.NewRequest(http.MethodGet, path, nil))
		if invalid.Code != http.StatusBadRequest {
			t.Errorf("GET %s status = %d, want 400", path, invalid.Code)
		}
	}
}

func TestHandlerExposesNodeHistoryAndComparison(t *testing.T) {
	t.Parallel()
	store, err := storage.Open(filepath.Join(t.TempDir(), "tinyprobe.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	for nodeIndex, nodeID := range []string{"singapore-01", "tokyo-01", "us-west-01"} {
		for minute := 2; minute >= 1; minute-- {
			observedAt := now.Add(-time.Duration(minute) * time.Minute).Add(10 * time.Second)
			rtt := float64(20 + nodeIndex*10 + minute)
			batch := protocol.Batch{
				SchemaVersion: protocol.SchemaVersion, AgentID: nodeID,
				BatchID: "batch-" + nodeID + "-" + time.Duration(minute).String(), GeneratedAt: observedAt,
				AgentVersion: "dev", ConfigDigest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				SystemSamples: []protocol.SystemSample{{ObservedAt: observedAt, CPUPercent: float64(nodeIndex + minute), MemoryTotalBytes: 1024, DiskTotalBytes: 1024}},
				ProbeSamples:  []protocol.ProbeSample{{TargetID: "return-path", ObservedAt: observedAt, Method: "icmp", RTTMS: &rtt, Success: true}},
			}
			metadata := storage.NodeMetadata{DisplayName: "节点 " + nodeID, RegionLabel: "测试区域"}
			if _, err := store.AcceptBatchWithMetadata(context.Background(), batch, observedAt, metadata); err != nil {
				t.Fatalf("accept %s: %v", nodeID, err)
			}
		}
	}
	if _, err := store.RollupDirtyMinutes(context.Background(), now, 100); err != nil {
		t.Fatalf("roll up history: %v", err)
	}
	handler := NewHandler(store, func() time.Time { return now })

	detailRequest := httptest.NewRequest(http.MethodGet, "/api/ui/v1/nodes/tokyo-01?range=24h", nil)
	detailResponse := httptest.NewRecorder()
	handler.ServeHTTP(detailResponse, detailRequest)
	if detailResponse.Code != http.StatusOK {
		t.Fatalf("detail status = %d, body %s", detailResponse.Code, detailResponse.Body.String())
	}
	var detail struct {
		Range             string                 `json:"range"`
		ResolutionSeconds int                    `json:"resolution_seconds"`
		PrimaryTargetID   string                 `json:"primary_target_id"`
		History           []storage.HistoryPoint `json:"history"`
	}
	if err := json.Unmarshal(detailResponse.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if detail.Range != "24h" || detail.ResolutionSeconds != 120 || detail.PrimaryTargetID != "return-path" || len(detail.History) != 1 {
		t.Fatalf("detail = %#v", detail)
	}

	compareRequest := httptest.NewRequest(http.MethodGet, "/api/ui/v1/compare?metric=p95&range=1h&target=return-path", nil)
	compareResponse := httptest.NewRecorder()
	handler.ServeHTTP(compareResponse, compareRequest)
	if compareResponse.Code != http.StatusOK {
		t.Fatalf("compare status = %d, body %s", compareResponse.Code, compareResponse.Body.String())
	}
	var comparison struct {
		Metric string `json:"metric"`
		Series []struct {
			NodeID string         `json:"node_id"`
			Points []comparePoint `json:"points"`
		} `json:"series"`
	}
	if err := json.Unmarshal(compareResponse.Body.Bytes(), &comparison); err != nil {
		t.Fatalf("decode comparison: %v", err)
	}
	if comparison.Metric != "p95" || len(comparison.Series) != 3 || len(comparison.Series[0].Points) != 2 || comparison.Series[0].Points[0].Value == nil {
		t.Fatalf("comparison = %#v", comparison)
	}
}

func TestHandlerRejectsInvalidHistoryRequests(t *testing.T) {
	t.Parallel()
	store, err := storage.Open(filepath.Join(t.TempDir(), "tinyprobe.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	handler := NewHandler(store, func() time.Time { return time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC) })
	tests := []struct {
		path string
		want int
	}{
		{path: "/api/ui/v1/nodes/not_found?range=24h", want: http.StatusNotFound},
		{path: "/api/ui/v1/nodes/bad%2Fid?range=24h", want: http.StatusBadRequest},
		{path: "/api/ui/v1/nodes/tokyo-01?range=forever", want: http.StatusBadRequest},
		{path: "/api/ui/v1/compare?metric=cpu&range=1h", want: http.StatusBadRequest},
		{path: "/api/ui/v1/compare?metric=latency&target=cq&range=30d", want: http.StatusBadRequest},
		{path: "/api/ui/v1/compare?metric=latency&target=cq&range=24h&node=bad%2Fid", want: http.StatusBadRequest},
	}
	for _, test := range tests {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, test.path, nil))
		if response.Code != test.want {
			t.Errorf("GET %s status = %d, want %d; body %s", test.path, response.Code, test.want, response.Body.String())
		}
	}
}
