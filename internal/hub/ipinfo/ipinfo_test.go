package ipinfo

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func testService(fn roundTripFunc) *Service {
	return &Service{cache: map[string]entry{}, queue: make(chan string, 64), now: time.Now, client: &http.Client{Transport: fn}}
}
func response(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}
}

func TestPublicIPBoundary(t *testing.T) {
	for _, ip := range []string{"127.0.0.1", "::1", "10.0.0.1", "100.100.100.200", "169.254.169.254", "192.0.2.1", "198.18.0.1", "198.51.100.1", "203.0.113.1", "224.0.0.1", "::ffff:10.0.0.1", "2001:db8::1", "fe80::1%en0", "fc00::1", "64:ff9b::a00:1", "2002:a00:1::1", "3fff::1", "https://1.1.1.1", "1.1.1.1/path"} {
		if normalized, ok := PublicIP(ip); ok {
			t.Errorf("nonpublic %q allowed as %s", ip, normalized)
		}
	}
	for _, ip := range []string{"1.1.1.1", "221.5.203.98", "2606:4700:4700::1111", "::ffff:1.1.1.1"} {
		if _, ok := PublicIP(ip); !ok {
			t.Errorf("public IP %s rejected", ip)
		}
	}
}

func TestLookupNonblockingDeduplicatedAndCached(t *testing.T) {
	calls := 0
	s := testService(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Scheme != "https" || r.URL.Host != "ipwho.is" || r.URL.Path != "/1.1.1.1" {
			t.Errorf("unexpected request %s", r.URL)
		}
		return response(200, `{"success":true,"ip":"1.1.1.1","country":"Australia","connection":{"asn":13335,"org":"Cloudflare"}}`), nil
	})
	if s.Lookup("10.0.0.1").Status != "nonpublic" || len(s.queue) != 0 {
		t.Fatal("private IP queued")
	}
	for i := 0; i < 100; i++ {
		if s.Lookup("1.1.1.1").Status != "pending" {
			t.Fatal("expected pending")
		}
	}
	if len(s.queue) != 1 || calls != 0 {
		t.Fatal("lookup blocked or duplicated requests")
	}
	s.process(context.Background(), <-s.queue)
	info := s.Lookup("::ffff:1.1.1.1")
	if info.ASN != 13335 || info.Status != "ready" || info.Source != "ipwho.is" || info.QueriedAt == nil || calls != 1 || len(s.queue) != 0 {
		t.Fatalf("cache = %+v", info)
	}
}

func TestProviderFailuresAndGlobalBudget(t *testing.T) {
	for _, body := range []string{`{"success":false}`, `{"success":true,"ip":"8.8.8.8"}`, `{"success":true,"ip":"1.1.1.1","country":"bad\nvalue"}`, strings.Repeat("x", 17000)} {
		s := testService(func(*http.Request) (*http.Response, error) { return response(200, body), nil })
		if info, _ := s.fetch(context.Background(), "1.1.1.1"); info.Status != "unavailable" {
			t.Fatalf("bad response accepted: %+v", info)
		}
	}
	calls := 0
	s := testService(func(*http.Request) (*http.Response, error) { calls++; return response(429, ""), nil })
	s.Lookup("1.1.1.1")
	s.process(context.Background(), <-s.queue)
	s.Lookup("8.8.8.8")
	s.process(context.Background(), <-s.queue)
	if calls != 1 || s.Lookup("8.8.8.8").Status != "quota" {
		t.Fatal("429 did not stop all lookup attempts")
	}
	s.blockedUntil = time.Time{}
	s.attempts = 400
	s.Lookup("9.9.9.9")
	s.process(context.Background(), <-s.queue)
	if calls != 1 || s.Lookup("9.9.9.9").Status != "quota" {
		t.Fatal("budget exceeded")
	}
}

func TestBoundedQueueAndStaleFallback(t *testing.T) {
	s := testService(func(*http.Request) (*http.Response, error) { return nil, fmt.Errorf("offline") })
	for i := 1; i < 700; i++ {
		s.Lookup(fmt.Sprintf("8.8.%d.%d", i/256, i%256))
	}
	if len(s.queue) != 64 || len(s.cache) > 512 {
		t.Fatal("unbounded queue/cache")
	}
	for len(s.queue) > 0 {
		s.process(context.Background(), <-s.queue)
	}
	for i := 1; i < 700; i++ {
		s.Lookup(fmt.Sprintf("9.9.%d.%d", i/256, i%256))
		if len(s.queue) > 0 {
			s.process(context.Background(), <-s.queue)
		}
	}
	if len(s.cache) > 512 {
		t.Fatal("unbounded cache after completion")
	}
	s.cache["1.1.1.1"] = entry{info: Info{Status: "ready", ASN: 13335}, expires: time.Now().Add(-time.Hour)}
	if info := s.Lookup("1.1.1.1"); info.Status != "stale" || info.ASN != 13335 {
		t.Fatal("expired evidence lost")
	}
	s.process(context.Background(), <-s.queue)
	if info := s.Lookup("1.1.1.1"); info.Status != "stale" || info.ASN != 13335 {
		t.Fatal("failure lost stale evidence")
	}
}

func TestProductionTransportDisablesProxyAndRedirect(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s := New(ctx)
	cancel()
	if s.client.Transport.(*http.Transport).Proxy != nil {
		t.Fatal("environment proxy enabled")
	}
	if s.client.CheckRedirect(&http.Request{}, nil) != http.ErrUseLastResponse {
		t.Fatal("redirect allowed")
	}
	if s.client.Timeout != 4*time.Second {
		t.Fatal("unbounded HTTP timeout")
	}
}
