package storage

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestTrafficCycleSurvivesPruneAndSplitsNonMidnightBoundary(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "traffic-cycle.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	start, next := time.Date(2026, 12, 1, 0, 17, 0, 0, time.UTC), time.Date(2027, 1, 1, 0, 17, 0, 0, time.UTC)
	baseline := start.Add(-30 * time.Second)
	acceptTrafficFixture(t, store, trafficFixture(baseline, 1000, 2000))
	saveAt := baseline
	settings := TrafficCycleSettings{ResetDay: 1, ResetTime: "08:17", Direction: "both"}
	save := func() TrafficCycleReport {
		t.Helper()
		report, err := store.SaveTrafficCycle(ctx, "traffic-node", saveAt, settings)
		if err != nil {
			t.Fatal(err)
		}
		return report
	}
	read := func(at time.Time) TrafficCycleReport {
		t.Helper()
		report, err := store.TrafficCycle(ctx, "traffic-node", at)
		if err != nil {
			t.Fatal(err)
		}
		return report
	}
	if report := save(); report.State != "waiting" || report.UsedBytes != nil {
		t.Fatalf("single sample credited: %+v", report)
	}
	after := start.Add(30 * time.Second)
	batch := trafficFixture(after, 1600, 3200)
	acceptTrafficFixture(t, store, batch)
	if report := read(after); report.State != "complete" || report.UsedBytes == nil || *report.UsedBytes != 900 || !report.StartAt.Equal(start) || !report.ResetAt.Equal(next) || report.StartAt.Format(time.RFC3339) != "2026-12-01T08:17:00+08:00" {
		t.Fatalf("short boundary split: %+v", report)
	}
	// A late observation exactly at the boundary replaces the proportional split.
	acceptTrafficFixture(t, store, trafficFixture(start, 1100, 2400))
	acceptTrafficFixture(t, store, batch)
	batch.BatchID = "same-traffic-timestamp-new-receipt"
	acceptTrafficFixture(t, store, batch)
	if report := read(after); report.State != "complete" || report.UsedBytes == nil || *report.UsedBytes != 1300 {
		t.Fatalf("late boundary or dedup: %+v", report)
	}
	rx, tx := uint64(1600), uint64(3200)
	cursor := after
	fillThrough := func(until time.Time, rxDelta, txDelta uint64) {
		t.Helper()
		for cursor.Add(2 * time.Minute).Before(until) {
			cursor = cursor.Add(2 * time.Minute)
			acceptTrafficFixture(t, store, trafficFixture(cursor, rx, tx))
		}
		rx, tx, cursor = rx+rxDelta, tx+txDelta, until
		acceptTrafficFixture(t, store, trafficFixture(cursor, rx, tx))
	}
	for day := 1; day <= 30; day++ {
		fillThrough(after.AddDate(0, 0, day), 1_000_000, 2_000_000)
		if _, err := store.Prune(ctx, cursor, 1000); err != nil {
			t.Fatal(err)
		}
	}
	beforeReset := next.Add(-15 * time.Second)
	fillThrough(beforeReset, 100, 200)
	if _, err := store.Prune(ctx, beforeReset, 1000); err != nil {
		t.Fatal(err)
	}
	var firstSamples, firstDay int
	if err := store.database.QueryRow(`SELECT count(*) FROM traffic_samples WHERE observed_at<?`, after.AddDate(0, 0, 1).UnixNano()).Scan(&firstSamples); err != nil || firstSamples != 0 {
		t.Fatalf("first-day raw samples retained: %d %v", firstSamples, err)
	}
	if err := store.database.QueryRow(`SELECT count(*) FROM traffic_days WHERE date=?`, trafficDate(start)).Scan(&firstDay); err != nil || firstDay != 0 {
		t.Fatalf("first-day daily row retained: %d %v", firstDay, err)
	}
	saveAt = beforeReset
	for _, example := range []struct {
		direction, unit string
		used, remaining uint64
	}{
		{"rx", "GB", 30_000_600, 1_000_000_000 - 30_000_600},
		{"tx", "GiB", 60_001_000, (1 << 30) - 60_001_000},
		{"both", "TB", 90_001_600, 1_000_000_000_000 - 90_001_600},
		{"both", "TiB", 90_001_600, (1 << 40) - 90_001_600},
	} {
		settings.Direction, settings.Quota = example.direction, &TrafficCycleQuota{Value: "1", Unit: example.unit}
		if report := save(); report.State != "complete" || report.UsedBytes == nil || *report.UsedBytes != example.used ||
			report.RemainingBytes == nil || *report.RemainingBytes != example.remaining {
			t.Fatalf("31-day total for %s/%s: %+v", example.direction, example.unit, report)
		}
		t.Logf("%s/%s: used=%d remaining=%d", example.direction, example.unit, example.used, example.remaining)
	}
	settings.Quota = &TrafficCycleQuota{Value: "0.001", Unit: "GB"}
	if report := save(); report.RemainingBytes == nil || *report.RemainingBytes != 0 {
		t.Fatalf("over-quota balance: %+v", report)
	}
	settings.Quota = nil
	if report := save(); report.State != "complete" || report.RemainingBytes != nil {
		t.Fatalf("no-quota balance: %+v", report)
	}
	if report := read(next); report.State != "waiting" || report.UsedBytes != nil {
		t.Fatalf("previous period carried into next: %+v", report)
	}
	acceptTrafficFixture(t, store, trafficFixture(next.Add(15*time.Second), rx+300, tx+600))
	if report := read(next.Add(15 * time.Second)); report.State != "complete" || report.UsedBytes == nil || *report.UsedBytes != 450 {
		t.Fatalf("new period: %+v", report)
	}
	var previousRX, previousTX uint64
	if err := store.database.QueryRow(`SELECT rx_bytes,tx_bytes FROM traffic_cycle_usage WHERE node_id='traffic-node' AND start_at=?`, start.UnixNano()).Scan(&previousRX, &previousTX); err != nil || previousRX != 30_000_750 || previousTX != 60_001_300 {
		t.Fatalf("previous period got duplicate or missing bytes: %d %d %v", previousRX, previousTX, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if report := read(next.Add(15 * time.Second)); report.State != "complete" || report.UsedBytes == nil ||
		*report.UsedBytes != 450 || report.Settings.ResetTime != "08:17" {
		t.Fatalf("lost cycle after reopen: %+v", report)
	}
}

func TestTrafficCycleHonorsShortMonthAndHidesPartialBalance(t *testing.T) {
	ctx := context.Background()
	store, err := Open(filepath.Join(t.TempDir(), "traffic-cycle.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	at := time.Date(2027, 2, 28, 17, 26, 0, 0, trafficTimezone)
	settings := TrafficCycleSettings{ResetDay: 31, ResetTime: "17:30", Direction: "tx", Quota: &TrafficCycleQuota{Value: "3.25", Unit: "GiB"}}
	second := trafficFixture(at, 1000, 2000)
	second.AgentID = "other-node"
	acceptTrafficFixture(t, store, second)
	acceptTrafficFixture(t, store, trafficFixture(at, 1000, 2000))
	report, err := store.SaveTrafficCycle(ctx, "traffic-node", at, settings)
	if err != nil || report.ResetAt == nil || report.ResetAt.Format(time.RFC3339) != "2027-02-28T17:30:00+08:00" || report.UsedBytes != nil {
		t.Fatalf("short month: %+v %v", report, err)
	}
	reset := *report.ResetAt
	// A long gap spanning reset is unknown, but the known part after it can be credited.
	acceptTrafficFixture(t, store, trafficFixture(reset.Add(time.Minute), 2000, 4000))
	acceptTrafficFixture(t, store, trafficFixture(reset.Add(2*time.Minute), 2050, 4100))
	report, err = store.TrafficCycle(ctx, "traffic-node", reset.Add(2*time.Minute))
	if err != nil || report.StartAt == nil || !report.StartAt.Equal(reset) || report.ResetAt.Format(time.RFC3339) != "2027-03-31T17:30:00+08:00" ||
		report.State != "partial" || report.UsedBytes == nil || *report.UsedBytes != 100 || report.RemainingBytes != nil {
		t.Fatalf("partial March cycle: %+v %v", report, err)
	}
	// A sample on the boundary resolves the missing segment.
	acceptTrafficFixture(t, store, trafficFixture(reset, 1900, 3800))
	report, err = store.TrafficCycle(ctx, "traffic-node", reset.Add(2*time.Minute))
	if err != nil || report.State != "complete" || report.UsedBytes == nil || *report.UsedBytes != 300 ||
		report.RemainingBytes == nil || *report.RemainingBytes != (13*(1<<28))-300 {
		t.Fatalf("late sample repair: %+v %v", report, err)
	}
	// Counters continued increasing while the node was silent. Credit the bytes but not the coverage.
	resume := reset.Add(8 * time.Minute)
	acceptTrafficFixture(t, store, trafficFixture(resume, 2200, 4250))
	report, err = store.TrafficCycle(ctx, "traffic-node", resume)
	if err != nil || report.State != "partial" || report.Reason != "missing_samples" ||
		report.UsedBytes == nil || *report.UsedBytes != 450 || report.RemainingBytes != nil {
		t.Fatalf("same-period gap became complete: %+v %v", report, err)
	}
	acceptTrafficFixture(t, store, trafficFixture(reset.Add(4*time.Minute), 2100, 4150))
	acceptTrafficFixture(t, store, trafficFixture(reset.Add(6*time.Minute), 2150, 4200))
	report, err = store.TrafficCycle(ctx, "traffic-node", resume)
	if err != nil || report.State != "complete" || report.UsedBytes == nil || *report.UsedBytes != 450 ||
		report.RemainingBytes == nil || *report.RemainingBytes != (13*(1<<28))-450 {
		t.Fatalf("late samples did not restore coverage: %+v %v", report, err)
	}
	resetCounters := reset.Add(9 * time.Minute)
	acceptTrafficFixture(t, store, trafficFixture(resetCounters, 50, 10))
	report, err = store.TrafficCycle(ctx, "traffic-node", resetCounters)
	if err != nil || report.State != "partial" || report.UsedBytes == nil || *report.UsedBytes != 450 || report.RemainingBytes != nil {
		t.Fatalf("counter reset became used or complete: %+v %v", report, err)
	}
	report, err = store.TrafficCycle(ctx, "other-node", resetCounters)
	if err != nil || report.State != "unconfigured" || report.Settings != nil {
		t.Fatalf("policy escaped the selected node: %+v %v", report, err)
	}
	settings.ResetTime = "17:29"
	report, err = store.SaveTrafficCycle(ctx, "traffic-node", resetCounters, settings)
	if err != nil || report.State != "waiting" || report.Reason != "started_mid_cycle" || report.UsedBytes != nil ||
		report.TrackingSince == nil || !report.TrackingSince.Equal(resetCounters) {
		t.Fatalf("new schedule reused old usage: %+v %v", report, err)
	}
}
