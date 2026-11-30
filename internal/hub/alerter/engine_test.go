package alerter

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"tinyprobe/internal/hub/config"
	"tinyprobe/internal/hub/storage"
	"tinyprobe/internal/protocol"
)

func TestEngineTriggersAndRecoversCPUOfflineP95AndLossOnce(t *testing.T) {
	t.Parallel()
	store, err := storage.Open(filepath.Join(t.TempDir(), "tinyprobe.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	for minute := 10; minute >= 1; minute-- {
		at := now.Add(-time.Duration(minute) * time.Minute).Add(10 * time.Second)
		seedAlertMinute(t, store, at, now.Add(-4*time.Minute), 12, 300, true, minute)
	}
	if _, err := store.RollupDirtyMinutes(ctx, now, 100); err != nil {
		t.Fatal(err)
	}
	engine := Engine{Store: store, Config: testAlertConfig(), NotifyEnabled: true}
	result, err := engine.Evaluate(ctx, now)
	if err != nil || result.Triggered != 4 || result.Recovered != 0 {
		t.Fatalf("firing result = %#v, error %v", result, err)
	}
	result, err = engine.Evaluate(ctx, now.Add(15*time.Second))
	if err != nil || result.Triggered != 0 || result.Recovered != 0 {
		t.Fatalf("duplicate evaluation = %#v, error %v", result, err)
	}
	for minute := 0; minute < 3; minute++ {
		at := now.Add(time.Duration(minute)*time.Minute + 10*time.Second)
		seedAlertMinute(t, store, at, at, 5, 40, false, 100+minute)
	}
	recoveredAt := now.Add(3 * time.Minute)
	if _, err := store.RollupDirtyMinutes(ctx, recoveredAt, 100); err != nil {
		t.Fatal(err)
	}
	result, err = engine.Evaluate(ctx, recoveredAt)
	if err != nil || result.Triggered != 0 || result.Recovered != 4 {
		t.Fatalf("recovery result = %#v, error %v", result, err)
	}
	events, err := store.AlertEvents(ctx, storage.AlertQuery{State: "recovered", Start: now.Add(-time.Hour), Limit: 10})
	if err != nil || len(events) != 4 {
		t.Fatalf("recovered events = %#v, error %v", events, err)
	}
}

func TestEngineRecordsConfirmedRouteChangeOnce(t *testing.T) {
	t.Parallel()
	store, err := storage.Open(filepath.Join(t.TempDir(), "tinyprobe.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	rtt := 40.0
	batch := protocol.Batch{SchemaVersion: protocol.SchemaVersion, AgentID: "tokyo-01", BatchID: "route-alert", GeneratedAt: now, AgentVersion: "dev", ConfigDigest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", ProbeSamples: []protocol.ProbeSample{{TargetID: "return-path", ObservedAt: now, Method: "icmp", RTTMS: &rtt, Success: true}}, Routes: []protocol.RouteSnapshot{
		{TargetID: "return-path", ObservedAt: now.Add(-2 * time.Minute), Visibility: "visible", Hops: []protocol.RouteHop{{Number: 1, Address: "10.0.0.1"}}},
		{TargetID: "return-path", ObservedAt: now.Add(-time.Minute), Visibility: "visible", Hops: []protocol.RouteHop{{Number: 1, Address: "10.0.0.2"}}},
		{TargetID: "return-path", ObservedAt: now, Visibility: "visible", Hops: []protocol.RouteHop{{Number: 1, Address: "10.0.0.2"}}},
	}}
	if _, err := store.AcceptBatch(context.Background(), batch, now); err != nil {
		t.Fatal(err)
	}
	engine := Engine{Store: store, Config: testAlertConfig(), NotifyEnabled: true}
	result, err := engine.Evaluate(context.Background(), now)
	if err != nil || result.Route != 1 {
		t.Fatalf("route result = %#v, error %v", result, err)
	}
	result, err = engine.Evaluate(context.Background(), now.Add(15*time.Second))
	if err != nil || result.Route != 0 {
		t.Fatalf("duplicate route result = %#v, error %v", result, err)
	}
	// A further snapshot of the same confirmed path is not another change.
	batch.BatchID = "route-unchanged-followup"
	batch.GeneratedAt = now.Add(30 * time.Minute)
	batch.ProbeSamples[0].ObservedAt = batch.GeneratedAt
	batch.Routes = []protocol.RouteSnapshot{{TargetID: "return-path", ObservedAt: batch.GeneratedAt, Visibility: "visible", Hops: []protocol.RouteHop{{Number: 1, Address: "10.0.0.2"}}}}
	if _, err := store.AcceptBatch(context.Background(), batch, batch.GeneratedAt); err != nil {
		t.Fatal(err)
	}
	result, err = engine.Evaluate(context.Background(), batch.GeneratedAt)
	if err != nil || result.Route != 0 {
		t.Fatalf("unchanged path created another route event: %#v, %v", result, err)
	}
}

func seedAlertMinute(t *testing.T, store *storage.Store, observedAt, receivedAt time.Time, cpu, rtt float64, includeFailure bool, sequence int) {
	t.Helper()
	probes := []protocol.ProbeSample{{TargetID: "return-path", ObservedAt: observedAt, Method: "icmp", RTTMS: &rtt, Success: true}}
	if includeFailure {
		probes = append(probes, protocol.ProbeSample{TargetID: "return-path", ObservedAt: observedAt.Add(time.Second), Method: "icmp", Success: false, FailureKind: "timeout"})
	}
	batch := protocol.Batch{SchemaVersion: protocol.SchemaVersion, AgentID: "tokyo-01", BatchID: fmt.Sprintf("alert-%03d", sequence), GeneratedAt: observedAt, AgentVersion: "dev", ConfigDigest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", SystemSamples: []protocol.SystemSample{{ObservedAt: observedAt, CPUPercent: cpu, MemoryTotalBytes: 1024, DiskTotalBytes: 1024}}, ProbeSamples: probes}
	if _, err := store.AcceptBatch(context.Background(), batch, receivedAt); err != nil {
		t.Fatal(err)
	}
}

func testAlertConfig() config.Alerts {
	return config.Alerts{CPU: config.CPUAlert{ThresholdPercent: 10, WindowMinutes: 10}, Targets: []config.TargetAlert{{TargetID: "return-path", P95MS: 250, LossPercent: 5, TriggerMinutes: 3, RecoveryMinutes: 2}}, OfflineMinutes: 3, RecoveryMinutes: 2, CooldownMinutes: 60, RouteChange: true}
}

func TestTelegramOfflineOnly(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		for _, offlineOnly := range []bool{false, true} {
			e := Engine{NotifyEnabled: enabled, OfflineOnly: offlineOnly}
			for _, rule := range []string{"offline", "cpu", "loss", "p95", "route_change"} {
				if got := e.notify(rule); got != (enabled && (!offlineOnly || rule == "offline")) {
					t.Fatalf("enabled=%v offlineOnly=%v rule=%s notified=%v", enabled, offlineOnly, rule, got)
				}
			}
		}
	}
}
