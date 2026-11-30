package protocol

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"
)

func TestTrafficBatchCompatibilityAndValidation(t *testing.T) {
	base := TrafficObservation{Status: "ok", Interface: "ens3", IfIndex: 2, BootID: "01234567-89ab-cdef-0123-456789abcdef", RXBytes: 1000, TXBytes: 2000}
	batch := Batch{SchemaVersion: SchemaVersion, AgentID: "one", BatchID: "first", GeneratedAt: time.Now().UTC(), AgentVersion: "test", ConfigDigest: strings.Repeat("a", 64), SystemSamples: []SystemSample{{ObservedAt: time.Now().UTC(), MemoryTotalBytes: 1, DiskTotalBytes: 1}}}
	old, _ := json.Marshal(batch)
	if bytes.Contains(old, []byte(`"traffic"`)) {
		t.Fatal("legacy batch should omit the optional traffic observation")
	}
	if _, err := DecodeBatch(bytes.NewReader(old)); err != nil {
		t.Fatal(err)
	}
	batch.SystemSamples[0].Traffic = &base
	payload, _ := json.Marshal(batch)
	decoded, err := DecodeBatch(bytes.NewReader(payload))
	if err != nil || decoded.SystemSamples[0].Traffic == nil || *decoded.SystemSamples[0].Traffic != base {
		t.Fatalf("new observation roundtrip: %v, %#v", err, decoded)
	}
	for name, edit := range map[string]func(*TrafficObservation){
		"path":              func(o *TrafficObservation) { o.Interface = "../eth0" },
		"loopback":          func(o *TrafficObservation) { o.Interface = "lo" },
		"missing index":     func(o *TrafficObservation) { o.IfIndex = 0 },
		"invalid boot":      func(o *TrafficObservation) { o.BootID = "not-a-boot" },
		"unknown state":     func(o *TrafficObservation) { o.Status = "guessed" },
		"unbounded counter": func(o *TrafficObservation) { o.RXBytes = math.MaxUint64 },
		"state mismatch":    func(o *TrafficObservation) { o.Status = "unavailable"; o.Reason = "read_failed" },
	} {
		t.Run(name, func(t *testing.T) {
			observation := base
			edit(&observation)
			batch.SystemSamples[0].Traffic = &observation
			payload, _ := json.Marshal(batch)
			if _, err := DecodeBatch(bytes.NewReader(payload)); err == nil {
				t.Fatal("malformed traffic should be rejected by the batch decoder")
			}
		})
	}
	for _, observation := range []TrafficObservation{{Status: "interface_required", Reason: "ambiguous_route"}, {Status: "unavailable", Reason: "read_failed", Interface: "ens3"}} {
		if err := observation.Validate(); err != nil {
			t.Fatalf("explicit unavailable state should remain reportable: %v", err)
		}
	}
}
