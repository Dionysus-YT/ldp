package deployment

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"ldp/internal/credential"
	"ldp/internal/server/identity"
	"ldp/internal/servicelog"
)

const sessionCookie = "ldp_session"

type browserSession struct {
	csrf    string
	expires time.Time
}

// Browser 提供单管理员登录与独立的浏览器会话，不接受机器凭据或来源 IP 作为用户身份。
type Browser struct {
	settings Settings
	// passwordMu 串行化口令核验、会话签发与密码轮换，阻止旧密码在轮换后签发新会话。
	passwordMu sync.Mutex
	mu         sync.Mutex
	sessions   map[string]browserSession
	attempts   int
	window     time.Time
}

// NewBrowser 创建固定管理员的认证边界，重启后浏览器重新登录，Agent 身份不受影响。
func NewBrowser(settings Settings) (*Browser, error) {
	if err := validateSettings(settings); err != nil {
		return nil, err
	}
	settings.PasswordSalt = append([]byte(nil), settings.PasswordSalt...)
	settings.PasswordHash = append([]byte(nil), settings.PasswordHash...)
	return &Browser{settings: settings, sessions: make(map[string]browserSession)}, nil
}

func (b *Browser) session(r *http.Request) (browserSession, bool) {
	cookie, err := r.Cookie(sessionCookie)
	if err != nil {
		return browserSession{}, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	session, ok := b.sessions[cookie.Value]
	if ok && !time.Now().Before(session.expires) {
		delete(b.sessions, cookie.Value)
		ok = false
	}
	return session, ok
}

// AuthenticateBrowser 只接受本服务通过登录建立的有效会话。
func (b *Browser) AuthenticateBrowser(r *http.Request) (identity.Principal, error) {
	if _, ok := b.session(r); !ok {
		return identity.Principal{}, identity.ErrUnauthenticated
	}
	return identity.Principal{Type: identity.BrowserPrincipal, ID: SubjectID}, nil
}

// AuthenticateAgent 明确拒绝以浏览器认证边界代替机器协议认证。
func (b *Browser) AuthenticateAgent(*http.Request) (identity.Principal, error) {
	return identity.Principal{}, identity.ErrUnauthenticated
}

// Authorize 将初始管理员显式绑定到现有业务范围，不接受客户端声明角色。
func (b *Browser) Authorize(_ context.Context, p identity.Principal, scope identity.Scope, object string) error {
	if p.Type != identity.BrowserPrincipal || p.ID != SubjectID || object == "" {
		return identity.ErrDenied
	}
	switch scope {
	case identity.ScopeDataSourceRead, identity.ScopeDataSourceUse, identity.ScopeDataSourceWrite, identity.ScopeNodeUse, identity.ScopeNodeManage, identity.ScopeTaskRead, identity.ScopeTaskReadAll:
		return nil
	}
	return identity.ErrDenied
}

// AuthorizeRole 为可信固定管理员授予全局、数据源和节点职责，客户端不能自授角色。
func (b *Browser) AuthorizeRole(_ context.Context, p identity.Principal, role identity.Role) error {
	if p.Type == identity.BrowserPrincipal && p.ID == SubjectID && (role == identity.RoleDataSourceAdmin || role == identity.RoleNodeAdmin || role == identity.RoleGlobalAdmin) {
		return nil
	}
	return identity.ErrDenied
}

// ValidateCSRF 将写请求令牌绑定到当前会话，同时拒绝跨来源请求。
func (b *Browser) ValidateCSRF(r *http.Request) error {
	session, ok := b.session(r)
	if !ok || !b.sameOrigin(r) || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-CSRF-Token")), []byte(session.csrf)) != 1 {
		return errors.New("请求安全令牌无效")
	}
	return nil
}

func (b *Browser) sameOrigin(r *http.Request) bool {
	return (r.Header.Get("Origin") == "" || strings.TrimSuffix(r.Header.Get("Origin"), "/") == strings.TrimSuffix(b.settings.PublicURL, "/")) && r.Header.Get("Sec-Fetch-Site") != "cross-site"
}

// Handler 将登录、受认证静态网页及下载与业务 API 组成同一个 HTTP 服务。
func (b *Browser) Handler(api http.Handler, webDirectory, packageDirectory string) (http.Handler, error) {
	return b.handler(api, webDirectory, packageDirectory, nil)
}

func (b *Browser) handler(api http.Handler, webDirectory, packageDirectory string, development http.Handler) (http.Handler, error) {
	index, err := os.ReadFile(filepath.Join(webDirectory, "index.html"))
	if err != nil {
		cause := servicelog.Diagnose(err, servicelog.Cause{Code: "WEB_INDEX_READ_FAILED", Message: "网页资源读取失败"})
		cause.Message = "无法读取网页入口 web/index.html，" + cause.Message
		return nil, cause.Wrap(err)
	}
	if !strings.Contains(string(index), "ldp-csrf-v1") {
		return nil, servicelog.WithCause(errors.New("网页安全令牌占位缺失，请重新构建安装包"), "WEB_CSRF_PLACEHOLDER_MISSING", "网页入口缺少安全令牌占位，请重新构建安装包")
	}
	static := webAssetHandler(http.Dir(webDirectory))
	installers := filepath.Join(filepath.Dir(packageDirectory), "installers")
	// 开发资源独立于 var/dev 的重建与重置，正式包只读取服务端同级目录。
	if development != nil {
		installers = filepath.Join(filepath.Dir(packageDirectory), "..", "..", "installers")
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Cache-Control", "no-store")
		if strings.HasPrefix(r.URL.Path, "/agent/v2/") || r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
			api.ServeHTTP(w, r)
			return
		}
		if development == nil && strings.HasPrefix(r.URL.Path, "/assets/") && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			static.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/login" {
			b.login(w, r)
			return
		}
		session, ok := b.session(r)
		if !ok {
			if strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/logout" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "UNAUTHENTICATED", "message": "请登录"}})
			} else {
				http.Redirect(w, r, "/login", http.StatusSeeOther)
			}
			return
		}
		if r.URL.Path == "/logout" {
			if r.Method != http.MethodPost || b.ValidateCSRF(r) != nil {
				http.Error(w, "请求无效", http.StatusForbidden)
				return
			}
			cookie, _ := r.Cookie(sessionCookie)
			b.mu.Lock()
			delete(b.sessions, cookie.Value)
			b.mu.Unlock()
			http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if b.accountEntry(w, r) {
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			api.ServeHTTP(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if strings.HasPrefix(r.URL.Path, installerPrefix) {
			serveInstaller(w, r, installers)
			return
		}
		if strings.HasPrefix(r.URL.Path, agentPackagePrefix) {
			b.agentPackage(w, r, packageDirectory)
			return
		}
		if development != nil {
			if !b.sameOrigin(r) {
				http.Error(w, "开发资源来源无效", http.StatusForbidden)
				return
			}
			development.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/assets/") {
			static.ServeHTTP(w, r)
			return
		}
		if filepath.Ext(r.URL.Path) != "" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.Method == http.MethodGet {
			_, _ = w.Write(browserPage(index, session.csrf))
		}
	}), nil
}

// browserPage 只注入认证适配器确定的账户事实，不使用客户端名称或主体 ID 猜测登录名。
func browserPage(index []byte, csrf string) []byte {
	content := bytes.ReplaceAll(index, []byte("ldp-csrf-v1"), []byte(csrf))
	fingerprint := sha256.Sum256([]byte(csrf))
	content = bytes.ReplaceAll(content, []byte("ldp-session-fingerprint-v1"), []byte(hex.EncodeToString(fingerprint[:])))
	return bytes.ReplaceAll(content, []byte("ldp-username-v1"), []byte("admin"))
}

// login 处理固定管理员认证；HTML 失败导航由一次性反馈回到 GET，原始客户端保留失败状态码。
func (b *Browser) login(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		if !b.sameOrigin(r) {
			writeLoginFailure(w, r, loginInvalidOrigin)
			return
		}
		b.mu.Lock()
		now := time.Now()
		if now.Sub(b.window) >= time.Minute {
			b.window = now
			b.attempts = 0
		}
		b.attempts++
		allowed := b.attempts <= 12
		b.mu.Unlock()
		if !allowed {
			writeLoginFailure(w, r, loginRateLimited)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		if r.ParseForm() != nil {
			writeLoginFailure(w, r, loginInvalidInput)
			return
		}
		username := r.PostForm.Get("username")
		password := []byte(r.PostForm.Get("password"))
		r.PostForm.Del("password")
		r.Form.Del("password")
		b.passwordMu.Lock()
		defer b.passwordMu.Unlock()
		hash, err := passwordKey(password, b.settings.PasswordSalt)
		credential.Zero(password)
		valid := err == nil && subtle.ConstantTimeCompare(hash, b.settings.PasswordHash) == 1 && username == "admin"
		credential.Zero(hash)
		if valid {
			token, csrf := randomToken(), randomToken()
			if token == "" || csrf == "" {
				writeLoginFailure(w, r, loginUnavailable)
				return
			}
			b.mu.Lock()
			for key, session := range b.sessions {
				if !now.Before(session.expires) {
					delete(b.sessions, key)
				}
			}
			if len(b.sessions) >= 128 {
				b.mu.Unlock()
				writeLoginFailure(w, r, loginSessionsFull)
				return
			}
			b.sessions[token] = browserSession{csrf: csrf, expires: now.Add(12 * time.Hour)}
			b.mu.Unlock()
			if _, err := r.Cookie(loginFeedbackCookie); err == nil {
				clearLoginFeedback(w)
			}
			http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: token, Path: "/", MaxAge: 43200, HttpOnly: true, SameSite: http.SameSiteStrictMode})
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		writeLoginFailure(w, r, loginInvalidCredentials)
		return
	}
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	status, message := consumeLoginFeedback(w, r)
	renderLogin(w, status, message)
}

func randomToken() string {
	value := make([]byte, 32)
	if _, err := rand.Read(value); err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(value)
}
