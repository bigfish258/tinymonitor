package protocol

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"time"
)

const (
	SigningVersion = "tinyprobe-hmac-v1"
	IngestPath     = "/api/agent/v1/batches"
)

var signingIdentifierPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

func ValidIdentifier(value string) bool {
	return signingIdentifierPattern.MatchString(value)
}

type SigningMetadata struct {
	Method    string
	Path      string
	AgentID   string
	Timestamp string
	BatchID   string
}

func Sign(secret []byte, metadata SigningMetadata, body []byte) (string, error) {
	canonical, err := canonicalRequest(secret, metadata, body)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write(canonical)
	return hex.EncodeToString(mac.Sum(nil)), nil
}

func Verify(secret []byte, metadata SigningMetadata, body []byte, signature string) (bool, error) {
	provided, err := hex.DecodeString(signature)
	if err != nil || len(provided) != sha256.Size {
		return false, errors.New("signature must be a 64-character hexadecimal SHA-256 HMAC")
	}
	canonical, err := canonicalRequest(secret, metadata, body)
	if err != nil {
		return false, err
	}
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write(canonical)
	return hmac.Equal(mac.Sum(nil), provided), nil
}

func canonicalRequest(secret []byte, metadata SigningMetadata, body []byte) ([]byte, error) {
	if len(secret) < 32 {
		return nil, errors.New("HMAC secret must contain at least 32 bytes")
	}
	if metadata.Method != "POST" || metadata.Path != IngestPath {
		return nil, errors.New("unsupported signed request target")
	}
	if !signingIdentifierPattern.MatchString(metadata.AgentID) {
		return nil, errors.New("invalid signed agent id")
	}
	if !signingIdentifierPattern.MatchString(metadata.BatchID) {
		return nil, errors.New("invalid signed batch id")
	}
	if _, err := time.Parse(time.RFC3339, metadata.Timestamp); err != nil {
		return nil, fmt.Errorf("invalid signed timestamp: %w", err)
	}
	digest := sha256.Sum256(body)
	fields := []string{
		SigningVersion,
		metadata.Method,
		metadata.Path,
		metadata.AgentID,
		metadata.Timestamp,
		metadata.BatchID,
		hex.EncodeToString(digest[:]),
	}
	var canonical bytes.Buffer
	for _, field := range fields {
		fmt.Fprintf(&canonical, "%d:%s\n", len(field), field)
	}
	return canonical.Bytes(), nil
}
