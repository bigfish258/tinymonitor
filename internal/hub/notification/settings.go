package notification

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

var tokenFormat = regexp.MustCompile(`^[0-9]+:[A-Za-z0-9_-]{16,128}$`)

// savedSettings contains only the small amount of state the page is allowed to
// change. Server credentials remain in the existing private files.
type savedSettings struct {
	Source  string    `json:"source"`
	Token   string    `json:"token,omitempty"`
	Chat    string    `json:"chat_id,omitempty"`
	Bot     string    `json:"bot,omitempty"`
	Enabled bool      `json:"enabled"`
	Since   time.Time `json:"since,omitzero"`
}

type Settings struct {
	mu                                          sync.RWMutex
	current                                     savedSettings
	legacyToken, legacyChat, path, dashboardURL string
	legacyOfflineOnly                           bool
	client                                      *http.Client
	actionMu                                    sync.Mutex
	currentTestUntil                            time.Time
}

func NewSettings(path, legacyToken, legacyChat, dashboardURL string, legacyOfflineOnly bool) (*Settings, error) {
	settings := &Settings{
		path:              path,
		legacyToken:       legacyToken,
		legacyChat:        legacyChat,
		legacyOfflineOnly: legacyOfflineOnly,
		dashboardURL:      dashboardURL,
		client:            &http.Client{Timeout: 6 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		current:           savedSettings{Source: "none"},
	}
	if legacyToken != "" && legacyChat != "" {
		settings.current = savedSettings{Source: "server", Enabled: true}
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return settings, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Size() > 4096 {
		return nil, errors.New("Telegram 通知设置文件无法安全读取")
	}
	data, err := os.ReadFile(path)
	var saved savedSettings
	if err != nil || json.Unmarshal(data, &saved) != nil || (saved.Source != "server" && saved.Source != "ui") || (saved.Source == "ui" && (!tokenFormat.MatchString(saved.Token) || !validChat(saved.Chat))) {
		return nil, errors.New("Telegram 通知设置文件无效")
	}
	settings.current = saved
	return settings, nil
}

func validChat(value string) bool {
	id, err := strconv.ParseInt(value, 10, 64)
	return err == nil && id != 0 && strconv.FormatInt(id, 10) == value
}

func (settings *Settings) snapshot() (savedSettings, bool) {
	settings.mu.RLock()
	defer settings.mu.RUnlock()
	current := settings.current
	if current.Source == "server" {
		current.Token = settings.legacyToken
		current.Chat = settings.legacyChat
		if current.Token == "" || current.Chat == "" {
			current = savedSettings{Source: "none"}
		}
	}
	return current, current.Source != "server" || settings.legacyOfflineOnly
}

func (settings *Settings) Policy() (bool, bool) {
	current, offlineOnly := settings.snapshot()
	return current.Enabled, offlineOnly
}

func (settings *Settings) Sender() *TelegramSender {
	sender, _, _ := settings.Delivery()
	return sender
}

func (settings *Settings) Delivery() (*TelegramSender, bool, time.Time) {
	current, offlineOnly := settings.snapshot()
	if !current.Enabled {
		return nil, offlineOnly, current.Since
	}
	return NewTelegramSender(current.Token, current.Chat, settings.dashboardURL, settings.client), offlineOnly, current.Since
}

func (settings *Settings) save(current savedSettings) error {
	if current.Source == "server" {
		current.Chat, current.Token = "", ""
	}
	file, err := os.CreateTemp(filepath.Dir(settings.path), ".telegram-settings-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err = json.NewEncoder(file).Encode(current); err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(file.Name(), settings.path); err != nil {
		return err
	}
	settings.mu.Lock()
	settings.current = current
	settings.currentTestUntil = time.Time{}
	settings.mu.Unlock()
	return nil
}

type settingsRequest struct {
	Action string `json:"action"`
}

type settingsFailure struct {
	status  int
	message string
}

func (settings *Settings) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	settings.actionMu.Lock()
	defer settings.actionMu.Unlock()

	var result any
	var problem *settingsFailure
	switch r.Method {
	case http.MethodGet:
		current, offlineOnly := settings.snapshot()
		result = map[string]any{
			"enabled":      current.Enabled,
			"configured":   current.Token != "" && current.Chat != "",
			"source":       current.Source,
			"bot":          current.Bot,
			"chat_id":      maskedChat(current.Chat),
			"offline_only": offlineOnly,
		}
	case http.MethodPost:
		var input settingsRequest
		reader := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
		reader.DisallowUnknownFields()
		if reader.Decode(&input) != nil {
			problem = &settingsFailure{http.StatusBadRequest, "请求格式无效"}
		} else {
			result, problem = settings.action(r.Context(), input)
		}
	default:
		w.Header().Set("Allow", "GET, POST")
		problem = &settingsFailure{http.StatusMethodNotAllowed, "不支持的请求方式"}
	}
	if problem != nil {
		w.WriteHeader(problem.status)
		result = map[string]string{"error": problem.message}
	}
	_ = json.NewEncoder(w).Encode(result)
}

func maskedChat(chat string) string {
	if chat == "" {
		return ""
	}
	if len(chat) <= 4 {
		return "••••"
	}
	return "••••" + chat[len(chat)-4:]
}

func (settings *Settings) action(ctx context.Context, input settingsRequest) (any, *settingsFailure) {
	current, _ := settings.snapshot()
	switch input.Action {
	case "test_current":
		if current.Token == "" || current.Chat == "" {
			return nil, &settingsFailure{http.StatusConflict, "尚未配置 Telegram 通知"}
		}
		settings.currentTestUntil = time.Time{}
		if problem := settings.sendTest(ctx, current.Token, current.Chat); problem != nil {
			return nil, problem
		}
		settings.currentTestUntil = time.Now().Add(10 * time.Minute)
		return map[string]bool{"ok": true}, nil
	case "resume":
		if current.Source == "none" || current.Token == "" || current.Chat == "" {
			return nil, &settingsFailure{http.StatusConflict, "尚未配置 Telegram 通知"}
		}
		if current.Enabled {
			return map[string]bool{"ok": true}, nil
		}
		if !time.Now().Before(settings.currentTestUntil) {
			return nil, &settingsFailure{http.StatusConflict, "请先成功发送测试消息"}
		}
		current.Enabled = true
		current.Since = time.Now().UTC()
		if err := settings.save(current); err != nil {
			return nil, &settingsFailure{http.StatusInternalServerError, "保存设置失败，请检查 Hub 数据目录"}
		}
		return map[string]bool{"ok": true}, nil
	case "pause":
		if current.Source == "none" || current.Token == "" || current.Chat == "" {
			return nil, &settingsFailure{http.StatusConflict, "尚未配置 Telegram 通知"}
		}
		current.Enabled = false
		if err := settings.save(current); err != nil {
			return nil, &settingsFailure{http.StatusInternalServerError, "保存设置失败，请检查 Hub 数据目录"}
		}
		return map[string]bool{"ok": true}, nil
	default:
		return nil, &settingsFailure{http.StatusBadRequest, "未知操作"}
	}
}

func (settings *Settings) sendTest(ctx context.Context, token, chat string) *settingsFailure {
	return settings.call(ctx, token, "sendMessage", url.Values{"chat_id": {chat}, "text": {"tinymonitor 测试通知：此会话可以接收消息。"}}, nil)
}

func (settings *Settings) call(ctx context.Context, token, method string, form url.Values, out any) *settingsFailure {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.telegram.org/bot"+token+"/"+method, strings.NewReader(form.Encode()))
	if err != nil {
		return &settingsFailure{http.StatusBadRequest, "Bot Token 无效"}
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := settings.client.Do(request)
	if err != nil {
		return &settingsFailure{http.StatusBadGateway, "无法连接 Telegram，请稍后重试"}
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusTooManyRequests {
		return &settingsFailure{http.StatusTooManyRequests, "Telegram 请求过于频繁，请稍后重试"}
	}
	if response.StatusCode != http.StatusOK {
		return &settingsFailure{http.StatusBadGateway, "Telegram 拒绝了请求，请检查 Bot 和 Chat ID"}
	}
	const limit = 1 << 20
	payload, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	var body struct {
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
	}
	if err != nil || len(payload) > limit || json.Unmarshal(payload, &body) != nil || !body.OK || (out != nil && json.Unmarshal(body.Result, out) != nil) {
		return &settingsFailure{http.StatusBadGateway, "Telegram 返回的结果无效，请重试"}
	}
	return nil
}
