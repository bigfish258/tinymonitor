package dashboard

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"tinyprobe/internal/hub/storage"
	"tinyprobe/internal/protocol"
)

func TestEgressPersistsAndIsSeparateFromRoute(t *testing.T) {
	path := filepath.Join(t.TempDir(), "egress.db")
	store, err := storage.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	batch := protocol.Batch{SchemaVersion: protocol.SchemaVersion, AgentID: "node", BatchID: "new", GeneratedAt: now, AgentVersion: "test", ConfigDigest: strings.Repeat("a", 64), Routes: []protocol.RouteSnapshot{{TargetID: "target", ObservedAt: now, Visibility: "visible", Hops: []protocol.RouteHop{{Number: 1, Address: "1.1.1.1"}}}}, Egress: &protocol.EgressObservation{Status: "ready", IP: "1.0.0.1", Source: protocol.EgressSource, ObservedAt: now}}
	if _, err := store.AcceptBatch(context.Background(), batch, now); err != nil {
		t.Fatal(err)
	}
	if duplicate, err := store.AcceptBatch(context.Background(), batch, now); err != nil || !duplicate {
		t.Fatalf("duplicate=%v err=%v", duplicate, err)
	}
	batch.BatchID = "older"
	batch.Egress = &protocol.EgressObservation{Status: "unavailable", Source: protocol.EgressSource, ObservedAt: now.Add(-time.Minute)}
	if _, err := store.AcceptBatch(context.Background(), batch, now); err != nil {
		t.Fatal(err)
	}
	store.Close()
	store, err = storage.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	h := NewHandler(store, func() time.Time { return now.Add(10 * time.Minute) })
	lookup := &recordedLookup{}
	h.IPInfo = lookup
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/ui/v1/nodes/node?range=1h", nil))
	var result struct {
		Egress     protocol.EgressObservation
		EgressInfo struct{ ASN uint32 }       `json:"egress_info"`
		IPInfo     map[string]json.RawMessage `json:"ip_info"`
	}
	if rec.Code != 200 {
		t.Fatal(rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Egress.IP != "1.0.0.1" || result.EgressInfo.ASN != 13335 || len(result.IPInfo) != 1 || result.IPInfo["1.0.0.1"] != nil {
		t.Fatalf("mixed identity and hops: %+v", result)
	}
	if len(lookup.ips) != 2 || lookup.ips[0] != "1.0.0.1" {
		t.Fatalf("lookup=%v", lookup.ips)
	}
	batch.BatchID = "failed-new"
	batch.Egress.ObservedAt = now.Add(time.Second)
	if _, err := store.AcceptBatch(context.Background(), batch, now); err != nil {
		t.Fatal(err)
	}
	e, err := store.LatestEgress(context.Background(), "node")
	if err != nil || e.Status != "unavailable" || e.IP != "" {
		t.Fatalf("failure retained old IP: %+v %v", e, err)
	}
}
