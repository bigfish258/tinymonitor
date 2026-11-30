package storage

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	hubalert "tinyprobe/internal/hub/alert"
	"tinyprobe/internal/protocol"
)

func TestHistoryPreservesGapsAndAggregatesWithoutInventingZeros(t *testing.T) {
	t.Parallel()
	store, err := Open(filepath.Join(t.TempDir(), "tinyprobe.db"))
	if err != nil {
		t.Fatalf("Open returned error: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	start := time.Date(2026, 9, 2, 10, 0, 0, 0, time.UTC)
	for index, item := range []struct {
		minute int
		rtt    *float64
	}{
		{minute: 0, rtt: number(10)},
		{minute: 1, rtt: nil},
		{minute: 3, rtt: number(30)},
	} {
		observedAt := start.Add(time.Duration(item.minute)*time.Minute + 10*time.Second)
		probe := protocol.ProbeSample{TargetID: "return-path", ObservedAt: observedAt, Method: "icmp", RTTMS: item.rtt, Success: item.rtt != nil}
		if item.rtt == nil {
			probe.FailureKind = "timeout"
		}
		batch := protocol.Batch{
			SchemaVersion: protocol.SchemaVersion, AgentID: "tokyo-01", BatchID: "history-" + string(rune('a'+index)),
			GeneratedAt: observedAt, AgentVersion: "dev", ConfigDigest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			SystemSamples: []protocol.SystemSample{{ObservedAt: observedAt, CPUPercent: float64(2 + index), MemoryTotalBytes: 1024, DiskTotalBytes: 1024, RXBytes: uint64(100 + index*20), TXBytes: uint64(200 + index*30)}},
			ProbeSamples:  []protocol.ProbeSample{probe},
		}
		if _, err := store.AcceptBatchWithMetadata(ctx, batch, observedAt, NodeMetadata{DisplayName: "东京主节点", RegionLabel: "JP · Tokyo"}); err != nil {
			t.Fatalf("AcceptBatchWithMetadata returned error: %v", err)
		}
		if err := store.RollupMinute(ctx, observedAt); err != nil {
			t.Fatalf("RollupMinute returned error: %v", err)
		}
	}

	summary, err := store.NodeSummary(ctx, "tokyo-01", start.Add(4*time.Minute))
	if err != nil || summary.DisplayName != "东京主节点" || summary.RegionLabel != "JP · Tokyo" {
		t.Fatalf("summary metadata = %#v, error %v", summary, err)
	}
	points, err := store.History(ctx, "tokyo-01", "return-path", start, start.Add(5*time.Minute), time.Minute)
	if err != nil {
		t.Fatalf("History returned error: %v", err)
	}
	if len(points) != 3 || points[0].GapBefore || points[1].GapBefore || !points[2].GapBefore {
		t.Fatalf("history gaps = %#v, want only third point to start a new segment", points)
	}
	if value(points[0].CurrentRTTMS) != 10 || points[1].CurrentRTTMS != nil || value(points[2].CurrentRTTMS) != 30 {
		t.Fatalf("history current RTT = %#v, want 10, null, 30", points)
	}
	aggregated, err := store.History(ctx, "tokyo-01", "return-path", start, start.Add(4*time.Minute), 2*time.Minute)
	if err != nil || len(aggregated) != 2 {
		t.Fatalf("aggregated History = %#v, error %v", aggregated, err)
	}
	if aggregated[0].Planned != 2 || aggregated[0].Successful != 1 || aggregated[0].LossPercent != 50 || aggregated[0].CurrentRTTMS != nil {
		t.Fatalf("first aggregate = %#v, want exact 50%% loss and null last RTT", aggregated[0])
	}
}

func TestLatestRouteRequiresTwoConsecutiveMatchingSnapshots(t *testing.T) {
	t.Parallel()
	store, err := Open(filepath.Join(t.TempDir(), "tinyprobe.db"))
	if err != nil {
		t.Fatalf("Open returned error: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	start := time.Date(2026, 9, 2, 10, 0, 0, 0, time.UTC)
	oldHops := []protocol.RouteHop{{Number: 1, Address: "10.0.0.1"}}
	newHops := []protocol.RouteHop{{Number: 1, Address: "10.0.0.2"}}
	batch := protocol.Batch{
		SchemaVersion: protocol.SchemaVersion, AgentID: "tokyo-01", BatchID: "routes", GeneratedAt: start.Add(2 * time.Minute),
		AgentVersion: "dev", ConfigDigest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Routes: []protocol.RouteSnapshot{
			{TargetID: "return-path", ObservedAt: start, Visibility: "visible", Hops: oldHops},
			{TargetID: "return-path", ObservedAt: start.Add(time.Minute), Visibility: "visible", Hops: newHops},
			{TargetID: "return-path", ObservedAt: start.Add(2 * time.Minute), Visibility: "visible", Hops: newHops},
		},
	}
	if _, err := store.AcceptBatch(context.Background(), batch, batch.GeneratedAt); err != nil {
		t.Fatalf("AcceptBatch returned error: %v", err)
	}
	route, err := store.LatestRoute(context.Background(), "tokyo-01", "return-path")
	if err != nil || route == nil || !route.ChangeConfirmed || route.ChangedAt == nil || len(route.PreviousHops) != 1 || route.PreviousHops[0].Address != "10.0.0.1" {
		t.Fatalf("LatestRoute = %#v, error %v", route, err)
	}
}

func TestPruneKeepsDirtyRawMinutesAndDeletesCompletedExpiredData(t *testing.T) {
	t.Parallel()
	store, err := Open(filepath.Join(t.TempDir(), "tinyprobe.db"))
	if err != nil {
		t.Fatalf("Open returned error: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	old := now.Add(-25 * time.Hour)
	batch := protocol.Batch{
		SchemaVersion: protocol.SchemaVersion, AgentID: "tokyo-01", BatchID: "expired", GeneratedAt: old,
		AgentVersion: "dev", ConfigDigest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		SystemSamples: []protocol.SystemSample{{ObservedAt: old, MemoryTotalBytes: 1024, DiskTotalBytes: 1024}},
		ProbeSamples:  []protocol.ProbeSample{{TargetID: "return-path", ObservedAt: old, Method: "icmp", RTTMS: number(10), Success: true}},
	}
	if _, err := store.AcceptBatch(context.Background(), batch, old); err != nil {
		t.Fatalf("AcceptBatch returned error: %v", err)
	}
	result, err := store.Prune(context.Background(), now, 100)
	if err != nil || result.SystemSamples != 0 || result.ProbeSamples != 0 || result.RequestReceipts != 1 {
		t.Fatalf("dirty Prune = %#v, error %v; want raw samples preserved", result, err)
	}
	if _, err := store.RollupDirtyMinutes(context.Background(), now, 100); err != nil {
		t.Fatalf("RollupDirtyMinutes returned error: %v", err)
	}
	result, err = store.Prune(context.Background(), now, 100)
	if err != nil || result.SystemSamples != 1 || result.ProbeSamples != 1 || result.RequestReceipts != 0 {
		t.Fatalf("completed Prune = %#v, error %v", result, err)
	}
	rollups, err := store.MinuteRollups(context.Background(), "tokyo-01", "return-path", old.Add(-time.Minute), old.Add(time.Minute))
	if err != nil || len(rollups) != 1 {
		t.Fatalf("retained rollups = %#v, error %v", rollups, err)
	}
}

func TestPruneDeletesOnlyRecoveredAlertsOlderThanNinetyDays(t *testing.T) {
	t.Parallel()
	store, err := Open(filepath.Join(t.TempDir(), "tinyprobe.db"))
	if err != nil {
		t.Fatalf("Open returned error: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	batch := protocol.Batch{
		SchemaVersion: protocol.SchemaVersion, AgentID: "tokyo-01", BatchID: "alerts-retention", GeneratedAt: now,
		AgentVersion: "dev", ConfigDigest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		SystemSamples: []protocol.SystemSample{{ObservedAt: now, MemoryTotalBytes: 1024, DiskTotalBytes: 1024}},
	}
	if _, err := store.AcceptBatch(context.Background(), batch, now); err != nil {
		t.Fatalf("AcceptBatch returned error: %v", err)
	}
	for _, item := range []struct {
		key       string
		startedAt time.Time
		recover   bool
	}{
		{key: "old-recovered", startedAt: now.Add(-100 * 24 * time.Hour), recover: true},
		{key: "recent-recovered", startedAt: now.Add(-10 * 24 * time.Hour), recover: true},
		{key: "old-active", startedAt: now.Add(-100 * 24 * time.Hour)},
	} {
		triggerAt := item.startedAt.Add(3 * time.Minute)
		if _, err := store.ApplyAlertEvaluation(context.Background(), AlertEvaluation{RuleKey: item.key, RuleType: "offline", NodeID: "tokyo-01", Condition: hubalert.ConditionFiring, Value: 1, Threshold: 1, ObservedAt: triggerAt, ConditionAt: item.startedAt}); err != nil {
			t.Fatalf("trigger %s: %v", item.key, err)
		}
		if item.recover {
			if _, err := store.ApplyAlertEvaluation(context.Background(), AlertEvaluation{RuleKey: item.key, RuleType: "offline", NodeID: "tokyo-01", Condition: hubalert.ConditionHealthy, Value: 0, Threshold: 1, ObservedAt: triggerAt.Add(time.Minute)}); err != nil {
				t.Fatalf("recover %s: %v", item.key, err)
			}
		}
	}
	result, err := store.Prune(context.Background(), now, 100)
	if err != nil || result.AlertEvents != 1 {
		t.Fatalf("Prune = %#v, error %v; want one old recovered alert deleted", result, err)
	}
	events, err := store.AlertEvents(context.Background(), AlertQuery{State: "all", Start: now.Add(-365 * 24 * time.Hour), Limit: 10})
	if err != nil || len(events) != 2 {
		t.Fatalf("retained alerts = %#v, error %v", events, err)
	}
	states := map[string]int{}
	for _, event := range events {
		states[event.State]++
	}
	if states["active"] != 1 || states["recovered"] != 1 {
		t.Fatalf("retained alert states = %#v", states)
	}
}

func TestOpenMigratesM2DatabaseToHistorySchema(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "tinyprobe.db")
	database, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open old sqlite: %v", err)
	}
	_, err = database.Exec(`
		CREATE TABLE schema_migrations(version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL);
		INSERT INTO schema_migrations VALUES(1, 1);
		CREATE TABLE nodes(id TEXT PRIMARY KEY, agent_version TEXT NOT NULL, config_digest TEXT NOT NULL, last_seen_at INTEGER NOT NULL, last_batch_id TEXT NOT NULL);
		CREATE TABLE minute_rollups(node_id TEXT NOT NULL, target_id TEXT NOT NULL, bucket_at INTEGER NOT NULL, planned INTEGER NOT NULL, successful INTEGER NOT NULL, p50_ms REAL, p95_ms REAL, jitter_ms REAL, loss_percent REAL NOT NULL, cpu_average REAL NOT NULL, cpu_max REAL NOT NULL, rx_delta INTEGER NOT NULL, tx_delta INTEGER NOT NULL, PRIMARY KEY(node_id,target_id,bucket_at));
	`)
	if err != nil {
		t.Fatalf("create M2 schema: %v", err)
	}
	if err := database.Close(); err != nil {
		t.Fatalf("close M2 sqlite: %v", err)
	}
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open migrated database: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	for table, expected := range map[string][]string{
		"nodes":          {"display_name", "region_label"},
		"minute_rollups": {"current_rtt_ms"},
	} {
		columns, err := tableColumns(store.database, table)
		if err != nil {
			t.Fatalf("tableColumns(%s): %v", table, err)
		}
		for _, column := range expected {
			if !columns[column] {
				t.Fatalf("%s missing migrated column %s", table, column)
			}
		}
	}
	var version int
	if err := store.database.QueryRow(`SELECT max(version) FROM schema_migrations`).Scan(&version); err != nil || version != CurrentSchemaVersion {
		t.Fatalf("migration version = %d, error %v", version, err)
	}
}

func TestHistoryThirtyDaysStreamsIntoBoundedHourlyPoints(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "tinyprobe.db"))
	if err != nil {
		t.Fatalf("Open returned error: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	end := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	start := end.Add(-30 * 24 * time.Hour)
	transaction, err := store.database.Begin()
	if err != nil {
		t.Fatalf("begin fixture transaction: %v", err)
	}
	if _, err := transaction.Exec(`INSERT INTO nodes(id,display_name,region_label,agent_version,config_digest,last_seen_at,last_batch_id) VALUES(?,?,?,?,?,?,?)`, "tokyo-01", "东京主节点", "JP · Tokyo", "dev", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", end.UnixNano(), "fixture"); err != nil {
		t.Fatalf("insert fixture node: %v", err)
	}
	statement, err := transaction.Prepare(`INSERT INTO minute_rollups(
		node_id,target_id,bucket_at,planned,successful,p50_ms,p95_ms,jitter_ms,current_rtt_ms,
		loss_percent,cpu_average,cpu_max,rx_delta,tx_delta) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		t.Fatalf("prepare fixture: %v", err)
	}
	for minute := 0; minute < 30*24*60; minute++ {
		value := float64(20 + minute%11)
		if _, err := statement.Exec("tokyo-01", "return-path", start.Add(time.Duration(minute)*time.Minute).UnixNano(), 1, 1, value, value, 1.0, value, 0.0, 3.0, 4.0, 10, 5); err != nil {
			t.Fatalf("insert fixture minute %d: %v", minute, err)
		}
	}
	if err := statement.Close(); err != nil {
		t.Fatalf("close fixture statement: %v", err)
	}
	if err := transaction.Commit(); err != nil {
		t.Fatalf("commit fixture: %v", err)
	}
	queryStarted := time.Now()
	points, err := store.History(context.Background(), "tokyo-01", "return-path", start, end, time.Hour)
	queryDuration := time.Since(queryStarted)
	if err != nil {
		t.Fatalf("History returned error: %v", err)
	}
	if len(points) != 720 {
		t.Fatalf("30-day history returned %d points, want 720", len(points))
	}
	if queryDuration > 5*time.Second {
		t.Fatalf("30-day history took %s, want under 5s", queryDuration)
	}
	t.Logf("streamed 43,200 minute rows into %d hourly points in %s", len(points), queryDuration)
}
