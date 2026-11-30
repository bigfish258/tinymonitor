package protocol

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"regexp"
	"time"
)

const (
	SchemaVersion     = 1
	MaxBatchBytes     = 256 << 10
	MaxSystemSamples  = 2
	MaxProbeSamples   = 64
	MaxRouteSnapshots = 8
	MaxRouteHops      = 64
)

var agentVersionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,31}$`)

type Batch struct {
	SchemaVersion int                `json:"schema_version"`
	AgentID       string             `json:"agent_id"`
	BatchID       string             `json:"batch_id"`
	GeneratedAt   time.Time          `json:"generated_at"`
	AgentVersion  string             `json:"agent_version"`
	ConfigDigest  string             `json:"config_digest"`
	SystemSamples []SystemSample     `json:"system_samples"`
	ProbeSamples  []ProbeSample      `json:"probe_samples"`
	Routes        []RouteSnapshot    `json:"route_snapshots"`
	Egress        *EgressObservation `json:"egress,omitempty"`
}

type SystemSample struct {
	ObservedAt       time.Time           `json:"observed_at"`
	CPUPercent       float64             `json:"cpu_percent"`
	Load1            float64             `json:"load_1"`
	MemoryUsedBytes  uint64              `json:"memory_used_bytes"`
	MemoryTotalBytes uint64              `json:"memory_total_bytes"`
	SwapUsedBytes    uint64              `json:"swap_used_bytes"`
	SwapTotalBytes   uint64              `json:"swap_total_bytes"`
	DiskUsedBytes    uint64              `json:"disk_used_bytes"`
	DiskTotalBytes   uint64              `json:"disk_total_bytes"`
	RXBytes          uint64              `json:"rx_bytes"`
	TXBytes          uint64              `json:"tx_bytes"`
	UptimeSeconds    float64             `json:"uptime_seconds"`
	Traffic          *TrafficObservation `json:"traffic,omitempty"`
}

type ProbeSample struct {
	TargetID    string    `json:"target_id"`
	ObservedAt  time.Time `json:"observed_at"`
	Method      string    `json:"method"`
	RTTMS       *float64  `json:"rtt_ms"`
	Success     bool      `json:"success"`
	FailureKind string    `json:"failure_kind,omitempty"`
}

type RouteSnapshot struct {
	TargetID        string     `json:"target_id"`
	ObservedAt      time.Time  `json:"observed_at"`
	Visibility      string     `json:"visibility"`
	FailureKind     string     `json:"failure_kind,omitempty"`
	Hops            []RouteHop `json:"hops"`
	Method          string     `json:"method,omitempty"`
	ResolvedAddress string     `json:"resolved_address,omitempty"`
	Reached         *bool      `json:"reached,omitempty"`
}

type RouteHop struct {
	Number  int      `json:"number"`
	Address string   `json:"address"`
	RTTMS   *float64 `json:"rtt_ms,omitempty"`
}

func DecodeBatch(reader io.Reader) (Batch, error) {
	limited := io.LimitReader(reader, MaxBatchBytes+1)
	payload, err := io.ReadAll(limited)
	if err != nil {
		return Batch{}, fmt.Errorf("read batch: %w", err)
	}
	if len(payload) > MaxBatchBytes {
		return Batch{}, fmt.Errorf("batch exceeds %d bytes", MaxBatchBytes)
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	var batch Batch
	if err := decoder.Decode(&batch); err != nil {
		return Batch{}, fmt.Errorf("decode batch: %w", err)
	}
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return Batch{}, errors.New("batch must contain a single JSON object")
	}
	if batch.SchemaVersion != SchemaVersion {
		return Batch{}, fmt.Errorf("unsupported schema_version %d", batch.SchemaVersion)
	}
	if err := batch.Validate(); err != nil {
		return Batch{}, err
	}
	return batch, nil
}

func (batch Batch) Validate() error {
	if !signingIdentifierPattern.MatchString(batch.AgentID) {
		return errors.New("invalid batch agent_id")
	}
	if !signingIdentifierPattern.MatchString(batch.BatchID) {
		return errors.New("invalid batch batch_id")
	}
	if batch.GeneratedAt.IsZero() {
		return errors.New("batch generated_at is required")
	}
	if !agentVersionPattern.MatchString(batch.AgentVersion) {
		return errors.New("invalid batch agent_version")
	}
	digest, err := hex.DecodeString(batch.ConfigDigest)
	if err != nil || len(digest) != 32 {
		return errors.New("config_digest must be a 64-character hexadecimal SHA-256 digest")
	}
	if len(batch.SystemSamples)+len(batch.ProbeSamples)+len(batch.Routes) == 0 {
		return errors.New("batch must contain at least one sample")
	}
	if len(batch.SystemSamples) > MaxSystemSamples || len(batch.ProbeSamples) > MaxProbeSamples || len(batch.Routes) > MaxRouteSnapshots {
		return errors.New("batch sample count exceeds protocol limits")
	}
	for index, sample := range batch.SystemSamples {
		if err := validateSystemSample(sample); err != nil {
			return fmt.Errorf("system_samples[%d]: %w", index, err)
		}
	}
	for index, sample := range batch.ProbeSamples {
		if err := validateProbeSample(sample); err != nil {
			return fmt.Errorf("probe_samples[%d]: %w", index, err)
		}
	}
	for index, route := range batch.Routes {
		if err := validateRouteSnapshot(route); err != nil {
			return fmt.Errorf("route_snapshots[%d]: %w", index, err)
		}
	}
	if batch.Egress != nil {
		if err := batch.Egress.Validate(); err != nil {
			return err
		}
	}
	return nil
}

func validateSystemSample(sample SystemSample) error {
	if sample.ObservedAt.IsZero() {
		return errors.New("observed_at is required")
	}
	if !finite(sample.CPUPercent) || sample.CPUPercent < 0 || sample.CPUPercent > 100 {
		return errors.New("cpu_percent must be between 0 and 100")
	}
	if !finite(sample.Load1) || sample.Load1 < 0 || !finite(sample.UptimeSeconds) || sample.UptimeSeconds < 0 {
		return errors.New("load_1 and uptime_seconds must be finite and non-negative")
	}
	if sample.MemoryTotalBytes == 0 || sample.MemoryUsedBytes > sample.MemoryTotalBytes {
		return errors.New("memory values are incoherent")
	}
	if sample.SwapUsedBytes > sample.SwapTotalBytes {
		return errors.New("swap values are incoherent")
	}
	if sample.DiskTotalBytes == 0 || sample.DiskUsedBytes > sample.DiskTotalBytes {
		return errors.New("disk values are incoherent")
	}
	if sample.Traffic != nil {
		return sample.Traffic.Validate()
	}
	return nil
}

func validateProbeSample(sample ProbeSample) error {
	if !signingIdentifierPattern.MatchString(sample.TargetID) || sample.ObservedAt.IsZero() || sample.Method != "icmp" {
		return errors.New("target_id, observed_at, or method is invalid")
	}
	if sample.Success {
		if sample.RTTMS == nil || !finite(*sample.RTTMS) || *sample.RTTMS < 0 || *sample.RTTMS > 120_000 {
			return errors.New("successful probe requires a valid rtt_ms")
		}
		if sample.FailureKind != "" {
			return errors.New("successful probe must not include failure_kind")
		}
		return nil
	}
	if sample.RTTMS != nil {
		return errors.New("failed probe must use null rtt_ms")
	}
	if !validProbeFailure(sample.FailureKind) {
		return errors.New("failed probe requires a supported failure_kind")
	}
	return nil
}

func validateRouteSnapshot(route RouteSnapshot) error {
	if !signingIdentifierPattern.MatchString(route.TargetID) || route.ObservedAt.IsZero() || len(route.Hops) > MaxRouteHops {
		return errors.New("target_id, observed_at, or hop count is invalid")
	}
	switch route.Visibility {
	case "visible":
		if len(route.Hops) == 0 || route.FailureKind != "" {
			return errors.New("visible route requires hops and no failure_kind")
		}
	case "unobservable":
		if route.FailureKind != "" {
			return errors.New("unobservable route must not include failure_kind")
		}
	case "unavailable":
		if len(route.Hops) != 0 || route.FailureKind == "" {
			return errors.New("unavailable route requires failure_kind and no hops")
		}
	default:
		return errors.New("unsupported route visibility")
	}
	if route.Method != "" && route.Method != "udp" {
		return errors.New("unsupported route method")
	}
	if route.ResolvedAddress != "" && net.ParseIP(route.ResolvedAddress) == nil {
		return errors.New("invalid route destination")
	}
	visible, last := 0, 0
	for _, hop := range route.Hops {
		if hop.Number <= last || hop.Number > MaxRouteHops || (hop.Address != "" && net.ParseIP(hop.Address) == nil) {
			return errors.New("route hop is invalid")
		}
		last = hop.Number
		if hop.Address != "" {
			visible++
		}
		if hop.RTTMS != nil && (hop.Address == "" || !finite(*hop.RTTMS) || *hop.RTTMS < 0 || *hop.RTTMS > 120000) {
			return errors.New("invalid hop rtt")
		}
	}
	if route.Visibility == "visible" && visible == 0 || route.Visibility == "unobservable" && visible != 0 {
		return errors.New("route visibility contradicts hops")
	}
	if route.Reached != nil {
		if route.Method == "" || route.ResolvedAddress == "" {
			return errors.New("reached requires method and destination")
		}
		found := false
		for _, hop := range route.Hops {
			if hop.Address != "" && net.ParseIP(hop.Address).Equal(net.ParseIP(route.ResolvedAddress)) {
				found = true
			}
		}
		if *route.Reached != found {
			return errors.New("reached contradicts hops")
		}
	}
	return nil
}

func validProbeFailure(kind string) bool {
	switch kind {
	case "timeout", "unreachable", "command_failed", "permission_denied", "dns_failed", "canceled":
		return true
	default:
		return false
	}
}

func finite(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0)
}
