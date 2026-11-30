package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tinyprobe/internal/hub/alerter"
	"tinyprobe/internal/hub/notification"
	"tinyprobe/internal/hub/storage"
)

func TestValidateEmitsRedactedHubSummary(t *testing.T) {
	t.Parallel()

	directory := t.TempDir()
	path := filepath.Join(directory, "hub.json")
	secretPath := filepath.Join(directory, "agent.key")
	payload := `{
  "ingest_listen": "127.0.0.1:9443",
  "dashboard_listen": "127.0.0.1:4312",
  "database_path": "` + filepath.Join(directory, "tinyprobe.db") + `",
  "tls_cert_file": "` + filepath.Join(directory, "hub.crt") + `",
  "tls_key_file": "` + filepath.Join(directory, "hub.key") + `",
  "agents": [{"id":"tokyo-01","key_id":"key-01","secret_file":"` + secretPath + `"}]
}`
	if err := os.WriteFile(path, []byte(payload), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	exitCode := run([]string{"validate", "--config", path}, &stdout, &stderr)
	if exitCode != 0 {
		t.Fatalf("validate exit code = %d, stderr %q", exitCode, stderr.String())
	}
	if !strings.Contains(stdout.String(), `"agent_count":1`) || !strings.Contains(stdout.String(), `"id":"tokyo-01"`) {
		t.Fatalf("validate output = %q, want redacted Agent summary", stdout.String())
	}
	if strings.Contains(stdout.String(), secretPath) || strings.Contains(stdout.String(), "agent.key") {
		t.Fatalf("validate output = %q, want no Secret path", stdout.String())
	}
}

func TestDoctorReportsUnsafeAgentSecretWithoutLeakingIt(t *testing.T) {
	t.Parallel()

	directory := t.TempDir()
	secretPath := filepath.Join(directory, "agent.key")
	secret := "hub-doctor-secret-must-not-appear"
	if err := os.WriteFile(secretPath, []byte(secret), 0o644); err != nil {
		t.Fatalf("write Secret: %v", err)
	}
	configPath := filepath.Join(directory, "hub.json")
	payload := `{
  "ingest_listen":"127.0.0.1:19443",
  "dashboard_listen":"127.0.0.1:14312",
  "database_path":"` + filepath.Join(directory, "tinyprobe.db") + `",
  "tls_cert_file":"` + filepath.Join(directory, "hub.crt") + `",
  "tls_key_file":"` + filepath.Join(directory, "hub.key") + `",
  "agents":[{"id":"tokyo-01","key_id":"key-01","secret_file":"` + secretPath + `"}]
}`
	if err := os.WriteFile(configPath, []byte(payload), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	exitCode := run([]string{"doctor", "--config", configPath}, &stdout, &stderr)

	if exitCode != 1 {
		t.Fatalf("doctor exit code = %d, stdout %q, stderr %q; want operational failure", exitCode, stdout.String(), stderr.String())
	}
	for _, expected := range []string{`"healthy":false`, `"name":"agent_secrets"`, `"status":"fail"`, `"code":"unsafe_permissions"`} {
		if !strings.Contains(stdout.String(), expected) {
			t.Fatalf("doctor output = %q, want %s", stdout.String(), expected)
		}
	}
	if strings.Contains(stdout.String(), secret) || strings.Contains(stdout.String(), secretPath) || strings.Contains(stderr.String(), secret) || strings.Contains(stderr.String(), secretPath) {
		t.Fatalf("doctor leaked Secret material: stdout %q stderr %q", stdout.String(), stderr.String())
	}
}

func TestDoctorReportsHealthyHubWithoutSensitiveConfiguration(t *testing.T) {
	t.Parallel()

	directory := t.TempDir()
	secretPath := filepath.Join(directory, "agent.key")
	if err := os.WriteFile(secretPath, []byte("0123456789abcdef0123456789abcdef"), 0o600); err != nil {
		t.Fatalf("write Secret: %v", err)
	}
	certPath := filepath.Join(directory, "hub.crt")
	keyPath := filepath.Join(directory, "hub.key")
	writeTestKeyPair(t, certPath, keyPath)
	databasePath := filepath.Join(directory, "tinyprobe.db")
	configPath := filepath.Join(directory, "hub.json")
	payload := `{
  "ingest_listen":"127.0.0.1:19443",
  "dashboard_listen":"127.0.0.1:14312",
  "database_path":"` + databasePath + `",
  "tls_cert_file":"` + certPath + `",
  "tls_key_file":"` + keyPath + `",
  "agents":[{"id":"tokyo-01","key_id":"key-01","secret_file":"` + secretPath + `"}]
}`
	if err := os.WriteFile(configPath, []byte(payload), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	deps := hubDependencies{doctor: fakeHubDoctorEnvironment{schemaVersion: storage.CurrentSchemaVersion}}
	exitCode := runWithDependencies(context.Background(), []string{"doctor", "--config", configPath}, &stdout, &stderr, deps)

	if exitCode != 0 || stderr.Len() != 0 {
		t.Fatalf("doctor exit code = %d, stderr %q", exitCode, stderr.String())
	}
	for _, expected := range []string{`"healthy":true`, `"name":"config"`, `"name":"agent_secrets"`, `"name":"telegram_secrets"`, `"status":"skip"`, `"name":"tls_keypair"`, `"name":"database"`, `"name":"ingest_listener"`, `"name":"dashboard_listener"`} {
		if !strings.Contains(stdout.String(), expected) {
			t.Fatalf("doctor output = %q, want %s", stdout.String(), expected)
		}
	}
	for _, sensitive := range []string{secretPath, certPath, keyPath, databasePath} {
		if strings.Contains(stdout.String(), sensitive) || strings.Contains(stderr.String(), sensitive) {
			t.Fatalf("doctor leaked sensitive configuration %q", sensitive)
		}
	}
}

func TestDoctorRejectsTLSKeyReadableByOtherUsers(t *testing.T) {
	t.Parallel()

	directory := t.TempDir()
	secretPath := filepath.Join(directory, "agent.key")
	if err := os.WriteFile(secretPath, []byte("0123456789abcdef0123456789abcdef"), 0o600); err != nil {
		t.Fatalf("write Secret: %v", err)
	}
	certPath := filepath.Join(directory, "hub.crt")
	keyPath := filepath.Join(directory, "hub.key")
	writeTestKeyPair(t, certPath, keyPath)
	if err := os.Chmod(keyPath, 0o644); err != nil {
		t.Fatalf("make TLS key unsafe: %v", err)
	}
	configPath := filepath.Join(directory, "hub.json")
	payload := `{
  "ingest_listen":"127.0.0.1:19443",
  "dashboard_listen":"127.0.0.1:14312",
  "database_path":"` + filepath.Join(directory, "tinyprobe.db") + `",
  "tls_cert_file":"` + certPath + `",
  "tls_key_file":"` + keyPath + `",
  "agents":[{"id":"tokyo-01","key_id":"key-01","secret_file":"` + secretPath + `"}]
}`
	if err := os.WriteFile(configPath, []byte(payload), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	deps := hubDependencies{doctor: fakeHubDoctorEnvironment{schemaVersion: storage.CurrentSchemaVersion}}
	exitCode := runWithDependencies(context.Background(), []string{"doctor", "--config", configPath}, &stdout, &stderr, deps)

	if exitCode != 1 {
		t.Fatalf("doctor exit code = %d, output %q", exitCode, stdout.String())
	}
	for _, expected := range []string{`"name":"tls_keypair"`, `"status":"fail"`, `"code":"unsafe_permissions"`} {
		if !strings.Contains(stdout.String(), expected) {
			t.Fatalf("doctor output = %q, want %s", stdout.String(), expected)
		}
	}
	if strings.Contains(stdout.String(), keyPath) || strings.Contains(stderr.String(), keyPath) {
		t.Fatalf("doctor leaked TLS key path")
	}
}

func TestBackupCreatesRestrictedConsistentDatabase(t *testing.T) {
	t.Parallel()

	directory := t.TempDir()
	databasePath := filepath.Join(directory, "tinyprobe.db")
	store, err := storage.Open(databasePath)
	if err != nil {
		t.Fatalf("open source database: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close source database: %v", err)
	}
	configPath := filepath.Join(directory, "hub.json")
	payload := `{
  "ingest_listen":"127.0.0.1:19443",
  "dashboard_listen":"127.0.0.1:14312",
  "database_path":"` + databasePath + `",
  "tls_cert_file":"` + filepath.Join(directory, "hub.crt") + `",
  "tls_key_file":"` + filepath.Join(directory, "hub.key") + `",
  "agents":[{"id":"tokyo-01","key_id":"key-01","secret_file":"` + filepath.Join(directory, "agent.key") + `"}]
}`
	if err := os.WriteFile(configPath, []byte(payload), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	backupPath := filepath.Join(directory, "backups", "tinyprobe.db")
	if err := os.Mkdir(filepath.Dir(backupPath), 0o700); err != nil {
		t.Fatalf("create backup directory: %v", err)
	}

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	exitCode := run([]string{"backup", "--config", configPath, "--output", backupPath}, &stdout, &stderr)

	if exitCode != 0 || stderr.Len() != 0 {
		t.Fatalf("backup exit code = %d, stderr %q", exitCode, stderr.String())
	}
	if !strings.Contains(stdout.String(), `"ok":true`) || !strings.Contains(stdout.String(), fmt.Sprintf(`"schema_version":%d`, storage.CurrentSchemaVersion)) {
		t.Fatalf("backup output = %q", stdout.String())
	}
	if strings.Contains(stdout.String(), databasePath) || strings.Contains(stdout.String(), backupPath) {
		t.Fatalf("backup output leaked filesystem paths: %q", stdout.String())
	}
	info, err := os.Stat(backupPath)
	if err != nil {
		t.Fatalf("stat backup: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("backup mode = %o, want 600", info.Mode().Perm())
	}
	version, err := storage.Inspect(backupPath)
	if err != nil || version != storage.CurrentSchemaVersion {
		t.Fatalf("inspect backup version = %d, error %v", version, err)
	}
}

func TestBackupRefusesToOverwriteExistingFile(t *testing.T) {
	t.Parallel()

	directory := t.TempDir()
	databasePath := filepath.Join(directory, "tinyprobe.db")
	store, err := storage.Open(databasePath)
	if err != nil {
		t.Fatalf("open source database: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close source database: %v", err)
	}
	configPath := filepath.Join(directory, "hub.json")
	payload := `{
  "ingest_listen":"127.0.0.1:19443",
  "dashboard_listen":"127.0.0.1:14312",
  "database_path":"` + databasePath + `",
  "tls_cert_file":"` + filepath.Join(directory, "hub.crt") + `",
  "tls_key_file":"` + filepath.Join(directory, "hub.key") + `",
  "agents":[{"id":"tokyo-01","key_id":"key-01","secret_file":"` + filepath.Join(directory, "agent.key") + `"}]
}`
	if err := os.WriteFile(configPath, []byte(payload), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	backupDirectory := filepath.Join(directory, "backups")
	if err := os.Mkdir(backupDirectory, 0o700); err != nil {
		t.Fatalf("create backup directory: %v", err)
	}
	backupPath := filepath.Join(backupDirectory, "tinyprobe.db")
	sentinel := []byte("keep-existing-backup")
	if err := os.WriteFile(backupPath, sentinel, 0o600); err != nil {
		t.Fatalf("write existing backup: %v", err)
	}

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	exitCode := run([]string{"backup", "--config", configPath, "--output", backupPath}, &stdout, &stderr)
	if exitCode != 1 || !strings.Contains(stderr.String(), "backup failed") {
		t.Fatalf("backup exit code = %d, stdout %q, stderr %q", exitCode, stdout.String(), stderr.String())
	}
	content, err := os.ReadFile(backupPath)
	if err != nil || !bytes.Equal(content, sentinel) {
		t.Fatalf("existing backup changed: content %q, error %v", content, err)
	}
}

type fakeHubDoctorEnvironment struct {
	schemaVersion int
	databaseErr   error
	listenerErr   error
}

func (environment fakeHubDoctorEnvironment) CheckDatabase(string) (int, error) {
	return environment.schemaVersion, environment.databaseErr
}

func (environment fakeHubDoctorEnvironment) CheckListener(string) error {
	return environment.listenerErr
}

func writeTestKeyPair(t *testing.T, certificatePath, keyPath string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	template := x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "127.0.0.1"},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	if err := os.WriteFile(certificatePath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatalf("write certificate: %v", err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600); err != nil {
		t.Fatalf("write private key: %v", err)
	}
}

func TestRollupMaintenanceProcessesCompletedMinuteAndStops(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 9, 2, 12, 34, 45, 0, time.FixedZone("SGT", 8*60*60))
	roller := &fakeMinuteRoller{cutoffs: make(chan time.Time, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- runRollupMaintenance(ctx, roller, func() time.Time { return now }, make(chan time.Time))
	}()
	if cutoff := <-roller.cutoffs; !cutoff.Equal(time.Date(2026, 9, 2, 4, 34, 0, 0, time.UTC)) {
		t.Fatalf("rollup cutoff = %s, want current UTC minute boundary", cutoff)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("runRollupMaintenance returned error: %v", err)
	}
}

func TestRollupMaintenanceReturnsStorageFailure(t *testing.T) {
	t.Parallel()

	want := errors.New("sqlite unavailable")
	err := runRollupMaintenance(context.Background(), &fakeMinuteRoller{err: want}, time.Now, make(chan time.Time))
	if !errors.Is(err, want) {
		t.Fatalf("runRollupMaintenance error = %v, want storage failure", err)
	}
}

func TestRollupMaintenanceTreatsCancellationAsCleanShutdown(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	roller := &fakeMinuteRoller{err: errors.New("must not be observed after cancellation")}
	if err := runRollupMaintenance(ctx, roller, time.Now, make(chan time.Time)); err != nil {
		t.Fatalf("runRollupMaintenance returned cancellation error: %v", err)
	}
}

type fakeMinuteRoller struct {
	cutoffs chan time.Time
	err     error
}

func TestAlertMaintenanceRunsImmediatelyContinuesAfterFailureAndStops(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 2, 12, 34, 45, 0, time.UTC)
	evaluator := &fakeAlertEvaluator{times: make(chan time.Time, 2), err: errors.New("must stay private")}
	ticks := make(chan time.Time, 1)
	ticks <- now.Add(15 * time.Second)
	close(ticks)
	var logs bytes.Buffer
	if err := runAlertMaintenance(context.Background(), evaluator, func() time.Time { return now }, ticks, log.New(&logs, "", 0)); err != nil {
		t.Fatalf("runAlertMaintenance returned error: %v", err)
	}
	if len(evaluator.times) != 2 || <-evaluator.times != now || <-evaluator.times != now.Add(15*time.Second) {
		t.Fatalf("alert evaluator did not receive immediate and tick times")
	}
	if strings.Count(logs.String(), `"code":"alert_evaluation_failed"`) != 2 || strings.Contains(logs.String(), "must stay private") {
		t.Fatalf("maintenance logs = %q", logs.String())
	}
}

func TestNotificationMaintenanceRunsImmediatelyContinuesAfterFailureAndStops(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 2, 12, 34, 45, 0, time.UTC)
	processor := &fakeNotificationProcessor{times: make(chan time.Time, 2), err: errors.New("token must stay private")}
	ticks := make(chan time.Time, 1)
	ticks <- now.Add(15 * time.Second)
	close(ticks)
	var logs bytes.Buffer
	if err := runNotificationMaintenance(context.Background(), processor, func() time.Time { return now }, ticks, log.New(&logs, "", 0)); err != nil {
		t.Fatalf("runNotificationMaintenance returned error: %v", err)
	}
	if len(processor.times) != 2 || <-processor.times != now || <-processor.times != now.Add(15*time.Second) {
		t.Fatalf("notification processor did not receive immediate and tick times")
	}
	if strings.Count(logs.String(), `"code":"notification_worker_failed"`) != 2 || strings.Contains(logs.String(), "token must stay private") {
		t.Fatalf("maintenance logs = %q", logs.String())
	}
}

type fakeAlertEvaluator struct {
	times chan time.Time
	err   error
}

func (evaluator *fakeAlertEvaluator) Evaluate(_ context.Context, now time.Time) (alerter.Result, error) {
	evaluator.times <- now
	return alerter.Result{}, evaluator.err
}

type fakeNotificationProcessor struct {
	times chan time.Time
	err   error
}

func (processor *fakeNotificationProcessor) Process(_ context.Context, now time.Time) (notification.WorkerResult, error) {
	processor.times <- now
	return notification.WorkerResult{}, processor.err
}

func TestRetentionMaintenancePrunesImmediatelyAndStops(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 2, 12, 34, 45, 0, time.FixedZone("SGT", 8*60*60))
	pruner := &fakeRetentionPruner{times: make(chan time.Time, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- runRetentionMaintenance(ctx, pruner, func() time.Time { return now }, make(chan time.Time))
	}()
	if actual := <-pruner.times; !actual.Equal(time.Date(2026, 9, 2, 4, 34, 45, 0, time.UTC)) {
		t.Fatalf("retention time = %s", actual)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("runRetentionMaintenance returned error: %v", err)
	}
}

func TestRetentionMaintenanceReturnsStorageFailure(t *testing.T) {
	t.Parallel()
	want := errors.New("sqlite unavailable")
	err := runRetentionMaintenance(context.Background(), &fakeRetentionPruner{err: want}, time.Now, make(chan time.Time))
	if !errors.Is(err, want) {
		t.Fatalf("runRetentionMaintenance error = %v, want storage failure", err)
	}
}

func TestRetentionMaintenanceKeepsUpWithCurrentVolumeInSmallBatches(t *testing.T) {
	// 模拟最近一天的新增记录加已有积压，不需要实际等待一天。
	now := time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC)
	ticksPerDay := int(24 * time.Hour / retentionInterval)
	ticks := make(chan time.Time, ticksPerDay)
	for i := 1; i <= ticksPerDay; i++ {
		ticks <- now.Add(time.Duration(i) * retentionInterval)
	}
	close(ticks)
	pruner := &fakeRetentionPruner{remaining: 414_704 + 381_472}
	if err := runRetentionMaintenance(context.Background(), pruner, func() time.Time { return now }, ticks); err != nil {
		t.Fatal(err)
	}
	if pruner.remaining != 0 {
		t.Fatalf("after one day still %d eligible records remain", pruner.remaining)
	}
	if pruner.largestLimit > 2_000 {
		t.Fatalf("batch limit %d exceeds small-transaction budget", pruner.largestLimit)
	}
}

type fakeRetentionPruner struct {
	times        chan time.Time
	err          error
	remaining    int
	largestLimit int
}

func (pruner *fakeRetentionPruner) Prune(_ context.Context, now time.Time, limit int) (storage.RetentionResult, error) {
	if pruner.times != nil {
		pruner.times <- now
	}
	if limit > pruner.largestLimit {
		pruner.largestLimit = limit
	}
	deleted := min(limit, pruner.remaining)
	pruner.remaining -= deleted
	return storage.RetentionResult{ProbeSamples: int64(deleted)}, pruner.err
}

func (roller *fakeMinuteRoller) RollupDirtyMinutes(_ context.Context, cutoff time.Time, _ int) (int, error) {
	if roller.cutoffs != nil {
		roller.cutoffs <- cutoff
	}
	return 0, roller.err
}

func TestServeRejectsSecretReadableByOtherUsersBeforeListening(t *testing.T) {
	t.Parallel()

	directory := t.TempDir()
	secretPath := filepath.Join(directory, "agent.key")
	if err := os.WriteFile(secretPath, []byte("0123456789abcdef0123456789abcdef\n"), 0o644); err != nil {
		t.Fatalf("write Secret: %v", err)
	}
	path := filepath.Join(directory, "hub.json")
	payload := `{
  "ingest_listen": "127.0.0.1:19443",
  "dashboard_listen": "127.0.0.1:14312",
  "database_path": "` + filepath.Join(directory, "tinyprobe.db") + `",
  "tls_cert_file": "` + filepath.Join(directory, "hub.crt") + `",
  "tls_key_file": "` + filepath.Join(directory, "hub.key") + `",
  "agents": [{"id":"tokyo-01","key_id":"key-01","secret_file":"` + secretPath + `"}]
}`
	if err := os.WriteFile(path, []byte(payload), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	exitCode := run([]string{"serve", "--config", path}, &stdout, &stderr)
	if exitCode != 1 || !strings.Contains(stderr.String(), "group or others") {
		t.Fatalf("serve exit code = %d, stderr %q; want Secret permission rejection", exitCode, stderr.String())
	}
}

func TestServeRejectsTLSKeyReadableByOtherUsersBeforeListening(t *testing.T) {
	t.Parallel()

	directory := t.TempDir()
	secretPath := filepath.Join(directory, "agent.key")
	if err := os.WriteFile(secretPath, []byte("0123456789abcdef0123456789abcdef\n"), 0o600); err != nil {
		t.Fatalf("write Secret: %v", err)
	}
	certPath := filepath.Join(directory, "hub.crt")
	keyPath := filepath.Join(directory, "hub.key")
	writeTestKeyPair(t, certPath, keyPath)
	if err := os.Chmod(keyPath, 0o644); err != nil {
		t.Fatalf("make TLS key unsafe: %v", err)
	}
	path := filepath.Join(directory, "hub.json")
	payload := `{
  "ingest_listen": "127.0.0.1:19443",
  "dashboard_listen": "127.0.0.1:14312",
  "database_path": "` + filepath.Join(directory, "tinyprobe.db") + `",
  "tls_cert_file": "` + certPath + `",
  "tls_key_file": "` + keyPath + `",
  "agents": [{"id":"tokyo-01","key_id":"key-01","secret_file":"` + secretPath + `"}]
}`
	if err := os.WriteFile(path, []byte(payload), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	exitCode := run([]string{"serve", "--config", path}, &stdout, &stderr)
	if exitCode != 1 || !strings.Contains(stderr.String(), "group or others") {
		t.Fatalf("serve exit code = %d, stderr %q; want TLS key permission rejection", exitCode, stderr.String())
	}
}
