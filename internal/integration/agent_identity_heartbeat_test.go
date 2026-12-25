package integration

import (
	"context"

	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"ldp/internal/agent/agentwire"
	"ldp/internal/buildinfo"
	"ldp/internal/server/httpapi"
	"ldp/internal/server/identity"
	"ldp/internal/server/store"
)

// TestAgentEnrollmentAndHeartbeatOverHTTP 只验证 G2 合成关联与环境事实链路。
// 测试服务器不连接数据库目标、不解析真实凭据，也不允许领取或启动任务。
func TestAgentEnrollmentAndHeartbeatOverHTTP(t *testing.T) {
	metadata, _ := openSyntheticStore(t)
	ctx := context.Background()
	operatingSystem, architecture := strings.ToUpper(runtime.GOOS), strings.ToUpper(runtime.GOARCH)
	platform := operatingSystem + "_" + architecture
	toolHome, javaPath, allowedRoot, updatedToolHome := "/synthetic/ob-loader-dumper", "/synthetic/java8/bin/java", "/synthetic/exports", "/synthetic/updated-tool"
	// Agent 以本机路径语义验证配置；合成节点、心跳和后续配置更新必须绑定同一受支持平台。
	switch platform {
	case "WINDOWS_AMD64":
		toolHome, javaPath, allowedRoot, updatedToolHome = `E:\synthetic\ob-loader-dumper`, `C:\synthetic\java8\bin\java.exe`, `E:\synthetic\exports`, `E:\synthetic\updated-tool`
	case "LINUX_AMD64", "LINUX_ARM64":
	default:
		t.Fatalf("HTTP 关联集成夹具不支持运行平台 %s", platform)
	}
	if err := metadata.EnsureAuthSubject(ctx, store.AuthSubject{
		SubjectID: "node-admin", ExternalSubject: "synthetic-node-admin", DisplayName: "Synthetic Node Admin", AccountStatus: "ACTIVE",
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("EnsureAuthSubject() error = %v", err)
	}
	handler := httpapi.NewHandlerWithDependencies(buildinfo.Info{Version: "synthetic-test"}, httpapi.Dependencies{
		Identity: agentWireBrowserIdentity{}, Authorizer: agentWireNodeAuthorizer{}, AgentProtocol: metadata,
		CSRF: agentWireCSRF{}, HeartbeatTTL: 2 * time.Minute,
	})
	server := httptest.NewServer(handler)
	defer server.Close()

	state, err := agentwire.OpenStateStore(filepath.Join(t.TempDir(), "agent-security"))
	if err != nil {
		t.Fatalf("OpenStateStore() error = %v", err)
	}
	if err := state.PrepareEnrollment(agentwire.EnrollmentConfig{ServerURL: server.URL}); err != nil {
		t.Fatalf("PrepareEnrollment() error = %v", err)
	}
	if err := state.EnsureEnrollment(ctx); !errors.Is(err, agentwire.ErrEnrollmentPending) {
		t.Fatal(err)
	}
	items, err := metadata.PendingAdmissions(ctx, time.Now())
	if err != nil || len(items) != 1 {
		t.Fatal(err)
	}
	if _, err := metadata.CreateExecutionNode(ctx, store.ExecutionNodeCreate{
		AdmissionID: items[0].ID, NodeID: "node-agent-http", CreatorSubjectID: "node-admin", DisplayName: "Synthetic HTTP Node", NormalizedName: "synthetic http node",
		Platform: platform, ToolHome: toolHome, JavaPath: javaPath, AllowedRoots: []string{allowedRoot}, RequestID: "node-agent-http-create",
		IdempotencyKey: "node-agent-http-create-idempotency", RequestDigest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateExecutionNode() error = %v", err)
	}

	if err := state.EnsureEnrollment(ctx); err != nil {
		t.Fatalf("EnsureEnrollment() error = %v", err)
	}
	now := time.Now().UTC()
	result, err := state.SendHeartbeat(ctx, agentwire.Heartbeat{
		BootID: "synthetic-http-boot", SentAt: now,
		Facts: agentwire.EnvironmentFacts{OperatingSystem: operatingSystem, Architecture: architecture, AgentVersion: "synthetic-agent-v2", ObservedAt: now, CapacityTotal: 1, CapacityUsed: 0},
	})
	if err != nil || result.FactsRevision != 1 {
		t.Fatalf("SendHeartbeat() = %#v, %v", result, err)
	}
	node, err := metadata.GetExecutionNode(ctx, "node-agent-http")
	if err != nil || node.Agent == nil || node.Agent.AgentID == "" || node.Agent.FactsRevision != 1 || node.Agent.BootID != "synthetic-http-boot" ||
		node.Agent.EnvironmentFacts.OperatingSystem != operatingSystem || node.Agent.EnvironmentFacts.Architecture != architecture || node.Agent.EnvironmentFacts.AgentVersion != "synthetic-agent-v2" || !node.Agent.EnvironmentFacts.ObservedAt.Equal(now) ||
		node.Agent.EnvironmentFacts.CPUUsagePercent != nil || node.Agent.EnvironmentFacts.MemoryUsagePercent != nil || len(node.Agent.EnvironmentFacts.DataRootUsages) != 0 {
		t.Fatalf("GetExecutionNode() = %#v, %v", node, err)
	}
	original, err := state.AgentIdentity()
	if err != nil {
		t.Fatal(err)
	}
	configuration, err := state.RuntimeConfiguration()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := metadata.UpdateExecutionNode(ctx, store.ExecutionNodeUpdate{NodeID: node.NodeID, ActorSubjectID: "node-admin", ExpectedRevision: node.Revision, DisplayName: node.DisplayName, NormalizedName: "synthetic http node", Platform: node.Platform, AllowedRoots: node.AllowedRoots, ToolHome: updatedToolHome, JavaPath: node.JavaPath, RequestID: "configuration-update", UpdatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	release, ok := state.TryHoldRuntimeConfiguration()
	if !ok {
		t.Fatal("配置尚未同步时未取得执行读锁")
	}
	if err := state.SyncRuntimeConfiguration(ctx); err != nil {
		release()
		t.Fatal(err)
	}
	frozen, err := state.RuntimeConfiguration()
	release()
	if err != nil || frozen.Digest != configuration.Digest {
		t.Fatal("运行期间配置改变")
	}
	if err := state.SyncRuntimeConfiguration(ctx); err != nil {
		t.Fatal(err)
	}
	updated, err := state.RuntimeConfiguration()
	if err != nil || updated.ToolHome != updatedToolHome || updated.Digest == configuration.Digest {
		t.Fatal("空闲后配置未应用")
	}
	current, err := state.AgentIdentity()
	if err != nil || current != original {
		t.Fatal("配置同步改变机器身份")
	}
	anonymous, err := http.NewRequest("POST", server.URL+"/agent/v2/runtime-configuration:sync", strings.NewReader(`{"protocolVersion":"agent-v2"}`))
	if err != nil {
		t.Fatal(err)
	}
	denied, err := server.Client().Do(anonymous)
	if err != nil {
		t.Fatal(err)
	}
	denied.Body.Close()
	if denied.StatusCode != 401 {
		t.Fatal("匿名配置同步未被拒绝")
	}

}

type agentWireBrowserIdentity struct{}

func (agentWireBrowserIdentity) AuthenticateBrowser(*http.Request) (identity.Principal, error) {
	return identity.Principal{Type: identity.BrowserPrincipal, ID: "node-admin"}, nil
}

func (agentWireBrowserIdentity) AuthenticateAgent(*http.Request) (identity.Principal, error) {
	return identity.Principal{}, identity.ErrUnauthenticated
}

type agentWireNodeAuthorizer struct{}

func (agentWireNodeAuthorizer) Authorize(_ context.Context, principal identity.Principal, scope identity.Scope, objectID string) error {
	if principal.Type == identity.BrowserPrincipal && principal.ID == "node-admin" && scope == identity.ScopeNodeManage && objectID == "node-agent-http" {
		return nil
	}
	return errors.New("synthetic node authorization denied")
}

type agentWireCSRF struct{}

func (agentWireCSRF) ValidateCSRF(request *http.Request) error {
	if request.Header.Get("X-CSRF-Token") != "synthetic-csrf" {
		return errors.New("synthetic CSRF rejected")
	}
	return nil
}
