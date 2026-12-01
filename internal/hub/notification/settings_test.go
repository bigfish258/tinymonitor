package notification

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

type settingsRoundTripFunc func(*http.Request) (*http.Response, error)

func (fn settingsRoundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}

func TestSettingsExistingConfigRequiresTestBeforeResume(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	settings, err := NewSettings(filepath.Join(root, "telegram-settings.json"), "123456789:local_test_token_123456", "-100123456", "https://probe.example", true)
	if err != nil {
		t.Fatal(err)
	}
	settings.client = &http.Client{Transport: settingsRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.Path != "/bot123456789:local_test_token_123456/sendMessage" {
			t.Fatalf("unexpected Telegram path: %s", request.URL.Path)
		}
		if err := request.ParseForm(); err != nil {
			t.Fatal(err)
		}
		if got := request.Form.Get("text"); got != "tinymonitor 测试通知：此会话可以接收消息。" {
			t.Fatalf("test notification = %q", got)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"ok":true}`)), Header: make(http.Header)}, nil
	})}

	call := func(action string) *httptest.ResponseRecorder {
		body := `{"action":"` + action + `"}`
		request := httptest.NewRequest(http.MethodPost, "/api/admin/v1/telegram", strings.NewReader(body))
		response := httptest.NewRecorder()
		settings.ServeHTTP(response, request)
		return response
	}
	if enabled, offlineOnly := settings.Policy(); !enabled || !offlineOnly {
		t.Fatalf("legacy policy = enabled %v, offline_only %v", enabled, offlineOnly)
	}
	if response := call("pause"); response.Code != http.StatusOK {
		t.Fatalf("pause status = %d, body %s", response.Code, response.Body.String())
	}
	if response := call("resume"); response.Code != http.StatusConflict {
		t.Fatalf("resume without test status = %d, body %s", response.Code, response.Body.String())
	}
	if response := call("test_current"); response.Code != http.StatusOK {
		t.Fatalf("test status = %d, body %s", response.Code, response.Body.String())
	}
	if response := call("resume"); response.Code != http.StatusOK {
		t.Fatalf("resume after test status = %d, body %s", response.Code, response.Body.String())
	}
	if enabled, offlineOnly := settings.Policy(); !enabled || !offlineOnly {
		t.Fatalf("resumed policy = enabled %v, offline_only %v", enabled, offlineOnly)
	}
	if sender, _, _ := settings.Delivery(); sender == nil {
		t.Fatal("resumed settings did not provide a sender")
	}
}
