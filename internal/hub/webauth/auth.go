package webauth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
	"tinyprobe/internal/hub/appearance"
)

const cookieName = "__Host-tinyprobe"
const lifetime = 24 * time.Hour

//go:embed login.html
var loginHTML string

//go:embed login.css
var loginCSS string

//go:embed login.js
var loginJS string

//go:embed session.js
var sessionJS string

var loginPage = template.Must(template.New("login").Parse(loginHTML))

type session struct{ expires time.Time }
type Auth struct {
	origin, username string
	hash             []byte
	now              func() time.Time
	mu               sync.Mutex
	sessions         map[[32]byte]session
	attempts         []time.Time
	verifying        chan struct{}
	Appearance       *appearance.Settings
}

func New(origin, passwordFile string) (*Auth, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("web login requires an HTTPS origin")
	}
	info, err := os.Lstat(passwordFile)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0027 != 0 {
		return nil, errors.New("web login requires a protected regular password file")
	}
	f, err := os.Open(passwordFile)
	if err != nil {
		return nil, errors.New("web login password file unavailable")
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil || len(data) > 4096 {
		return nil, errors.New("invalid web login password file")
	}
	fields := strings.Split(strings.TrimSpace(string(data)), ":")
	if len(fields) != 2 || fields[0] == "" || len(fields[0]) > 64 || strings.ContainsAny(fields[0], "\r\n\t ") || len(fields[1]) != 60 || !(strings.HasPrefix(fields[1], "$2y$") || strings.HasPrefix(fields[1], "$2b$") || strings.HasPrefix(fields[1], "$2a$")) {
		return nil, errors.New("web login requires one bcrypt account")
	}
	cost, err := bcrypt.Cost([]byte(fields[1]))
	if err != nil || cost < 10 || cost > 14 {
		return nil, errors.New("unsupported web login bcrypt cost")
	}
	return &Auth{origin: origin, username: fields[0], hash: []byte(fields[1]), now: time.Now, sessions: map[[32]byte]session{}, verifying: make(chan struct{}, 1)}, nil
}

// 机器接入仍使用各自的短期凭据；其他路径默认要求网页登录。
func machinePath(path string) bool {
	switch path {
	case "/api/enroll/v1/redeem", "/api/enroll/v2/redeem", "/install.sh", "/install-v2.sh", "/api/speedtest/v1/claim", "/api/speedtest/v1/mac", "/api/speedtest/v1/worker", "/speedtest/v1/run-mac.sh", "/speedtest/v1/tinyprobe-speedtest-darwin-arm64", "/speedtest/v1/tinyprobe-speedtest-darwin-amd64":
		return true
	}
	return strings.HasPrefix(path, "/releases/v1/") || strings.HasPrefix(path, "/releases/v2/")
}

func reply(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

func (a *Auth) current(r *http.Request) (session, bool) {
	cookies := r.CookiesNamed(cookieName)
	if len(cookies) != 1 || len(cookies[0].Value) != 64 {
		return session{}, false
	}
	token, err := hex.DecodeString(cookies[0].Value)
	if err != nil {
		return session{}, false
	}
	key := sha256.Sum256(token)
	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok := a.sessions[key]
	if ok && !a.now().Before(s.expires) {
		delete(a.sessions, key)
		ok = false
	}
	return s, ok
}

func (a *Auth) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if machinePath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
		if r.Method != "GET" && r.Method != "HEAD" && (len(r.Header.Values("Origin")) != 1 || r.Header.Get("Origin") != a.origin) {
			reply(w, 403, "不允许跨站操作。")
			return
		}
		switch r.URL.Path {
		case "/login", "/assets/login.css", "/assets/login.js", "/assets/session.js", "/assets/appearance.js":
			if r.Method != "GET" && r.Method != "HEAD" {
				reply(w, 405, "不支持此操作。")
				return
			}
			var content, kind string
			switch r.URL.Path {
			case "/login":
				a.Appearance.ServePage(w, r, loginPage)
				return
			case "/assets/login.css":
				content, kind = appearance.CSS+loginCSS, "text/css; charset=utf-8"
			case "/assets/login.js":
				content, kind = loginJS, "text/javascript; charset=utf-8"
			case "/assets/appearance.js":
				content, kind = appearance.BrowserJS, "text/javascript; charset=utf-8"
			case "/assets/session.js":
				content, kind = sessionJS, "text/javascript; charset=utf-8"
			}
			w.Header().Set("Content-Type", kind)
			if r.Method != "HEAD" {
				_, _ = io.WriteString(w, content)
			}
			return
		case "/api/auth/login":
			a.login(w, r)
			return
		}
		s, ok := a.current(r)
		if !ok {
			if (r.URL.Path == "/" || r.URL.Path == "/local-test") && (r.Method == "GET" || r.Method == "HEAD") {
				http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
			} else {
				reply(w, 401, "登录已失效，请重新登录。")
			}
			return
		}
		switch r.URL.Path {
		case "/api/auth/session":
			if r.Method != "GET" {
				reply(w, 405, "不支持此操作。")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"username": a.username, "expires_at": s.expires})
			return
		case "/api/auth/logout":
			if r.Method != "POST" {
				reply(w, 405, "不支持此操作。")
				return
			}
			token, _ := hex.DecodeString(r.CookiesNamed(cookieName)[0].Value)
			a.mu.Lock()
			delete(a.sessions, sha256.Sum256(token))
			a.mu.Unlock()
			http.SetCookie(w, &http.Cookie{Name: cookieName, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: -1})
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (a *Auth) login(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		reply(w, 405, "不支持此操作。")
		return
	}
	kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || kind != "application/json" {
		reply(w, 400, "请通过登录页面提交。")
		return
	}
	a.mu.Lock()
	now := a.now()
	kept := a.attempts[:0]
	for _, at := range a.attempts {
		if now.Sub(at) < time.Minute {
			kept = append(kept, at)
		}
	}
	a.attempts = kept
	if len(a.attempts) >= 5 {
		a.mu.Unlock()
		w.Header().Set("Retry-After", "60")
		reply(w, 429, "尝试次数过多，请稍后再试。")
		return
	}
	a.attempts = append(a.attempts, now)
	a.mu.Unlock()
	select {
	case a.verifying <- struct{}{}:
		defer func() { <-a.verifying }()
	default:
		reply(w, 429, "登录请求正在处理，请稍后再试。")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 2048)
	var input struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF || len(input.Username) > 64 || len(input.Password) == 0 || len(input.Password) > 72 {
		reply(w, 400, "请检查账号和密码的长度。")
		return
	}
	passwordOK := bcrypt.CompareHashAndPassword(a.hash, []byte(input.Password)) == nil
	if !passwordOK || subtle.ConstantTimeCompare([]byte(input.Username), []byte(a.username)) != 1 {
		reply(w, 401, "用户名或密码不正确。")
		return
	}
	token := make([]byte, 32)
	if _, err := rand.Read(token); err != nil {
		reply(w, 503, "暂时无法登录，请重试。")
		return
	}
	a.mu.Lock()
	for key, s := range a.sessions {
		if !now.Before(s.expires) {
			delete(a.sessions, key)
		}
	}
	if len(a.sessions) >= 32 {
		a.mu.Unlock()
		reply(w, 503, "登录会话已满，请稍后再试。")
		return
	}
	// 再次登录时替换当前会话，避免同一浏览器积累无法退出的会话。
	if cookies := r.CookiesNamed(cookieName); len(cookies) == 1 {
		old, err := hex.DecodeString(cookies[0].Value)
		if err == nil {
			delete(a.sessions, sha256.Sum256(old))
		}
	}
	a.sessions[sha256.Sum256(token)] = session{expires: now.Add(lifetime)}
	a.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: hex.EncodeToString(token), Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: int(lifetime.Seconds())})
	w.WriteHeader(http.StatusNoContent)
}
