package main

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math/big"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"tinyprobe/internal/agent/collect"
	agentconfig "tinyprobe/internal/agent/config"
	"tinyprobe/internal/agent/probe"
	"tinyprobe/internal/agent/runner"
	"tinyprobe/internal/agent/transport"
)

const defaultConfigPath = "/etc/tinyprobe/agent.json"

var agentVersion = "0.1.0-dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	os.Exit(runWithDependencies(ctx, os.Args[1:], os.Stdout, os.Stderr, platformDependencies()))
}

func run(args []string, stdout, stderr io.Writer) int {
	return runWithDependencies(context.Background(), args, stdout, stderr, platformDependencies())
}

type targetProber interface {
	Probe(context.Context, agentconfig.Target) (probe.Result, error)
}

type rawSampler interface {
	Sample(context.Context, agentconfig.Target) (probe.Observation, error)
}

type dependencies struct {
	collector     collect.Collector
	prober        targetProber
	sampler       rawSampler
	doctor        agentDoctorEnvironment
	now           func() time.Time
	initErr       error
	observeEgress func(context.Context) (probe.EgressObservation, error)
}

type agentDoctorEnvironment interface {
	Executables() (pingPath, traceroutePath string, err error)
	CheckHubTLS(context.Context, string, *x509.CertPool) error
}

func runWithDependencies(ctx context.Context, args []string, stdout, stderr io.Writer, deps dependencies) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: tinyprobe-agent <validate|doctor|probe-once|run|targets|uninstall> [options]")
		return 2
	}

	switch args[0] {
	case "validate":
		return runValidate(args[1:], stdout, stderr)
	case "doctor":
		return runDoctor(ctx, args[1:], stdout, stderr, deps)
	case "probe-once":
		return runProbeOnce(ctx, args[1:], stdout, stderr, deps)
	case "run":
		return runContinuous(ctx, args[1:], stdout, stderr, deps)
	case "targets":
		return runTargets(ctx, args[1:], stdout, stderr)
	case "uninstall":
		flags := flag.NewFlagSet("uninstall", flag.ContinueOnError)
		flags.SetOutput(stderr)
		preview := flags.Bool("dry-run", false, "预览要删除和保留的项目（默认）")
		apply := flags.Bool("apply", false, "确认卸载本机 Agent")
		if err := flags.Parse(args[1:]); err != nil {
			if err == flag.ErrHelp {
				return 0
			}
			return 2
		}
		if flags.NArg() != 0 || (*preview && *apply) {
			fmt.Fprintln(stderr, "用法：tinyprobe-agent uninstall [--dry-run | --apply]")
			return 2
		}
		if err := uninstallAgent(ctx, stdout, *apply); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	default:
		fmt.Fprintf(stderr, "unknown command %q\n", args[0])
		return 2
	}
}

func runTargets(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("targets add", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() {
		fmt.Fprintln(stderr, "用法：tinyprobe-agent targets add --agent-id NODE --id TARGET --address IP_OR_DOMAIN")
	}
	agentID := flags.String("agent-id", "", "面板所选节点的 ID")
	id := flags.String("id", "", "探测目标 ID")
	address := flags.String("address", "", "探测 IP 或域名")
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		flags.Usage()
		return 0
	}
	if len(args) == 0 || args[0] != "add" {
		flags.Usage()
		return 2
	}
	if err := flags.Parse(args[1:]); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 || *agentID == "" || *id == "" || *address == "" {
		flags.Usage()
		return 2
	}
	changed, err := addAgentTarget(ctx, *agentID, agentconfig.Target{ID: *id, Address: *address})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if changed {
		fmt.Fprintf(stdout, "已添加 %s，Agent 已重启。请等下一批上报后在面板查看。\n", *id)
	} else {
		fmt.Fprintf(stdout, "目标 %s 已存在，配置和服务无需更新。\n", *id)
	}
	return 0
}

type doctorCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Code   string `json:"code"`
}

type doctorReport struct {
	Healthy bool          `json:"healthy"`
	Checks  []doctorCheck `json:"checks"`
}

func runDoctor(ctx context.Context, args []string, stdout, stderr io.Writer, deps dependencies) int {
	flags := flag.NewFlagSet("doctor", flag.ContinueOnError)
	flags.SetOutput(stderr)
	path := flags.String("config", defaultConfigPath, "path to the local Agent configuration")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	config, err := agentconfig.Load(*path)
	if err != nil {
		fmt.Fprintf(stderr, "invalid config: %v\n", err)
		return 2
	}
	if err := config.ValidateRuntime(); err != nil {
		fmt.Fprintf(stderr, "invalid runtime config: %v\n", err)
		return 2
	}
	report := doctorReport{Healthy: true, Checks: []doctorCheck{{Name: "config", Status: "pass", Code: "ok"}}}
	if _, err := config.Hub.ReadSecret(); err != nil {
		appendDoctorCheck(&report, "agent_secret", "fail", secretErrorCode(err))
	} else {
		appendDoctorCheck(&report, "agent_secret", "pass", "ok")
	}
	roots, rootsErr := config.Hub.ReadRootCAs()
	if rootsErr != nil {
		appendDoctorCheck(&report, "hub_ca", "fail", "invalid")
	} else {
		appendDoctorCheck(&report, "hub_ca", "pass", "ok")
	}
	if deps.doctor == nil {
		appendDoctorCheck(&report, "ping_executable", "fail", "unsupported_platform")
		appendDoctorCheck(&report, "traceroute_executable", "warn", "unsupported_platform")
		appendDoctorCheck(&report, "hub_tls", "fail", "unsupported_platform")
	} else {
		pingPath, traceroutePath, executableErr := deps.doctor.Executables()
		if executableErr != nil || pingPath == "" {
			appendDoctorCheck(&report, "ping_executable", "fail", "missing")
		} else {
			appendDoctorCheck(&report, "ping_executable", "pass", "ok")
		}
		if traceroutePath == "" {
			appendDoctorCheck(&report, "traceroute_executable", "warn", "missing")
		} else {
			appendDoctorCheck(&report, "traceroute_executable", "pass", "ok")
		}
		if rootsErr != nil {
			appendDoctorCheck(&report, "hub_tls", "fail", "prerequisite_failed")
		} else if err := deps.doctor.CheckHubTLS(ctx, config.Hub.URL, roots); err != nil {
			appendDoctorCheck(&report, "hub_tls", "fail", "connection_failed")
		} else {
			appendDoctorCheck(&report, "hub_tls", "pass", "ok")
		}
	}
	if err := json.NewEncoder(stdout).Encode(report); err != nil {
		fmt.Fprintln(stderr, "write doctor result")
		return 1
	}
	if !report.Healthy {
		return 1
	}
	return 0
}

func appendDoctorCheck(report *doctorReport, name, status, code string) {
	report.Checks = append(report.Checks, doctorCheck{Name: name, Status: status, Code: code})
	if status == "fail" {
		report.Healthy = false
	}
}

func secretErrorCode(err error) string {
	switch {
	case strings.Contains(err.Error(), "group or others"):
		return "unsafe_permissions"
	case strings.Contains(err.Error(), "does not exist"):
		return "missing"
	case strings.Contains(err.Error(), "permission denied"):
		return "permission_denied"
	default:
		return "invalid"
	}
}

func runContinuous(ctx context.Context, args []string, stdout, stderr io.Writer, deps dependencies) int {
	flags := flag.NewFlagSet("run", flag.ContinueOnError)
	flags.SetOutput(stderr)
	path := flags.String("config", defaultConfigPath, "path to the local Agent configuration")
	skipRoutes := flags.Bool("skip-routes", false, "keep existing route snapshots without tracing after startup")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	config, err := agentconfig.Load(*path)
	if err != nil {
		fmt.Fprintf(stderr, "invalid config: %v\n", err)
		return 2
	}
	if err := config.ValidateRuntime(); err != nil {
		fmt.Fprintf(stderr, "invalid runtime config: %v\n", err)
		return 2
	}
	if deps.collector == nil || deps.sampler == nil {
		if deps.initErr != nil {
			fmt.Fprintf(stderr, "initialize Agent dependencies: %v\n", deps.initErr)
			return 1
		}
		fmt.Fprintln(stderr, "Agent run is not supported on this platform")
		return 1
	}
	if collector, ok := deps.collector.(interface{ SetTrafficInterface(string) }); ok {
		collector.SetTrafficInterface(config.TrafficInterface)
	}
	secret, err := config.Hub.ReadSecret()
	if err != nil {
		fmt.Fprintf(stderr, "load Agent Secret: %v\n", err)
		return 1
	}
	roots, err := config.Hub.ReadRootCAs()
	if err != nil {
		fmt.Fprintf(stderr, "load Hub CA: %v\n", err)
		return 1
	}
	client, err := transport.NewClient(transport.ClientConfig{
		HubURL: config.Hub.URL, RootCAs: roots, AgentID: config.AgentID,
		KeyID: config.Hub.KeyID, Secret: secret, Now: deps.now,
	})
	if err != nil {
		fmt.Fprintf(stderr, "initialize Agent transport: %v\n", err)
		return 1
	}
	defer client.CloseIdleConnections()
	digest, err := config.Digest()
	if err != nil {
		fmt.Fprintf(stderr, "digest Agent config: %v\n", err)
		return 1
	}
	agent := runner.New(runner.Config{
		AgentID: config.AgentID, AgentVersion: agentVersion, ConfigDigest: digest, Targets: config.Targets,
		ObserveEgress: deps.observeEgress,
		DisableRoutes: *skipRoutes,
		RouteOnce:     true, RouteJitter: generateRouteJitter(), OnEvent: func(event runner.Event) {
			_ = json.NewEncoder(stdout).Encode(event)
		},
	}, deps.collector, deps.sampler, client, runner.RealClock{}, generateBatchID)
	_ = json.NewEncoder(stdout).Encode(struct {
		Component string `json:"component"`
		Event     string `json:"event"`
		AgentID   string `json:"agent_id"`
	}{Component: "agent", Event: "started", AgentID: config.AgentID})
	if err := agent.Run(ctx); err != nil {
		fmt.Fprintf(stderr, "run Agent: %v\n", err)
		return 1
	}
	return 0
}

func generateRouteJitter() time.Duration {
	value, err := rand.Int(rand.Reader, big.NewInt(19))
	if err != nil {
		return 0
	}
	return time.Duration(value.Int64()) * 5 * time.Second
}

func generateBatchID() (string, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	return "b-" + hex.EncodeToString(random[:]), nil
}

func runProbeOnce(ctx context.Context, args []string, stdout, stderr io.Writer, deps dependencies) int {
	flags := flag.NewFlagSet("probe-once", flag.ContinueOnError)
	flags.SetOutput(stderr)
	path := flags.String("config", defaultConfigPath, "path to the local Agent configuration")
	if err := flags.Parse(args); err != nil {
		return 2
	}

	cfg, err := agentconfig.Load(*path)
	if err != nil {
		fmt.Fprintf(stderr, "invalid config: %v\n", err)
		return 2
	}
	if deps.collector == nil || deps.prober == nil {
		if deps.initErr != nil {
			fmt.Fprintf(stderr, "initialize probe dependencies: %v\n", deps.initErr)
			return 1
		}
		fmt.Fprintln(stderr, "probe-once is not supported on this platform")
		return 1
	}

	system, err := deps.collector.Collect(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "collect system snapshot: %v\n", err)
		return 1
	}

	targets := make([]targetEvidence, 0, len(cfg.Targets))
	for _, target := range cfg.Targets {
		result, err := deps.prober.Probe(ctx, target)
		if err != nil {
			fmt.Fprintf(stderr, "probe target %q: %v\n", target.ID, err)
			return 1
		}
		targets = append(targets, targetEvidence{ID: target.ID, Address: target.Address, Result: result})
	}

	now := time.Now
	if deps.now != nil {
		now = deps.now
	}
	evidence := struct {
		SchemaVersion int              `json:"schema_version"`
		AgentID       string           `json:"agent_id"`
		GeneratedAt   time.Time        `json:"generated_at"`
		System        collect.Snapshot `json:"system"`
		Targets       []targetEvidence `json:"targets"`
	}{SchemaVersion: 1, AgentID: cfg.AgentID, GeneratedAt: now().UTC(), System: system, Targets: targets}
	if err := json.NewEncoder(stdout).Encode(evidence); err != nil {
		fmt.Fprintf(stderr, "write result: %v\n", err)
		return 1
	}
	return 0
}

type targetEvidence struct {
	ID      string `json:"id"`
	Address string `json:"address"`
	probe.Result
}

func runValidate(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("validate", flag.ContinueOnError)
	flags.SetOutput(stderr)
	path := flags.String("config", defaultConfigPath, "path to the local Agent configuration")
	if err := flags.Parse(args); err != nil {
		return 2
	}

	cfg, err := agentconfig.Load(*path)
	if err != nil {
		fmt.Fprintf(stderr, "invalid config: %v\n", err)
		return 2
	}

	result := struct {
		Valid bool `json:"valid"`
		agentconfig.Summary
	}{Valid: true, Summary: cfg.RedactedSummary()}
	if err := json.NewEncoder(stdout).Encode(result); err != nil {
		fmt.Fprintf(stderr, "write result: %v\n", err)
		return 1
	}
	return 0
}
