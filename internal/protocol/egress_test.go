package protocol

import (
	"testing"
	"time"
)

func TestEgressValidation(t *testing.T) {
	valid := EgressObservation{Status: "ready", IP: "1.0.0.1", Source: EgressSource, ObservedAt: time.Now()}
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, modify := range []func(*EgressObservation){
		func(e *EgressObservation) { e.IP = "127.0.0.1" },
		func(e *EgressObservation) { e.Source = "https://example.com" },
		func(e *EgressObservation) { e.ObservedAt = time.Time{} },
		func(e *EgressObservation) { e.Status = "unavailable" },
	} {
		invalid := valid
		modify(&invalid)
		if invalid.Validate() == nil {
			t.Fatalf("accepted invalid observation: %+v", invalid)
		}
	}
	valid.Status, valid.IP = "unavailable", ""
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
}
