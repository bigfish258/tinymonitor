package enrollment

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tinyprobe/internal/hub/ingest"
	"tinyprobe/internal/hub/storage"
	"tinyprobe/internal/protocol"
)

func TestConfiguredCapacityAPIAdmissionAndStartup(t *testing.T) {
	for _, limit := range []int{0, 3, 64} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			store, err := storage.Open(filepath.Join(t.TempDir(), "hub.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			ctx := context.Background()
			now := time.Now().UTC()
			token := strings.Repeat("a", 64)
			h := New(store, Options{PublicURL: "https://example.invalid", MaxNodes: limit, ManagementToken: token, StaticIDs: map[string]bool{"static1": true, "static2": true, "revoked-static": false}})
			h.Now = func() time.Time { return now }
			want := limit
			if want == 0 {
				want = 32
			}
			w := httptest.NewRecorder()
			r := httptest.NewRequest("GET", "/api/admin/v1/nodes", nil)
			r.Header.Set("X-TinyProbe-Admin", token)
			h.ServeHTTP(w, r)
			var response struct {
				MaxActive     int    `json:"max_active"`
				StaticCount   int    `json:"static_count"`
				RejoinCommand string `json:"rejoin_command"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if w.Code != 200 || response.MaxActive != want || response.StaticCount != 2 ||
				!strings.Contains(response.RejoinCommand, "https://example.invalid/agent-rejoin/v1/rejoin.sh") ||
				!strings.Contains(response.RejoinCommand, "bash -s -- --new") {
				t.Fatalf("capacity response: %d %s", w.Code, w.Body.String())
			}
			var lastBody string
			var lastID string
			claim := func(body string) *httptest.ResponseRecorder {
				r := httptest.NewRequest("POST", "/api/enroll/v1/redeem", strings.NewReader(body))
				r.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				return w
			}
			for i := 0; i < want-2; i++ {
				// Clean old invite recovery records without bypassing node admission.
				now = now.Add(25 * time.Hour)
				invite, err := store.CreateInvitation(ctx, fmt.Sprintf("node-%d", i), now)
				if err != nil {
					t.Fatal(err)
				}
				body, _ := json.Marshal(map[string]string{"code": invite.Code, "secret": fmt.Sprintf("%064x", i+1), "nonce": fmt.Sprintf("%064x", i+1000)})
				lastBody = string(body)
				w = claim(lastBody)
				if w.Code != 200 {
					t.Fatalf("node %d at max %d: %d %s", i+3, want, w.Code, w.Body.String())
				}
				var result struct {
					AgentID string `json:"agent_id"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
					t.Fatal(err)
				}
				lastID = result.AgentID
			}
			if err := h.ValidateRegistry(ctx); err != nil {
				t.Fatalf("full valid registry: %v", err)
			}
			if w := claim(lastBody); w.Code != 200 {
				t.Fatal("full registry rejected same identity retry", w.Code)
			}
			invite, err := store.CreateInvitation(ctx, "over-limit", now)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := json.Marshal(map[string]string{"code": invite.Code, "secret": strings.Repeat("e", 64), "nonce": strings.Repeat("f", 64)})
			if w := claim(string(body)); w.Code != 409 {
				t.Fatalf("extra node status=%d", w.Code)
			}
			h.Options.MaxNodes = want - 1
			if err := h.ValidateRegistry(ctx); err == nil {
				t.Fatal("lower limit accepted oversized registry")
			}
			h.Options.MaxNodes = want
			if err := store.RevokeRegistration(ctx, lastID, now); err != nil {
				t.Fatal(err)
			}
			if w := claim(string(body)); w.Code != 200 {
				t.Fatal("revoke did not free active capacity", w.Code)
			}
		})
	}
}

func TestInstallCommandRootAndSudo(t *testing.T) {
	h := New(nil, Options{PublicURL: "https://hub.example:8443"})
	for _, tc := range []struct {
		name, uid     string
		sudo, success bool
	}{{"root-without-sudo", "0", false, true}, {"user-with-sudo", "1000", true, true}, {"user-without-sudo", "1000", false, false}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, name := range []string{"mktemp", "rm", "rmdir"} {
				p, err := exec.LookPath(name)
				if err != nil {
					t.Fatal(err)
				}
				if err = os.Symlink(p, filepath.Join(dir, name)); err != nil {
					t.Fatal(err)
				}
			}
			mocks := map[string]string{"id": "echo " + tc.uid, "curl": `while [ "$1" != "-o" ]; do shift; done; shift; printf ':' > "$1"`, "bash": `[ "$2" = 'https://hub.example:8443' ] && echo INSTALL_OK`}
			if tc.sudo {
				mocks["sudo"] = `exec "$@"`
			}
			for name, body := range mocks {
				if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			command := exec.Command("/bin/sh", "-c", h.InstallCommand())
			command.Env = []string{"PATH=" + dir, "TMPDIR=" + t.TempDir()}
			output, err := command.CombinedOutput()
			if (err == nil) != tc.success || strings.Contains(string(output), "INSTALL_OK") != tc.success {
				t.Fatalf("unexpected command outcome: %v %s", err, output)
			}
		})
	}
}

func TestRejoinCommandPinsHubAndNewMode(t *testing.T) {
	h := New(nil, Options{PublicURL: "https://hub.example:8443"})
	command := h.RejoinCommand()
	for _, want := range []string{
		"https://hub.example:8443/agent-rejoin/v1/rejoin.sh",
		"bash -s -- --new",
	} {
		if !strings.Contains(command, want) {
			t.Fatalf("rejoin command missing %q: %s", want, command)
		}
	}
	for _, forbidden := range []string{"HUB_URL", "read -r", "请输入 Hub"} {
		if strings.Contains(command, forbidden) {
			t.Fatalf("rejoin command still requires manual Hub input %q: %s", forbidden, command)
		}
	}
}

func TestRejoinCommandRootAndSudoExecution(t *testing.T) {
	h := New(nil, Options{PublicURL: "https://hub.example:8443"})
	for _, tc := range []struct {
		name, uid     string
		sudo, success bool
	}{{"root", "0", false, true}, {"user-with-sudo", "1000", true, true}, {"user-without-sudo", "1000", false, false}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			curlCapture := filepath.Join(dir, "curl.args")
			bashCapture := filepath.Join(dir, "bash.args")
			mocks := map[string]string{
				"id":   "echo " + tc.uid,
				"curl": "printf '%s\\n' \"$@\" > \"$CURL_CAPTURE\"; printf '#!/bin/sh\\nexit 0\\n'",
				"bash": "printf '%s\\n' \"$@\" > \"$BASH_CAPTURE\"; while IFS= read -r _; do :; done",
			}
			if tc.sudo {
				mocks["sudo"] = `exec "$@"`
			}
			for name, body := range mocks {
				if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			commandRun := exec.Command("bash", "-c", h.RejoinCommand())
			commandRun.Env = []string{
				"PATH=" + dir,
				"CURL_CAPTURE=" + curlCapture,
				"BASH_CAPTURE=" + bashCapture,
			}
			output, err := commandRun.CombinedOutput()
			if (err == nil) != tc.success {
				t.Fatalf("unexpected command outcome: %v %s", err, output)
			}
			if !tc.success {
				return
			}
			curlArgs, err := os.ReadFile(curlCapture)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(curlArgs), "https://hub.example:8443/agent-rejoin/v1/rejoin.sh") {
				t.Fatalf("curl did not receive fixed Hub URL: %s", curlArgs)
			}
			bashArgs, err := os.ReadFile(bashCapture)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(bashArgs), "--new") {
				t.Fatalf("bash did not receive --new: %s", bashArgs)
			}
		})
	}
}

func TestV1RecoveryMaterialsRemainStableWithV2(t *testing.T) {
	s, err := storage.Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now().UTC()
	invite, err := s.CreateInvitation(context.Background(), "old install", now)
	if err != nil {
		t.Fatal(err)
	}
	h := New(s, Options{PublicURL: "https://probe.example:8443", HubURL: "https://old.example:9443", CAPEM: "old-ca", ReleaseDir: t.TempDir()})
	body, _ := json.Marshal(map[string]string{"code": invite.Code, "secret": strings.Repeat("c", 64), "nonce": strings.Repeat("d", 64)})
	claim := func(version string) []byte {
		r := httptest.NewRequest("POST", "/api/enroll/"+version+"/redeem", strings.NewReader(string(body)))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("claim %s=%d", version, w.Code)
		}
		return w.Body.Bytes()
	}
	before := string(claim("v1"))
	h.Options.V2 = &Release{HubURL: "https://probe.example:9443", CAPEM: "new-ca", Directory: t.TempDir()}
	if after := string(claim("v1")); after != before {
		t.Fatal("v1 interrupted install material changed")
	}
	if !strings.Contains(string(claim("v2")), "new-ca") {
		t.Fatal("v2 did not use new CA")
	}
	if !strings.Contains(h.InstallCommand(), "/install-v2.sh") {
		t.Fatal("new command not versioned")
	}
	for _, fixture := range []struct{ dir, value string }{{h.Options.ReleaseDir, "old"}, {h.Options.V2.Directory, "new"}} {
		if err := os.WriteFile(filepath.Join(fixture.dir, "install.sh"), []byte(fixture.value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for path, want := range map[string]string{"/install.sh": "old", "/install-v2.sh": "new"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 200 || w.Body.String() != want {
			t.Fatal("bootstrap changed", path)
		}
	}
	for _, path := range []string{"/releases/v2/../../hub.json", "/releases/v3/install.py", "/install-v3.sh"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 404 {
			t.Fatal("unknown release accepted")
		}
	}
}

func TestEnrollmentAuthorizationAndLiveIngestRevocation(t *testing.T) {
	store, err := storage.Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now().UTC().Truncate(time.Second)
	token := strings.Repeat("a", 64)
	h := New(store, Options{PublicURL: "https://hub.example:8443", ManagementToken: token, HubURL: "https://hub.example:9443", CAPEM: "public-ca", StaticIDs: map[string]bool{"old-node": true}})
	h.Now = func() time.Time { return now }
	call := func(path, body, auth, origin string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if auth != "" {
			r.Header.Set("X-TinyProbe-Admin", auth)
		}
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	for _, tc := range []struct{ auth, origin string }{{"", h.Options.PublicURL}, {token, ""}, {token, "null"}, {token, "https://hub.example:8443.evil"}, {"wrong", h.Options.PublicURL}} {
		if w := call("/api/admin/v1/invites", `{"name":"node"}`, tc.auth, tc.origin); w.Code != 403 {
			t.Fatalf("bad admin request accepted %d", w.Code)
		}
	}
	duplicate := httptest.NewRequest("POST", "/api/admin/v1/invites", strings.NewReader(`{"name":"node"}`))
	duplicate.Header.Add("X-TinyProbe-Admin", token)
	duplicate.Header.Add("X-TinyProbe-Admin", token)
	duplicate.Header.Set("Origin", h.Options.PublicURL)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, duplicate)
	if w.Code != 403 {
		t.Fatal("duplicate token header accepted")
	}
	for _, body := range []string{`{"name":"node","unknown":true}`, `{"name":"node"} {}`, strings.Repeat("x", 2050)} {
		if w := call("/api/admin/v1/invites", body, token, h.Options.PublicURL); w.Code != 400 {
			t.Fatal("bad JSON accepted")
		}
	}
	created := call("/api/admin/v1/invites", `{"name":"新节点"}`, token, h.Options.PublicURL)
	if created.Code != 201 {
		t.Fatal(created.Body.String())
	}
	var invite storage.Invitation
	json.Unmarshal(created.Body.Bytes(), &invite)
	secret := strings.Repeat("b", 64)
	nonce := strings.Repeat("c", 64)
	claim, _ := json.Marshal(map[string]string{"code": invite.Code, "secret": secret, "nonce": nonce})
	redeemed := call("/api/enroll/v1/redeem", string(claim), "", "")
	if redeemed.Code != 200 || strings.Contains(redeemed.Body.String(), secret) || strings.Contains(redeemed.Body.String(), invite.Code) {
		t.Fatal("claim failed or leaked credentials", redeemed.Body.String())
	}
	var identity struct {
		AgentID string `json:"agent_id"`
		KeyID   string `json:"key_id"`
	}
	json.Unmarshal(redeemed.Body.Bytes(), &identity)
	receiver := ingest.NewHandler(store, ingest.Credentials{Lookup: ingest.RegistryLookup(store)}, func() time.Time { return now })
	batch := protocol.Batch{SchemaVersion: 1, AgentID: identity.AgentID, BatchID: "accepted", GeneratedAt: now, AgentVersion: "test", ConfigDigest: strings.Repeat("a", 64), SystemSamples: []protocol.SystemSample{{ObservedAt: now, MemoryTotalBytes: 1024, DiskTotalBytes: 1024}}}
	payload, _ := json.Marshal(batch)
	metadata := protocol.SigningMetadata{Method: "POST", Path: protocol.IngestPath, AgentID: identity.AgentID, Timestamp: now.Format(time.RFC3339), BatchID: batch.BatchID}
	signature, err := protocol.Sign([]byte(secret), metadata, payload)
	if err != nil {
		t.Fatal(err)
	}
	send := func() int {
		r := httptest.NewRequest("POST", protocol.IngestPath, strings.NewReader(string(payload)))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-TinyProbe-Agent", identity.AgentID)
		r.Header.Set("X-TinyProbe-Key-ID", identity.KeyID)
		r.Header.Set("X-TinyProbe-Timestamp", metadata.Timestamp)
		r.Header.Set("X-TinyProbe-Batch-ID", batch.BatchID)
		r.Header.Set("X-TinyProbe-Signature", signature)
		w := httptest.NewRecorder()
		receiver.ServeHTTP(w, r)
		return w.Code
	}
	if code := send(); code != 200 {
		t.Fatalf("registered signed batch status=%d", code)
	}
	revoked := call("/api/admin/v1/revoke", `{"agent_id":"`+identity.AgentID+`"}`, token, h.Options.PublicURL)
	if revoked.Code != 200 {
		t.Fatal(revoked.Body.String())
	}
	if send() != 401 {
		t.Fatal("revoked key accepted")
	}
	if call("/api/enroll/v1/redeem", string(claim), "", "").Code != 403 {
		t.Fatal("revoked identity resurrected")
	}
	if call("/api/admin/v1/revoke", `{"agent_id":"old-node"}`, token, h.Options.PublicURL).Code != 403 {
		t.Fatal("static node revoked by self-service")
	}
	summary, err := store.NodeSummary(context.Background(), identity.AgentID, now)
	if err != nil || !summary.Revoked || summary.Online {
		t.Fatal("revoked summary wrong")
	}
}
func TestPublicReleaseAndRateBoundaries(t *testing.T) {
	s, err := storage.Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	h := New(s, Options{ReleaseDir: t.TempDir()})
	for _, path := range []string{"/releases/../hub.db", "/releases/v1/../../hub.db", "/releases/v1/secret", "/api/admin/v1/nodes"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 404 && w.Code != 403 {
			t.Fatalf("unexpected public path %s %d", path, w.Code)
		}
	}
	h.Now = func() time.Time { return time.Unix(1000, 0) }
	for i := 0; i < 31; i++ {
		r := httptest.NewRequest(http.MethodPost, "/api/enroll/v1/redeem", strings.NewReader("{}"))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if i == 30 && w.Code != 429 {
			t.Fatal("unbounded enrollment attempts")
		}
	}
}

func TestVersionedReleasesKeepExistingInstallers(t *testing.T) {
	oldDir, newDir, routesDir := t.TempDir(), t.TempDir(), t.TempDir()
	for dir, payload := range map[string]string{oldDir: "old", newDir: "new", routesDir: "routes"} {
		if err := os.WriteFile(filepath.Join(dir, "install.sh"), []byte(payload), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "THIRD_PARTY_NOTICES"), []byte("notice "+payload), 0644); err != nil {
			t.Fatal(err)
		}
	}
	h := New(nil, Options{ReleaseDir: oldDir, V2: &Release{Directory: oldDir}})
	if !strings.Contains(h.InstallCommand(), "/install-v2.sh'") {
		t.Fatal("existing v2 configuration changed its install command")
	}
	h.Options.V2.TrafficDirectory = newDir
	if !strings.Contains(h.InstallCommand(), trafficReleasePrefix+"install.sh'") {
		t.Fatal("new command does not select the traffic release")
	}
	h.Options.V2.RoutesDirectory = routesDir
	if !strings.Contains(h.InstallCommand(), routesReleasePrefix+"install.sh'") {
		t.Fatal("new command does not select the routes release")
	}
	for path, want := range map[string]string{
		"/install-v2.sh": "old", trafficReleasePrefix + "install.sh": "new", routesReleasePrefix + "install.sh": "routes",
		"/releases/v1/THIRD_PARTY_NOTICES": "notice old", "/releases/v2/THIRD_PARTY_NOTICES": "notice old",
		trafficReleasePrefix + "THIRD_PARTY_NOTICES": "notice new", routesReleasePrefix + "THIRD_PARTY_NOTICES": "notice routes",
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 200 || w.Body.String() != want {
			t.Fatalf("%s returned %d %q", path, w.Code, w.Body.String())
		}
	}
}
