package runner

import (
	"testing"

	"tinyprobe/internal/agent/collect"
	"tinyprobe/internal/protocol"
)

func TestSystemSamplePreservesDedicatedTrafficObservation(t *testing.T) {
	observation := &protocol.TrafficObservation{Status: "ok", Interface: "eth0", IfIndex: 2, BootID: "12345678-abcd-abcd-abcd-1234567890ab", RXBytes: 10, TXBytes: 20}
	sample := systemSample(collect.Snapshot{RXBytes: 100, TXBytes: 200, Traffic: observation})
	if sample.Traffic != observation || sample.RXBytes != 100 || sample.TXBytes != 200 {
		t.Fatalf("dedicated traffic changed cumulative resource values: %+v", sample)
	}
	if sample := systemSample(collect.Snapshot{}); sample.Traffic != nil {
		t.Fatalf("legacy collector must not invent traffic counters: %+v", sample)
	}
}
