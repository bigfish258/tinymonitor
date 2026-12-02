package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"tinyprobe/internal/hub/alerter"
	"tinyprobe/internal/hub/appearance"
	hubconfig "tinyprobe/internal/hub/config"
	"tinyprobe/internal/hub/dashboard"
	"tinyprobe/internal/hub/enrollment"
	"tinyprobe/internal/hub/ingest"
	"tinyprobe/internal/hub/ipinfo"
	"tinyprobe/internal/hub/notification"
	"tinyprobe/internal/hub/speedtasks"
	"tinyprobe/internal/hub/storage"
	"tinyprobe/internal/hub/webauth"
)

const defaultHubConfigPath = "/etc/tinyprobe/hub.json"

const retentionInterval = time.Minute
const retentionBatchLimit = 2_000

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	os.Exit(runWithDependencies(ctx, os.Args[1:], os.Stdout, os.Stderr, defaultHubDependencies()))
}

func run(args []string, stdout, stderr io.Writer) int {
	return runWithDependencies(context.Background(), args, stdout, stderr, defaultHubDependencies())
}

func runWithContext(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return runWithDependencies(ctx, args, stdout, stderr, defaultHubDependencies())
}

type hubDoctorEnvironment interface {
	CheckDatabase(string) (int, error)
	CheckListener(string) error
}

type hubDependencies struct {
	doctor hubDoctorEnvironment
}

type osHubDoctorEnvironment struct{}

func defaultHubDependencies() hubDependencies {
	return hubDependencies{doctor: osHubDoctorEnvironment{}}
}

func (osHubDoctorEnvironment) CheckDatabase(path string) (int, error) {
	return storage.Inspect(path)
}

func (osHubDoctorEnvironment) CheckListener(address string) error {
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	return listener.Close()
}

func runWithDependencies(ctx context.Context, args []string, stdout, stderr io.Writer, deps hubDependencies) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: tinyprobe-hub <validate|doctor|backup|serve|uninstall> [options]")
		return 2
	}
	switch args[0] {
	case "validate":
		return runValidate(args[1:], stdout, stderr)
	case "doctor":
		return runDoctor(ctx, args[1:], stdout, stderr, deps)
	case "backup":
		return runBackup(ctx, args[1:], stdout, stderr)
	case "serve":
		return runServe(ctx, args[1:], stdout, stderr)
	case "uninstall":
		return runUninstall(ctx, args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown command %q\n", args[0])
		return 2
	}
}

func runBackup(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("backup", flag.ContinueOnError)
	flags.SetOutput(stderr)
	configPath := flags.String("config", defaultHubConfigPath, "path to the local Hub configuration")
	outputPath := flags.String("output", "", "clean absolute path for the new SQLite backup")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *outputPath == "" || !filepath.IsAbs(*outputPath) || filepath.Clean(*outputPath) != *outputPath {
		fmt.Fprintln(stderr, "invalid backup output path")
		return 2
	}
	config, err := hubconfig.Load(*configPath)
	if err != nil {
		fmt.Fprintf(stderr, "invalid Hub config: %v\n", err)
		return 2
	}
	version, err := storage.Backup(ctx, config.DatabasePath, *outputPath)
	if err != nil {
		fmt.Fprintln(stderr, "backup failed")
		return 1
	}
	result := struct {
		OK            bool `json:"ok"`
		SchemaVersion int  `json:"schema_version"`
	}{OK: true, SchemaVersion: version}
	if err := json.NewEncoder(stdout).Encode(result); err != nil {
		fmt.Fprintln(stderr, "write backup result")
		return 1
	}
	return 0
}

type doctorCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Code   string `json:"code"`
}

type doctorReport struct {
	Healthy bool          `json:"healthy"`
	Checks  []doctorCheck `json:"checks"`
}

func runDoctor(_ context.Context, args []string, stdout, stderr io.Writer, deps hubDependencies) int {
	flags := flag.NewFlagSet("doctor", flag.ContinueOnError)
	flags.SetOutput(stderr)
	path := flags.String("config", defaultHubConfigPath, "path to the local Hub configuration")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	config, err := hubconfig.Load(*path)
	if err != nil {
		fmt.Fprintf(stderr, "invalid Hub config: %v\n", err)
		return 2
	}
	report := doctorReport{Healthy: true, Checks: []doctorCheck{{Name: "config", Status: "pass", Code: "ok"}}}
	if _, err := config.ReadSecrets(); err != nil {
		appendDoctorCheck(&report, "agent_secrets", "fail", secretErrorCode(err))
	} else {
		appendDoctorCheck(&report, "agent_secrets", "pass", "ok")
	}
	if config.Telegram == nil || !config.Telegram.Enabled {
		report.Checks = append(report.Checks, doctorCheck{Name: "telegram_secrets", Status: "skip", Code: "disabled"})
	} else if _, err := config.ReadTelegramSecrets(); err != nil {
		appendDoctorCheck(&report, "telegram_secrets", "fail", secretErrorCode(err))
	} else {
		appendDoctorCheck(&report, "telegram_secrets", "pass", "ok")
	}
	if _, err := loadHubTLSCertificate(config.TLSCertFile, config.TLSKeyFile); err != nil {
		code := "invalid"
		if strings.Contains(err.Error(), "group or others") {
			code = "unsafe_permissions"
		}
		appendDoctorCheck(&report, "tls_keypair", "fail", code)
	} else {
		appendDoctorCheck(&report, "tls_keypair", "pass", "ok")
	}
	if deps.doctor == nil {
		appendDoctorCheck(&report, "database", "fail", "unsupported_platform")
		appendDoctorCheck(&report, "ingest_listener", "fail", "unsupported_platform")
		appendDoctorCheck(&report, "dashboard_listener", "fail", "unsupported_platform")
	} else {
		version, err := deps.doctor.CheckDatabase(config.DatabasePath)
		switch {
		case err != nil:
			appendDoctorCheck(&report, "database", "fail", "unavailable")
		case version != storage.CurrentSchemaVersion:
			appendDoctorCheck(&report, "database", "fail", "schema_mismatch")
		default:
			appendDoctorCheck(&report, "database", "pass", "ok")
		}
		for _, listener := range []struct {
			name    string
			address string
		}{{"ingest_listener", config.IngestListen}, {"dashboard_listener", config.DashboardListen}} {
			if err := deps.doctor.CheckListener(listener.address); err != nil {
				appendDoctorCheck(&report, listener.name, "fail", "unavailable")
			} else {
				appendDoctorCheck(&report, listener.name, "pass", "ok")
			}
		}
	}
	if err := json.NewEncoder(stdout).Encode(report); err != nil {
		fmt.Fprintln(stderr, "write doctor result")
		return 1
	}
	if !report.Healthy {
		return 1
	}
	return 0
}

func appendDoctorCheck(report *doctorReport, name, status, code string) {
	report.Checks = append(report.Checks, doctorCheck{Name: name, Status: status, Code: code})
	if status == "fail" {
		report.Healthy = false
	}
}

func secretErrorCode(err error) string {
	switch {
	case strings.Contains(err.Error(), "group or others"):
		return "unsafe_permissions"
	case strings.Contains(err.Error(), "does not exist"):
		return "missing"
	case strings.Contains(err.Error(), "permission denied"):
		return "permission_denied"
	default:
		return "invalid"
	}
}

func runServe(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	flags.SetOutput(stderr)
	path := flags.String("config", defaultHubConfigPath, "path to the local Hub configuration")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	config, err := hubconfig.Load(*path)
	if err != nil {
		fmt.Fprintf(stderr, "invalid Hub config: %v\n", err)
		return 2
	}
	secrets, err := config.ReadSecrets()
	if err != nil {
		fmt.Fprintf(stderr, "load Hub Secrets: %v\n", err)
		return 1
	}
	telegramSecrets, err := config.ReadTelegramSecrets()
	if err != nil {
		fmt.Fprintf(stderr, "load Telegram Secrets: %v\n", err)
		return 1
	}
	certificate, err := loadHubTLSCertificate(config.TLSCertFile, config.TLSKeyFile)
	if err != nil {
		fmt.Fprintf(stderr, "load Hub TLS certificate: %v\n", err)
		return 1
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{certificate}}
	if d := config.DomainTLS; d != nil {
		domainCertificate, err := loadHubTLSCertificate(d.CertFile, d.KeyFile)
		if err != nil {
			fmt.Fprintln(stderr, "load domain TLS certificate failed")
			return 1
		}
		leaf, err := x509.ParseCertificate(domainCertificate.Certificate[0])
		if err != nil || leaf.VerifyHostname(d.ServerName) != nil {
			fmt.Fprintln(stderr, "domain TLS identity mismatch")
			return 1
		}
		tlsConfig.GetCertificate = func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			if hello.ServerName == d.ServerName {
				return &domainCertificate, nil
			}
			return &certificate, nil
		}
	}
	store, err := storage.Open(config.DatabasePath)
	if err != nil {
		fmt.Fprintf(stderr, "open Hub storage: %v\n", err)
		return 1
	}
	defer store.Close()
	credentials := ingest.Credentials{Agents: make(map[string]ingest.AgentKey, len(config.Agents))}
	for _, agent := range config.Agents {
		credentials.Agents[agent.ID] = ingest.AgentKey{
			KeyID: agent.KeyID, Secret: secrets[agent.ID], Revoked: agent.Revoked,
			DisplayName: agent.DisplayName, RegionLabel: agent.RegionLabel,
		}
	}
	auditLog := log.New(stderr, "", 0)
	audit := func(event ingest.AuditEvent) {
		payload, _ := json.Marshal(struct {
			Component string `json:"component"`
			Event     string `json:"event"`
			AgentID   string `json:"agent_id,omitempty"`
			Code      string `json:"code"`
		}{Component: "hub", Event: "ingest_rejected", AgentID: event.AgentID, Code: event.Code})
		auditLog.Print(string(payload))
	}
	ingestServer := &http.Server{
		Addr: config.IngestListen, Handler: ingest.NewHandlerWithAudit(store, credentials, time.Now, audit),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second,
		IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10,
		TLSConfig: tlsConfig,
	}
	dashboardHandler := dashboard.NewHandler(store, time.Now)
	var dashboardEndpoint http.Handler = dashboardHandler
	if config.Enrollment != nil {
		if err := storage.CheckPrivateDatabase(config.DatabasePath); err != nil {
			fmt.Fprintln(stderr, "unsafe enrollment storage")
			return 1
		}
		token, ca, err := config.Enrollment.ReadMaterials()
		if err != nil {
			fmt.Fprintln(stderr, "enrollment materials unavailable")
			return 1
		}
		static := make(map[string]bool)
		for _, agent := range config.Agents {
			static[agent.ID] = !agent.Revoked
		}
		targets := []enrollment.Target{
			{ID: "chongqing-unicom", Address: "221.5.203.98"},
			{ID: "chongqing-unicom-alt", Address: "221.7.92.98"},
			{ID: "chongqing-unicom-v5", Address: "113.207.71.132"},
			{ID: "public-dns", Address: "1.1.1.1"},
			{ID: "chongqing-telecom", Address: "119.84.169.10"},
			{ID: "chongqing-mobile", Address: "218.201.4.3"},
			{ID: "beijing-telecom", Address: "106.37.71.253"},
			{ID: "beijing-unicom", Address: "123.124.147.249"},
			{ID: "beijing-mobile", Address: "221.179.155.161"},
			{ID: "shanghai-telecom", Address: "202.96.209.133"},
			{ID: "shanghai-unicom", Address: "220.196.190.1"},
			{ID: "shanghai-mobile", Address: "211.136.112.200"},
			{ID: "guangzhou-telecom", Address: "202.96.128.86"},
			{ID: "guangzhou-unicom", Address: "58.254.137.226"},
			{ID: "guangzhou-mobile", Address: "120.196.165.24"},
		}
		registration := enrollment.New(store, enrollment.Options{
			MaxNodes: config.NodeLimit(), PublicURL: config.Enrollment.PublicURL,
			HubURL: config.Enrollment.HubURL, CAPEM: ca, ManagementToken: token,
			ReleaseDir: config.Enrollment.ReleaseDir, StaticIDs: static, Targets: targets,
		})
		if v2 := config.Enrollment.V2; v2 != nil {
			ca, err := hubconfig.ReadEnrollmentCA(v2.CAFile)
			if err != nil {
				fmt.Fprintln(stderr, "v2 enrollment CA unavailable")
				return 1
			}
			registration.Options.V2 = &enrollment.Release{HubURL: v2.HubURL, CAPEM: ca, Directory: v2.ReleaseDir, TrafficDirectory: v2.TrafficReleaseDir, RoutesDirectory: v2.RoutesReleaseDir}
		}
		if err := registration.ValidateRegistry(ctx); err != nil {
			if errors.Is(err, storage.ErrEnrollmentCapacity) {
				fmt.Fprintf(stderr, "active nodes exceed max_nodes (%d); increase max_nodes or explicitly revoke unused nodes before restarting\n", config.NodeLimit())
			} else {
				fmt.Fprintln(stderr, "enrollment registry validation failed")
			}
			return 1
		}
		credentials.Lookup = ingest.RegistryLookup(store)
		ingestServer.Handler = ingest.NewHandlerWithAudit(store, credentials, time.Now, audit)
		mux := http.NewServeMux()
		if config.Speedtest != nil {
			nodes := make([]speedtasks.Node, 0, len(config.Speedtest.Nodes))
			for _, node := range config.Speedtest.Nodes {
				secret, err := node.ReadSecret()
				if err != nil {
					fmt.Fprintln(stderr, "speedtest worker materials unavailable")
					return 1
				}
				for _, monitorSecret := range secrets {
					if fmt.Sprintf("%x", monitorSecret) == secret {
						fmt.Fprintln(stderr, "speedtest requires an independent worker key")
						return 1
					}
				}
				if reg, err := store.Registration(ctx, node.ID); err == nil && reg.Secret == secret {
					fmt.Fprintln(stderr, "speedtest requires an independent worker key")
					return 1
				}
				nodes = append(nodes, speedtasks.Node{ID: node.ID, DisplayName: node.DisplayName, Address: node.Address, Port: node.Port, Secret: secret})
			}
			manager := speedtasks.New(nodes)
			manager.Active = func(id string) bool {
				for _, agent := range config.Agents {
					if agent.ID == id {
						return !agent.Revoked
					}
				}
				reg, err := store.Registration(ctx, id)
				return err == nil && !reg.Revoked
			}
			if err := speedtasks.CheckRelease(config.Speedtest.ReleaseDir, config.Enrollment.PublicURL); err != nil {
				fmt.Fprintln(stderr, "speedtest Mac release unavailable")
				return 1
			}
			for _, node := range nodes {
				if !manager.Active(node.ID) {
					fmt.Fprintln(stderr, "speedtest node is not active in this Hub")
					return 1
				}
			}
			tests := speedtasks.NewHandler(manager, config.Enrollment.PublicURL, token, config.Speedtest.ReleaseDir)
			mux.Handle("/api/admin/v1/speedtest/", tests)
			mux.Handle("/api/speedtest/v1/", tests)
			mux.Handle("/speedtest/v1/", tests)
		} else {
			// 未启用时页面显示空列表，不将旧 Hub 的正常状态误报为任务丢失。
			mux.Handle("/api/admin/v1/speedtest/", speedtasks.NewHandler(speedtasks.New(nil), config.Enrollment.PublicURL, token, ""))
		}
		mux.Handle("/api/admin/v1/", registration)
		mux.Handle("/api/enroll/v1/", registration)
		mux.Handle("/api/enroll/v2/", registration)
		mux.Handle("/install.sh", registration)
		mux.Handle("/install-v2.sh", registration)
		mux.Handle("/releases/", registration)
		mux.Handle("/", dashboardHandler)
		dashboardEndpoint = mux
	}
	var telegramSettings *notification.Settings
	if config.WebLogin != nil {
		login, err := webauth.New(config.Enrollment.PublicURL, config.WebLogin.PasswordFile)
		if err != nil {
			fmt.Fprintln(stderr, "web login materials unavailable or invalid")
			return 1
		}
		prefs, err := appearance.Open(filepath.Join(filepath.Dir(config.DatabasePath), "appearance.json"))
		if err != nil {
			fmt.Fprintln(stderr, "外观设置无法读取，使用默认外观。")
		}
		dashboardHandler.Appearance = prefs
		login.Appearance = prefs
		mux := http.NewServeMux()
		mux.Handle("/api/admin/v1/appearance", prefs)
		mux.HandleFunc("/api/admin/v1/traffic-cycle/", dashboardHandler.ServeTrafficCycle)
		mux.HandleFunc("/api/ui/v1/traffic", dashboardHandler.ServeOverviewTrafficWithCycles)
		if config.Alerts != nil {
			dashboardURL := config.Enrollment.PublicURL
			legacyOfflineOnly := true
			if config.Telegram != nil && config.Telegram.Enabled {
				dashboardURL = config.Telegram.DashboardBaseURL
				legacyOfflineOnly = config.Telegram.OfflineOnly
			}
			settingsPath := filepath.Join(filepath.Dir(config.DatabasePath), "telegram-settings.json")
			telegramSettings, err = notification.NewSettings(settingsPath, telegramSecrets.BotToken, telegramSecrets.ChatID, dashboardURL, legacyOfflineOnly)
			if err != nil {
				fmt.Fprintln(stderr, "load Telegram notification settings failed")
				return 1
			}
			mux.Handle("/api/admin/v1/telegram", telegramSettings)
		}
		mux.Handle("/", dashboardEndpoint)
		dashboardEndpoint = login.Wrap(mux)
	}
	lookupContext, cancelLookup := context.WithCancel(ctx)
	defer cancelLookup()
	if config.IPLookupEnabled {
		dashboardHandler.IPInfo = ipinfo.New(lookupContext)
	}
	dashboardServer := &http.Server{
		Addr: config.DashboardListen, Handler: dashboardEndpoint,
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second,
		IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10,
	}
	type serverResult struct {
		name string
		err  error
	}
	serveContext, cancelServe := context.WithCancel(ctx)
	defer cancelServe()
	results := make(chan serverResult, 6)
	go func() { results <- serverResult{name: "ingest", err: ingestServer.ListenAndServeTLS("", "")} }()
	go func() { results <- serverResult{name: "dashboard", err: dashboardServer.ListenAndServe()} }()
	maintenanceTicker := time.NewTicker(time.Minute)
	go func() {
		defer maintenanceTicker.Stop()
		results <- serverResult{name: "rollup", err: runRollupMaintenance(serveContext, store, time.Now, maintenanceTicker.C)}
	}()
	retentionTicker := time.NewTicker(retentionInterval)
	go func() {
		defer retentionTicker.Stop()
		results <- serverResult{name: "retention", err: runRetentionMaintenance(serveContext, store, time.Now, retentionTicker.C)}
	}()
	if config.Alerts != nil {
		alertEngine := alerter.Engine{Store: store, Config: *config.Alerts, NotifyEnabled: config.Telegram != nil && config.Telegram.Enabled, OfflineOnly: config.Telegram != nil && config.Telegram.OfflineOnly}
		if telegramSettings != nil {
			alertEngine.NotificationPolicy = telegramSettings.Policy
		}
		alertTicker := time.NewTicker(15 * time.Second)
		go func() {
			defer alertTicker.Stop()
			results <- serverResult{name: "alert", err: runAlertMaintenance(serveContext, alertEngine, time.Now, alertTicker.C, auditLog)}
		}()
	}
	if telegramSettings != nil || config.Telegram != nil && config.Telegram.Enabled {
		worker := notification.Worker{Store: store}
		if telegramSettings != nil {
			worker.Delivery = telegramSettings.Delivery
		} else {
			worker.Sender = notification.NewTelegramSender(telegramSecrets.BotToken, telegramSecrets.ChatID, config.Telegram.DashboardBaseURL, nil)
		}
		notificationTicker := time.NewTicker(15 * time.Second)
		go func() {
			defer notificationTicker.Stop()
			results <- serverResult{name: "notification", err: runNotificationMaintenance(serveContext, worker, time.Now, notificationTicker.C, auditLog)}
		}()
	}
	fmt.Fprintf(stdout, "tinyprobe-hub serving ingest=%s dashboard=%s\n", config.IngestListen, config.DashboardListen)

	var failure serverResult
	select {
	case <-ctx.Done():
	case failure = <-results:
	}
	cancelServe()
	shutdownContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = ingestServer.Shutdown(shutdownContext)
	_ = dashboardServer.Shutdown(shutdownContext)
	if failure.err != nil && !errors.Is(failure.err, http.ErrServerClosed) {
		fmt.Fprintf(stderr, "%s server stopped: %v\n", failure.name, failure.err)
		return 1
	}
	return 0
}

func loadHubTLSCertificate(certificatePath, keyPath string) (tls.Certificate, error) {
	info, err := os.Stat(keyPath)
	if err != nil {
		return tls.Certificate{}, errors.New("TLS private key is unavailable")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return tls.Certificate{}, errors.New("TLS private key must not be accessible by group or others")
	}
	certificate, err := tls.LoadX509KeyPair(certificatePath, keyPath)
	if err != nil {
		return tls.Certificate{}, errors.New("TLS keypair is invalid")
	}
	return certificate, nil
}

type minuteRoller interface {
	RollupDirtyMinutes(context.Context, time.Time, int) (int, error)
}

type retentionPruner interface {
	Prune(context.Context, time.Time, int) (storage.RetentionResult, error)
}

type alertEvaluator interface {
	Evaluate(context.Context, time.Time) (alerter.Result, error)
}

type notificationProcessor interface {
	Process(context.Context, time.Time) (notification.WorkerResult, error)
}

func runRollupMaintenance(ctx context.Context, store minuteRoller, now func() time.Time, ticks <-chan time.Time) error {
	rollup := func(reference time.Time) error {
		if ctx.Err() != nil {
			return nil
		}
		cutoff := reference.UTC().Truncate(time.Minute)
		if _, err := store.RollupDirtyMinutes(ctx, cutoff, 60); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("roll up dirty minutes before %s: %w", cutoff.Format(time.RFC3339), err)
		}
		return nil
	}
	if err := rollup(now()); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case tick, ok := <-ticks:
			if !ok {
				return nil
			}
			if err := rollup(tick); err != nil {
				return err
			}
		}
	}
}

func runRetentionMaintenance(ctx context.Context, store retentionPruner, now func() time.Time, ticks <-chan time.Time) error {
	prune := func(reference time.Time) error {
		if ctx.Err() != nil {
			return nil
		}
		if _, err := store.Prune(ctx, reference.UTC(), retentionBatchLimit); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("prune expired Hub data: %w", err)
		}
		return nil
	}
	if err := prune(now()); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case tick, ok := <-ticks:
			if !ok {
				return nil
			}
			if err := prune(tick); err != nil {
				return err
			}
		}
	}
}

func runAlertMaintenance(ctx context.Context, evaluator alertEvaluator, now func() time.Time, ticks <-chan time.Time, logger *log.Logger) error {
	run := func(reference time.Time) {
		if _, err := evaluator.Evaluate(ctx, reference.UTC()); err != nil && ctx.Err() == nil {
			logMaintenanceError(logger, "alert_evaluation_failed")
		}
	}
	run(now())
	for {
		select {
		case <-ctx.Done():
			return nil
		case tick, ok := <-ticks:
			if !ok {
				return nil
			}
			run(tick)
		}
	}
}

func runNotificationMaintenance(ctx context.Context, processor notificationProcessor, now func() time.Time, ticks <-chan time.Time, logger *log.Logger) error {
	run := func(reference time.Time) {
		if _, err := processor.Process(ctx, reference.UTC()); err != nil && ctx.Err() == nil {
			logMaintenanceError(logger, "notification_worker_failed")
		}
	}
	run(now())
	for {
		select {
		case <-ctx.Done():
			return nil
		case tick, ok := <-ticks:
			if !ok {
				return nil
			}
			run(tick)
		}
	}
}

func logMaintenanceError(logger *log.Logger, code string) {
	if logger == nil {
		return
	}
	payload, _ := json.Marshal(struct {
		Component string `json:"component"`
		Event     string `json:"event"`
		Code      string `json:"code"`
	}{Component: "hub", Event: "maintenance_error", Code: code})
	logger.Print(string(payload))
}

func runValidate(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("validate", flag.ContinueOnError)
	flags.SetOutput(stderr)
	path := flags.String("config", defaultHubConfigPath, "path to the local Hub configuration")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	config, err := hubconfig.Load(*path)
	if err != nil {
		fmt.Fprintf(stderr, "invalid Hub config: %v\n", err)
		return 2
	}
	if config.WebLogin != nil {
		if _, err := webauth.New(config.Enrollment.PublicURL, config.WebLogin.PasswordFile); err != nil {
			fmt.Fprintln(stderr, "web login materials unavailable or invalid")
			return 2
		}
	}
	result := struct {
		Valid bool `json:"valid"`
		hubconfig.Summary
	}{Valid: true, Summary: config.RedactedSummary()}
	if err := json.NewEncoder(stdout).Encode(result); err != nil {
		fmt.Fprintf(stderr, "write result: %v\n", err)
		return 1
	}
	return 0
}
