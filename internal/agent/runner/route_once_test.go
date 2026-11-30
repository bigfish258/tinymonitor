package runner

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"tinyprobe/internal/agent/collect"
	agentconfig "tinyprobe/internal/agent/config"
	"tinyprobe/internal/agent/probe"
	"tinyprobe/internal/protocol"
)

type onceProber struct{ calls atomic.Int32 }

func (p *onceProber) Sample(context.Context, agentconfig.Target) (probe.Observation, error) {
	return probe.Observation{Success: true, RTTMS: number(1)}, nil
}
func (p *onceProber) Trace(context.Context, agentconfig.Target) (probe.TraceObservation, error) {
	p.calls.Add(1)
	return probe.TraceObservation{ObservedAt: time.Now(), ResolvedAddress: "1.1.1.1", Route: probe.Route{Visibility: probe.RouteVisible, Hops: []probe.RouteHop{{Number: 1, Address: "1.1.1.1", RTTMS: number(2)}}}}, nil
}

func TestRouteOnceDoesNotRepeatWhileMetricsContinue(t *testing.T) {
	now := time.Now()
	ticker := &fakeTicker{channel: make(chan time.Time)}
	prober := &onceProber{}
	sender := &fakeSender{submitted: make(chan protocol.Batch, 20)}
	agent := New(Config{AgentID: "node", Targets: []agentconfig.Target{{ID: "target", Address: "1.1.1.1"}}, PingInterval: time.Second, UploadInterval: time.Second, RouteInterval: time.Second, RouteOnce: true}, fakeCollector{snapshot: collect.Snapshot{ObservedAt: now}}, prober, sender, fakeClock{now: now, ticker: ticker}, func() (string, error) { return "batch", nil })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- agent.Run(ctx) }()
	defer func() { cancel(); <-done }()
	uploadedRoute := false
	for i := 1; i <= 20; i++ {
		ticker.channel <- now.Add(time.Duration(i) * time.Second)
		select {
		case batch := <-sender.submitted:
			if len(batch.ProbeSamples) != 1 {
				t.Fatal("quality sampling stopped")
			}
			if len(batch.Routes) > 0 {
				uploadedRoute = true
				if batch.Routes[0].Reached == nil || !*batch.Routes[0].Reached || batch.Routes[0].Hops[0].RTTMS == nil {
					t.Fatal("route metadata missing")
				}
			}
		case <-time.After(time.Second):
			t.Fatal("upload blocked")
		}
	}
	if prober.calls.Load() != 1 {
		t.Fatalf("trace calls=%d, expected exactly one", prober.calls.Load())
	}
	if !uploadedRoute {
		t.Fatal("initial route never uploaded")
	}
}

func TestEgressOnceDoesNotBlockMonitoring(t *testing.T) {
	now := time.Now()
	ticker := &fakeTicker{channel: make(chan time.Time)}
	sender := &fakeSender{submitted: make(chan protocol.Batch, 20)}
	release := make(chan struct{})
	var calls atomic.Int32
	prober := &onceProber{}
	agent := New(Config{AgentID: "node", Targets: []agentconfig.Target{{ID: "target", Address: "1.1.1.1"}}, DisableRoutes: true, PingInterval: time.Second, UploadInterval: time.Second, ObserveEgress: func(ctx context.Context) (probe.EgressObservation, error) {
		calls.Add(1)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return probe.EgressObservation{Status: "ready", IP: "1.0.0.1", Source: protocol.EgressSource, ObservedAt: now}, nil
	}}, fakeCollector{snapshot: collect.Snapshot{ObservedAt: now}}, prober, sender, fakeClock{now: now, ticker: ticker}, func() (string, error) { return "batch", nil })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- agent.Run(ctx) }()
	defer func() { cancel(); <-done }()
	count := 0
	for i := 1; i <= 20; i++ {
		// 给异步查询结果一次调度机会；假时钟本身不会推进 goroutine。
		time.Sleep(time.Millisecond)
		ticker.channel <- now.Add(time.Duration(i) * time.Second)
		select {
		case batch := <-sender.submitted:
			if len(batch.ProbeSamples) != 1 {
				t.Fatal("monitoring stopped")
			}
			if batch.Egress != nil {
				count++
			}
		case <-time.After(time.Second):
			t.Fatal("monitoring blocked by egress")
		}
		if i == 1 {
			close(release)
		}
	}
	if calls.Load() != 1 || count != 1 {
		t.Fatalf("calls=%d reports=%d", calls.Load(), count)
	}
	if prober.calls.Load() != 0 {
		t.Fatal("disabled routes were traced")
	}
}

func TestFifteenRoutesFitSuccessiveQualityBatches(t *testing.T) {
	now := time.Now()
	ticker := &fakeTicker{channel: make(chan time.Time)}
	sender := &fakeSender{submitted: make(chan protocol.Batch, 1)}
	var targets []agentconfig.Target
	for i := 0; i < 15; i++ {
		targets = append(targets, agentconfig.Target{ID: fmt.Sprintf("target-%d", i), Address: "127.0.0.1"})
	}
	agent := New(Config{AgentID: "node", Targets: targets, RouteInterval: 15 * time.Second, RouteOnce: true}, fakeCollector{}, &onceProber{}, sender, fakeClock{now: now, ticker: ticker}, func() (string, error) { return "batch", nil })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- agent.Run(ctx) }()
	defer func() { cancel(); <-done }()
	received := 0
	for tick := 1; tick <= 90; tick++ {
		ticker.channel <- now.Add(time.Duration(tick) * 5 * time.Second)
		if tick%3 != 0 {
			continue
		}
		batch := <-sender.submitted
		if len(batch.ProbeSamples) != 45 {
			t.Fatalf("quality samples = %d", len(batch.ProbeSamples))
		}
		if len(batch.Routes) == 0 {
			continue
		}
		want := min(protocol.MaxRouteSnapshots, len(targets)-received)
		if len(batch.Routes) != want {
			t.Fatalf("route batch = %d, want %d", len(batch.Routes), want)
		}
		for _, r := range batch.Routes {
			if r.TargetID != targets[received].ID {
				t.Fatalf("route %d: %s", received, r.TargetID)
			}
			received++
		}
	}
	if received != len(targets) {
		t.Fatalf("received %d of %d routes", received, len(targets))
	}
}
