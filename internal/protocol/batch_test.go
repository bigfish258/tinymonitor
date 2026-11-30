package protocol

import (
	"strings"
	"testing"
)

func TestDecodeBatchAcceptsVersionedRawSamples(t *testing.T) {
	t.Parallel()

	payload := `{
  "schema_version": 1,
  "agent_id": "tokyo-01",
  "batch_id": "batch-0001",
  "generated_at": "2026-09-02T00:00:15Z",
  "agent_version": "dev",
  "config_digest": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
  "system_samples": [{
    "observed_at": "2026-09-02T00:00:15Z",
    "cpu_percent": 4.5,
    "load_1": 0.1,
    "memory_used_bytes": 536870912,
    "memory_total_bytes": 1073741824,
    "swap_used_bytes": 0,
    "swap_total_bytes": 2147483648,
    "disk_used_bytes": 4294967296,
    "disk_total_bytes": 21474836480,
    "rx_bytes": 1000,
    "tx_bytes": 2000,
    "uptime_seconds": 3600
  }],
  "probe_samples": [{
    "target_id": "shanghai-telecom",
    "observed_at": "2026-09-02T00:00:10Z",
    "method": "icmp",
    "rtt_ms": 42.5,
    "success": true
  }],
  "route_snapshots": []
}`

	batch, err := DecodeBatch(strings.NewReader(payload))
	if err != nil {
		t.Fatalf("DecodeBatch returned error: %v", err)
	}
	if batch.AgentID != "tokyo-01" || len(batch.SystemSamples) != 1 || len(batch.ProbeSamples) != 1 {
		t.Fatalf("batch = %#v, want one versioned system and probe sample", batch)
	}
	if batch.ProbeSamples[0].RTTMS == nil || *batch.ProbeSamples[0].RTTMS != 42.5 {
		t.Fatalf("probe sample = %#v, want measured RTT 42.5", batch.ProbeSamples[0])
	}
}

func TestDecodeBatchRejectsFailedProbeWithoutFailureKind(t *testing.T) {
	t.Parallel()

	payload := `{
  "schema_version": 1,
  "agent_id": "tokyo-01",
  "batch_id": "batch-0002",
  "generated_at": "2026-09-02T00:00:15Z",
  "agent_version": "dev",
  "config_digest": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
  "system_samples": [],
  "probe_samples": [{
    "target_id": "shanghai-telecom",
    "observed_at": "2026-09-02T00:00:10Z",
    "method": "icmp",
    "rtt_ms": null,
    "success": false
  }],
  "route_snapshots": []
}`

	_, err := DecodeBatch(strings.NewReader(payload))
	if err == nil || !strings.Contains(err.Error(), "failure_kind") {
		t.Fatalf("DecodeBatch error = %v, want missing failure_kind rejection", err)
	}
}
