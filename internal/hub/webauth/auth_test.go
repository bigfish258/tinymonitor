package webauth

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
	"tinyprobe/internal/hub/appearance"
)

func testAuth(t *testing.T) *Auth {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte("test-only-password"), 10)
	if err != nil {
		t.Fatal(err)
	}
	// Apache htpasswd 的 $2y$ 哈希必须与现有安装兼容。
	hash = bytes.Replace(hash, []byte("$2a$"), []byte("$2y$"), 1)
	path := filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(path, append([]byte("dashboard:"), hash...), 0600); err != nil {
		t.Fatal(err)
	}
	auth, err := New("https://probe.example:8443", path)
	if err != nil {
		t.Fatal(err)
	}
	return auth
}

func call(handler http.Handler, method, path, body, origin string, cookie *http.Cookie) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, "https://probe.example:8443"+path, strings.NewReader(body))
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	if origin != "" {
		request.Header.Set("Origin", origin)
	}
	if cookie != nil {
		request.AddCookie(cookie)
	}
	result := httptest.NewRecorder()
	handler.ServeHTTP(result, request)
	return result
}

func TestAppearanceUsesLoginAndPersistsEscapedText(t *testing.T) {
	const path = "/api/admin/v1/appearance"
	const origin = "https://probe.example:8443"
	const update = `{"site_name":"  <b>测试台</b>  ","theme":"night"}`
	file := filepath.Join(t.TempDir(), "appearance.json")
	prefs, err := appearance.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	auth := testAuth(t)
	auth.Appearance = prefs
	mux := http.NewServeMux()
	mux.Handle(path, prefs)
	handler := auth.Wrap(mux)

	initial := call(handler, "GET", "/login", "", "", nil)
	if !strings.Contains(initial.Body.String(), `data-theme="warm"`) || !strings.Contains(initial.Body.String(), "登录 · tinymonitor") {
		t.Fatal("old Hub without appearance settings should render the defaults")
	}
	page := initial.Body.String()
	themeScript := strings.Index(page, `src="/assets/appearance.js"`)
	if themeScript < 0 || themeScript > strings.Index(page, `href="/assets/login.css"`) {
		t.Fatal("the login page should set the reader theme before applying styles")
	}
	if asset := call(handler, "GET", "/assets/appearance.js", "", "", nil); asset.Code != 200 || asset.Body.String() != appearance.BrowserJS {
		t.Fatal("the shared theme script should be available before login")
	}
	if got := call(handler, "PUT", path, update, origin, nil).Code; got != 401 {
		t.Fatalf("anonymous write: %d", got)
	}
	login := call(handler, "POST", "/api/auth/login", `{"username":"dashboard","password":"test-only-password"}`, origin, nil)
	if login.Code != 204 {
		t.Fatalf("login: %d", login.Code)
	}
	cookie := login.Result().Cookies()[0]
	if got := call(handler, "PUT", path, update, "https://other.example", cookie).Code; got != 403 {
		t.Fatalf("cross-origin write: %d", got)
	}
	for _, invalid := range []string{
		`{"site_name":"","theme":"custom"}`, `{"site_name":"` + strings.Repeat("川", 41) + `","theme":"warm"}`,
		`{"theme":"warm"} {}`, `{"theme":"sea","extra":1}`,
	} {
		if got := call(handler, "PUT", path, invalid, origin, cookie).Code; got != 400 {
			t.Fatalf("invalid settings: %d", got)
		}
	}
	if got := call(handler, "PUT", path, update, origin, cookie).Code; got != 200 {
		t.Fatalf("same-origin write: %d", got)
	}
	reopened, err := appearance.Open(file)
	if err != nil || reopened.Page().Name() != "<b>测试台</b>" || reopened.Page().Theme != "night" {
		t.Fatalf("could not reopen saved appearance: %v", err)
	}
	auth.Appearance = reopened
	anonymous := call(handler, "GET", "/login", "", "", nil).Body.String()
	if !strings.Contains(anonymous, `data-theme="night"`) || !strings.Contains(anonymous, "登录 · &lt;b&gt;测试台&lt;/b&gt;") || strings.Contains(anonymous, "<b>测试台</b>") {
		t.Fatal("anonymous first response did not render escaped saved appearance")
	}
	info, err := os.Stat(file)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("appearance file is not private")
	}
}

func TestLoginSessionAndProtection(t *testing.T) {
	auth := testAuth(t)
	now := time.Now()
	auth.now = func() time.Time { return now }
	calls := 0
	handler := auth.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++; w.WriteHeader(200) }))
	for _, path := range []string{"/api/ui/v1/summary", "/api/ui/v1/traffic?days=1", "/api/ui/v1/nodes/one/traffic?days=7", "/api/admin/v1/nodes", "/api/admin/v1/speedtest/tasks", "/assets/app.js", "/assets/traffic.js", "/assets/traffic.css", "/api/auth/session"} {
		result := call(handler, "GET", path, "", "", nil)
		if result.Code != 401 || result.Header().Get("WWW-Authenticate") != "" {
			t.Fatalf("unprotected or native challenge: %s %d", path, result.Code)
		}
	}
	for _, path := range []string{"/", "/local-test?node=one"} {
		result := call(handler, "GET", path, "", "", nil)
		if result.Code != 303 || !strings.HasPrefix(result.Header().Get("Location"), "/login?next=") {
			t.Fatal("missing login redirect")
		}
	}
	for _, path := range []string{"/login", "/assets/login.css", "/assets/login.js", "/assets/session.js"} {
		if result := call(handler, "GET", path, "", "", nil); result.Code != 200 {
			t.Fatalf("login asset %s", path)
		}
	}
	wrong := call(handler, "POST", "/api/auth/login", `{"username":"dashboard","password":"wrong"}`, auth.origin, nil)
	if wrong.Code != 401 || len(wrong.Result().Cookies()) != 0 {
		t.Fatal("wrong password accepted")
	}
	if result := call(handler, "POST", "/api/auth/login", `{"username":"dashboard","password":"test-only-password"}`, "https://evil.example", nil); result.Code != 403 {
		t.Fatal("cross-site login accepted")
	}
	login := call(handler, "POST", "/api/auth/login", `{"username":"dashboard","password":"test-only-password"}`, auth.origin, nil)
	if login.Code != 204 {
		t.Fatalf("bcrypt compatibility/login: %d", login.Code)
	}
	cookies := login.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatal("missing cookie")
	}
	cookie := cookies[0]
	if !cookie.Secure || !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode || cookie.Path != "/" || cookie.Domain != "" || cookie.MaxAge != 86400 {
		t.Fatal("unsafe cookie")
	}
	for _, path := range []string{"/", "/api/ui/v1/summary", "/api/admin/v1/nodes"} {
		if result := call(handler, "GET", path, "", "", cookie); result.Code != 200 {
			t.Fatal("valid session refused")
		}
	}
	if result := call(handler, "POST", "/api/admin/v1/speedtest/tasks", `{}`, "", cookie); result.Code != 403 {
		t.Fatal("missing Origin accepted")
	}
	if result := call(handler, "POST", "/api/admin/v1/nodes", `{}`, "https://evil.example", cookie); result.Code != 403 {
		t.Fatal("cross-site write accepted")
	}
	if result := call(handler, "POST", "/api/admin/v1/nodes", `{}`, auth.origin, cookie); result.Code != 200 {
		t.Fatal("same-origin write refused")
	}
	forged := *cookie
	forged.Value = strings.Repeat("a", 64)
	if result := call(handler, "GET", "/api/ui/v1/summary", "", "", &forged); result.Code != 401 {
		t.Fatal("forged cookie accepted")
	}
	duplicate := httptest.NewRequest("GET", "https://probe.example:8443/api/ui/v1/summary", nil)
	duplicate.AddCookie(cookie)
	duplicate.AddCookie(cookie)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, duplicate)
	if rec.Code != 401 {
		t.Fatal("duplicate cookies accepted")
	}
	status := call(handler, "GET", "/api/auth/session", "", "", cookie)
	var data map[string]any
	if json.Unmarshal(status.Body.Bytes(), &data) != nil || data["username"] != "dashboard" {
		t.Fatal("session status unavailable")
	}
	now = now.Add(lifetime)
	if result := call(handler, "GET", "/api/ui/v1/summary", "", "", cookie); result.Code != 401 {
		t.Fatal("expired session accepted")
	}
	if calls != 4 {
		t.Fatalf("unexpected protected downstream calls: %d", calls)
	}
}

func TestLogoutRestartAndMachineBoundary(t *testing.T) {
	auth := testAuth(t)
	handler := auth.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(418) }))
	login := call(handler, "POST", "/api/auth/login", `{"username":"dashboard","password":"test-only-password"}`, auth.origin, nil)
	cookie := login.Result().Cookies()[0]
	restarted := testAuth(t).Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Fatal("restarted server accepted old session") }))
	if result := call(restarted, "GET", "/api/ui/v1/summary", "", "", cookie); result.Code != 401 {
		t.Fatal("restart did not expire session")
	}
	if result := call(handler, "POST", "/api/auth/logout", "", auth.origin, cookie); result.Code != 204 || result.Result().Cookies()[0].MaxAge != -1 {
		t.Fatal("logout failed")
	}
	if result := call(handler, "GET", "/api/ui/v1/summary", "", "", cookie); result.Code != 401 {
		t.Fatal("logged-out session accepted")
	}
	for _, path := range []string{"/api/enroll/v1/redeem", "/api/enroll/v2/redeem", "/api/speedtest/v1/claim", "/api/speedtest/v1/mac", "/api/speedtest/v1/worker", "/install-v2.sh", "/releases/v2/checksums", "/speedtest/v1/run-mac.sh"} {
		if result := call(handler, "POST", path, `{}`, "", nil); result.Code != 418 {
			t.Fatalf("machine authentication intercepted: %s %d", path, result.Code)
		}
	}
	for _, path := range []string{"/api/enroll/v2/anything", "/api/speedtest/v1/unknown", "/speedtest/v1/secret", "/releases/other/secret"} {
		if result := call(handler, "GET", path, "", "", nil); result.Code != 401 {
			t.Fatalf("overbroad exception %s", path)
		}
	}
}

func TestLoginLimitsAndPasswordFile(t *testing.T) {
	auth := testAuth(t)
	now := time.Now()
	auth.now = func() time.Time { return now }
	handler := auth.Wrap(http.NotFoundHandler())
	for i := 0; i < 5; i++ {
		call(handler, "POST", "/api/auth/login", `{"username":"dashboard","password":"wrong"}`, auth.origin, nil)
	}
	if result := call(handler, "POST", "/api/auth/login", `{"username":"dashboard","password":"test-only-password"}`, auth.origin, nil); result.Code != 429 {
		t.Fatal("rate limit missing")
	}
	now = now.Add(time.Minute)
	if result := call(handler, "POST", "/api/auth/login", `{"username":"dashboard","password":"test-only-password"}`, auth.origin, nil); result.Code != 204 {
		t.Fatal("rate limit cannot recover")
	}
	for _, body := range []string{`{} {}`, `{"username":"dashboard","password":"x","extra":1}`, strings.Repeat("x", 2049)} {
		if result := call(handler, "POST", "/api/auth/login", body, auth.origin, nil); result.Code != 400 {
			t.Fatal("invalid body accepted")
		}
	}
	path := filepath.Join(t.TempDir(), "unsafe")
	os.WriteFile(path, []byte("dashboard:plaintext"), 0600)
	if _, err := New(auth.origin, path); err == nil {
		t.Fatal("plaintext accepted")
	}
	os.Chmod(path, 0644)
	if _, err := New(auth.origin, path); err == nil {
		t.Fatal("world-readable file accepted")
	}
	if _, err := New("http://probe.example", path); err == nil {
		t.Fatal("HTTP origin accepted")
	}
}

func TestHTTPSLoginRoundTrip(t *testing.T) {
	auth := testAuth(t)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "protected") })).ServeHTTP(w, r)
	}))
	defer server.Close()
	auth.origin = server.URL
	client := server.Client()
	response, err := client.Get(server.URL + "/login")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatal("login page unavailable")
	}
	req, _ := http.NewRequest("POST", server.URL+"/api/auth/login", strings.NewReader(`{"username":"dashboard","password":"test-only-password"}`))
	req.Header.Set("Origin", server.URL)
	req.Header.Set("Content-Type", "application/json")
	response, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 204 {
		t.Fatal("HTTPS login failed")
	}
	req, _ = http.NewRequest("GET", server.URL+"/api/ui/v1/summary", nil)
	req.AddCookie(response.Cookies()[0])
	response, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	if string(body) != "protected" {
		t.Fatal("authenticated request failed")
	}
}
