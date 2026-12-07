package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ob-data-orch/internal/controlplane"
	"ob-data-orch/internal/credential"
	"ob-data-orch/internal/deployment"
	"ob-data-orch/internal/store"
)

type localTLSControlPlane struct {
	*httptest.Server
	browser localBrowserSession
}

type localBrowserSession struct {
	cookie *http.Cookie
	csrf   string
}

func (session localBrowserSession) authorize(request *http.Request) {
	request.AddCookie(session.cookie)
	request.Header.Set("X-CSRF-Token", session.csrf)
}

// localTLSDependencies 使用正式浏览器认证和 SQLite 授权，在内存响应中完成合成登录。
func localTLSDependencies(t *testing.T, ctx context.Context, database *store.Store) (controlplane.Dependencies, localBrowserSession) {
	t.Helper()
	now := time.Now().UTC()
	if err := database.EnsureAuthSubject(ctx, store.AuthSubject{
		SubjectID: deployment.SubjectID, ExternalSubject: deployment.SubjectID, DisplayName: "合成管理员",
		AccountStatus: "ACTIVE", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := database.BootstrapPermissionOwner(ctx, deployment.SubjectID, now); err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	const address, password = "https://synthetic.example.test:8443", "synthetic-admin-password"
	settings, err := deployment.OpenSettings(directory, strings.NewReader(address+"\n"+password+"\n"), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	settings.RealExecutionEnabled = false
	settings.NormalImportExecutionEnabled = false
	settings.DirectLoadProbeEnabled = false
	settings.DirectLoadExecutionEnabled = false
	browser, err := deployment.NewBrowser(settings)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "index.html"), []byte("local-mvp-csrf-v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	handler, err := browser.Handler(http.NotFoundHandler(), directory, directory, directory)
	if err != nil {
		t.Fatal(err)
	}
	form := url.Values{"username": {"admin"}, "password": {password}}
	login := httptest.NewRequest(http.MethodPost, address+"/login", strings.NewReader(form.Encode()))
	login.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	login.Header.Set("Origin", address)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, login)
	cookies := response.Result().Cookies()
	if response.Code != http.StatusSeeOther || len(cookies) != 1 {
		t.Fatalf("合成登录未建立单一会话，状态=%d", response.Code)
	}
	page := httptest.NewRequest(http.MethodGet, address+"/", nil)
	page.AddCookie(cookies[0])
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, page)
	if response.Code != http.StatusOK || response.Body.Len() == 0 || response.Body.String() == "local-mvp-csrf-v1" {
		t.Fatal("合成页面未返回会话安全令牌")
	}
	keyring, err := credential.NewKeyring(map[string][]byte{deployment.CredentialKeyID: bytes.Repeat([]byte{9}, 32)})
	if err != nil {
		t.Fatal(err)
	}
	dependencies, err := deployment.ControlPlaneDependencies(database, keyring, browser, settings, filepath.Join(directory, "logs"))
	if err != nil {
		t.Fatal(err)
	}
	return dependencies, localBrowserSession{cookie: cookies[0], csrf: response.Body.String()}
}
