package appearance

import (
	_ "embed"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

//go:embed theme.css
var CSS string

//go:embed browser.js
var BrowserJS string

const maxSize = 2048

type Preference struct {
	SiteName string `json:"site_name"`
	Theme    string `json:"theme"`
}

type Page struct {
	Preference
	Editable bool
}

func (page Page) Name() string {
	if page.SiteName == "" {
		return "tinymonitor"
	}
	return page.SiteName
}

func (page Page) ColorScheme() string {
	if page.Theme == "night" {
		return "dark"
	}
	return "light"
}

func normalized(p Preference) (Preference, error) {
	p.SiteName = strings.TrimSpace(p.SiteName)
	if utf8.RuneCountInString(p.SiteName) > 40 || strings.ContainsFunc(p.SiteName, unicode.IsControl) {
		return Preference{}, errors.New("站名最多 40 个字符，不能包含控制字符。")
	}
	switch p.Theme {
	case "warm", "sea", "berry", "night":
		return p, nil
	default:
		return Preference{}, errors.New("请选择已有主题。")
	}
}

type Settings struct {
	mu      sync.RWMutex
	path    string
	current Preference
}

// Open keeps the default available when an existing file cannot be read.
func Open(path string) (*Settings, error) {
	settings := &Settings{path: path, current: Preference{Theme: "warm"}}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return settings, nil
	}
	if err != nil || !privateFile(info) || info.Size() > maxSize {
		return settings, errors.New("外观设置文件无法安全读取")
	}
	data, err := os.ReadFile(path)
	var saved Preference
	if err != nil || json.Unmarshal(data, &saved) != nil {
		return settings, errors.New("外观设置文件无效")
	}
	saved, err = normalized(saved)
	if err == nil {
		settings.current = saved
	}
	return settings, err
}

func privateFile(info os.FileInfo) bool {
	return info.Mode().IsRegular() && info.Mode().Perm()&0o077 == 0
}

func (settings *Settings) snapshot() Preference {
	settings.mu.RLock()
	defer settings.mu.RUnlock()
	return settings.current
}

func (settings *Settings) Page() Page {
	if settings == nil {
		return Page{Preference: Preference{Theme: "warm"}}
	}
	return Page{Preference: settings.snapshot(), Editable: true}
}

func (settings *Settings) save(p Preference) error {
	settings.mu.Lock()
	defer settings.mu.Unlock()
	if info, err := os.Lstat(settings.path); !errors.Is(err, os.ErrNotExist) && (err != nil || !privateFile(info)) {
		return errors.New("不安全的外观设置文件")
	}
	file, err := os.CreateTemp(filepath.Dir(settings.path), ".appearance-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err = json.NewEncoder(file).Encode(p); err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(file.Name(), settings.path); err != nil {
		return err
	}
	settings.current = p
	return nil
}

func (settings *Settings) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	encoder := json.NewEncoder(w)
	reject := func(status int, message string) {
		w.WriteHeader(status)
		_ = encoder.Encode(map[string]string{"error": message})
	}
	switch r.Method {
	case http.MethodGet:
		_ = encoder.Encode(settings.snapshot())
	case http.MethodPut:
		kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || kind != "application/json" {
			reject(http.StatusUnsupportedMediaType, "外观设置需要 JSON。")
			return
		}
		var input *Preference
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSize))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&input) != nil || input == nil || decoder.Decode(new(any)) != io.EOF {
			reject(http.StatusBadRequest, "外观设置格式无效。")
			return
		}
		p, err := normalized(*input)
		if err != nil {
			reject(http.StatusBadRequest, err.Error())
			return
		}
		if err := settings.save(p); err != nil {
			reject(http.StatusInternalServerError, "保存失败，请重试。")
			return
		}
		_ = encoder.Encode(p)
	default:
		w.Header().Set("Allow", "GET, PUT")
		reject(http.StatusMethodNotAllowed, "不支持此操作。")
	}
}

func (settings *Settings) ServePage(w http.ResponseWriter, r *http.Request, page *template.Template) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodHead {
		_ = page.Execute(w, settings.Page())
	}
}
