package probe

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"time"

	agentconfig "tinyprobe/internal/agent/config"
)

var pingRTTPattern = regexp.MustCompile(`time[=<]([0-9]+(?:\.[0-9]+)?)\s*ms`)

type CommandExecutor interface {
	Run(context.Context, string, ...string) ([]byte, error)
}

type OSCommandExecutor struct{}

func (OSCommandExecutor) Run(ctx context.Context, path string, args ...string) ([]byte, error) {
	command := exec.CommandContext(ctx, path, args...)
	command.Env = append(os.Environ(), "LC_ALL=C", "LANG=C")
	return command.CombinedOutput()
}

type AddressResolver interface {
	LookupIPAddr(context.Context, string) ([]net.IPAddr, error)
}

type CommandProber struct {
	executor       CommandExecutor
	resolver       AddressResolver
	pingPath       string
	traceroutePath string
	count          int
	now            func() time.Time
}

type Observation struct {
	ObservedAt      time.Time
	ResolvedAddress string
	RTTMS           *float64
	Success         bool
	FailureKind     string
}

type TraceObservation struct {
	ObservedAt      time.Time
	ResolvedAddress string
	Route           Route
}

func NewCommandProber(executor CommandExecutor, resolver AddressResolver, pingPath, traceroutePath string, count int, now func() time.Time) *CommandProber {
	return &CommandProber{executor: executor, resolver: resolver, pingPath: pingPath, traceroutePath: traceroutePath, count: count, now: now}
}

func (prober *CommandProber) Sample(ctx context.Context, target agentconfig.Target) (Observation, error) {
	if prober.executor == nil || prober.pingPath == "" {
		return Observation{}, errors.New("command prober is not configured")
	}
	resolvedAddress, err := prober.resolveAddress(ctx, target.Address)
	if err != nil {
		return Observation{}, fmt.Errorf("resolve target: %w", err)
	}
	pingContext, cancelPing := context.WithTimeout(ctx, 5*time.Second)
	output, pingErr := prober.executor.Run(pingContext, prober.pingPath, "-n", "-c", "1", "-W", "2", resolvedAddress)
	contextErr := pingContext.Err()
	cancelPing()
	if contextErr != nil || errors.Is(pingErr, context.DeadlineExceeded) || errors.Is(pingErr, context.Canceled) {
		if contextErr == nil {
			contextErr = pingErr
		}
		return Observation{}, fmt.Errorf("ping target: %w", contextErr)
	}
	now := time.Now
	if prober.now != nil {
		now = prober.now
	}
	observation := Observation{ObservedAt: now().UTC(), ResolvedAddress: resolvedAddress}
	if pingErr != nil {
		if isNoReplyExit(pingErr) {
			observation.FailureKind = "timeout"
			return observation, nil
		}
		return Observation{}, fmt.Errorf("execute ping: %w", pingErr)
	}
	samples, err := parsePingSamples(output)
	if err != nil {
		return Observation{}, err
	}
	if len(samples) != 1 {
		return Observation{}, errors.New("ping output did not contain exactly one RTT sample")
	}
	rtt := float64(samples[0].RTT) / float64(time.Millisecond)
	observation.RTTMS = &rtt
	observation.Success = true
	return observation, nil
}

func (prober *CommandProber) Trace(ctx context.Context, target agentconfig.Target) (TraceObservation, error) {
	if prober.executor == nil {
		return TraceObservation{}, errors.New("command prober is not configured")
	}
	resolvedAddress, err := prober.resolveAddress(ctx, target.Address)
	if err != nil {
		return TraceObservation{}, fmt.Errorf("resolve target: %w", err)
	}
	return TraceObservation{
		ObservedAt: prober.currentTime(), ResolvedAddress: resolvedAddress,
		Route: prober.traceResolved(ctx, resolvedAddress),
	}, nil
}

func (prober *CommandProber) Probe(ctx context.Context, target agentconfig.Target) (Result, error) {
	if prober.executor == nil || prober.pingPath == "" || prober.count <= 0 {
		return Result{}, fmt.Errorf("command prober is not configured")
	}
	resolvedAddress, err := prober.resolveAddress(ctx, target.Address)
	if err != nil {
		return Result{}, fmt.Errorf("resolve target: %w", err)
	}

	pingTimeout := time.Duration(prober.count)*3*time.Second + 2*time.Second
	pingContext, cancelPing := context.WithTimeout(ctx, pingTimeout)
	pingOutput, pingErr := prober.executor.Run(pingContext, prober.pingPath, "-n", "-c", strconv.Itoa(prober.count), "-W", "2", resolvedAddress)
	pingContextErr := pingContext.Err()
	cancelPing()
	if pingContextErr != nil || errors.Is(pingErr, context.DeadlineExceeded) || errors.Is(pingErr, context.Canceled) {
		if pingContextErr == nil {
			pingContextErr = pingErr
		}
		return Result{}, fmt.Errorf("ping target: %w", pingContextErr)
	}
	if pingErr != nil && !isNoReplyExit(pingErr) {
		return Result{}, fmt.Errorf("execute ping: %w", pingErr)
	}

	samples, err := parsePingSamples(pingOutput)
	if err != nil {
		return Result{}, err
	}
	summary, err := Summarize(prober.count, samples)
	if err != nil {
		return Result{}, err
	}

	route := prober.traceResolved(ctx, resolvedAddress)

	now := time.Now
	if prober.now != nil {
		now = prober.now
	}
	return Result{ObservedAt: now().UTC(), Method: "icmp", ResolvedAddress: resolvedAddress, Summary: summary, Route: route}, nil
}

func (prober *CommandProber) traceResolved(ctx context.Context, resolvedAddress string) Route {
	if prober.traceroutePath == "" {
		return Route{Visibility: RouteUnavailable, FailureKind: "executable_missing"}
	}
	routeContext, cancelRoute := context.WithTimeout(ctx, 25*time.Second)
	routeOutput, routeErr := prober.executor.Run(routeContext, prober.traceroutePath, "-n", "-m", "20", "-w", "1", "-q", "1", resolvedAddress)
	routeContextErr := routeContext.Err()
	cancelRoute()
	switch {
	case routeContextErr != nil || errors.Is(routeErr, context.DeadlineExceeded) || errors.Is(routeErr, context.Canceled):
		return Route{Visibility: RouteUnavailable, FailureKind: "timeout"}
	case len(routeOutput) > 0:
		parsed, parseErr := ParseRoute(string(routeOutput))
		if parseErr == nil {
			return parsed
		}
		return Route{Visibility: RouteUnavailable, FailureKind: "invalid_output"}
	case routeErr != nil:
		return Route{Visibility: RouteUnavailable, FailureKind: "command_failed"}
	default:
		return Route{Visibility: RouteUnavailable, FailureKind: "empty_output"}
	}
}

func (prober *CommandProber) currentTime() time.Time {
	if prober.now != nil {
		return prober.now().UTC()
	}
	return time.Now().UTC()
}

type exitCoder interface {
	ExitCode() int
}

func isNoReplyExit(err error) bool {
	var status exitCoder
	return errors.As(err, &status) && status.ExitCode() == 1
}

func (prober *CommandProber) resolveAddress(ctx context.Context, address string) (string, error) {
	if parsed := net.ParseIP(address); parsed != nil {
		return parsed.String(), nil
	}
	if prober.resolver == nil {
		return "", errors.New("DNS resolver is not configured")
	}
	addresses, err := prober.resolver.LookupIPAddr(ctx, address)
	if err != nil {
		return "", err
	}
	for _, candidate := range addresses {
		if ipv4 := candidate.IP.To4(); ipv4 != nil {
			return ipv4.String(), nil
		}
	}
	for _, candidate := range addresses {
		if candidate.IP != nil {
			return candidate.IP.String(), nil
		}
	}
	return "", errors.New("DNS lookup returned no IP addresses")
}

func parsePingSamples(output []byte) ([]Sample, error) {
	matches := pingRTTPattern.FindAllSubmatch(output, -1)
	samples := make([]Sample, 0, len(matches))
	for _, match := range matches {
		milliseconds, err := strconv.ParseFloat(string(match[1]), 64)
		if err != nil {
			return nil, fmt.Errorf("parse ping RTT: %w", err)
		}
		samples = append(samples, Sample{RTT: time.Duration(milliseconds * float64(time.Millisecond)), Success: true})
	}
	return samples, nil
}
