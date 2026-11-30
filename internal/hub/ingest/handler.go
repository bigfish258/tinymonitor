package ingest

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"sync"
	"time"

	"tinyprobe/internal/hub/storage"
	"tinyprobe/internal/protocol"
)

const (
	maxClockSkew         = 2 * time.Minute
	maxObservationAge    = time.Hour
	minimumBatchSpacing  = time.Second
	batchBurstCapacity   = 2
	maxConcurrentBatches = 8
)

type AgentKey struct {
	KeyID       string
	Secret      []byte
	Revoked     bool
	DisplayName string
	RegionLabel string
}

type Credentials struct {
	Agents map[string]AgentKey
	Lookup func(context.Context, string) (AgentKey, bool, error)
}

type AuditEvent struct {
	AgentID string
	Code    string
}

type Handler struct {
	store       *storage.Store
	credentials Credentials
	now         func() time.Time
	limiter     *agentLimiter
	audit       func(AuditEvent)
	slots       chan struct{}
}

func NewHandler(store *storage.Store, credentials Credentials, now func() time.Time) *Handler {
	return NewHandlerWithAudit(store, credentials, now, nil)
}

func NewHandlerWithAudit(store *storage.Store, credentials Credentials, now func() time.Time, audit func(AuditEvent)) *Handler {
	return &Handler{
		store: store, credentials: credentials, now: now, limiter: newAgentLimiter(), audit: audit,
		slots: make(chan struct{}, maxConcurrentBatches),
	}
}

func (handler *Handler) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	select {
	case handler.slots <- struct{}{}:
		defer func() { <-handler.slots }()
	default:
		handler.reject(response, http.StatusTooManyRequests, "server_busy", "Hub is processing too many batches", true, "")
		return
	}
	if request.Method != http.MethodPost || request.URL.Path != protocol.IngestPath {
		handler.reject(response, http.StatusNotFound, "not_found", "endpoint not found", false, "")
		return
	}
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		handler.reject(response, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json", false, "")
		return
	}
	body, err := io.ReadAll(io.LimitReader(request.Body, protocol.MaxBatchBytes+1))
	if err != nil {
		handler.reject(response, http.StatusBadRequest, "invalid_body", "request body could not be read", false, "")
		return
	}
	if len(body) > protocol.MaxBatchBytes {
		handler.reject(response, http.StatusRequestEntityTooLarge, "body_too_large", "request body exceeds protocol limit", false, "")
		return
	}
	agentID, ok := singleHeader(request, "X-TinyProbe-Agent")
	if !ok {
		handler.writeAuthenticationError(response, "")
		return
	}
	keyID, ok := singleHeader(request, "X-TinyProbe-Key-ID")
	if !ok {
		handler.writeAuthenticationError(response, agentID)
		return
	}
	timestamp, ok := singleHeader(request, "X-TinyProbe-Timestamp")
	if !ok {
		handler.writeAuthenticationError(response, agentID)
		return
	}
	batchID, ok := singleHeader(request, "X-TinyProbe-Batch-ID")
	if !ok {
		handler.writeAuthenticationError(response, agentID)
		return
	}
	signature, ok := singleHeader(request, "X-TinyProbe-Signature")
	if !ok {
		handler.writeAuthenticationError(response, agentID)
		return
	}
	requestTime, err := time.Parse(time.RFC3339, timestamp)
	if err != nil || outsideWindow(requestTime, handler.currentTime(), maxClockSkew) {
		handler.reject(response, http.StatusUnauthorized, "request_expired", "request timestamp outside accepted window", false, agentID)
		return
	}
	credential, exists := handler.credentials.Agents[agentID]
	if !exists && handler.credentials.Lookup != nil {
		var lookupErr error
		credential, exists, lookupErr = handler.credentials.Lookup(request.Context(), agentID)
		if lookupErr != nil {
			handler.reject(response, http.StatusServiceUnavailable, "storage_unavailable", "credentials unavailable", true, "")
			return
		}
	}
	if !exists || credential.Revoked || credential.KeyID != keyID {
		handler.writeAuthenticationError(response, agentID)
		return
	}
	metadata := protocol.SigningMetadata{
		Method: request.Method, Path: request.URL.Path, AgentID: agentID,
		Timestamp: timestamp, BatchID: batchID,
	}
	valid, err := protocol.Verify(credential.Secret, metadata, body, signature)
	if err != nil || !valid {
		handler.writeAuthenticationError(response, agentID)
		return
	}
	batch, err := protocol.DecodeBatch(bytes.NewReader(body))
	if err != nil {
		handler.reject(response, http.StatusBadRequest, "invalid_batch", "batch does not satisfy the protocol", false, agentID)
		return
	}
	if batch.AgentID != agentID || batch.BatchID != batchID {
		handler.reject(response, http.StatusBadRequest, "metadata_mismatch", "signed headers do not match batch metadata", false, agentID)
		return
	}
	receivedAt := handler.currentTime()
	if !batchTimesWithinWindow(batch, receivedAt) {
		handler.reject(response, http.StatusBadRequest, "sample_time_out_of_range", "batch contains timestamps outside the accepted window", false, agentID)
		return
	}
	if !handler.limiter.Allow(agentID, batchID, receivedAt) {
		handler.reject(response, http.StatusTooManyRequests, "rate_limited", "Agent submitted batches too frequently", true, agentID)
		return
	}
	duplicate, err := handler.store.AcceptBatchWithMetadata(request.Context(), batch, receivedAt, storage.NodeMetadata{
		DisplayName: credential.DisplayName,
		RegionLabel: credential.RegionLabel,
	})
	if err != nil {
		if errors.Is(err, storage.ErrNodeRevoked) {
			handler.writeAuthenticationError(response, agentID)
			return
		}
		handler.reject(response, http.StatusServiceUnavailable, "storage_unavailable", "batch could not be persisted", true, agentID)
		return
	}
	writeJSON(response, http.StatusOK, struct {
		Accepted   bool      `json:"accepted"`
		Duplicate  bool      `json:"duplicate"`
		ServerTime time.Time `json:"server_time"`
	}{Accepted: true, Duplicate: duplicate, ServerTime: receivedAt.UTC()})
}

func RegistryLookup(store *storage.Store) func(context.Context, string) (AgentKey, bool, error) {
	return func(ctx context.Context, id string) (AgentKey, bool, error) {
		reg, err := store.Registration(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return AgentKey{}, false, nil
		}
		if err != nil {
			return AgentKey{}, false, err
		}
		return AgentKey{KeyID: reg.KeyID, Secret: []byte(reg.Secret), Revoked: reg.Revoked, DisplayName: reg.DisplayName}, true, nil
	}
}

func batchTimesWithinWindow(batch protocol.Batch, now time.Time) bool {
	withinWindow := func(value time.Time) bool {
		return !value.Before(now.Add(-maxObservationAge)) && !value.After(now.Add(maxClockSkew))
	}
	if !withinWindow(batch.GeneratedAt) {
		return false
	}
	if batch.Egress != nil && !withinWindow(batch.Egress.ObservedAt) {
		return false
	}
	for _, sample := range batch.SystemSamples {
		if !withinWindow(sample.ObservedAt) {
			return false
		}
	}
	for _, sample := range batch.ProbeSamples {
		if !withinWindow(sample.ObservedAt) {
			return false
		}
	}
	for _, route := range batch.Routes {
		if !withinWindow(route.ObservedAt) {
			return false
		}
	}
	return true
}

type agentLimiter struct {
	mu     sync.Mutex
	agents map[string]agentLimit
}

type agentLimit struct {
	batchID      string
	tokens       int
	lastRefillAt time.Time
}

func newAgentLimiter() *agentLimiter {
	return &agentLimiter{agents: make(map[string]agentLimit)}
}

func (limiter *agentLimiter) Allow(agentID, batchID string, now time.Time) bool {
	limiter.mu.Lock()
	defer limiter.mu.Unlock()
	previous, exists := limiter.agents[agentID]
	if exists && previous.batchID == batchID {
		return true
	}
	if !exists {
		previous = agentLimit{tokens: batchBurstCapacity, lastRefillAt: now}
	} else if elapsed := now.Sub(previous.lastRefillAt); elapsed >= minimumBatchSpacing {
		refills := int(elapsed / minimumBatchSpacing)
		previous.tokens = min(batchBurstCapacity, previous.tokens+refills)
		previous.lastRefillAt = previous.lastRefillAt.Add(time.Duration(refills) * minimumBatchSpacing)
	}
	if previous.tokens == 0 {
		return false
	}
	previous.tokens--
	previous.batchID = batchID
	limiter.agents[agentID] = previous
	return true
}

func (handler *Handler) currentTime() time.Time {
	if handler.now != nil {
		return handler.now().UTC()
	}
	return time.Now().UTC()
}

func singleHeader(request *http.Request, name string) (string, bool) {
	values := request.Header.Values(name)
	returnValue := ""
	if len(values) == 1 {
		returnValue = values[0]
	}
	return returnValue, len(values) == 1 && returnValue != "" && len(returnValue) <= 256
}

func outsideWindow(value, reference time.Time, window time.Duration) bool {
	difference := value.Sub(reference)
	return difference < -window || difference > window
}

func (handler *Handler) writeAuthenticationError(response http.ResponseWriter, agentID string) {
	handler.reject(response, http.StatusUnauthorized, "authentication_failed", "request authentication failed", false, agentID)
}

func (handler *Handler) reject(response http.ResponseWriter, status int, code, message string, retryable bool, agentID string) {
	if handler.audit != nil {
		handler.audit(AuditEvent{AgentID: agentID, Code: code})
	}
	writeError(response, status, code, message, retryable)
}

func writeError(response http.ResponseWriter, status int, code, message string, retryable bool) {
	writeJSON(response, status, struct {
		Error struct {
			Code      string `json:"code"`
			Message   string `json:"message"`
			Retryable bool   `json:"retryable"`
		} `json:"error"`
	}{Error: struct {
		Code      string `json:"code"`
		Message   string `json:"message"`
		Retryable bool   `json:"retryable"`
	}{Code: code, Message: message, Retryable: retryable}})
}

func writeJSON(response http.ResponseWriter, status int, value any) {
	response.Header().Set("Content-Type", "application/json")
	response.Header().Set("Cache-Control", "no-store")
	response.WriteHeader(status)
	_ = json.NewEncoder(response).Encode(value)
}
