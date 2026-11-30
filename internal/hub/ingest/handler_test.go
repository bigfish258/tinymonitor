package ingest

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tinyprobe/internal/hub/storage"
	"tinyprobe/internal/protocol"
)

func TestHandlerAcceptsValidBatchAndTreatsReplayAsDuplicate(t *testing.T) {
	t.Parallel()

	store, err := storage.Open(filepath.Join(t.TempDir(), "tinyprobe.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Date(2026, 9, 2, 0, 0, 15, 0, time.UTC)
	secret := []byte("0123456789abcdef0123456789abcdef")
	handler := NewHandler(store, Credentials{Agents: map[string]AgentKey{
		"tokyo-01": {KeyID: "key-01", Secret: secret},
	}}, func() time.Time { return now })

	rtt := 42.5
	batch := protocol.Batch{
		SchemaVersion: protocol.SchemaVersion,
		AgentID:       "tokyo-01",
		BatchID:       "batch-0001",
		GeneratedAt:   now,
		AgentVersion:  "dev",
		ConfigDigest:  "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		SystemSamples: []protocol.SystemSample{{
			ObservedAt: now, CPUPercent: 4.5, MemoryUsedBytes: 512, MemoryTotalBytes: 1024,
			DiskUsedBytes: 100, DiskTotalBytes: 1000,
		}},
		ProbeSamples: []protocol.ProbeSample{{
			TargetID: "shanghai-telecom", ObservedAt: now, Method: "icmp", RTTMS: &rtt, Success: true,
		}},
	}
	body, err := json.Marshal(batch)
	if err != nil {
		t.Fatalf("marshal batch: %v", err)
	}
	metadata := protocol.SigningMetadata{
		Method: "POST", Path: protocol.IngestPath, AgentID: batch.AgentID,
		Timestamp: now.Format(time.RFC3339), BatchID: batch.BatchID,
	}
	signature, err := protocol.Sign(secret, metadata, body)
	if err != nil {
		t.Fatalf("sign batch: %v", err)
	}

	first := serveBatch(t, handler, body, metadata, "key-01", signature)
	if first.Code != http.StatusOK || first.Body.String() != `{"accepted":true,"duplicate":false,"server_time":"2026-09-02T00:00:15Z"}`+"\n" {
		t.Fatalf("first response = %d %s", first.Code, first.Body.String())
	}
	second := serveBatch(t, handler, body, metadata, "key-01", signature)
	if second.Code != http.StatusOK || second.Body.String() != `{"accepted":true,"duplicate":true,"server_time":"2026-09-02T00:00:15Z"}`+"\n" {
		t.Fatalf("second response = %d %s", second.Code, second.Body.String())
	}
	batch.BatchID = "batch-0002"
	batch.ProbeSamples[0].ObservedAt = now.Add(time.Nanosecond)
	newBody, err := json.Marshal(batch)
	if err != nil {
		t.Fatalf("marshal second batch: %v", err)
	}
	newMetadata := metadata
	newMetadata.BatchID = batch.BatchID
	newSignature, err := protocol.Sign(secret, newMetadata, newBody)
	if err != nil {
		t.Fatalf("sign second batch: %v", err)
	}
	burst := serveBatch(t, handler, newBody, newMetadata, "key-01", newSignature)
	if burst.Code != http.StatusOK {
		t.Fatalf("second immediate batch response = %d %s, want recovery burst allowance", burst.Code, burst.Body.String())
	}
	batch.BatchID = "batch-0003"
	batch.ProbeSamples[0].ObservedAt = now.Add(2 * time.Nanosecond)
	thirdBody, err := json.Marshal(batch)
	if err != nil {
		t.Fatalf("marshal third batch: %v", err)
	}
	thirdMetadata := metadata
	thirdMetadata.BatchID = batch.BatchID
	thirdSignature, err := protocol.Sign(secret, thirdMetadata, thirdBody)
	if err != nil {
		t.Fatalf("sign third batch: %v", err)
	}
	rateLimited := serveBatch(t, handler, thirdBody, thirdMetadata, "key-01", thirdSignature)
	if rateLimited.Code != http.StatusTooManyRequests || !bytes.Contains(rateLimited.Body.Bytes(), []byte(`"code":"rate_limited"`)) {
		t.Fatalf("third immediate batch response = %d %s, want rate limit", rateLimited.Code, rateLimited.Body.String())
	}
	summary, err := store.NodeSummary(context.Background(), "tokyo-01", now.Add(time.Minute))
	if err != nil {
		t.Fatalf("read summary: %v", err)
	}
	if len(summary.Targets) != 1 || summary.Targets[0].Planned != 2 {
		t.Fatalf("summary targets = %#v, want replay-safe two-batch burst", summary.Targets)
	}
}

func TestHandlerRejectsUntrustedRequestsWithSafeAuditReason(t *testing.T) {
	t.Parallel()

	store, err := storage.Open(filepath.Join(t.TempDir(), "tinyprobe.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Date(2026, 9, 2, 0, 0, 15, 0, time.UTC)
	secret := []byte("0123456789abcdef0123456789abcdef")
	rtt := 42.5
	batch := protocol.Batch{
		SchemaVersion: protocol.SchemaVersion, AgentID: "tokyo-01", BatchID: "batch-untrusted",
		GeneratedAt: now, AgentVersion: "dev", ConfigDigest: strings.Repeat("a", 64),
		ProbeSamples: []protocol.ProbeSample{{
			TargetID: "return-path", ObservedAt: now, Method: "icmp", RTTMS: &rtt, Success: true,
		}},
	}
	body, err := json.Marshal(batch)
	if err != nil {
		t.Fatalf("marshal batch: %v", err)
	}
	metadata := protocol.SigningMetadata{
		Method: http.MethodPost, Path: protocol.IngestPath, AgentID: batch.AgentID,
		Timestamp: now.Add(-3 * time.Minute).Format(time.RFC3339), BatchID: batch.BatchID,
	}
	signature, err := protocol.Sign(secret, metadata, body)
	if err != nil {
		t.Fatalf("sign expired request: %v", err)
	}
	var audits []AuditEvent
	handler := NewHandlerWithAudit(store, Credentials{Agents: map[string]AgentKey{
		"tokyo-01": {KeyID: "key-01", Secret: secret},
	}}, func() time.Time { return now }, func(event AuditEvent) { audits = append(audits, event) })

	expired := serveBatch(t, handler, body, metadata, "key-01", signature)
	if expired.Code != http.StatusUnauthorized || !bytes.Contains(expired.Body.Bytes(), []byte(`"code":"request_expired"`)) {
		t.Fatalf("expired response = %d %s", expired.Code, expired.Body.String())
	}
	metadata.Timestamp = now.Format(time.RFC3339)
	validSignature, err := protocol.Sign(secret, metadata, body)
	if err != nil {
		t.Fatalf("sign request: %v", err)
	}
	tamperedBody := append(append([]byte(nil), body...), '\n')
	tampered := serveBatch(t, handler, tamperedBody, metadata, "key-01", validSignature)
	if tampered.Code != http.StatusUnauthorized || !bytes.Contains(tampered.Body.Bytes(), []byte(`"code":"authentication_failed"`)) {
		t.Fatalf("tampered response = %d %s", tampered.Code, tampered.Body.String())
	}
	revokedHandler := NewHandlerWithAudit(store, Credentials{Agents: map[string]AgentKey{
		"tokyo-01": {KeyID: "key-01", Revoked: true},
	}}, func() time.Time { return now }, func(event AuditEvent) { audits = append(audits, event) })
	revoked := serveBatch(t, revokedHandler, body, metadata, "key-01", validSignature)
	if revoked.Code != http.StatusUnauthorized {
		t.Fatalf("revoked response = %d %s", revoked.Code, revoked.Body.String())
	}

	request := httptest.NewRequest(http.MethodPost, protocol.IngestPath, bytes.NewReader(bytes.Repeat([]byte{'x'}, protocol.MaxBatchBytes+1)))
	request.Header.Set("Content-Type", "application/json")
	tooLarge := httptest.NewRecorder()
	handler.ServeHTTP(tooLarge, request)
	if tooLarge.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized response = %d %s", tooLarge.Code, tooLarge.Body.String())
	}
	if len(audits) != 4 || audits[0] != (AuditEvent{AgentID: "tokyo-01", Code: "request_expired"}) || audits[1].Code != "authentication_failed" || audits[2].Code != "authentication_failed" || audits[3].Code != "body_too_large" {
		t.Fatalf("audit events = %#v, want safe rejection codes without keys or signatures", audits)
	}
}

func TestHandlerRejectsBatchWhenConcurrencyLimitIsFull(t *testing.T) {
	t.Parallel()

	handler := NewHandler(nil, Credentials{}, time.Now)
	for index := 0; index < maxConcurrentBatches; index++ {
		handler.slots <- struct{}{}
	}
	request := httptest.NewRequest(http.MethodPost, protocol.IngestPath, nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusTooManyRequests || !bytes.Contains(response.Body.Bytes(), []byte(`"code":"server_busy"`)) {
		t.Fatalf("busy response = %d %s", response.Code, response.Body.String())
	}
}

func TestHandlerRejectsAuthenticatedBatchOutsideObservationWindow(t *testing.T) {
	t.Parallel()

	store, err := storage.Open(filepath.Join(t.TempDir(), "tinyprobe.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Date(2026, 9, 2, 0, 0, 15, 0, time.UTC)
	secret := []byte("0123456789abcdef0123456789abcdef")
	rtt := 42.5
	batch := protocol.Batch{
		SchemaVersion: protocol.SchemaVersion, AgentID: "tokyo-01", BatchID: "batch-too-old",
		GeneratedAt: now, AgentVersion: "dev", ConfigDigest: strings.Repeat("a", 64),
		ProbeSamples: []protocol.ProbeSample{{
			TargetID: "return-path", ObservedAt: now.Add(-maxObservationAge - time.Second), Method: "icmp", RTTMS: &rtt, Success: true,
		}},
	}
	body, err := json.Marshal(batch)
	if err != nil {
		t.Fatalf("marshal batch: %v", err)
	}
	metadata := protocol.SigningMetadata{
		Method: http.MethodPost, Path: protocol.IngestPath, AgentID: batch.AgentID,
		Timestamp: now.Format(time.RFC3339), BatchID: batch.BatchID,
	}
	signature, err := protocol.Sign(secret, metadata, body)
	if err != nil {
		t.Fatalf("sign request: %v", err)
	}
	handler := NewHandler(store, Credentials{Agents: map[string]AgentKey{
		"tokyo-01": {KeyID: "key-01", Secret: secret},
	}}, func() time.Time { return now })
	response := serveBatch(t, handler, body, metadata, "key-01", signature)
	if response.Code != http.StatusBadRequest || !bytes.Contains(response.Body.Bytes(), []byte(`"code":"sample_time_out_of_range"`)) {
		t.Fatalf("out-of-range response = %d %s", response.Code, response.Body.String())
	}
}

func serveBatch(t *testing.T, handler http.Handler, body []byte, metadata protocol.SigningMetadata, keyID, signature string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, protocol.IngestPath, bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-TinyProbe-Agent", metadata.AgentID)
	request.Header.Set("X-TinyProbe-Key-ID", keyID)
	request.Header.Set("X-TinyProbe-Timestamp", metadata.Timestamp)
	request.Header.Set("X-TinyProbe-Batch-ID", metadata.BatchID)
	request.Header.Set("X-TinyProbe-Signature", signature)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}
