package dashboard

import (
	"context"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestOnlineTestAssetsAndLegacyParserIsolation(t *testing.T) {
	handler := NewHandler(nil, nil)
	for _, path := range []string{"/local-test", "/assets/online-test.html", "/assets/online-test.css", "/assets/online-test.mjs", "/assets/local-test.css", "/assets/local-test.mjs", "/assets/iperf-result.mjs"} {
		for _, method := range []string{"GET", "HEAD", "POST"} {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
			if method == "POST" {
				if rec.Code != 405 {
					t.Fatalf("unexpected write endpoint %s: %d", path, rec.Code)
				}
				continue
			}
			if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
				t.Fatalf("asset/header failure %s: %d", path, rec.Code)
			}
			if method == "HEAD" && rec.Body.Len() != 0 {
				t.Fatal("HEAD leaked a body")
			}
			if path == "/local-test" && !strings.Contains(rec.Header().Get("Content-Security-Policy"), "connect-src 'self'") {
				t.Fatal("online page must restrict requests to the same origin")
			}
			if path == "/local-test" && method == "GET" && (!strings.Contains(rec.Body.String(), "/assets/app.js") || strings.Contains(rec.Body.String(), "type=\"file\"")) {
				t.Fatal("online page must replace the local file import entry")
			}
		}
	}
	for _, forbidden := range []string{"fetch(", "XMLHttpRequest", "localStorage", "sessionStorage", "sendBeacon", "innerHTML", "WebSocket"} {
		if strings.Contains(localTestJS, forbidden) || strings.Contains(iperfResultJS, forbidden) {
			t.Fatalf("unexpected data sink %s", forbidden)
		}
	}
	if !strings.Contains(indexHTML, `href="#/local-test"`) {
		t.Fatal("navigation entry missing")
	}
}

func TestLocalTestParserAndInteractions(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js required for local result tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, node, "--test", "localtest/iperf-result.test.mjs").CombinedOutput(); err != nil {
		t.Fatalf("local import tests: %v\n%s", err, out)
	}
}
