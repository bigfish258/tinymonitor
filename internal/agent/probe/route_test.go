package probe

import "testing"

func TestParseRouteTreatsAllTimeoutsAsUnobservable(t *testing.T) {
	t.Parallel()

	output := `traceroute to 202.96.209.5 (202.96.209.5), 8 hops max
 1  * * *
 2  * * *
 3  * * *`

	route, err := ParseRoute(output)
	if err != nil {
		t.Fatalf("ParseRoute returned error: %v", err)
	}
	if route.Visibility != RouteUnobservable {
		t.Fatalf("route visibility = %q, want %q", route.Visibility, RouteUnobservable)
	}
}

func TestParseRouteNormalizesVisibleHopAddresses(t *testing.T) {
	t.Parallel()

	output := `traceroute to 202.96.209.5 (202.96.209.5), 8 hops max
 1  gateway.local (10.0.0.1)  0.441 ms
 2  * * *
 3  203.0.113.9  151.024 ms`

	route, err := ParseRoute(output)
	if err != nil {
		t.Fatalf("ParseRoute returned error: %v", err)
	}
	if route.Visibility != RouteVisible {
		t.Fatalf("route visibility = %q, want %q", route.Visibility, RouteVisible)
	}
	if len(route.Hops) != 3 {
		t.Fatalf("route hops = %#v, want 3 hops including timeout", route.Hops)
	}
	if route.Hops[0].RTTMS == nil || *route.Hops[0].RTTMS != 0.441 || route.Hops[1].Address != "" || route.Hops[1].RTTMS != nil || route.Hops[2].RTTMS == nil || *route.Hops[2].RTTMS != 151.024 {
		t.Fatalf("hop measurements = %#v", route.Hops)
	}
	if route.Hops[0].Number != 1 || route.Hops[0].Address != "10.0.0.1" {
		t.Fatalf("first hop = %#v, want hop 1 at 10.0.0.1", route.Hops[0])
	}
}

func TestParseRouteRejectsNonRouteOutput(t *testing.T) {
	t.Parallel()

	_, err := ParseRoute("traceroute: socket: Operation not permitted\n")
	if err == nil {
		t.Fatal("ParseRoute returned nil error for non-route command output")
	}
}
