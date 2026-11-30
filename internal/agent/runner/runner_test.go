package runner

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"tinyprobe/internal/agent/collect"
	agentconfig "tinyprobe/internal/agent/config"
	"tinyprobe/internal/agent/probe"
	"tinyprobe/internal/agent/transport"
	"tinyprobe/internal/protocol"
)

func TestInitialRouteIsPromptButSteadyIntervalUnchanged(t *testing.T) {
	r := &Runner{config: Config{RouteJitter: 90 * time.Second}}
	ping, upload, route, initial, err := r.schedule()
	if err != nil || ping != 5*time.Second || upload != 3 || route != 360 || initial != 24 {
		t.Fatalf("schedule = %v %d %d %d %v", ping, upload, route, initial, err)
	}
}

func TestRunnerReportsSafeUploadFailureCategories(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failure error
		code    string
		status  int
	}{
		{"timeout", context.DeadlineExceeded, "timeout", 0},
		{"tls", x509.UnknownAuthorityError{}, "tls_certificate", 0},
		{"dns", &net.DNSError{Err: "SECRET", Name: "private.example", IsNotFound: true}, "dns", 0},
		{"network", &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("SECRET")}, "network", 0},
		{"storage", &transport.SubmitError{StatusCode: 503, Code: "storage_unavailable", Retryable: true}, "storage_unavailable", 503},
		{"untrusted hub code", &transport.SubmitError{StatusCode: 400, Code: "SECRET", Retryable: false}, "hub_rejected", 400},
		{"unknown", errors.New("SECRET"), "unknown", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Date(2026, 9, 7, 0, 0, 0, 0, time.UTC)
			ticker := &fakeTicker{channel: make(chan time.Time, 3)}
			events := make(chan Event, 4)
			sender := &fakeSender{submitted: make(chan protocol.Batch, 4), results: []error{tc.failure}}
			agent := New(Config{AgentID: "tokyo-01", Targets: []agentconfig.Target{{ID: "public-dns", Address: "1.1.1.1"}}, OnEvent: func(e Event) { events <- e }}, fakeCollector{}, &fakeProber{observations: []probe.Observation{{}, {}, {}}}, sender, fakeClock{now: start, ticker: ticker}, func() (string, error) { return "batch-diagnostic", nil })
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- agent.Run(ctx) }()
			defer func() { cancel(); <-done }()
			for i := 1; i <= 3; i++ {
				ticker.channel <- start.Add(time.Duration(i) * 5 * time.Second)
			}
			select {
			case event := <-events:
				payload, err := json.Marshal(event)
				if err != nil {
					t.Fatal(err)
				}
				var logged map[string]any
				if err := json.Unmarshal(payload, &logged); err != nil {
					t.Fatal(err)
				}
				if logged["error_code"] != tc.code {
					t.Fatalf("diagnostic %s, want %s", payload, tc.code)
				}
				if tc.status != 0 && logged["http_status"] != float64(tc.status) {
					t.Fatalf("HTTP status missing: %s", payload)
				}
				if strings.Contains(string(payload), "SECRET") || strings.Contains(string(payload), "private.example") {
					t.Fatalf("private error content leaked: %s", payload)
				}
			case <-time.After(time.Second):
				t.Fatal("missing failure event")
			}
		})
	}
}

func TestRunnerConfirmsFirstAcceptedUploadOnlyOnce(t *testing.T) {
	for _, tc := range []struct {
		name    string
		results []error
		want    []string
	}{
		{"normal uploads", []error{nil, nil}, []string{"first_upload_accepted"}},
		{"only failed", []error{context.DeadlineExceeded}, []string{"upload_retry_scheduled"}},
		{"recovered first upload", []error{context.DeadlineExceeded, nil, nil}, []string{"upload_retry_scheduled", "first_upload_accepted", "upload_recovered"}},
		{"rejected then accepted", []error{&transport.SubmitError{StatusCode: 401, Retryable: false}, nil}, []string{"batch_rejected", "first_upload_accepted"}},
		{"later recovery", []error{nil, context.DeadlineExceeded, nil}, []string{"first_upload_accepted", "upload_retry_scheduled", "upload_recovered"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var events []Event
			sender := &fakeSender{submitted: make(chan protocol.Batch, len(tc.results)), results: append([]error(nil), tc.results...)}
			agent := &Runner{sender: sender, retryBase: time.Second, onEvent: func(event Event) { events = append(events, event) }}
			for index := range tc.results {
				if len(agent.queue) == 0 {
					agent.enqueue(protocol.Batch{BatchID: fmt.Sprintf("batch-%d", index)})
				}
				agent.submitOldest(context.Background(), time.Now(), true)
			}
			if len(events) != len(tc.want) {
				t.Fatalf("events = %#v, want %v", events, tc.want)
			}
			for index, event := range events {
				if event.Component != "agent" || event.Event != tc.want[index] || event.BatchID == "" {
					t.Fatalf("event %d = %#v, want %s with safe batch identity", index, event, tc.want[index])
				}
			}
		})
	}
}

func TestRunnerDropsOldestBatchWhenQueueReachesBound(t *testing.T) {
	t.Parallel()

	var events []Event
	agent := &Runner{failures: 3, retryAt: time.Now().Add(time.Minute), onEvent: func(event Event) { events = append(events, event) }}
	for index := 0; index < maxQueuedBatch; index++ {
		agent.enqueue(protocol.Batch{BatchID: fmt.Sprintf("batch-%03d", index)})
	}
	agent.enqueue(protocol.Batch{BatchID: "batch-newest"})
	if len(agent.queue) != maxQueuedBatch || agent.queue[0].BatchID != "batch-001" || agent.queue[len(agent.queue)-1].BatchID != "batch-newest" {
		t.Fatalf("bounded queue = %#v, want oldest batch dropped", agent.queue)
	}
	if agent.failures != 0 || !agent.retryAt.IsZero() {
		t.Fatalf("retry state = failures %d, retry_at %s; want reset after dropping oldest", agent.failures, agent.retryAt)
	}
	if len(events) != 1 || events[0].Component != "agent" || events[0].Event != "queue_overflow_drop" || events[0].BatchID != "batch-000" || events[0].QueueDepth != maxQueuedBatch {
		t.Fatalf("queue events = %#v, want observable dropped-batch gap", events)
	}
}

func TestRunnerUploadsThreeRawSamplesEveryFifteenSeconds(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC)
	ticker := &fakeTicker{channel: make(chan time.Time, 3)}
	clock := fakeClock{now: start, ticker: ticker}
	collector := fakeCollector{snapshot: collect.Snapshot{
		ObservedAt: start.Add(15 * time.Second), CPUPercent: 4.5,
		MemoryUsedBytes: 512, MemoryTotalBytes: 1024, DiskUsedBytes: 100, DiskTotalBytes: 1000,
	}}
	prober := &fakeProber{observations: []probe.Observation{
		{ObservedAt: start.Add(5 * time.Second), RTTMS: number(40), Success: true},
		{ObservedAt: start.Add(10 * time.Second), FailureKind: "timeout"},
		{ObservedAt: start.Add(15 * time.Second), RTTMS: number(42), Success: true},
	}, trace: probe.TraceObservation{
		ObservedAt: start.Add(15 * time.Second),
		Route:      probe.Route{Visibility: probe.RouteVisible, Hops: []probe.RouteHop{{Number: 1, Address: "10.0.0.1"}}},
	}}
	sender := &fakeSender{submitted: make(chan protocol.Batch, 1)}
	agent := New(Config{
		AgentID: "tokyo-01", AgentVersion: "dev",
		ConfigDigest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Targets:      []agentconfig.Target{{ID: "return-path", Address: "202.96.209.5"}},
		PingInterval: 5 * time.Second, UploadInterval: 15 * time.Second, RouteInterval: 30 * time.Second,
	}, collector, prober, sender, clock, func() (string, error) { return "batch-0001", nil })

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- agent.Run(ctx) }()
	for offset := 5; offset <= 15; offset += 5 {
		ticker.channel <- start.Add(time.Duration(offset) * time.Second)
	}

	select {
	case batch := <-sender.submitted:
		if batch.BatchID != "batch-0001" || len(batch.SystemSamples) != 1 || len(batch.ProbeSamples) != 3 || len(batch.Routes) != 0 {
			t.Fatalf("submitted batch = %#v, want system, three probes, and no route before its schedule", batch)
		}
		if batch.ProbeSamples[1].Success || batch.ProbeSamples[1].FailureKind != "timeout" {
			t.Fatalf("failed sample = %#v, want explicit timeout", batch.ProbeSamples[1])
		}
	case <-time.After(time.Second):
		t.Fatal("Runner did not submit a batch after three ticks")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
}

func TestRunnerDoesNotLetSlowRouteTraceBlockPingAndUpload(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 9, 2, 0, 30, 0, 0, time.UTC)
	ticker := &fakeTicker{channel: make(chan time.Time, 6)}
	prober := &fakeProber{
		observations: []probe.Observation{
			{ObservedAt: start.Add(5 * time.Second), RTTMS: number(40), Success: true},
			{ObservedAt: start.Add(10 * time.Second), RTTMS: number(41), Success: true},
			{ObservedAt: start.Add(15 * time.Second), RTTMS: number(42), Success: true},
		},
		traceStarted: make(chan struct{}),
		traceRelease: make(chan struct{}),
	}
	sender := &fakeSender{submitted: make(chan protocol.Batch, 2)}
	agent := New(Config{
		AgentID: "tokyo-01", AgentVersion: "dev",
		ConfigDigest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Targets:      []agentconfig.Target{{ID: "return-path", Address: "202.96.209.5"}},
		PingInterval: 5 * time.Second, UploadInterval: 15 * time.Second, RouteInterval: 15 * time.Second,
	}, fakeCollector{snapshot: collect.Snapshot{
		ObservedAt: start, MemoryTotalBytes: 1024, DiskTotalBytes: 1000,
	}}, prober, sender, fakeClock{now: start, ticker: ticker}, func() (string, error) { return "batch-route", nil })

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- agent.Run(ctx) }()
	for offset := 5; offset <= 15; offset += 5 {
		ticker.channel <- start.Add(time.Duration(offset) * time.Second)
	}
	select {
	case <-prober.traceStarted:
	case <-time.After(time.Second):
		t.Fatal("route trace did not start on schedule")
	}
	select {
	case batch := <-sender.submitted:
		if len(batch.ProbeSamples) != 3 {
			t.Fatalf("batch probes = %d, want upload to continue while route trace is blocked", len(batch.ProbeSamples))
		}
	case <-time.After(time.Second):
		t.Fatal("slow route trace blocked the scheduled upload")
	}
	close(prober.traceRelease)
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
}

func TestRunnerRetainsFailedBatchUntilExponentialRetryWindow(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 9, 2, 1, 0, 0, 0, time.UTC)
	ticker := &fakeTicker{channel: make(chan time.Time, 9)}
	observations := make([]probe.Observation, 9)
	for index := range observations {
		observations[index] = probe.Observation{ObservedAt: start.Add(time.Duration(index+1) * 5 * time.Second), RTTMS: number(40), Success: true}
	}
	prober := &fakeProber{observations: observations}
	sender := &fakeSender{submitted: make(chan protocol.Batch, 8), results: []error{errors.New("network unavailable"), nil}}
	batchNumber := 0
	agent := New(Config{
		AgentID: "tokyo-01", AgentVersion: "dev",
		ConfigDigest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Targets:      []agentconfig.Target{{ID: "return-path", Address: "202.96.209.5"}},
		RetryJitter:  func(time.Duration) time.Duration { return 0 },
	}, fakeCollector{snapshot: collect.Snapshot{
		ObservedAt: start, MemoryTotalBytes: 1024, DiskTotalBytes: 1000,
	}}, prober, sender, fakeClock{now: start, ticker: ticker}, func() (string, error) {
		batchNumber++
		return "batch-" + string(rune('0'+batchNumber)), nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- agent.Run(ctx) }()
	for offset := 5; offset <= 30; offset += 5 {
		ticker.channel <- start.Add(time.Duration(offset) * time.Second)
	}
	first := <-sender.submitted
	if first.BatchID != "batch-1" {
		t.Fatalf("first attempt batch = %q, want batch-1", first.BatchID)
	}
	select {
	case unexpected := <-sender.submitted:
		t.Fatalf("retried too early with batch %q", unexpected.BatchID)
	case <-time.After(50 * time.Millisecond):
	}
	for offset := 35; offset <= 45; offset += 5 {
		ticker.channel <- start.Add(time.Duration(offset) * time.Second)
	}
	select {
	case retried := <-sender.submitted:
		if retried.BatchID != "batch-1" {
			t.Fatalf("retried batch = %q, want oldest batch-1", retried.BatchID)
		}
	case <-time.After(time.Second):
		t.Fatal("Runner did not retry the oldest batch after backoff")
	}
	select {
	case drained := <-sender.submitted:
		if drained.BatchID != "batch-2" {
			t.Fatalf("drained batch = %q, want next queued batch-2", drained.BatchID)
		}
	case <-time.After(time.Second):
		t.Fatal("Runner did not use the recovery burst to drain the next queued batch")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
}

type fakeClock struct {
	now    time.Time
	ticker *fakeTicker
}

func (clock fakeClock) Now() time.Time {
	return clock.now
}

func (clock fakeClock) NewTicker(time.Duration) Ticker {
	return clock.ticker
}

type fakeTicker struct {
	channel chan time.Time
}

func (ticker *fakeTicker) C() <-chan time.Time {
	return ticker.channel
}

func (ticker *fakeTicker) Stop() {}

type fakeCollector struct {
	snapshot collect.Snapshot
}

func (collector fakeCollector) Collect(context.Context) (collect.Snapshot, error) {
	return collector.snapshot, nil
}

type fakeProber struct {
	mu           sync.Mutex
	observations []probe.Observation
	trace        probe.TraceObservation
	traceStarted chan struct{}
	traceRelease chan struct{}
}

func (prober *fakeProber) Trace(context.Context, agentconfig.Target) (probe.TraceObservation, error) {
	if prober.traceStarted != nil {
		close(prober.traceStarted)
	}
	if prober.traceRelease != nil {
		<-prober.traceRelease
	}
	return prober.trace, nil
}

func (prober *fakeProber) Sample(context.Context, agentconfig.Target) (probe.Observation, error) {
	prober.mu.Lock()
	defer prober.mu.Unlock()
	observation := prober.observations[0]
	prober.observations = prober.observations[1:]
	return observation, nil
}

type fakeSender struct {
	submitted chan protocol.Batch
	mu        sync.Mutex
	results   []error
}

func (sender *fakeSender) Submit(_ context.Context, batch protocol.Batch) (transport.SubmitResult, error) {
	sender.submitted <- batch
	sender.mu.Lock()
	defer sender.mu.Unlock()
	if len(sender.results) > 0 {
		err := sender.results[0]
		sender.results = sender.results[1:]
		return transport.SubmitResult{Accepted: err == nil}, err
	}
	return transport.SubmitResult{Accepted: true}, nil
}

func number(value float64) *float64 {
	return &value
}
