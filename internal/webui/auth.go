package webui

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	sessionCookieName = "youye_webui"
	defaultSessionTTL = 7 * 24 * 3600
	maxLoginFails     = 8
	loginFailWindow   = 10 * time.Minute
)

// AuthSettings 与现有 configs/webui.json 100% 兼容。
type AuthSettings struct {
	Username       string `json:"username"`
	Password       string `json:"password"`
	PasswordSHA256 string `json:"password_sha256,omitempty"`
	SessionTTL     int    `json:"session_ttl"`
	Bind           string `json:"bind"`
	Port           int    `json:"port"`
	Note           string `json:"note,omitempty"`
}

// ThemeConfig 与现有 configs/webui_theme.json 100% 兼容。
type ThemeConfig struct {
	Bg      string `json:"bg"`
	Card    string `json:"card"`
	Gold    string `json:"gold"`
	Amber   string `json:"amber"`
	Text    string `json:"text"`
	BgImage string `json:"bg_image"`
	BgBlur  int    `json:"bg_blur"`
	BgDim   int    `json:"bg_dim"`
}

func DefaultTheme() ThemeConfig {
	return ThemeConfig{
		Bg:    "#1a1215",
		Card:  "#251a1f",
		Gold:  "#ff9ec4",
		Amber: "#ffb8d4",
		Text:  "#fdf2f6",
		BgDim: 16,
	}
}

type AuthManager struct {
	configPath string
	themePath  string

	mu       sync.RWMutex
	settings AuthSettings
	theme    ThemeConfig
	sessions map[string]time.Time
	fails    map[string][]time.Time
}

func NewAuthManager(configDir string) *AuthManager {
	am := &AuthManager{
		configPath: filepath.Join(configDir, "webui.json"),
		themePath:  filepath.Join(configDir, "webui_theme.json"),
		settings: AuthSettings{
			Username:   "astrbot",
			SessionTTL: defaultSessionTTL,
			Bind:       "0.0.0.0",
			Port:       8778,
		},
		theme:    DefaultTheme(),
		sessions: make(map[string]time.Time),
		fails:    make(map[string][]time.Time),
	}
	am.load()
	return am
}

func (a *AuthManager) load() {
	if raw, err := os.ReadFile(a.configPath); err == nil {
		var s AuthSettings
		if json.Unmarshal(raw, &s) == nil {
			if strings.TrimSpace(s.Username) != "" {
				a.settings.Username = strings.TrimSpace(s.Username)
			}
			if s.Password != "" {
				a.settings.Password = s.Password
			}
			if s.PasswordSHA256 != "" {
				a.settings.PasswordSHA256 = s.PasswordSHA256
			}
			if s.SessionTTL > 0 {
				a.settings.SessionTTL = s.SessionTTL
			}
			if s.Bind != "" {
				a.settings.Bind = s.Bind
			}
			if s.Port > 0 {
				a.settings.Port = s.Port
			}
			a.settings.Note = s.Note
		}
	}
	if envUser := strings.TrimSpace(os.Getenv("YUKI_WEBUI_USERNAME")); envUser != "" {
		a.settings.Username = envUser
	}
	if envPass := strings.TrimSpace(os.Getenv("YUKI_WEBUI_PASSWORD")); envPass != "" {
		a.settings.Password = envPass
		a.settings.PasswordSHA256 = ""
	}
	if a.settings.Password == "" && a.settings.PasswordSHA256 == "" {
		buf := make([]byte, 9)
		_, _ = rand.Read(buf)
		a.settings.Password = base64.RawURLEncoding.EncodeToString(buf)
	}

	if raw, err := os.ReadFile(a.themePath); err == nil {
		var t ThemeConfig
		if json.Unmarshal(raw, &t) == nil {
			if t.Bg != "" {
				a.theme.Bg = t.Bg
			}
			if t.Card != "" {
				a.theme.Card = t.Card
			}
			if t.Gold != "" {
				a.theme.Gold = t.Gold
			}
			if t.Amber != "" {
				a.theme.Amber = t.Amber
			}
			if t.Text != "" {
				a.theme.Text = t.Text
			}
			a.theme.BgImage = t.BgImage
			a.theme.BgBlur = t.BgBlur
			a.theme.BgDim = t.BgDim
		}
	}
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func (a *AuthManager) expectedDigestLocked() string {
	if a.settings.Password != "" {
		return sha256Hex(a.settings.Password)
	}
	return a.settings.PasswordSHA256
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	// 仅在请求来自本机反向代理（127.0.0.1 / ::1）时采信 X-Forwarded-For，防止公网伪造请求头绕过防爆破限流
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
			if idx := strings.IndexByte(xff, ','); idx > 0 {
				return strings.TrimSpace(xff[:idx])
			}
			return xff
		}
	}
	return host
}

func (a *AuthManager) Login(r *http.Request, username, password string) (token string, errMsg string, status int) {
	ip := clientIP(r)
	now := time.Now()

	a.mu.Lock()
	defer a.mu.Unlock()

	// 防爆破滑窗检查
	recent := a.fails[ip][:0]
	for _, ts := range a.fails[ip] {
		if now.Sub(ts) < loginFailWindow {
			recent = append(recent, ts)
		}
	}
	a.fails[ip] = recent
	if len(recent) >= maxLoginFails {
		return "", "登录失败次数过多，请 10 分钟后再试", http.StatusTooManyRequests
	}

	userOK := subtle.ConstantTimeCompare([]byte(strings.TrimSpace(username)), []byte(a.settings.Username)) == 1
	passOK := subtle.ConstantTimeCompare([]byte(sha256Hex(password)), []byte(a.expectedDigestLocked())) == 1
	if !userOK || !passOK {
		a.fails[ip] = append(a.fails[ip], now)
		return "", "用户名或密码错误", http.StatusUnauthorized
	}

	delete(a.fails, ip)
	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	token = base64.RawURLEncoding.EncodeToString(raw)

	ttl := time.Duration(a.settings.SessionTTL) * time.Second
	if ttl <= 0 {
		ttl = defaultSessionTTL * time.Second
	}
	for k, exp := range a.sessions {
		if exp.Before(now) {
			delete(a.sessions, k)
		}
	}
	a.sessions[token] = now.Add(ttl)
	return token, "", http.StatusOK
}

func (a *AuthManager) IsAuthenticated(r *http.Request) bool {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return false
	}
	now := time.Now()
	a.mu.RLock()
	exp, ok := a.sessions[c.Value]
	a.mu.RUnlock()
	if !ok || exp.Before(now) {
		return false
	}
	return true
}

func (a *AuthManager) Logout(r *http.Request) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return
	}
	a.mu.Lock()
	delete(a.sessions, c.Value)
	a.mu.Unlock()
}

func (a *AuthManager) SessionTTLSeconds() int {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.settings.SessionTTL > 0 {
		return a.settings.SessionTTL
	}
	return defaultSessionTTL
}

func (a *AuthManager) AccountInfo() map[string]any {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return map[string]any{
		"username":         a.settings.Username,
		"sessions":         len(a.sessions),
		"session_ttl":      a.settings.SessionTTL,
		"min_password_len": 6,
	}
}

func (a *AuthManager) ChangePassword(oldPass, newPass string) (bool, string) {
	if len(newPass) < 6 || len(newPass) > 128 {
		return false, "新密码长度需在 6 到 128 位之间"
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if subtle.ConstantTimeCompare([]byte(sha256Hex(oldPass)), []byte(a.expectedDigestLocked())) != 1 {
		return false, "当前密码不正确"
	}
	updated := a.settings
	updated.Password = newPass
	updated.PasswordSHA256 = ""
	if err := atomicWriteJSON(a.configPath, updated); err != nil {
		return false, "写入配置文件失败: " + err.Error()
	}
	a.settings = updated
	a.sessions = make(map[string]time.Time)
	return true, "密码已修改，请重新登录"
}

func (a *AuthManager) Theme() ThemeConfig {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.theme
}

func (a *AuthManager) SaveTheme(t ThemeConfig) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if t.Bg == "" {
		t.Bg = a.theme.Bg
	}
	if t.Card == "" {
		t.Card = a.theme.Card
	}
	if t.Gold == "" {
		t.Gold = a.theme.Gold
	}
	if t.Amber == "" {
		t.Amber = a.theme.Amber
	}
	if t.Text == "" {
		t.Text = a.theme.Text
	}
	if err := atomicWriteJSON(a.themePath, t); err != nil {
		return err
	}
	a.theme = t
	return nil
}

func atomicWriteJSON(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
