package notification

import (
	"context"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	hubalert "tinyprobe/internal/hub/alert"
	"tinyprobe/internal/hub/storage"
	"tinyprobe/internal/protocol"
)

func TestTelegramSenderPostsTriggerAndRecoveryWithoutLeakingResponse(t *testing.T) {
	t.Parallel()
	var receivedPath, receivedText string
	client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		receivedPath = request.URL.Path
		if err := request.ParseForm(); err != nil {
			t.Fatal(err)
		}
		receivedText = request.Form.Get("text")
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":{"message_id":1}}`))}, nil
	})}
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	recovered := now.Add(12 * time.Minute)
	recoveryValue := 4.0
	job := storage.NotificationJob{Kind: "recovery", Event: storage.AlertEvent{ID: 7, RuleType: "p95", NodeID: "tokyo-01", DisplayName: "东京主节点", TargetID: "return-path", StartedAt: now, RecoveredAt: &recovered, TriggerValue: 300, RecoveryValue: &recoveryValue, Threshold: 250, LastObservedAt: recovered}}
	sender := NewTelegramSender("123456789:secret-token", "-100123", "http://127.0.0.1:4312", client)
	sender.baseURL = "https://telegram.test"
	trigger := storage.NotificationJob{Kind: "trigger", Event: storage.AlertEvent{ID: 6, RuleType: "offline", NodeID: "tokyo-01", DisplayName: "东京主节点", StartedAt: now, LastObservedAt: now}}
	if err := sender.Send(context.Background(), trigger); err != nil {
		t.Fatalf("Send trigger returned error: %v", err)
	}
	for _, expected := range []string{"tinymonitor 告警", "节点离线", "打开 tinymonitor"} {
		if !strings.Contains(receivedText, expected) {
			t.Fatalf("trigger missing %q: %s", expected, receivedText)
		}
	}
	offlineRecovery := trigger
	offlineRecovery.Kind = "recovery"
	offlineRecovery.Event.RecoveredAt = &recovered
	if err := sender.Send(context.Background(), offlineRecovery); err != nil {
		t.Fatalf("Send offline recovery returned error: %v", err)
	}
	if !strings.HasPrefix(receivedText, "✅ tinymonitor 已恢复\n") ||
		!strings.Contains(receivedText, "规则：节点离线\n") ||
		!strings.Contains(receivedText, "打开 tinymonitor") {
		t.Fatalf("unexpected offline recovery: %s", receivedText)
	}
	if err := sender.Send(context.Background(), job); err != nil {
		t.Fatalf("Send returned error: %v", err)
	}
	if receivedPath != "/bot123456789:secret-token/sendMessage" {
		t.Fatalf("request path = %q", receivedPath)
	}
	for _, expected := range []string{"tinymonitor 已恢复", "东京主节点", "P95 延迟", "持续：12 分钟", "打开 tinymonitor", "#/nodes/tokyo-01?range=1h&alert=7"} {
		if !strings.Contains(receivedText, expected) {
			t.Fatalf("message missing %q: %s", expected, receivedText)
		}
	}
}

func TestTelegramSenderReturnsStableSanitizedErrorCode(t *testing.T) {
	t.Parallel()
	client := &http.Client{Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusTooManyRequests, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("token=do-not-leak"))}, nil
	})}
	sender := NewTelegramSender("123456789:secret-token", "-100123", "http://127.0.0.1:4312", client)
	sender.baseURL = "https://telegram.test"
	err := sender.Send(context.Background(), storage.NotificationJob{Kind: "trigger", Event: storage.AlertEvent{RuleType: "offline", NodeID: "tokyo-01", DisplayName: "东京主节点", StartedAt: time.Now(), LastObservedAt: time.Now()}})
	if ErrorCode(err) != "http_429" || strings.Contains(err.Error(), "secret-token") || strings.Contains(err.Error(), "do-not-leak") || strings.Contains(err.Error(), "telegram.test") {
		t.Fatalf("unsafe delivery error: %v", err)
	}
}

func TestWorkerRetriesTwiceThenMarksNotificationFailed(t *testing.T) {
	t.Parallel()
	store, now := seedNotificationJob(t, true)
	worker := Worker{Store: store, Sender: failingSender{}}
	for attempt, offset := range []time.Duration{0, time.Minute, 6 * time.Minute} {
		result, err := worker.Process(context.Background(), now.Add(offset))
		if err != nil || result.Processed != 1 || result.Failed != 1 {
			t.Fatalf("attempt %d result = %#v, error %v", attempt+1, result, err)
		}
	}
	result, err := worker.Process(context.Background(), now.Add(20*time.Minute))
	if err != nil || result.Processed != 0 {
		t.Fatalf("after final failure = %#v, error %v", result, err)
	}
	events, err := store.AlertEvents(context.Background(), storage.AlertQuery{State: "notification_failed", Start: now.Add(-time.Hour), Limit: 10})
	if err != nil || len(events) != 1 || events[0].TriggerNotificationStatus != "failed" {
		t.Fatalf("failed events = %#v, error %v", events, err)
	}
}

func TestWorkerMarksSuccessfulDeliverySent(t *testing.T) {
	t.Parallel()
	store, now := seedNotificationJob(t, true)
	worker := Worker{Store: store, Sender: successfulSender{}}
	result, err := worker.Process(context.Background(), now)
	if err != nil || result.Sent != 1 || result.Failed != 0 {
		t.Fatalf("successful result = %#v, error %v", result, err)
	}
	events, err := store.AlertEvents(context.Background(), storage.AlertQuery{State: "all", Start: now.Add(-time.Hour), Limit: 10})
	if err != nil || len(events) != 1 || events[0].TriggerNotificationStatus != "sent" {
		t.Fatalf("sent events = %#v, error %v", events, err)
	}
}

type failingSender struct{}

func (failingSender) Send(context.Context, storage.NotificationJob) error {
	return DeliveryError{Code: "network"}
}

type successfulSender struct{}

func (successfulSender) Send(context.Context, storage.NotificationJob) error { return nil }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (function roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return function(request)
}

func seedNotificationJob(t *testing.T, notify bool) (*storage.Store, time.Time) {
	t.Helper()
	store, err := storage.Open(filepath.Join(t.TempDir(), "tinyprobe.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	batch := protocol.Batch{SchemaVersion: protocol.SchemaVersion, AgentID: "tokyo-01", BatchID: "notification-node", GeneratedAt: now, AgentVersion: "dev", ConfigDigest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", SystemSamples: []protocol.SystemSample{{ObservedAt: now, MemoryTotalBytes: 1024, DiskTotalBytes: 1024}}}
	if _, err := store.AcceptBatchWithMetadata(context.Background(), batch, now, storage.NodeMetadata{DisplayName: "东京主节点"}); err != nil {
		t.Fatal(err)
	}
	_, err = store.ApplyAlertEvaluation(context.Background(), storage.AlertEvaluation{RuleKey: "offline:tokyo-01", RuleType: "offline", NodeID: "tokyo-01", Condition: hubalert.ConditionFiring, Value: 4, Threshold: 3, ObservedAt: now, Notify: notify})
	if err != nil {
		t.Fatal(err)
	}
	return store, now
}
