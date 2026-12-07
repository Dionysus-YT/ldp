package deployment

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func testSettings(t *testing.T) Settings {
	t.Helper()
	settings, err := OpenSettings(t.TempDir(), strings.NewReader("https://orch.example.test:8080\nsynthetic-password-1234\n"), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	// 通用浏览器夹具保持合成模式；正式安装默认值由专用场景独立核对。
	settings.RealExecutionEnabled = false
	settings.NormalImportExecutionEnabled = false
	settings.DirectLoadProbeEnabled = false
	settings.DirectLoadExecutionEnabled = false
	return settings
}

func Test新安装启用三类真实能力且升级保留停用配置(t *testing.T) {
	directory := t.TempDir()
	settings, err := OpenSettings(directory, strings.NewReader("https://orch.example.test:8080\nsynthetic-password-1234\n"), io.Discard)
	if err != nil || !settings.RealExecutionEnabled || !settings.NormalImportExecutionEnabled || !settings.DirectLoadProbeEnabled || !settings.DirectLoadExecutionEnabled {
		t.Fatal("新安装未按正式任务模式初始化", err)
	}
	settings.RealExecutionEnabled, settings.NormalImportExecutionEnabled = false, false
	settings.DirectLoadProbeEnabled, settings.DirectLoadExecutionEnabled = false, false
	body, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "settings.json")
	if err := os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
	reloaded, err := OpenSettings(directory, strings.NewReader(""), io.Discard)
	if err != nil || reloaded.RealExecutionEnabled || reloaded.NormalImportExecutionEnabled || reloaded.DirectLoadProbeEnabled || reloaded.DirectLoadExecutionEnabled {
		t.Fatal("升级覆盖了原部署的停用选择", err)
	}
	if !bytes.Equal(settings.PasswordHash, reloaded.PasswordHash) || !bytes.Equal(settings.PasswordSalt, reloaded.PasswordSalt) {
		t.Fatal("能力配置读取改变了管理员身份")
	}
}

func Test日志保留部署配置兼容默认与边界(t *testing.T) {
	settings := testSettings(t)
	for _, days := range []int{0, 7, 30, 365} {
		settings.LogRetentionDays = days
		if err := validateSettings(settings); err != nil {
			t.Fatal("有效日志保留配置被拒绝", days, err)
		}
	}
	for _, days := range []int{-1, 1, 6, 366} {
		settings.LogRetentionDays = days
		if err := validateSettings(settings); err == nil {
			t.Fatal("非法日志保留配置被接受", days)
		}
	}
}

func TestSettingsRestartPreservesIdentityAndRejectsCorruption(t *testing.T) {
	directory := t.TempDir()
	first, err := OpenSettings(directory, strings.NewReader("https://orch.example.test:8080\nsynthetic-password-1234\n"), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	second, err := OpenSettings(directory, strings.NewReader(""), io.Discard)
	if err != nil || !bytes.Equal(first.PasswordHash, second.PasswordHash) {
		t.Fatal("重启改变管理员身份")
	}
	content, _ := os.ReadFile(filepath.Join(directory, "settings.json"))
	if bytes.Contains(content, []byte("synthetic-password")) {
		t.Fatal("密码不得明文保存")
	}
	os.WriteFile(filepath.Join(directory, "settings.json"), []byte("{}"), 0600)
	if _, err := OpenSettings(directory, strings.NewReader(""), io.Discard); err == nil {
		t.Fatal("损坏配置不能自动重建")
	}
}

func TestBrowserLoginCSRFAndMachineIsolation(t *testing.T) {
	settings := testSettings(t)
	browser, err := NewBrowser(settings)
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	os.WriteFile(filepath.Join(directory, "index.html"), []byte(`<meta name="ob-data-orch-csrf-token" content="local-mvp-csrf-v1">`), 0600)
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	handler, err := browser.Handler(api, directory, directory, directory)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/v1/data-sources", "/ldp_agent-windows-x86_64.zip", "/"} {
		request := httptest.NewRequest("GET", settings.PublicURL+path, nil)
		request.RemoteAddr = "127.0.0.1:12345"
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != 401 && response.Code != 303 {
			t.Fatalf("匿名访问未被拒绝 %s: %d", path, response.Code)
		}
	}
	login := func(password, origin string) *httptest.ResponseRecorder {
		request := httptest.NewRequest("POST", settings.PublicURL+"/login", strings.NewReader(url.Values{"username": {"admin"}, "password": {password}}.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		request.Header.Set("Accept", "application/json")
		request.Header.Set("Origin", origin)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	if login("wrong", settings.PublicURL).Code != 401 {
		t.Fatal("错误密码被接受")
	}
	if login("synthetic-password-1234", "https://other.example.test").Code != 403 {
		t.Fatal("跨来源登录被接受")
	}
	response := login("synthetic-password-1234", settings.PublicURL)
	if response.Code != 303 {
		t.Fatalf("登录失败 %d", response.Code)
	}
	cookies := response.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || !cookies[0].Secure {
		t.Fatal("会话 Cookie 缺少保护")
	}
	request := httptest.NewRequest("POST", settings.PublicURL+"/api/v1/example", nil)
	request.AddCookie(cookies[0])
	request.Header.Set("Origin", settings.PublicURL)
	if _, err := browser.AuthenticateBrowser(request); err != nil {
		t.Fatal(err)
	}
	if _, err := browser.AuthenticateAgent(request); err == nil {
		t.Fatal("浏览器身份不能成为机器身份")
	}
	if browser.ValidateCSRF(request) == nil {
		t.Fatal("缺少 CSRF 未拒绝")
	}
	session, _ := browser.session(request)
	request.Header.Set("X-CSRF-Token", session.csrf)
	if err := browser.ValidateCSRF(request); err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Origin", "https://other.example.test")
	if browser.ValidateCSRF(request) == nil {
		t.Fatal("跨来源写入未拒绝")
	}
	request = httptest.NewRequest("GET", settings.PublicURL+"/nodes", nil)
	request.AddCookie(cookies[0])
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != 200 || !strings.Contains(response.Body.String(), session.csrf) || strings.Contains(response.Body.String(), "local-mvp-csrf-v1") {
		t.Fatal("页面未注入会话令牌")
	}
	second, _ := NewBrowser(settings)
	if _, err := second.AuthenticateBrowser(request); err == nil {
		t.Fatal("重启后旧浏览器会话应失效")
	}
	request = httptest.NewRequest("GET", settings.PublicURL+"/agent/v1/test", nil)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != 204 {
		t.Fatal("机器请求不应被浏览器登录拦截，须交由机器协议认证")
	}
}

// 登录页须自包含；仅显示固定失败提示，不预填或回显账户与口令。
func TestLoginPageSelfContainedAndFailureFeedback(t *testing.T) {
	settings := testSettings(t)
	browser, err := NewBrowser(settings)
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	os.WriteFile(filepath.Join(directory, "index.html"), []byte(`<meta name="ob-data-orch-csrf-token" content="local-mvp-csrf-v1">`), 0600)
	handler, err := browser.Handler(http.NotFoundHandler(), directory, directory, directory)
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest("GET", settings.PublicURL+"/login", nil))
	page := response.Body.String()
	if response.Code != 200 || !strings.Contains(page, "data:image/png;base64,") || !strings.Contains(page, "--ob-color-primary") {
		t.Fatalf("登录页未嵌入标识或 Token：%d", response.Code)
	}
	if strings.Contains(page, `href="/assets/`) || strings.Contains(page, `src="/assets/`) || strings.Contains(page, `role="alert"`) {
		t.Fatal("首次打开登录页不得引用需会话资源或预置错误提示")
	}
	if strings.Contains(page, `value="admin"`) || strings.Contains(page, `value="synthetic-`) {
		t.Fatal("初始登录页不得预填账户或口令")
	}
	// 所有登录图片必须随页面内嵌，避免认证前依赖受保护资源或向外部暴露访问事实。
	for _, image := range regexp.MustCompile(`<img\b[^>]*\bsrc="([^"]+)"`).FindAllStringSubmatch(page, -1) {
		if !strings.HasPrefix(image[1], "data:image/png;base64,") && !strings.HasPrefix(image[1], "data:image/jpeg;base64,") {
			t.Fatal("登录页图片不得引用外部或需会话的资源")
		}
	}
	post := func(form url.Values, origin string) *httptest.ResponseRecorder {
		request := httptest.NewRequest("POST", settings.PublicURL+"/login", strings.NewReader(form.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		request.Header.Set("Origin", origin)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	failed := post(url.Values{"username": {`<script>x</script>`}, "password": {"synthetic-wrong-secret"}}, settings.PublicURL)
	body := failed.Body.String()
	if failed.Code != 401 || !strings.Contains(body, "账户或密码不正确") || !strings.Contains(body, `role="alert"`) || !strings.Contains(body, `aria-invalid="true"`) {
		t.Fatalf("登录失败未给出页面内反馈：%d", failed.Code)
	}
	if strings.Contains(body, "<script>x</script>") || strings.Contains(body, "&lt;script&gt;x&lt;/script&gt;") {
		t.Fatal("失败页面不得回填输入的账户名")
	}
	if strings.Contains(body, "synthetic-wrong-secret") {
		t.Fatal("登录失败页回显了口令")
	}
	if long := post(url.Values{"username": {strings.Repeat("a", 65)}, "password": {"x"}}, settings.PublicURL); strings.Contains(long.Body.String(), `value="admin"`) || strings.Contains(long.Body.String(), strings.Repeat("a", 65)) {
		t.Fatal("超长账户名不得回填或回退为预填管理员")
	}
	if forbidden := post(url.Values{"username": {"admin"}, "password": {"x"}}, "https://other.example.test"); forbidden.Code != 403 || !strings.Contains(forbidden.Body.String(), "请求来源无效") {
		t.Fatalf("跨来源登录未以登录页拒绝：%d", forbidden.Code)
	}
	for range 12 {
		post(url.Values{"username": {"admin"}, "password": {"x"}}, settings.PublicURL)
	}
	if limited := post(url.Values{"username": {"admin"}, "password": {"x"}}, settings.PublicURL); limited.Code != 429 || limited.Header().Get("Retry-After") != "60" || !strings.Contains(limited.Body.String(), "尝试过于频繁") {
		t.Fatalf("频率限制未保持：%d", limited.Code)
	}
}

func TestTLSStableTrustAndHostnameVerification(t *testing.T) {
	directory := t.TempDir()
	first, err := TLSConfig(directory, "https://orch.example.test:8080")
	if err != nil {
		t.Fatal(err)
	}
	second, err := TLSConfig(directory, "https://orch.example.test:8080")
	if err != nil {
		t.Fatal(err)
	}
	a, err := first.GetCertificate(&tls.ClientHelloInfo{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := second.GetCertificate(&tls.ClientHelloInfo{})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a.Certificate[1], b.Certificate[1]) {
		t.Fatal("重启更换了信任根")
	}
	roots := x509.NewCertPool()
	ca, _ := x509.ParseCertificate(a.Certificate[1])
	roots.AddCert(ca)
	if _, err := b.Leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: "orch.example.test"}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: "other.example.test"}); err == nil {
		t.Fatal("错误主机名被接受")
	}
	os.Remove(filepath.Join(directory, "server-trust-key.json"))
	if _, err := TLSConfig(directory, "https://orch.example.test:8080"); err == nil {
		t.Fatal("缺失私钥不能自动替换已有信任")
	}
}
