package protocol

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"
)

func TestRouteCompatibilityAndMeasurements(t *testing.T) {
	rtt := 12.3
	reached := true
	old := RouteSnapshot{TargetID: "public-dns", ObservedAt: time.Now().UTC(), Visibility: "visible", Hops: []RouteHop{{Number: 1, Address: "1.1.1.1"}}}
	modern := old
	modern.Method = "udp"
	modern.ResolvedAddress = "1.1.1.1"
	modern.Reached = &reached
	modern.Hops = []RouteHop{{Number: 1}, {Number: 2, Address: "1.1.1.1", RTTMS: &rtt}}
	for _, route := range []RouteSnapshot{old, modern} {
		batch := Batch{SchemaVersion: SchemaVersion, AgentID: "node", BatchID: "route-test", GeneratedAt: route.ObservedAt, AgentVersion: "test", ConfigDigest: strings.Repeat("a", 64), Routes: []RouteSnapshot{route}}
		payload, err := json.Marshal(batch)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := DecodeBatch(strings.NewReader(string(payload)))
		if err != nil {
			t.Fatal(err)
		}
		if decoded.Routes[0].Method != route.Method || len(decoded.Routes[0].Hops) != len(route.Hops) {
			t.Fatal("route data lost")
		}
	}
	for _, test := range []struct {
		name   string
		mutate func(*RouteSnapshot)
	}{
		{"nan", func(r *RouteSnapshot) { v := math.NaN(); r.Hops[1].RTTMS = &v }},
		{"unknown RTT", func(r *RouteSnapshot) { r.Hops[0].RTTMS = &rtt }},
		{"out of order", func(r *RouteSnapshot) { r.Hops[1].Number = 1 }},
		{"false reached", func(r *RouteSnapshot) { v := false; r.Reached = &v }},
		{"tcp unsupported", func(r *RouteSnapshot) { r.Method = "tcp" }},
		{"visibility mismatch", func(r *RouteSnapshot) { r.Visibility = "unobservable" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			candidate := modern
			candidate.Hops = append([]RouteHop(nil), modern.Hops...)
			test.mutate(&candidate)
			if validateRouteSnapshot(candidate) == nil {
				t.Fatal("invalid route accepted")
			}
		})
	}
	allTimeouts := RouteSnapshot{TargetID: "public-dns", ObservedAt: time.Now(), Visibility: "unobservable", Hops: []RouteHop{{Number: 1}, {Number: 2}}}
	if err := validateRouteSnapshot(allTimeouts); err != nil {
		t.Fatal(err)
	}
}
