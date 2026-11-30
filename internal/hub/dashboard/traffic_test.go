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

	"tinyprobe/internal/hub/storage"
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
