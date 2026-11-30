package storage

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	hubalert "tinyprobe/internal/hub/alert"
	"tinyprobe/internal/protocol"
)

func TestApplyAlertEvaluationPersistsOneTriggerAndOneRecovery(t *testing.T) {
	t.Parallel()
	store, err := Open(filepath.Join(t.TempDir(), "tinyprobe.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	seedAlertNode(t, store, now)
	evaluation := AlertEvaluation{RuleKey: "cpu:tokyo-01", RuleType: "cpu", NodeID: "tokyo-01", Condition: hubalert.ConditionFiring, Value: 12, Threshold: 10, ObservedAt: now, ConditionAt: now.Add(-10 * time.Minute), Cooldown: time.Hour, Notify: true}
	transition, err := store.ApplyAlertEvaluation(context.Background(), evaluation)
	if err != nil || transition.Action != hubalert.ActionTrigger || transition.Event == nil || transition.Event.State != "active" || transition.Event.TriggerNotificationStatus != "pending" {
		t.Fatalf("trigger = %#v, error %v", transition, err)
	}
	transition, err = store.ApplyAlertEvaluation(context.Background(), evaluation)
	if err != nil || transition.Action != hubalert.ActionNone {
		t.Fatalf("continued firing = %#v, error %v", transition, err)
	}
	evaluation.Condition = hubalert.ConditionUnknown
	if transition, err = store.ApplyAlertEvaluation(context.Background(), evaluation); err != nil || transition.Action != hubalert.ActionNone {
		t.Fatalf("unknown evaluation = %#v, error %v", transition, err)
	}
	evaluation.Condition = hubalert.ConditionHealthy
	evaluation.Value = 5
	evaluation.ObservedAt = now.Add(5 * time.Minute)
	transition, err = store.ApplyAlertEvaluation(context.Background(), evaluation)
	if err != nil || transition.Action != hubalert.ActionRecover || transition.Event == nil || transition.Event.State != "recovered" || transition.Event.RecoveryNotificationStatus != "pending" {
		t.Fatalf("recovery = %#v, error %v", transition, err)
	}
	evaluation.Condition = hubalert.ConditionFiring
	evaluation.ObservedAt = now.Add(10 * time.Minute)
	transition, err = store.ApplyAlertEvaluation(context.Background(), evaluation)
	if err != nil || transition.Action != hubalert.ActionNone {
		t.Fatalf("cooldown firing = %#v, error %v", transition, err)
	}
	events, err := store.AlertEvents(context.Background(), AlertQuery{State: "all", Start: now.Add(-time.Hour), Limit: 10})
	if err != nil || len(events) != 1 || events[0].RecoveryValue == nil || *events[0].RecoveryValue != 5 {
		t.Fatalf("events = %#v, error %v", events, err)
	}
}

func TestApplyAlertEvaluationRecordsDisabledNotificationWithoutFailure(t *testing.T) {
	t.Parallel()
	store, err := Open(filepath.Join(t.TempDir(), "tinyprobe.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	seedAlertNode(t, store, now)
	transition, err := store.ApplyAlertEvaluation(context.Background(), AlertEvaluation{RuleKey: "offline:tokyo-01", RuleType: "offline", NodeID: "tokyo-01", Condition: hubalert.ConditionFiring, Value: 4, Threshold: 3, ObservedAt: now, Notify: false})
	if err != nil || transition.Event == nil || transition.Event.TriggerNotificationStatus != "disabled" {
		t.Fatalf("disabled trigger = %#v, error %v", transition, err)
	}
}

func seedAlertNode(t *testing.T, store *Store, now time.Time) {
	t.Helper()
	batch := protocol.Batch{SchemaVersion: protocol.SchemaVersion, AgentID: "tokyo-01", BatchID: "seed-alert-node", GeneratedAt: now, AgentVersion: "dev", ConfigDigest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", SystemSamples: []protocol.SystemSample{{ObservedAt: now, MemoryTotalBytes: 1024, DiskTotalBytes: 1024}}}
	if _, err := store.AcceptBatchWithMetadata(context.Background(), batch, now, NodeMetadata{DisplayName: "东京主节点", RegionLabel: "JP · Tokyo"}); err != nil {
		t.Fatal(err)
	}
}

func TestAlertQueriesIncludeOngoingAndRecentlyRecoveredOldEvents(t *testing.T) {
	t.Parallel()
	store, err := Open(filepath.Join(t.TempDir(), "tinyprobe.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	now := time.Date(2026, 9, 7, 2, 0, 0, 0, time.UTC)
	seedAlertNode(t, store, now)
	eval := AlertEvaluation{RuleKey: "offline:tokyo-01", RuleType: "offline", NodeID: "tokyo-01", Condition: hubalert.ConditionFiring, ObservedAt: now.Add(-48 * time.Hour), Notify: true}
	if _, err := store.ApplyAlertEvaluation(ctx, eval); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"active", "all"} {
		events, err := store.AlertEvents(ctx, AlertQuery{State: state, Start: now.Add(-24 * time.Hour), Limit: 10})
		if err != nil || len(events) != 1 {
			t.Fatalf("%s query omitted ongoing event: %v, %v", state, events, err)
		}
	}
	eval.Condition = hubalert.ConditionHealthy
	eval.ObservedAt = now
	if _, err := store.ApplyAlertEvaluation(ctx, eval); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"recovered", "all"} {
		events, err := store.AlertEvents(ctx, AlertQuery{State: state, Start: now.Add(-24 * time.Hour), Limit: 10})
		if err != nil || len(events) != 1 {
			t.Fatalf("%s query omitted recent recovery: %v, %v", state, events, err)
		}
	}
	events, err := store.AlertEvents(ctx, AlertQuery{State: "all", Start: now.Add(time.Hour), Limit: 10})
	if err != nil || len(events) != 0 {
		t.Fatalf("expired recovered event still visible: %v, %v", events, err)
	}
}
