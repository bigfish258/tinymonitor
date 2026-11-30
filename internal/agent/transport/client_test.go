package transport

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tinyprobe/internal/hub/dashboard"
	"tinyprobe/internal/hub/ingest"
	"tinyprobe/internal/hub/storage"
	"tinyprobe/internal/protocol"
)

func TestClientSubmitsSignedBatchOverPinnedTLS(t *testing.T) {
	t.Parallel()

	store, err := storage.Open(filepath.Join(t.TempDir(), "tinyprobe.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Date(2026, 9, 2, 0, 0, 15, 0, time.UTC)
	secret := []byte("0123456789abcdef0123456789abcdef")
	handler := ingest.NewHandler(store, ingest.Credentials{Agents: map[string]ingest.AgentKey{
		"tokyo-01": {KeyID: "key-01", Secret: secret},
	}}, func() time.Time { return now })
	listener, server := pipeTLSServer(t, "127.0.0.1:443", handler)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	client, err := NewClient(ClientConfig{
		HubURL: server.URL, RootCAs: roots, AgentID: "tokyo-01", KeyID: "key-01", Secret: secret,
		Now: func() time.Time { return now },
		dialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		},
	})
	if err != nil {
		t.Fatalf("NewClient returned error: %v", err)
	}
	t.Cleanup(client.CloseIdleConnections)
	result, err := client.Submit(context.Background(), testProbeBatch(now))
	if err != nil {
		t.Fatalf("Submit returned error: %v", err)
	}
	if !result.Accepted || result.Duplicate {
		t.Fatalf("Submit result = %#v, want newly accepted batch", result)
	}
	summary, err := store.NodeSummary(context.Background(), "tokyo-01", now)
	if err != nil || len(summary.Targets) != 1 || summary.Targets[0].Planned != 1 {
		t.Fatalf("persisted summary = %#v, error %v", summary, err)
	}
	dashboardHandler := dashboard.NewHandler(store, func() time.Time { return now })
	request := httptest.NewRequest(http.MethodGet, "/api/ui/v1/summary", nil)
	response := httptest.NewRecorder()
	dashboardHandler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"node_id":"tokyo-01"`) || !strings.Contains(response.Body.String(), `"current_rtt_ms":42.5`) {
		t.Fatalf("Dashboard summary = %d %s, want TLS-ingested Agent data", response.Code, response.Body.String())
	}
}

func TestClientStopsAtUploadRedirect(t *testing.T) {
	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var requests, receivedBytes atomic.Int64
			second, secondServer := pipeTLSServer(t, "127.0.0.1:9443", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				n, _ := io.Copy(io.Discard, r.Body)
				receivedBytes.Add(n)
				w.WriteHeader(http.StatusNoContent)
			}))
			first, hub := pipeTLSServer(t, "127.0.0.1:443", http.RedirectHandler(secondServer.URL+protocol.IngestPath, status))
			roots := x509.NewCertPool()
			roots.AddCert(hub.Certificate())
			roots.AddCert(secondServer.Certificate())
			batch := testProbeBatch(time.Now().UTC())
			client, err := NewClient(ClientConfig{
				HubURL: hub.URL, RootCAs: roots, AgentID: batch.AgentID, KeyID: "key-01", Secret: make([]byte, 32),
				dialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
					switch addr {
					case first.Addr().String():
						return first.DialContext(ctx)
					case second.Addr().String():
						return second.DialContext(ctx)
					default:
						return nil, errors.New("unexpected test address")
					}
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(client.CloseIdleConnections)
			result, err := client.Submit(context.Background(), batch)
			var rejected *SubmitError
			if result.Accepted || !errors.As(err, &rejected) || rejected.StatusCode != status {
				t.Errorf("Submit = %+v, %v, want Hub status %d", result, err, status)
			}
			if got, size := requests.Load(), receivedBytes.Load(); got != 0 || size != 0 {
				t.Errorf("second address received %d requests, %d bytes", got, size)
			}
		})
	}
}

func testProbeBatch(now time.Time) protocol.Batch {
	rtt := 42.5
	return protocol.Batch{
		SchemaVersion: protocol.SchemaVersion,
		AgentID:       "tokyo-01",
		BatchID:       "batch-0001",
		GeneratedAt:   now,
		AgentVersion:  "dev",
		ConfigDigest:  strings.Repeat("a", 64),
		ProbeSamples: []protocol.ProbeSample{{
			TargetID: "return-path", ObservedAt: now, Method: "icmp", RTTMS: &rtt, Success: true,
		}},
	}
}

func TestCheckHubTLSAcceptsPinnedCertificate(t *testing.T) {
	t.Parallel()

	listener, server := pipeTLSServer(t, "127.0.0.1:443", http.NotFoundHandler())
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())

	err := checkHubTLS(context.Background(), "https://127.0.0.1", roots, func(ctx context.Context, _, _ string) (net.Conn, error) {
		return listener.DialContext(ctx)
	})
	if err != nil {
		t.Fatalf("checkHubTLS returned error: %v", err)
	}
}

func pipeTLSServer(t *testing.T, address pipeAddress, handler http.Handler) (*pipeListener, *httptest.Server) {
	t.Helper()
	listener := &pipeListener{address: address, connections: make(chan net.Conn), closed: make(chan struct{})}
	server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: handler}}
	server.StartTLS()
	t.Cleanup(server.Close)
	return listener, server
}

type pipeListener struct {
	address     pipeAddress
	connections chan net.Conn
	closed      chan struct{}
	closeOnce   sync.Once
}

func (listener *pipeListener) DialContext(ctx context.Context) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case listener.connections <- server:
		return client, nil
	case <-listener.closed:
		_ = client.Close()
		_ = server.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		_ = client.Close()
		_ = server.Close()
		return nil, ctx.Err()
	}
}

func (listener *pipeListener) Accept() (net.Conn, error) {
	select {
	case connection := <-listener.connections:
		return connection, nil
	case <-listener.closed:
		return nil, net.ErrClosed
	}
}

func (listener *pipeListener) Close() error {
	listener.closeOnce.Do(func() { close(listener.closed) })
	return nil
}

func (listener *pipeListener) Addr() net.Addr {
	return listener.address
}

type pipeAddress string

func (address pipeAddress) Network() string { return "pipe" }
func (address pipeAddress) String() string  { return string(address) }

var _ net.Listener = (*pipeListener)(nil)
var _ net.Addr = pipeAddress("")
