package transport

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"tinyprobe/internal/protocol"
)

const maxResponseBytes = 64 << 10

var keyIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

type ClientConfig struct {
	HubURL  string
	RootCAs *x509.CertPool
	AgentID string
	KeyID   string
	Secret  []byte
	Now     func() time.Time

	// dialContext is package-private so tests can exercise real TLS over a Unix
	// socket without exposing a production escape hatch around HTTPS validation.
	dialContext func(context.Context, string, string) (net.Conn, error)
}

type Client struct {
	endpoint *url.URL
	agentID  string
	keyID    string
	secret   []byte
	now      func() time.Time
	http     *http.Client
}

type SubmitResult struct {
	Accepted   bool      `json:"accepted"`
	Duplicate  bool      `json:"duplicate"`
	ServerTime time.Time `json:"server_time"`
}

type SubmitError struct {
	StatusCode int
	Code       string
	Retryable  bool
}

func (err *SubmitError) Error() string {
	return fmt.Sprintf("hub rejected batch with status %d and code %q", err.StatusCode, err.Code)
}

func NewClient(config ClientConfig) (*Client, error) {
	endpoint, err := url.Parse(config.HubURL)
	if err != nil {
		return nil, fmt.Errorf("parse hub URL: %w", err)
	}
	if endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || (endpoint.Path != "" && endpoint.Path != "/") {
		return nil, errors.New("hub URL must be an HTTPS origin without credentials, path, query, or fragment")
	}
	if config.RootCAs == nil {
		return nil, errors.New("Hub CA pool is required")
	}
	if !keyIDPattern.MatchString(config.AgentID) || !keyIDPattern.MatchString(config.KeyID) {
		return nil, errors.New("Agent ID and Key ID must be valid identifiers")
	}
	if len(config.Secret) < 32 {
		return nil, errors.New("Agent HMAC secret must contain at least 32 bytes")
	}
	endpoint.Path = protocol.IngestPath
	dialContext := (&net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
	}).DialContext
	if config.dialContext != nil {
		dialContext = config.dialContext
	}
	transport := &http.Transport{
		Proxy:       http.ProxyFromEnvironment,
		DialContext: dialContext,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    config.RootCAs,
		},
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		IdleConnTimeout:       30 * time.Second,
		MaxIdleConns:          2,
		MaxIdleConnsPerHost:   1,
	}
	return &Client{
		endpoint: endpoint,
		agentID:  config.AgentID,
		keyID:    config.KeyID,
		secret:   append([]byte(nil), config.Secret...),
		now:      config.Now,
		http: &http.Client{
			Transport:     transport,
			Timeout:       20 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func (client *Client) Submit(ctx context.Context, batch protocol.Batch) (SubmitResult, error) {
	if err := batch.Validate(); err != nil {
		return SubmitResult{}, fmt.Errorf("validate batch: %w", err)
	}
	if batch.AgentID != client.agentID {
		return SubmitResult{}, errors.New("batch Agent ID does not match transport identity")
	}
	body, err := json.Marshal(batch)
	if err != nil {
		return SubmitResult{}, fmt.Errorf("encode batch: %w", err)
	}
	timestamp := client.currentTime().Format(time.RFC3339)
	metadata := protocol.SigningMetadata{
		Method: http.MethodPost, Path: protocol.IngestPath, AgentID: client.agentID,
		Timestamp: timestamp, BatchID: batch.BatchID,
	}
	signature, err := protocol.Sign(client.secret, metadata, body)
	if err != nil {
		return SubmitResult{}, fmt.Errorf("sign batch: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, client.endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return SubmitResult{}, fmt.Errorf("create batch request: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-TinyProbe-Agent", client.agentID)
	request.Header.Set("X-TinyProbe-Key-ID", client.keyID)
	request.Header.Set("X-TinyProbe-Timestamp", timestamp)
	request.Header.Set("X-TinyProbe-Batch-ID", batch.BatchID)
	request.Header.Set("X-TinyProbe-Signature", signature)
	response, err := client.http.Do(request)
	if err != nil {
		return SubmitResult{}, fmt.Errorf("submit batch: %w", err)
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	if err != nil {
		return SubmitResult{}, fmt.Errorf("read Hub response: %w", err)
	}
	if len(payload) > maxResponseBytes {
		return SubmitResult{}, errors.New("Hub response exceeds protocol limit")
	}
	if response.StatusCode != http.StatusOK {
		return SubmitResult{}, decodeSubmitError(response.StatusCode, payload)
	}
	var result SubmitResult
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&result); err != nil || !result.Accepted || result.ServerTime.IsZero() {
		return SubmitResult{}, errors.New("Hub returned an invalid success response")
	}
	return result, nil
}

func (client *Client) CloseIdleConnections() {
	client.http.CloseIdleConnections()
}

func (client *Client) currentTime() time.Time {
	if client.now != nil {
		return client.now().UTC()
	}
	return time.Now().UTC()
}

func decodeSubmitError(statusCode int, payload []byte) error {
	parsed := struct {
		Error struct {
			Code      string `json:"code"`
			Retryable bool   `json:"retryable"`
		} `json:"error"`
	}{}
	if err := json.Unmarshal(payload, &parsed); err != nil || parsed.Error.Code == "" {
		return &SubmitError{StatusCode: statusCode, Code: "invalid_error_response", Retryable: statusCode == http.StatusTooManyRequests || statusCode >= 500}
	}
	return &SubmitError{StatusCode: statusCode, Code: parsed.Error.Code, Retryable: parsed.Error.Retryable}
}
