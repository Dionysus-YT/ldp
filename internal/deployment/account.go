package deployment

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"ob-data-orch/internal/credential"
	"ob-data-orch/internal/servicelog"
)

// accountEntry 由现役认证适配器处理自己的账户，不开放主体选择或代改密码。
func (b *Browser) accountEntry(w http.ResponseWriter, r *http.Request) bool {
	switch r.URL.Path {
	case "/api/v1/session":
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			accountError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED")
		} else {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_ = json.NewEncoder(w).Encode(map[string]string{"username": "admin"})
		}
	case "/api/v1/session/password":
		b.changePassword(w, r)
	default:
		return false
	}
	return true
}

func (b *Browser) changePassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		accountError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED")
		return
	}
	if b.ValidateCSRF(r) != nil {
		accountError(w, http.StatusForbidden, "CSRF_INVALID")
		return
	}
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType != "application/x-www-form-urlencoded" {
		accountError(w, http.StatusBadRequest, "PASSWORD_FIELDS_INVALID")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if r.ParseForm() != nil {
		accountError(w, http.StatusBadRequest, "PASSWORD_FIELDS_INVALID")
		return
	}
	current := []byte(r.PostForm.Get("currentPassword"))
	next := []byte(r.PostForm.Get("newPassword"))
	defer credential.Zero(current)
	defer credential.Zero(next)
	validFields := len(r.PostForm) == 2 && len(r.PostForm["currentPassword"]) == 1 && len(r.PostForm["newPassword"]) == 1
	r.PostForm = nil
	r.Form = nil
	if !validFields || len(current) == 0 || len(current) > 256 || len(next) < 8 || len(next) > 256 || bytes.Equal(current, next) {
		accountError(w, http.StatusBadRequest, "PASSWORD_FIELDS_INVALID")
		return
	}
	b.passwordMu.Lock()
	defer b.passwordMu.Unlock()
	// 等待其他轮换后必须重新核对会话，旧页面与并发请求不能继续修改新口令。
	if _, ok := b.session(r); !ok {
		accountError(w, http.StatusUnauthorized, "UNAUTHENTICATED")
		return
	}
	b.mu.Lock()
	now := time.Now()
	if now.Sub(b.window) >= time.Minute {
		b.window, b.attempts = now, 0
	}
	b.attempts++
	allowed := b.attempts <= 12
	b.mu.Unlock()
	if !allowed {
		w.Header().Set("Retry-After", "60")
		accountError(w, http.StatusTooManyRequests, "PASSWORD_RATE_LIMITED")
		return
	}
	hash, err := passwordKey(current, b.settings.PasswordSalt)
	valid := err == nil && subtle.ConstantTimeCompare(hash, b.settings.PasswordHash) == 1
	credential.Zero(hash)
	if !valid {
		accountError(w, http.StatusBadRequest, "CURRENT_PASSWORD_INVALID")
		return
	}
	salt := make([]byte, 32)
	if _, err := rand.Read(salt); err != nil {
		recordPasswordChangeFailure(r, servicelog.WithOperationFailure(err, "BROWSER_PASSWORD_SALT_FAILED", "系统未能生成密码校验所需的随机盐"))
		accountError(w, http.StatusServiceUnavailable, "PASSWORD_CHANGE_UNAVAILABLE")
		return
	}
	newHash, err := passwordKey(next, salt)
	if err != nil {
		err = servicelog.WithOperationFailure(err, "BROWSER_PASSWORD_DERIVATION_FAILED", "无法生成新密码校验材料")
	} else {
		err = b.persistPassword(salt, newHash)
	}
	if err != nil {
		credential.Zero(newHash)
		recordPasswordChangeFailure(r, err)
		accountError(w, http.StatusServiceUnavailable, "PASSWORD_CHANGE_UNAVAILABLE")
		return
	}
	// 磁盘提交成功后才切换内存凭据并撤销全部浏览器会话；不改变 Agent 身份。
	credential.Zero(b.settings.PasswordHash)
	b.settings.PasswordSalt, b.settings.PasswordHash = salt, newHash
	b.mu.Lock()
	clear(b.sessions)
	b.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", MaxAge: -1, Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	w.WriteHeader(http.StatusNoContent)
}

// persistPassword 保留配置的其他字段，只替换已核对版本的盐和派生值。
// 同目录临时文件先同步再替换；任何替换前失败都保留旧文件和旧会话，不输出文件错误。
func (b *Browser) persistPassword(salt, hash []byte) error {
	path := b.settings.settingsPath
	if path == "" {
		return passwordPersistenceError(nil, "BROWSER_PASSWORD_SETTINGS_PATH_UNAVAILABLE", "未绑定可更新的安装配置文件")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return passwordPersistenceError(err, "BROWSER_PASSWORD_SETTINGS_STAT_FAILED", "无法检查当前安装配置文件")
	}
	if !info.Mode().IsRegular() {
		return passwordPersistenceError(nil, "BROWSER_PASSWORD_SETTINGS_FILE_INVALID", "安装配置不是普通文件，拒绝更新密码")
	}
	if err := credential.PreparePrivateDirectory(filepath.Dir(path)); err != nil {
		return passwordPersistenceError(err, "BROWSER_PASSWORD_SETTINGS_DIRECTORY_UNSAFE", "安装配置目录未通过运行账户的权限检查")
	}
	file, err := os.Open(path)
	if err != nil {
		return passwordPersistenceError(err, "BROWSER_PASSWORD_SETTINGS_OPEN_FAILED", "无法打开当前安装配置")
	}
	content, readErr := io.ReadAll(io.LimitReader(file, 65537))
	closeErr := file.Close()
	defer credential.Zero(content)
	var persisted Settings
	var fields map[string]json.RawMessage
	if err := errors.Join(readErr, closeErr); err != nil {
		return passwordPersistenceError(err, "BROWSER_PASSWORD_SETTINGS_READ_FAILED", "未能完整读取安装配置")
	}
	if len(content) > 65536 || json.Unmarshal(content, &persisted) != nil || validateSettings(persisted) != nil || json.Unmarshal(content, &fields) != nil {
		return passwordPersistenceError(nil, "BROWSER_PASSWORD_SETTINGS_CONTENT_INVALID", "安装配置大小、格式或字段未通过校验")
	}
	if !bytes.Equal(persisted.PasswordSalt, b.settings.PasswordSalt) || !bytes.Equal(persisted.PasswordHash, b.settings.PasswordHash) {
		return passwordPersistenceError(nil, "BROWSER_PASSWORD_SETTINGS_CHANGED", "磁盘中的密码校验材料已发生变化，拒绝覆盖")
	}
	fields["passwordSalt"], _ = json.Marshal(salt)
	fields["passwordHash"], _ = json.Marshal(hash)
	content, err = json.MarshalIndent(fields, "", "  ")
	if err != nil {
		return passwordPersistenceError(err, "BROWSER_PASSWORD_SETTINGS_ENCODE_FAILED", "无法生成更新后的安装配置")
	}
	defer credential.Zero(content)
	temporary, err := os.CreateTemp(filepath.Dir(path), ".password-settings-*")
	if err != nil {
		return passwordPersistenceError(err, "BROWSER_PASSWORD_TEMPFILE_CREATE_FAILED", "无法创建同目录的临时配置文件")
	}
	defer os.Remove(temporary.Name())
	_, writeErr := temporary.Write(content)
	syncErr := temporary.Sync()
	closeErr = temporary.Close()
	switch {
	case writeErr != nil:
		return passwordPersistenceError(writeErr, "BROWSER_PASSWORD_TEMPFILE_WRITE_FAILED", "新配置未完整写入临时文件")
	case syncErr != nil:
		return passwordPersistenceError(syncErr, "BROWSER_PASSWORD_TEMPFILE_SYNC_FAILED", "临时配置文件未能同步到磁盘")
	case closeErr != nil:
		return passwordPersistenceError(closeErr, "BROWSER_PASSWORD_TEMPFILE_CLOSE_FAILED", "未能关闭临时配置文件")
	}
	if err := os.Rename(temporary.Name(), path); err != nil {
		return passwordPersistenceError(err, "BROWSER_PASSWORD_SETTINGS_REPLACE_FAILED", "未能替换原安装配置文件")
	}
	return nil
}

func passwordPersistenceError(err error, code, message string) error {
	if err == nil {
		return servicelog.WithCause(errors.New(message), code, message)
	}
	return servicelog.WithOperationFailure(err, code, message)
}

func recordPasswordChangeFailure(r *http.Request, err error) {
	cause := servicelog.ClassifiedCause(err)
	servicelog.Event(r.Context(), slog.LevelError, "browser_auth", "browser.password_change_failed", cause.Message+"，未切换管理员密码",
		append(cause.Fields(err), slog.String("route", "/api/v1/session/password"), slog.Int("status_code", http.StatusServiceUnavailable))...)
}

func accountError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code}})
}
