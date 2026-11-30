package protocol

import "testing"

func TestSignMatchesIndependentCanonicalRequestVector(t *testing.T) {
	t.Parallel()

	metadata := SigningMetadata{
		Method:    "POST",
		Path:      "/api/agent/v1/batches",
		AgentID:   "tokyo-01",
		Timestamp: "2026-09-02T00:00:00Z",
		BatchID:   "batch-0001",
	}
	body := []byte(`{"schema_version":1}`)
	secret := []byte("0123456789abcdef0123456789abcdef")

	signature, err := Sign(secret, metadata, body)
	if err != nil {
		t.Fatalf("Sign returned error: %v", err)
	}
	const want = "539af7a15388ae69a018231e6836550f971474dbe418c0020ffc4c7531dc03e2"
	if signature != want {
		t.Fatalf("signature = %q, want independent vector %q", signature, want)
	}
}

func TestVerifyRejectsTamperedBody(t *testing.T) {
	t.Parallel()

	metadata := SigningMetadata{
		Method:    "POST",
		Path:      "/api/agent/v1/batches",
		AgentID:   "tokyo-01",
		Timestamp: "2026-09-02T00:00:00Z",
		BatchID:   "batch-0001",
	}
	secret := []byte("0123456789abcdef0123456789abcdef")
	signature, err := Sign(secret, metadata, []byte(`{"schema_version":1}`))
	if err != nil {
		t.Fatalf("Sign returned error: %v", err)
	}

	valid, err := Verify(secret, metadata, []byte(`{"schema_version":2}`), signature)
	if err != nil {
		t.Fatalf("Verify returned error: %v", err)
	}
	if valid {
		t.Fatal("Verify accepted a tampered body")
	}
}
