package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tinyprobe/internal/protocol"
)

func TestConfiguredLastSlotIsAtomic(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	now := time.Now().UTC()
	static := map[string]bool{"revoked": false}
	for i := 0; i < 31; i++ {
		static[fmt.Sprint(i)] = true
	}
	invites := make([]Invitation, 12)
	for i := range invites {
		invites[i], err = s.CreateInvitation(ctx, fmt.Sprintf("race-%d", i), now)
		if err != nil {
			t.Fatal(err)
		}
	}
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i, invite := range invites {
		wg.Add(1)
		go func(i int, invite Invitation) {
			defer wg.Done()
			_, err := s.RedeemInvitation(ctx, invite.Code, fmt.Sprintf("%064x", i+1), fmt.Sprintf("%064x", i+100), static, 0, now)
			if err == nil {
				wins.Add(1)
			} else if !errors.Is(err, ErrEnrollmentCapacity) {
				t.Errorf("unexpected claim error: %v", err)
			}
		}(i, invite)
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("last slot winners=%d", wins.Load())
	}
	for _, limit := range []int{-1, 129} {
		if _, err := s.RedeemInvitation(ctx, invites[0].Code, strings.Repeat("a", 64), strings.Repeat("b", 64), nil, limit, now); err == nil {
			t.Fatal("invalid store limit accepted")
		}
	}
}

func TestCapacityKeepsHistoryAndInviteGuards(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	now := time.Now().UTC()
	for i := 0; i < 32; i++ {
		if _, err := s.CreateInvitation(ctx, fmt.Sprint(i), now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.CreateInvitation(ctx, "extra", now); !errors.Is(err, ErrEnrollmentCapacity) {
		t.Fatal("invite guard bypassed", err)
	}
	var last Invitation
	var secret, nonce string
	for i := 0; i < 128; i++ {
		now = now.Add(25 * time.Hour)
		last, err = s.CreateInvitation(ctx, fmt.Sprint(i), now)
		if err != nil {
			t.Fatal(err)
		}
		secret, nonce = fmt.Sprintf("%064x", i+1), fmt.Sprintf("%064x", i+1000)
		reg, err := s.RedeemInvitation(ctx, last.Code, secret, nonce, nil, 32, now)
		if err != nil {
			t.Fatal(err)
		}
		if i < 127 {
			if err := s.RevokeRegistration(ctx, reg.AgentID, now); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := s.RedeemInvitation(ctx, last.Code, secret, nonce, nil, 32, now); err != nil {
		t.Fatal("history full rejected idempotent retry", err)
	}
	extra, err := s.CreateInvitation(ctx, "history-full", now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RedeemInvitation(ctx, extra.Code, strings.Repeat("e", 64), strings.Repeat("f", 64), nil, 128, now); !errors.Is(err, ErrEnrollmentCapacity) {
		t.Fatal("history guard bypassed", err)
	}
}

func enrollmentStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}
func TestSafeUnusedCodeReplacementNeverDuplicatesBoundIdentity(t *testing.T) {
	s := enrollmentStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	secret, nonce := strings.Repeat("a", 64), strings.Repeat("b", 64)
	old, _ := s.CreateInvitation(ctx, "expired", now)
	if _, err := s.RedeemInvitation(ctx, old.Code, secret, nonce, nil, 8, now.Add(16*time.Minute)); !errors.Is(err, ErrEnrollmentUnclaimed) {
		t.Fatal("unused expired code not recoverable", err)
	}
	fresh, _ := s.CreateInvitation(ctx, "fresh", now.Add(16*time.Minute))
	if _, err := s.RedeemInvitation(ctx, old.Code, secret, nonce, nil, 8, now.Add(16*time.Minute)); !errors.Is(err, ErrEnrollmentUnclaimed) {
		t.Fatal("cleaned unused code not recoverable", err)
	}
	reg, err := s.RedeemInvitation(ctx, fresh.Code, secret, nonce, nil, 8, now.Add(16*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	another, _ := s.CreateInvitation(ctx, "another", now.Add(17*time.Minute))
	if _, err := s.RedeemInvitation(ctx, another.Code, secret, nonce, nil, 8, now.Add(17*time.Minute)); !errors.Is(err, ErrEnrollmentDenied) || errors.Is(err, ErrEnrollmentUnclaimed) {
		t.Fatal("same installation bound to a second identity", err)
	}
	if err := s.RevokeRegistration(ctx, reg.AgentID, now); err != nil {
		t.Fatal(err)
	}
	_, _ = s.CreateInvitation(ctx, "cleanup used code", now.Add(26*time.Hour))
	if _, err := s.RedeemInvitation(ctx, fresh.Code, secret, nonce, nil, 8, now.Add(26*time.Hour)); !errors.Is(err, ErrEnrollmentDenied) || errors.Is(err, ErrEnrollmentUnclaimed) {
		t.Fatal("revoked cleaned identity offered code replacement", err)
	}
}
func TestInvitationRetryExpiryAndRevocation(t *testing.T) {
	s := enrollmentStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	secret := strings.Repeat("a", 64)
	nonce := strings.Repeat("b", 64)
	invitation, err := s.CreateInvitation(ctx, "新节点", now)
	if err != nil {
		t.Fatal(err)
	}
	var raw string
	if err := s.database.QueryRow(`SELECT token_hash FROM enrollment_invites`).Scan(&raw); err != nil || raw == invitation.Code {
		t.Fatal("plaintext token persisted")
	}
	reg, err := s.RedeemInvitation(ctx, invitation.Code, secret, nonce, nil, 8, now)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := s.RedeemInvitation(ctx, invitation.Code, secret, nonce, nil, 8, now.Add(time.Hour))
	if err != nil || retry.AgentID != reg.AgentID {
		t.Fatal("lost-response retry failed", err)
	}
	if _, err := s.RedeemInvitation(ctx, invitation.Code, strings.Repeat("c", 64), nonce, nil, 8, now); !errors.Is(err, ErrEnrollmentDenied) {
		t.Fatal("code reused for another installation")
	}
	if _, err := s.RedeemInvitation(ctx, invitation.Code, secret, nonce, nil, 8, now.Add(25*time.Hour)); !errors.Is(err, ErrEnrollmentDenied) {
		t.Fatal("expired retry accepted")
	}
	rtt := 10.
	batch := protocol.Batch{SchemaVersion: 1, AgentID: reg.AgentID, BatchID: "first", GeneratedAt: now, AgentVersion: "test", ConfigDigest: strings.Repeat("a", 64), ProbeSamples: []protocol.ProbeSample{{TargetID: "public-dns", ObservedAt: now, Method: "icmp", Success: true, RTTMS: &rtt}}}
	if _, err := s.AcceptBatch(ctx, batch, now); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeRegistration(ctx, reg.AgentID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AcceptBatch(ctx, batch, now); !errors.Is(err, ErrNodeRevoked) {
		t.Fatal("revoked duplicate accepted")
	}
	batch.BatchID = "second"
	if _, err := s.AcceptBatch(ctx, batch, now); !errors.Is(err, ErrNodeRevoked) {
		t.Fatal("revoked in-flight batch accepted")
	}
	if _, err := s.RedeemInvitation(ctx, invitation.Code, secret, nonce, nil, 8, now); !errors.Is(err, ErrEnrollmentDenied) {
		t.Fatal("revoked code resurrected node")
	}
	summary, err := s.NodeSummary(ctx, reg.AgentID, now)
	if err != nil || !summary.Revoked || summary.Online || len(summary.Targets) != 1 {
		t.Fatal("revocation lost history or appears online")
	}
	list, err := s.Registrations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(list)
	if strings.Contains(string(encoded), secret) || strings.Contains(string(encoded), nonce) {
		t.Fatal("registration list leaks secret")
	}
}
func TestInvitationConcurrentClaimsCapacityAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	now := time.Now().UTC()
	invite, err := s.CreateInvitation(ctx, "concurrent", now)
	if err != nil {
		t.Fatal(err)
	}
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			secret, _ := randomHex(32)
			nonce, _ := randomHex(32)
			if _, err := s.RedeemInvitation(ctx, invite.Code, secret, nonce, nil, 8, now); err == nil {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("claim winners=%d", wins.Load())
	}
	expired, _ := s.CreateInvitation(ctx, "expired", now)
	if _, err := s.RedeemInvitation(ctx, expired.Code, strings.Repeat("a", 64), strings.Repeat("b", 64), nil, 8, now.Add(15*time.Minute)); !errors.Is(err, ErrEnrollmentDenied) {
		t.Fatal("expired invite accepted")
	}
	full := map[string]bool{"one": true, "two": true, "three": true, "four": true, "five": true, "six": true, "seven": true}
	fresh, _ := s.CreateInvitation(ctx, "full", now)
	if _, err := s.RedeemInvitation(ctx, fresh.Code, strings.Repeat("a", 64), strings.Repeat("b", 64), full, 8, now); !errors.Is(err, ErrEnrollmentCapacity) {
		t.Fatal("capacity exceeded")
	}
	before, _ := s.Registrations(ctx)
	s.Close()
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	after, _ := s.Registrations(ctx)
	if len(after) != 1 || before[0].AgentID != after[0].AgentID {
		t.Fatal("restart lost registration")
	}
}
func TestEnrollmentStoragePermissions(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "hub.db")
	if err := os.WriteFile(path, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := CheckPrivateDatabase(path); err != nil {
		t.Fatal(err)
	}
	os.Chmod(path, 0644)
	if CheckPrivateDatabase(path) == nil {
		t.Fatal("world-readable database accepted")
	}
	os.Chmod(path, 0600)
	os.WriteFile(path+"-wal", nil, 0644)
	if CheckPrivateDatabase(path) == nil {
		t.Fatal("world-readable WAL accepted")
	}
}
