package runner

import (
	"context"
	cryptorand "crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"math/big"
	"net"
	"time"

	"tinyprobe/internal/agent/collect"
	agentconfig "tinyprobe/internal/agent/config"
	"tinyprobe/internal/agent/probe"
	"tinyprobe/internal/agent/transport"
	"tinyprobe/internal/protocol"
)

const (
	defaultPingInterval   = 5 * time.Second
	defaultUploadInterval = 15 * time.Second
	defaultRouteInterval  = 30 * time.Minute
	maxQueuedBatch        = 120
)

type Config struct {
	AgentID        string
	AgentVersion   string
	ConfigDigest   string
	Targets        []agentconfig.Target
	PingInterval   time.Duration
	UploadInterval time.Duration
	RouteInterval  time.Duration
	RouteOnce      bool
	DisableRoutes  bool
	RouteJitter    time.Duration
	RetryJitter    func(time.Duration) time.Duration
	OnEvent        func(Event)
	ObserveEgress  func(context.Context) (probe.EgressObservation, error)
}

type Event struct {
	Component  string     `json:"component"`
	Event      string     `json:"event"`
	BatchID    string     `json:"batch_id,omitempty"`
	QueueDepth int        `json:"queue_depth,omitempty"`
	RetryAt    *time.Time `json:"retry_at,omitempty"`
	ErrorCode  string     `json:"error_code,omitempty"`
	HTTPStatus int        `json:"http_status,omitempty"`
}

type Collector interface {
	Collect(context.Context) (collect.Snapshot, error)
}

type Prober interface {
	Sample(context.Context, agentconfig.Target) (probe.Observation, error)
}

type Tracer interface {
	Trace(context.Context, agentconfig.Target) (probe.TraceObservation, error)
}

type Sender interface {
	Submit(context.Context, protocol.Batch) (transport.SubmitResult, error)
}

type Clock interface {
	Now() time.Time
	NewTicker(time.Duration) Ticker
}

type Ticker interface {
	C() <-chan time.Time
	Stop()
}

type BatchIDGenerator func() (string, error)

type Runner struct {
	config    Config
	collector Collector
	prober    Prober
	tracer    Tracer
	sender    Sender
	clock     Clock
	batchIDs  BatchIDGenerator
	queue     []protocol.Batch
	retryBase time.Duration
	retryAt   time.Time
	failures  int
	onEvent   func(Event)

	firstUploadAccepted bool
}

type routeResult struct {
	routes []protocol.RouteSnapshot
}

func New(config Config, collector Collector, prober Prober, sender Sender, clock Clock, batchIDs BatchIDGenerator) *Runner {
	tracer, _ := prober.(Tracer)
	return &Runner{config: config, collector: collector, prober: prober, tracer: tracer, sender: sender, clock: clock, batchIDs: batchIDs, onEvent: config.OnEvent}
}

func (runner *Runner) Run(ctx context.Context) error {
	if runner.collector == nil || runner.prober == nil || runner.sender == nil || runner.clock == nil || runner.batchIDs == nil || len(runner.config.Targets) == 0 {
		return errors.New("Agent runner is not configured")
	}
	pingInterval, uploadEvery, routeEvery, firstRouteAt, err := runner.schedule()
	if err != nil {
		return err
	}
	runner.retryBase = pingInterval * time.Duration(uploadEvery)
	ticker := runner.clock.NewTicker(pingInterval)
	defer ticker.Stop()
	var samples []protocol.ProbeSample
	var routes []protocol.RouteSnapshot
	var egress *protocol.EgressObservation
	egressResults := make(chan probe.EgressObservation, 1)
	if runner.config.ObserveEgress != nil {
		go func() {
			result, _ := runner.config.ObserveEgress(ctx)
			select {
			case egressResults <- result:
			case <-ctx.Done():
			}
		}()
	}
	routeResults := make(chan routeResult, 1)
	routeRunning := false
	routeStarted := false
	ticks := 0
	nextRouteAt := firstRouteAt
	for {
		select {
		case <-ctx.Done():
			runner.flushOnShutdown()
			return nil
		case result := <-routeResults:
			routes = append(routes, result.routes...)
			routeRunning = false
		case result := <-egressResults:
			egress = &result
		case tickAt := <-ticker.C():
			for _, target := range runner.config.Targets {
				observation, err := runner.prober.Sample(ctx, target)
				if err != nil {
					samples = append(samples, protocol.ProbeSample{
						TargetID: target.ID, ObservedAt: tickAt.UTC(), Method: "icmp",
						Success: false, FailureKind: "command_failed",
					})
					continue
				}
				samples = append(samples, protocol.ProbeSample{
					TargetID: target.ID, ObservedAt: observation.ObservedAt.UTC(), Method: "icmp",
					RTTMS: observation.RTTMS, Success: observation.Success, FailureKind: observation.FailureKind,
				})
			}
			ticks++
			if !runner.config.DisableRoutes && runner.tracer != nil && ticks >= nextRouteAt && (!runner.config.RouteOnce || !routeStarted) {
				nextRouteAt += routeEvery
				if !routeRunning {
					routeRunning = true
					routeStarted = true
					go runner.traceRoutes(ctx, tickAt.UTC(), routeResults)
				}
			}
			if ticks%uploadEvery != 0 {
				continue
			}
			snapshot, err := runner.collector.Collect(ctx)
			if err != nil {
				return fmt.Errorf("collect system snapshot: %w", err)
			}
			batchID, err := runner.batchIDs()
			if err != nil {
				return fmt.Errorf("generate batch ID: %w", err)
			}
			routeCount := min(len(routes), protocol.MaxRouteSnapshots)
			batch := protocol.Batch{
				SchemaVersion: protocol.SchemaVersion,
				AgentID:       runner.config.AgentID, BatchID: batchID, GeneratedAt: tickAt.UTC(),
				AgentVersion: runner.config.AgentVersion, ConfigDigest: runner.config.ConfigDigest,
				SystemSamples: []protocol.SystemSample{systemSample(snapshot)},
				ProbeSamples:  samples,
				Routes:        routes[:routeCount:routeCount],
				Egress:        egress,
			}
			samples = nil
			routes = routes[routeCount:]
			egress = nil
			runner.enqueue(batch)
			for attempts := 0; attempts < batchBurstCapacity; attempts++ {
				if !runner.submitOldest(ctx, tickAt.UTC(), false) {
					break
				}
			}
		}
	}
}

const batchBurstCapacity = 2

func (runner *Runner) traceRoutes(ctx context.Context, observedAt time.Time, results chan<- routeResult) {
	routes := make([]protocol.RouteSnapshot, 0, len(runner.config.Targets))
	for _, target := range runner.config.Targets {
		observation, err := runner.tracer.Trace(ctx, target)
		if err != nil {
			routes = append(routes, protocol.RouteSnapshot{
				TargetID: target.ID, ObservedAt: observedAt, Visibility: "unavailable", FailureKind: "command_failed", Hops: []protocol.RouteHop{},
			})
			continue
		}
		route := protocol.RouteSnapshot{
			TargetID: target.ID, ObservedAt: observation.ObservedAt.UTC(), Visibility: string(observation.Route.Visibility), FailureKind: observation.Route.FailureKind,
			Method: "udp", ResolvedAddress: observation.ResolvedAddress,
			Hops: make([]protocol.RouteHop, 0, len(observation.Route.Hops)),
		}
		for _, hop := range observation.Route.Hops {
			route.Hops = append(route.Hops, protocol.RouteHop{Number: hop.Number, Address: hop.Address, RTTMS: hop.RTTMS})
		}
		if observation.ResolvedAddress != "" {
			reached := false
			for _, hop := range route.Hops {
				if hop.Address == observation.ResolvedAddress {
					reached = true
				}
			}
			route.Reached = &reached
		}
		routes = append(routes, route)
	}
	select {
	case results <- routeResult{routes: routes}:
	case <-ctx.Done():
	}
}

func (runner *Runner) schedule() (time.Duration, int, int, int, error) {
	ping := runner.config.PingInterval
	if ping == 0 {
		ping = defaultPingInterval
	}
	upload := runner.config.UploadInterval
	if upload == 0 {
		upload = defaultUploadInterval
	}
	route := runner.config.RouteInterval
	if route == 0 {
		route = defaultRouteInterval
	}
	if ping <= 0 || upload < ping || route < upload || upload%ping != 0 || route%ping != 0 {
		return 0, 0, 0, 0, errors.New("Agent intervals must be positive multiples with ping <= upload <= route")
	}
	if runner.config.RouteJitter < 0 || runner.config.RouteJitter > 90*time.Second {
		return 0, 0, 0, 0, errors.New("route jitter must be between 0 and 90 seconds")
	}
	uploadEvery := int(upload / ping)
	routeEvery := int(route / ping)
	jitterTicks := int((runner.config.RouteJitter + ping - 1) / ping)
	// Get initial route evidence shortly after startup; steady-state frequency is unchanged.
	return ping, uploadEvery, routeEvery, min(routeEvery, 2*uploadEvery) + jitterTicks, nil
}

func (runner *Runner) enqueue(batch protocol.Batch) {
	if len(runner.queue) == maxQueuedBatch {
		droppedBatchID := runner.queue[0].BatchID
		copy(runner.queue, runner.queue[1:])
		runner.queue[len(runner.queue)-1] = batch
		runner.failures = 0
		runner.retryAt = time.Time{}
		runner.emit(Event{Event: "queue_overflow_drop", BatchID: droppedBatchID, QueueDepth: len(runner.queue)})
		return
	}
	runner.queue = append(runner.queue, batch)
}

func (runner *Runner) submitOldest(ctx context.Context, now time.Time, ignoreSchedule bool) bool {
	if len(runner.queue) == 0 {
		return false
	}
	if !ignoreSchedule && !runner.retryAt.IsZero() && now.Before(runner.retryAt) {
		return false
	}
	batchID := runner.queue[0].BatchID
	previousFailures := runner.failures
	if _, err := runner.sender.Submit(ctx, runner.queue[0]); err == nil {
		runner.queue = runner.queue[1:]
		runner.failures = 0
		runner.retryAt = time.Time{}
		if !runner.firstUploadAccepted {
			runner.firstUploadAccepted = true
			runner.emit(Event{Event: "first_upload_accepted", BatchID: batchID})
		}
		if previousFailures > 0 {
			runner.emit(Event{Event: "upload_recovered", BatchID: batchID, QueueDepth: len(runner.queue)})
		}
		return true
	} else {
		code, status := uploadDiagnostic(err)
		var rejected *transport.SubmitError
		if errors.As(err, &rejected) && !rejected.Retryable {
			runner.queue = runner.queue[1:]
			runner.failures = 0
			runner.retryAt = time.Time{}
			runner.emit(Event{Event: "batch_rejected", BatchID: batchID, QueueDepth: len(runner.queue), ErrorCode: code, HTTPStatus: status})
			return true
		}
		runner.failures++
		delay := runner.retryBase * time.Duration(1<<min(runner.failures, 5))
		if delay > 5*time.Minute {
			delay = 5 * time.Minute
		}
		jitter := runner.retryJitter(delay / 4)
		runner.retryAt = now.Add(delay + jitter)
		retryAt := runner.retryAt
		runner.emit(Event{Event: "upload_retry_scheduled", BatchID: batchID, QueueDepth: len(runner.queue), RetryAt: &retryAt, ErrorCode: code, HTTPStatus: status})
		return false
	}
}

// Do not log error strings: URL, certificate, DNS and Hub error text may
// contain private or untrusted content. Only emit fixed diagnostic categories.
func uploadDiagnostic(err error) (string, int) {
	var rejected *transport.SubmitError
	if errors.As(err, &rejected) {
		code := "hub_rejected"
		switch rejected.Code {
		case "storage_unavailable", "server_busy", "rate_limited", "request_expired", "authentication_failed", "sample_time_out_of_range", "invalid_batch", "metadata_mismatch", "invalid_error_response", "not_found", "body_too_large", "invalid_body", "unsupported_media_type":
			code = rejected.Code
		}
		return code, rejected.StatusCode
	}
	if errors.Is(err, context.Canceled) {
		return "canceled", 0
	}
	var network net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &network) && network.Timeout() {
		return "timeout", 0
	}
	var verify *tls.CertificateVerificationError
	var authority x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var certificate x509.CertificateInvalidError
	if errors.As(err, &verify) || errors.As(err, &authority) || errors.As(err, &hostname) || errors.As(err, &certificate) {
		return "tls_certificate", 0
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return "dns", 0
	}
	var op *net.OpError
	if errors.As(err, &op) {
		return "network", 0
	}
	return "unknown", 0
}

func (runner *Runner) emit(event Event) {
	if runner.onEvent == nil {
		return
	}
	event.Component = "agent"
	runner.onEvent(event)
}

func (runner *Runner) flushOnShutdown() {
	if len(runner.queue) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	runner.submitOldest(ctx, time.Now().UTC(), true)
}

func (runner *Runner) retryJitter(maximum time.Duration) time.Duration {
	if maximum <= 0 {
		return 0
	}
	if runner.config.RetryJitter != nil {
		value := runner.config.RetryJitter(maximum)
		if value < 0 || value > maximum {
			return 0
		}
		return value
	}
	value, err := cryptorand.Int(cryptorand.Reader, big.NewInt(int64(maximum)+1))
	if err != nil {
		return 0
	}
	return time.Duration(value.Int64())
}

func systemSample(snapshot collect.Snapshot) protocol.SystemSample {
	return protocol.SystemSample{
		ObservedAt: snapshot.ObservedAt, CPUPercent: snapshot.CPUPercent, Load1: snapshot.Load1,
		MemoryUsedBytes: snapshot.MemoryUsedBytes, MemoryTotalBytes: snapshot.MemoryTotalBytes,
		SwapUsedBytes: snapshot.SwapUsedBytes, SwapTotalBytes: snapshot.SwapTotalBytes,
		DiskUsedBytes: snapshot.DiskUsedBytes, DiskTotalBytes: snapshot.DiskTotalBytes,
		RXBytes: snapshot.RXBytes, TXBytes: snapshot.TXBytes, UptimeSeconds: snapshot.UptimeSeconds,
		Traffic: snapshot.Traffic,
	}
}

type RealClock struct{}

func (RealClock) Now() time.Time {
	return time.Now()
}

func (RealClock) NewTicker(interval time.Duration) Ticker {
	return realTicker{Ticker: time.NewTicker(interval)}
}

type realTicker struct {
	*time.Ticker
}

func (ticker realTicker) C() <-chan time.Time {
	return ticker.Ticker.C
}
