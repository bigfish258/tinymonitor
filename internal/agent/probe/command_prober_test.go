package probe

import (
	"context"
	"errors"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"

	agentconfig "tinyprobe/internal/agent/config"
)

func TestCommandProberUsesFixedExecutablesAndReturnsEvidence(t *testing.T) {
	t.Parallel()

	executor := &fixtureExecutor{results: map[string]commandFixture{
		"/bin/ping": {
			output: []byte("64 bytes from 202.96.209.5: icmp_seq=1 ttl=51 time=10.0 ms\n64 bytes from 202.96.209.5: icmp_seq=2 ttl=51 time=20.0 ms\n3 packets transmitted, 2 received, 33.333% packet loss\n"),
			err:    fixtureExitError{code: 1},
		},
		"/usr/bin/traceroute": {
			output: []byte("traceroute to 202.96.209.5 (202.96.209.5), 8 hops max\n 1  10.0.0.1  0.4 ms\n 2  203.0.113.9  151 ms\n"),
		},
	}}
	observedAt := time.Date(2026, 9, 1, 15, 0, 0, 0, time.UTC)
	prober := NewCommandProber(executor, fixtureResolver{}, "/bin/ping", "/usr/bin/traceroute", 3, func() time.Time { return observedAt })

	result, err := prober.Probe(context.Background(), agentconfig.Target{ID: "shanghai-telecom", Address: "202.96.209.5"})
	if err != nil {
		t.Fatalf("Probe returned error: %v", err)
	}

	wantCalls := []commandCall{
		{path: "/bin/ping", args: []string{"-n", "-c", "3", "-W", "2", "202.96.209.5"}},
		{path: "/usr/bin/traceroute", args: []string{"-n", "-m", "20", "-w", "1", "-q", "1", "202.96.209.5"}},
	}
	if !reflect.DeepEqual(executor.calls, wantCalls) {
		t.Fatalf("command calls = %#v, want %#v", executor.calls, wantCalls)
	}
	assertClose(t, "P50", requiredMetric(t, "P50", result.Summary.P50MS), 15)
	assertClose(t, "P95", requiredMetric(t, "P95", result.Summary.P95MS), 19.5)
	assertClose(t, "Loss", result.Summary.LossPercent, 100.0/3.0)
	if result.ObservedAt != observedAt || result.Method != "icmp" || result.ResolvedAddress != "202.96.209.5" || result.Route.Visibility != RouteVisible || len(result.Route.Hops) != 2 {
		t.Fatalf("result = %#v, want timestamped ICMP evidence with visible route", result)
	}
}

func TestCommandProberDoesNotReportCommandStartupFailureAsPacketLoss(t *testing.T) {
	t.Parallel()

	executor := &fixtureExecutor{results: map[string]commandFixture{
		"/bin/ping": {err: errors.New("permission denied")},
	}}
	prober := NewCommandProber(executor, fixtureResolver{}, "/bin/ping", "", 3, time.Now)

	_, err := prober.Probe(context.Background(), agentconfig.Target{ID: "primary", Address: "202.96.209.5"})
	if err == nil || !strings.Contains(err.Error(), "execute ping") {
		t.Fatalf("Probe error = %v, want explicit ping execution failure", err)
	}
}

func TestCommandProberResolvesDNSOnceAndRecordsActualAddress(t *testing.T) {
	t.Parallel()

	executor := &fixtureExecutor{results: map[string]commandFixture{
		"/bin/ping": {output: []byte("64 bytes from 203.0.113.20: icmp_seq=1 ttl=51 time=10.0 ms\n")},
	}}
	resolver := fixtureResolver{addresses: []net.IPAddr{{IP: net.ParseIP("2001:db8::20")}, {IP: net.ParseIP("203.0.113.20")}}}
	prober := NewCommandProber(executor, resolver, "/bin/ping", "", 1, time.Now)

	result, err := prober.Probe(context.Background(), agentconfig.Target{ID: "dns-primary", Address: "return.example.com"})
	if err != nil {
		t.Fatalf("Probe returned error: %v", err)
	}
	if result.ResolvedAddress != "203.0.113.20" {
		t.Fatalf("resolved address = %q, want preferred IPv4 address", result.ResolvedAddress)
	}
	wantCall := commandCall{path: "/bin/ping", args: []string{"-n", "-c", "1", "-W", "2", "203.0.113.20"}}
	if len(executor.calls) != 1 || !reflect.DeepEqual(executor.calls[0], wantCall) {
		t.Fatalf("command calls = %#v, want %#v", executor.calls, wantCall)
	}
}

func TestCommandProberRecordsRouteTimeoutReason(t *testing.T) {
	t.Parallel()

	executor := &fixtureExecutor{results: map[string]commandFixture{
		"/bin/ping":           {output: []byte("64 bytes from 202.96.209.5: icmp_seq=1 ttl=51 time=10.0 ms\n")},
		"/usr/bin/traceroute": {err: context.DeadlineExceeded},
	}}
	prober := NewCommandProber(executor, fixtureResolver{}, "/bin/ping", "/usr/bin/traceroute", 1, time.Now)

	result, err := prober.Probe(context.Background(), agentconfig.Target{ID: "primary", Address: "202.96.209.5"})
	if err != nil {
		t.Fatalf("Probe returned error: %v", err)
	}
	if result.Route.Visibility != RouteUnavailable || result.Route.FailureKind != "timeout" {
		t.Fatalf("route = %#v, want unavailable timeout diagnosis", result.Route)
	}
}

func TestCommandProberSamplesOneRawObservation(t *testing.T) {
	t.Parallel()

	executor := &fixtureExecutor{results: map[string]commandFixture{
		"/bin/ping": {output: []byte("64 bytes from 202.96.209.5: icmp_seq=1 ttl=51 time=12.5 ms\n")},
	}}
	observedAt := time.Date(2026, 9, 2, 0, 0, 5, 0, time.UTC)
	prober := NewCommandProber(executor, fixtureResolver{}, "/bin/ping", "", 12, func() time.Time { return observedAt })

	observation, err := prober.Sample(context.Background(), agentconfig.Target{ID: "return-path", Address: "202.96.209.5"})
	if err != nil {
		t.Fatalf("Sample returned error: %v", err)
	}
	wantCall := commandCall{path: "/bin/ping", args: []string{"-n", "-c", "1", "-W", "2", "202.96.209.5"}}
	if len(executor.calls) != 1 || !reflect.DeepEqual(executor.calls[0], wantCall) {
		t.Fatalf("command calls = %#v, want one bounded ping %#v", executor.calls, wantCall)
	}
	if !observation.Success || observation.RTTMS == nil || *observation.RTTMS != 12.5 || observation.ObservedAt != observedAt {
		t.Fatalf("observation = %#v, want timestamped raw RTT 12.5", observation)
	}
}

func TestCommandProberTraceReportsMissingExecutableWithoutFailingAgent(t *testing.T) {
	t.Parallel()

	observedAt := time.Date(2026, 9, 2, 0, 30, 0, 0, time.UTC)
	prober := NewCommandProber(&fixtureExecutor{}, fixtureResolver{}, "/bin/ping", "", 12, func() time.Time { return observedAt })

	observation, err := prober.Trace(context.Background(), agentconfig.Target{ID: "return-path", Address: "202.96.209.5"})
	if err != nil {
		t.Fatalf("Trace returned error: %v", err)
	}
	if observation.ObservedAt != observedAt || observation.Route.Visibility != RouteUnavailable || observation.Route.FailureKind != "executable_missing" {
		t.Fatalf("trace observation = %#v, want explicit optional executable diagnosis", observation)
	}
}

type commandFixture struct {
	output []byte
	err    error
}

type fixtureExecutor struct {
	results map[string]commandFixture
	calls   []commandCall
}

type commandCall struct {
	path string
	args []string
}

type fixtureExitError struct {
	code int
}

func (err fixtureExitError) Error() string {
	return "exit status"
}

func (err fixtureExitError) ExitCode() int {
	return err.code
}

type fixtureResolver struct {
	addresses []net.IPAddr
	err       error
}

func (resolver fixtureResolver) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	return resolver.addresses, resolver.err
}

func (executor *fixtureExecutor) Run(_ context.Context, path string, args ...string) ([]byte, error) {
	executor.calls = append(executor.calls, commandCall{path: path, args: append([]string(nil), args...)})
	fixture := executor.results[path]
	return fixture.output, fixture.err
}
