package dashboard

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	hubalert "tinyprobe/internal/hub/alert"
	"tinyprobe/internal/hub/storage"
	"tinyprobe/internal/protocol"
)

func TestOverviewComparisonUsesExplicitTargetAndKeepsOfflineHistory(t *testing.T) {
	store, err := storage.Open(filepath.Join(t.TempDir(), "overview.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	observedAt := now.Add(-2 * time.Minute)
	for _, fixture := range []struct {
		node    string
		targets []string
		values  []float64
	}{
		{"node-a", []string{"aaa-other", "chongqing-unicom"}, []float64{999, 22}},
		{"node-b", []string{"chongqing-unicom", "zzz-other"}, []float64{44, 888}},
		{"node-c", []string{"public-dns"}, []float64{777}},
	} {
		batch := protocol.Batch{SchemaVersion: protocol.SchemaVersion, AgentID: fixture.node, BatchID: "overview", GeneratedAt: now, AgentVersion: "test", ConfigDigest: strings.Repeat("a", 64)}
		for i, target := range fixture.targets {
			value := fixture.values[i]
			batch.ProbeSamples = append(batch.ProbeSamples, protocol.ProbeSample{TargetID: target, ObservedAt: observedAt, Method: "icmp", Success: true, RTTMS: &value})
		}
		if _, err := store.AcceptBatch(ctx, batch, now); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.RollupMinute(ctx, observedAt); err != nil {
		t.Fatal(err)
	}
	clock := now
	handler := NewHandler(store, func() time.Time { return clock })
	lookup := &recordedLookup{}
	handler.IPInfo = lookup
	for _, delay := range []time.Duration{0, 10 * time.Minute} {
		clock = now.Add(delay)
		for _, target := range []string{"chongqing-unicom", "not-configured"} {
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/ui/v1/compare?metric=p95&range=1h&target="+target, nil))
			if response.Code != http.StatusOK {
				t.Fatalf("target=%s delay=%s: %d %s", target, delay, response.Code, response.Body.String())
			}
			var result struct {
				Series []struct {
					NodeID          string         `json:"node_id"`
					TargetID        string         `json:"target_id"`
					TargetAvailable *bool          `json:"target_available"`
					Online          bool           `json:"online"`
					Points          []comparePoint `json:"points"`
				} `json:"series"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if len(result.Series) != 3 {
				t.Fatalf("want all three nodes, got %s", response.Body.String())
			}
			seen := make(map[string]bool)
			for _, series := range result.Series {
				seen[series.NodeID] = true
				want, hasTarget := map[string]float64{"node-a": 22, "node-b": 44}[series.NodeID]
				available := target == "chongqing-unicom" && hasTarget
				if series.TargetID != target || series.TargetAvailable == nil || *series.TargetAvailable != available || series.Online != (delay == 0) {
					t.Fatalf("target or availability mixed: %+v", series)
				}
				if !available {
					if series.Points == nil || len(series.Points) != 0 {
						t.Fatalf("unconfigured target must return [] without fallback: %+v", series)
					}
				} else if len(series.Points) != 1 || series.Points[0].Value == nil || *series.Points[0].Value != want {
					t.Fatalf("selected history lost or mixed, delay=%s: %+v", delay, series)
				}
			}
			if len(seen) != 3 || !seen["node-a"] || !seen["node-b"] || !seen["node-c"] {
				t.Fatalf("unexpected nodes: %v", seen)
			}
		}
	}
	for _, suffix := range []string{"", "&target=", "&target=bad%2Fid", "&target=" + strings.Repeat("a", 65)} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/ui/v1/compare?metric=p95&range=1h"+suffix, nil))
		if response.Code != http.StatusBadRequest {
			t.Errorf("invalid target %q: status %d, want 400", suffix, response.Code)
		}
	}
	if len(lookup.ips) != 0 {
		t.Fatalf("comparison invoked route/IP lookup: %v", lookup.ips)
	}
}

func TestOverviewSummaryIncludesActiveAlertOlderThan24Hours(t *testing.T) {
	store, err := storage.Open(filepath.Join(t.TempDir(), "alerts.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	batch := protocol.Batch{SchemaVersion: protocol.SchemaVersion, AgentID: "node-a", BatchID: "alerts", GeneratedAt: now, AgentVersion: "test", ConfigDigest: strings.Repeat("a", 64), SystemSamples: []protocol.SystemSample{{ObservedAt: now, MemoryTotalBytes: 1024, DiskTotalBytes: 1024}}}
	if _, err := store.AcceptBatch(ctx, batch, now); err != nil {
		t.Fatal(err)
	}
	transition, err := store.ApplyAlertEvaluation(ctx, storage.AlertEvaluation{RuleKey: "p95:node-a:chongqing-unicom", RuleType: "p95", NodeID: "node-a", TargetID: "chongqing-unicom", Condition: hubalert.ConditionFiring, Value: 320, Threshold: 250, ObservedAt: now.Add(-48 * time.Hour)})
	if err != nil || transition.Event == nil {
		t.Fatalf("create old active alert: %+v, %v", transition, err)
	}
	handler := NewHandler(store, func() time.Time { return now })
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/ui/v1/summary", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("summary: %d %s", response.Code, response.Body.String())
	}
	var result struct {
		Nodes  []storage.Summary    `json:"nodes"`
		Events []storage.AlertEvent `json:"active_alert_events"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Nodes) != 1 || result.Nodes[0].ActiveAlerts != 1 || len(result.Events) != 1 {
		t.Fatalf("old active alert missing: %s", response.Body.String())
	}
	event := result.Events[0]
	if event.ID != transition.Event.ID || event.State != "active" || event.NodeID != "node-a" || event.RuleType != "p95" || event.TargetID != "chongqing-unicom" || !event.StartedAt.Equal(now.Add(-48*time.Hour)) || event.TriggerValue != 320 || event.Threshold != 250 {
		t.Fatalf("active alert details changed: %+v", event)
	}
}

func TestOverviewCompareKeepsOneMinuteBucketsAndActualProbeCounts(t *testing.T) {
	store, err := storage.Open(filepath.Join(t.TempDir(), "compare.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 12, 0, 30, 0, time.UTC)
	recent := now.Truncate(time.Minute).Add(-5 * time.Minute)
	old := recent.Add(-2 * time.Hour)
	const target = "chongqing-unicom-v5"
	for _, node := range []string{"node-a", "node-b", "other-node"} {
		batch := protocol.Batch{SchemaVersion: 1, AgentID: node, BatchID: "comparison", GeneratedAt: now, AgentVersion: "test", ConfigDigest: strings.Repeat("a", 64)}
		add := func(at time.Time, failure string) {
			value := 40.0
			point := protocol.ProbeSample{TargetID: target, ObservedAt: at, Method: "icmp", FailureKind: failure, Success: failure == ""}
			if point.Success {
				point.RTTMS = &value
			}
			batch.ProbeSamples = append(batch.ProbeSamples, point)
		}
		add(old, "")
		add(recent, "")
		if node == "node-b" {
			add(recent.Add(time.Minute), "timeout")
			add(recent.Add(time.Minute+time.Second), "timeout")
		}
		add(recent.Add(2*time.Minute), "timeout")
		add(recent.Add(2*time.Minute+time.Second), "command_failed")
		add(recent.Add(2*time.Minute+2*time.Second), "")
		add(recent.Add(3*time.Minute), "command_failed")
		if _, err := store.AcceptBatch(ctx, batch, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.RollupDirtyMinutes(ctx, now, 10); err != nil {
		t.Fatal(err)
	}
	handler := NewHandler(store, func() time.Time { return now })
	type point struct {
		At        time.Time `json:"at"`
		Value     *float64  `json:"value"`
		GapBefore bool      `json:"gap_before"`
		Sent      *int      `json:"sent"`
		Received  int       `json:"received"`
	}
	request := func(metric, suffix string) (result struct {
		Range      string    `json:"range"`
		StartAt    time.Time `json:"start_at"`
		EndAt      time.Time `json:"end_at"`
		Resolution int       `json:"resolution_seconds"`
		Series     []struct {
			NodeID string  `json:"node_id"`
			Points []point `json:"points"`
		}
	}) {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/ui/v1/compare?target="+target+"&metric="+metric+suffix, nil))
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &result) != nil {
			t.Fatalf("compare %s %s: %d %s", metric, suffix, response.Code, response.Body.String())
		}
		return
	}
	filter := "&range=24h&node=node-b&node=node-a"
	loss := request("loss", filter)
	if loss.Range != "24h" || loss.Resolution != 60 || !loss.EndAt.Equal(now.Truncate(time.Minute)) || loss.EndAt.Sub(loss.StartAt) != 24*time.Hour {
		t.Fatalf("incorrect common window: %+v", loss)
	}
	if len(loss.Series) != 2 || loss.Series[0].NodeID != "node-a" || loss.Series[1].NodeID != "node-b" {
		t.Fatalf("filter used unexpected identities: %+v", loss.Series)
	}
	a, b := loss.Series[0].Points, loss.Series[1].Points
	if len(a) != 4 || len(b) != 5 || !a[0].At.Equal(old) || !a[1].At.Equal(b[1].At) || !a[2].At.Equal(b[3].At) || !a[2].GapBefore || b[3].GapBefore {
		t.Fatalf("missing minute should remain a gap on the shared timeline: %v %v", a, b)
	}
	if p := b[2]; !p.At.Equal(recent.Add(time.Minute)) || p.Sent == nil || *p.Sent != 2 || p.Received != 0 || p.Value == nil || *p.Value != 100 {
		t.Fatalf("zero replies in a minute with two sends must mean 100%%: %+v", p)
	}
	if p := a[2]; p.Sent == nil || *p.Sent != 2 || p.Received != 1 || p.Value == nil || *p.Value != 50 {
		t.Fatalf("command failures must not inflate the sent count: %+v", p)
	}
	if p := b[4]; p.Sent == nil || *p.Sent != 0 || p.Value != nil {
		t.Fatalf("a command failure does not establish a loss rate: %+v", p)
	}
	if p := request("latency", filter).Series[1].Points[2]; p.Value != nil {
		t.Fatalf("zero replies cannot produce RTT: %+v", p)
	}
	if result := request("latency", ""); result.Range != "1h" || len(result.Series) != 3 || !result.Series[0].Points[0].At.Equal(recent) {
		t.Fatalf("default hour should keep all nodes without older samples: %+v", result)
	}
}
