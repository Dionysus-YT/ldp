package deployment

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"ldp/internal/buildinfo"
	"ldp/internal/credential"
	"ldp/internal/server/httpapi"
	"ldp/internal/server/store"
)

func TestControlPlaneRequiresSessionAndCSRFOnLoopback(t *testing.T) {
	handler := httpapi.NewHandlerWithDependencies(buildinfo.Info{Version: "test"}, newControlPlaneFixture(t))
	request := httptest.NewRequest(http.MethodGet, "/api/v2/data-sources", nil)
	request.RemoteAddr = "127.0.0.1:12000"
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("回环请求缺少会话时状态=%d", response.Code)
	}

	request = httptest.NewRequest(http.MethodPost, "/api/v2/agent-admissions/be868bc2-2b03-48e8-8a0d-d55f80014071:approve", bytes.NewBufferString(`{}`))
	request.RemoteAddr = "127.0.0.1:12000"
	request.AddCookie(testControlPlaneCookie())
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized || !bytes.Contains(response.Body.Bytes(), []byte("CSRF_VALIDATION_FAILED")) {
		t.Fatalf("会话缺少 CSRF 时状态=%d，响应=%s", response.Code, response.Body.String())
	}
}

func TestControlPlaneAllowsAuthenticatedDataSourceCreate(t *testing.T) {
	dependencies := newControlPlaneFixture(t)
	handler := httpapi.NewHandlerWithDependencies(buildinfo.Info{Version: "test"}, dependencies)
	request := httptest.NewRequest(http.MethodPost, "/api/v2/data-sources", bytes.NewBufferString(`{"displayName":"Synthetic Source","environment":"TEST","connectionKind":"ODP","compatibilityMode":"MYSQL","host":"192.0.2.10","port":2881,"clusterName":"synthetic-cluster","tenantName":"synthetic-tenant","username":"synthetic-user","password":"synthetic-password"}`))
	request.RemoteAddr = "127.0.0.1:12000"
	request.AddCookie(testControlPlaneCookie())
	request.Header.Set("Idempotency-Key", "synthetic-local-mvp-create")
	request.Header.Set("X-CSRF-Token", testControlPlaneCSRF)
	response := httptest.NewRecorder()

	handler.ServeHTTP(response, request)

	if response.Code != http.StatusCreated {
		t.Fatalf("服务端 创建数据源状态=%d，响应=%s", response.Code, response.Body.String())
	}
	if bytes.Contains(response.Body.Bytes(), []byte("synthetic-password")) {
		t.Fatal("服务端 创建响应泄露了密码")
	}
}

func TestControlPlaneAllowsDisabledExecutionNodeRegistration(t *testing.T) {
	dependencies := newControlPlaneFixture(t)
	handler := httpapi.NewHandlerWithDependencies(buildinfo.Info{Version: "test"}, dependencies)
	request := httptest.NewRequest(http.MethodPost, pendingURL(t, dependencies), bytes.NewBufferString(`{"displayName":"New node","platform":"WINDOWS_AMD64"}`))
	request.RemoteAddr = "127.0.0.1:12000"
	request.AddCookie(testControlPlaneCookie())
	request.Header.Set("Idempotency-Key", "synthetic-local-mvp-node-create")
	request.Header.Set("X-CSRF-Token", testControlPlaneCSRF)
	response := httptest.NewRecorder()

	handler.ServeHTTP(response, request)

	if response.Code != http.StatusCreated || !bytes.Contains(response.Body.Bytes(), []byte(`"managementState":"DISABLED"`)) {
		t.Fatalf("服务端 创建节点状态=%d，响应=%s", response.Code, response.Body.String())
	}
	listRequest := httptest.NewRequest(http.MethodGet, "/api/v2/execution-nodes", nil)
	listRequest.RemoteAddr = "127.0.0.1:12000"
	listRequest.AddCookie(testControlPlaneCookie())
	listResponse := httptest.NewRecorder()
	handler.ServeHTTP(listResponse, listRequest)
	if listResponse.Code != http.StatusOK || !bytes.Contains(listResponse.Body.Bytes(), []byte(`"acceptsNewTasks":false`)) {
		t.Fatalf("服务端 节点列表状态=%d，响应=%s", listResponse.Code, listResponse.Body.String())
	}
}

func TestControlPlaneConnectionTestFailsClosedWithoutAgent(t *testing.T) {
	dependencies := newControlPlaneFixture(t)
	handler := httpapi.NewHandlerWithDependencies(buildinfo.Info{Version: "test"}, dependencies)
	dataSourceCreate := httptest.NewRequest(http.MethodPost, "/api/v2/data-sources", bytes.NewBufferString(`{"displayName":"Synthetic Source","environment":"TEST","connectionKind":"ODP","compatibilityMode":"MYSQL","host":"192.0.2.10","port":2881,"clusterName":"synthetic-cluster","tenantName":"synthetic-tenant","username":"synthetic-user","password":"synthetic-password"}`))
	dataSourceCreate.RemoteAddr = "127.0.0.1:12000"
	dataSourceCreate.AddCookie(testControlPlaneCookie())
	dataSourceCreate.Header.Set("Idempotency-Key", "synthetic-local-mvp-source-create")
	dataSourceCreate.Header.Set("X-CSRF-Token", testControlPlaneCSRF)
	dataSourceResponse := httptest.NewRecorder()
	handler.ServeHTTP(dataSourceResponse, dataSourceCreate)
	if dataSourceResponse.Code != http.StatusCreated {
		t.Fatalf("服务端 创建数据源状态=%d，响应=%s", dataSourceResponse.Code, dataSourceResponse.Body.String())
	}
	var createdDataSource struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(dataSourceResponse.Body).Decode(&createdDataSource); err != nil || createdDataSource.ID == "" {
		t.Fatalf("服务端 数据源创建响应无效: %#v, %v", createdDataSource, err)
	}

	nodeCreate := httptest.NewRequest(http.MethodPost, pendingURL(t, dependencies), bytes.NewBufferString(`{"displayName":"New node","platform":"WINDOWS_AMD64"}`))
	nodeCreate.RemoteAddr = "127.0.0.1:12000"
	nodeCreate.AddCookie(testControlPlaneCookie())
	nodeCreate.Header.Set("Idempotency-Key", "synthetic-local-mvp-node-create")
	nodeCreate.Header.Set("X-CSRF-Token", testControlPlaneCSRF)
	nodeResponse := httptest.NewRecorder()
	handler.ServeHTTP(nodeResponse, nodeCreate)
	if nodeResponse.Code != http.StatusCreated {
		t.Fatalf("服务端 创建节点状态=%d，响应=%s", nodeResponse.Code, nodeResponse.Body.String())
	}
	var createdNode struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(nodeResponse.Body).Decode(&createdNode); err != nil || createdNode.ID == "" {
		t.Fatalf("服务端 节点创建响应无效: %#v, %v", createdNode, err)
	}

	request := httptest.NewRequest(http.MethodPost, "/api/v2/data-sources/"+createdDataSource.ID+":test-connection", bytes.NewBufferString(`{"nodeId":"`+createdNode.ID+`"}`))
	request.RemoteAddr = "127.0.0.1:12000"
	request.AddCookie(testControlPlaneCookie())
	request.Header.Set("X-CSRF-Token", testControlPlaneCSRF)
	request.Header.Set("Idempotency-Key", "synthetic-local-mvp-connection-test")
	request.Header.Set("If-Match", `"rev-1"`)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusUnprocessableEntity || !bytes.Contains(response.Body.Bytes(), []byte("AGENT_CONNECTION_TEST_NODE_UNAVAILABLE")) || bytes.Contains(response.Body.Bytes(), []byte("SUCCEEDED")) {
		t.Fatalf("服务端 无 Agent 连接测试响应=%d，响应=%s", response.Code, response.Body.String())
	}
}

// TestDependenciesConfigureExportDraft 验证服务端 的草稿入口不会因装配遗漏而退化为 503。
func TestDependenciesConfigureExportDraft(t *testing.T) {
	dependencies := newControlPlaneFixture(t)

	if dependencies.Drafts == nil || dependencies.Nodes == nil || dependencies.Generator == nil || dependencies.Prechecks == nil || dependencies.AgentPrechecks == nil || dependencies.PrecheckSecrets == nil || dependencies.PrecheckTTL <= 0 {
		t.Fatal("服务端 未完整装配导出草稿和预检查依赖")
	}
	if _, err := dependencies.Nodes.GetExecutionNodeFact(context.Background(), "missing-node"); err == nil {
		t.Fatal("缺失节点不应被适配为导出草稿节点事实")
	}
}

// TestControlPlaneExportDraftPassesDependencyBoundary 验证草稿请求会进入业务校验，不因本机装配遗漏返回 503。
func TestControlPlaneExportDraftPassesDependencyBoundary(t *testing.T) {
	dependencies := newControlPlaneFixture(t)
	handler := httpapi.NewHandlerWithDependencies(buildinfo.Info{Version: "test"}, dependencies)
	request := httptest.NewRequest(http.MethodPost, "/api/v2/task-drafts/export", bytes.NewBufferString(`{"dataSourceId":"missing-source","nodeId":"missing-node","database":"synthetic_db","table":"synthetic_table","format":"CSV","filePath":"E:\\tmp\\ob-data-orch-export"}`))
	request.RemoteAddr = "127.0.0.1:12000"
	request.AddCookie(testControlPlaneCookie())
	request.Header.Set("Idempotency-Key", "local-mvp-export-draft-dependency")
	request.Header.Set("X-CSRF-Token", testControlPlaneCSRF)
	response := httptest.NewRecorder()

	handler.ServeHTTP(response, request)

	if response.Code != http.StatusNotFound || bytes.Contains(response.Body.Bytes(), []byte("API_DEPENDENCY_NOT_CONFIGURED")) {
		t.Fatalf("服务端 草稿依赖边界响应=%d，响应=%s", response.Code, response.Body.String())
	}
}

// TestDependenciesConfigureStorageCredentials 验证服务端 已装配对象存储凭据管理（EX-I6 存储凭据槽位），
// 避免 EX-V1 存储验证链路因装配遗漏退化为 503 API_DEPENDENCY_NOT_CONFIGURED。
func TestDependenciesConfigureStorageCredentials(t *testing.T) {
	dependencies := newControlPlaneFixture(t)

	if dependencies.StorageCredentials == nil {
		t.Fatal("服务端 未装配对象存储凭据管理")
	}
	handler := httpapi.NewHandlerWithDependencies(buildinfo.Info{Version: "test"}, dependencies)
	request := httptest.NewRequest(http.MethodGet, "/api/v2/storage-credentials", nil)
	request.RemoteAddr = "127.0.0.1:12000"
	request.AddCookie(testControlPlaneCookie())
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || bytes.Contains(response.Body.Bytes(), []byte("API_DEPENDENCY_NOT_CONFIGURED")) {
		t.Fatalf("服务端 存储凭据列表响应=%d，响应=%s", response.Code, response.Body.String())
	}
}

const testControlPlaneCSRF = "synthetic-control-plane-csrf"

func testControlPlaneCookie() *http.Cookie {
	return &http.Cookie{Name: sessionCookie, Value: "synthetic-control-plane-session"}
}

// newControlPlaneFixture 使用正式装配，浏览器会话只在测试进程内建立。
func newControlPlaneFixture(t *testing.T) httpapi.Dependencies {
	t.Helper()
	ctx := context.Background()
	database, err := store.Open(ctx, filepath.Join(t.TempDir(), "control-plane.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	now := time.Now().UTC()
	if err := database.EnsureAuthSubject(ctx, store.AuthSubject{
		SubjectID: SubjectID, ExternalSubject: SubjectID, DisplayName: "合成管理员",
		AccountStatus: "ACTIVE", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := database.BootstrapPermissionOwner(ctx, SubjectID, now); err != nil {
		t.Fatal(err)
	}
	keyring, err := credential.NewKeyring(map[string][]byte{CredentialKeyID: bytes.Repeat([]byte{7}, 32)})
	if err != nil {
		t.Fatal(err)
	}
	settings := testSettings(t)
	browser, err := NewBrowser(settings)
	if err != nil {
		t.Fatal(err)
	}
	browser.sessions[testControlPlaneCookie().Value] = browserSession{csrf: testControlPlaneCSRF, expires: now.Add(time.Hour)}
	dependencies, err := ServerDependencies(database, keyring, browser, settings, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dependencies
}

func pendingURL(t *testing.T, d httpapi.Dependencies) string {
	t.Helper()
	ctx := context.Background()
	_, err := d.AgentProtocol.ApplyAdmission(ctx, store.AdmissionRequest{AgentID: "be868bc2-2b03-48e8-8a0d-d55f80014071", Hostname: "host", Platform: "WINDOWS_AMD64", ProtocolVersion: "agent-v2", SourceIP: "127.0.0.1", Digest: bytes.Repeat([]byte{3}, 32), Now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	items, err := d.AgentProtocol.PendingAdmissions(ctx, time.Now())
	if err != nil || len(items) != 1 {
		t.Fatal(err)
	}
	return "/api/v2/agent-admissions/" + items[0].ID + ":approve"
}
