package probe

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
)

type egressRoundTrip func(*http.Request) (*http.Response, error)

func (f egressRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestEgressResponse(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		valid      bool
	}{
		{"public", `{"ip":"1.0.0.1"}`, 200, true},
		{"private", `{"ip":"10.1.2.3"}`, 200, false},
		{"loopback", `{"ip":"127.0.0.1"}`, 200, false},
		{"shared", `{"ip":"100.64.0.1"}`, 200, false},
		{"reserved", `{"ip":"192.0.2.1"}`, 200, false},
		{"ipv6", `{"ip":"2606:4700:4700::1111"}`, 200, false},
		{"malformed", `{"ip":`, 200, false},
		{"oversized", strings.Repeat(" ", 257), 200, false},
		{"redirect", "", 302, false},
		{"failure", "", 503, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client := &http.Client{Transport: egressRoundTrip(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.String() != egressSource || r.Method != "GET" {
					t.Fatal("unexpected request")
				}
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body)), Header: make(http.Header)}, nil
			})}
			result, err := observeEgress(context.Background(), client)
			if calls != 1 || (err == nil) != tc.valid || result.Source != egressSource || result.ObservedAt.IsZero() {
				t.Fatalf("result=%+v err=%v calls=%d", result, err, calls)
			}
			if !tc.valid && (result.Status != "unavailable" || result.IP != "") {
				t.Fatalf("fabricated result: %+v", result)
			}
		})
	}
}

func TestEgressCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result, err := ObserveEgressIPv4(ctx)
	if err == nil || result.IP != "" || result.Status != "unavailable" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestRealEgressObservation(t *testing.T) {
	if os.Getenv("TINYPROBE_EGRESS_ACCEPTANCE") != "1" {
		t.Skip("explicit target acceptance only")
	}
	result, err := ObserveEgressIPv4(context.Background())
	encoded, _ := json.Marshal(result)
	fmt.Println(string(encoded))
	if err != nil {
		t.Fatal(err)
	}
}
