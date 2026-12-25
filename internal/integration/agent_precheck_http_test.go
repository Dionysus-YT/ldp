package integration

import (
	"context"
	"database/sql"

	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"ldp/internal/agent/agentwire"
	"ldp/internal/agent/precheckworker"
	"ldp/internal/agentpreflight"
	"ldp/internal/buildinfo"
	"ldp/internal/commandgen"
	"ldp/internal/credential"
	"ldp/internal/server/httpapi"
	"ldp/internal/server/identity"
)

// TestAuthenticatedPrecheckOverHTTP 覆盖 G2 受认证 Agent 的固定预检查闭环。
// 该测试只使用临时 SQLite、合成机器凭据与固定检查报告，不连接 ODP、不解析真实数据库密码且不启动工具。
func TestAuthenticatedPrecheckOverHTTP(t *testing.T) {
	t.Run("ODP", func(t *testing.T) { testAuthenticatedPrecheckOverHTTP(t, false) })
	t.Run("OBServer", func(t *testing.T) { testAuthenticatedPrecheckOverHTTP(t, true) })
}

func testAuthenticatedPrecheckOverHTTP(t *testing.T, direct bool) {
	metadata, databasePath := openSyntheticStore(t)
	seedSyntheticMetadata(t, databasePath)
	expectedUser := "synthetic-user@synthetic-tenant#synthetic-cluster"
	if direct {
		db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(databasePath))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec("UPDATE data_sources SET connection_kind='OBSERVER_DIRECT', cluster_name='' WHERE data_source_id='source-1'"); err != nil {
			t.Fatal(err)
		}
		expectedUser = "synthetic-user@synthetic-tenant"
	}
	generator, err := commandgen.NewDefault()
	if err != nil {
		t.Fatalf("NewDefault() error = %v", err)
	}
	handler := httpapi.NewHandlerWithDependencies(buildinfo.Info{Version: "synthetic-test"}, httpapi.Dependencies{
		Identity:        authenticatedPrecheckBrowserIdentity{},
		Authorizer:      authenticatedPrecheckAuthorizer{},
		Roles:           authenticatedPrecheckAuthorizer{},
		DataSources:     metadata,
		CredentialRefs:  metadata,
		Drafts:          metadata,
		Prechecks:       metadata,
		AgentProtocol:   metadata,
		AgentPrechecks:  metadata,
		PrecheckSecrets: metadata,
		Decryptor:       authenticatedPrecheckSyntheticDecryptor{},
		Nodes:           integrationNodeReader{},
		Generator:       generator,
		PrecheckTTL:     2 * time.Minute,

		HeartbeatTTL: 2 * time.Minute,
		CSRF:         integrationCSRF{},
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
	if err := state.EnsureEnrollment(context.Background()); !errors.Is(err, agentwire.ErrEnrollmentPending) {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(databasePath))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE agents SET status='REPLACED' WHERE node_id='node-1'; UPDATE agent_admissions SET node_id='node-1',status='APPROVED'; INSERT INTO agents(agent_id,node_id,credential_digest,credential_revision,status,protocol_version,capacity_total,capacity_used,facts_revision,created_at,environment_inspection_authorized) SELECT agent_id,node_id,credential_digest,1,'ACTIVE',protocol_version,1,0,0,?,1 FROM agent_admissions`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if err := state.EnsureEnrollment(context.Background()); err != nil {
		t.Fatalf("EnsureEnrollment() error = %v", err)
	}
	now := time.Now().UTC()
	heartbeat, err := state.SendHeartbeat(context.Background(), agentwire.Heartbeat{
		BootID: "precheck-http-boot",
		SentAt: now,
		Facts: agentwire.EnvironmentFacts{
			OperatingSystem: "WINDOWS", Architecture: "AMD64", AgentVersion: "synthetic-agent-v2",
			ObservedAt: now, CapacityTotal: 1, CapacityUsed: 0,
			MemoryTotalBytes: 16 << 30, MemoryAvailableBytes: 12 << 30,
		},
	})
	if err != nil || heartbeat.FactsRevision != 1 {
		t.Fatalf("SendHeartbeat() = %#v, %v", heartbeat, err)
	}

	draftID := requestID(t, handler, http.MethodPost, "/api/v2/task-drafts/export", `{"dataSourceId":"source-1","nodeId":"node-1","database":"synthetic_db","table":"synthetic_table","format":"CSV","filePath":"/E:/workespace/ob-data-orch/tmp/synthetic-output"}`, map[string]string{"Idempotency-Key": "authenticated-precheck-draft-key"}, http.StatusCreated)
	precheckID := requestID(t, handler, http.MethodPost, "/api/v2/task-drafts/export/"+draftID+":precheck", "", map[string]string{"If-Match": `"rev-1"`, "Idempotency-Key": "authenticated-precheck-create-key"}, http.StatusAccepted)

	var probe *authenticatedPrecheckSyntheticProbe
	worker := &precheckworker.Worker{
		Protocol: state,
		ProbeFactory: func(resolver precheckworker.SecretResolver) agentpreflight.Probe {
			probe = &authenticatedPrecheckSyntheticProbe{resolver: resolver, expectedUser: expectedUser}
			return probe
		},
		Clock:         func() time.Time { return time.Now().UTC() },
		BootID:        "precheck-http-boot",
		LocalPlatform: commandgen.PlatformWindowsAMD64,
	}
	outcome, found, err := worker.RunNext(context.Background())
	if err != nil || !found || outcome.State != agentwire.PrecheckSucceeded || !outcome.Report.Succeeded {
		t.Fatalf("Worker.RunNext() = %#v, %t, %v", outcome, found, err)
	}
	if probe == nil || !probe.resolvedSlot || len(probe.checks) != len(agentpreflight.FixedChecks()) {
		t.Fatalf("Worker synthetic probe = %#v", probe)
	}
	expectedProbeChecks := []agentpreflight.CheckID{
		agentpreflight.CheckToolEnvironment,
		agentpreflight.CheckNodeResource,
		agentpreflight.CheckOutputPath,
		agentpreflight.CheckOutputEmpty,
		agentpreflight.CheckAvailableSpace,
		agentpreflight.CheckDatabaseConnectivity,
		agentpreflight.CheckObjectAccess,
	}
	for index, check := range expectedProbeChecks {
		if probe.checks[index] != check {
			t.Fatalf("precheck probe order %d = %q, want %q", index, probe.checks[index], check)
		}
	}
	for index, check := range agentpreflight.FixedChecks() {
		if outcome.Report.Results[index].Check != check || outcome.Report.Results[index].Status != agentpreflight.StatusPassed {
			t.Fatalf("fixed precheck result %d = %#v", index, outcome.Report.Results[index])
		}
	}
	run, err := metadata.GetPrecheckRun(context.Background(), precheckID)
	machine, identityErr := state.AgentIdentity()
	if err != nil || identityErr != nil || run.Status != "SUCCEEDED" || run.IntegrityStatus != "COMPLETE" || run.BindingDigest == "" || run.BindingAgentID != machine.AgentID || run.NodeFactsRevision != heartbeat.FactsRevision {
		t.Fatalf("GetPrecheckRun() = %#v, %v", run, err)
	}
	assertCount(t, databasePath, "SELECT COUNT(*) FROM agent_precheck_secret_resolution_receipts WHERE status = 'RESOLVED'", 1)
}

// authenticatedPrecheckSyntheticDecryptor 仅为 HTTP 合成链路提供不可用于真实连接的短时占位字节。
// 测试仍经过服务端的权限复验、槽位回执和响应绑定，且不会读取真实密文或凭据。
type authenticatedPrecheckSyntheticDecryptor struct{}

func (authenticatedPrecheckSyntheticDecryptor) Decrypt(credential.Envelope) ([]byte, error) {
	return []byte("synthetic-placeholder"), nil
}

// authenticatedPrecheckSyntheticProbe 消费一次数据库槽位并返回当前完整合成报告。
// 它不调用 JDBC、文件系统或工具进程，因此 HTTP 测试不把合成成功表述为真实环境验证。
type authenticatedPrecheckSyntheticProbe struct {
	resolver     precheckworker.SecretResolver
	expectedUser string
	checks       []agentpreflight.CheckID
	resolvedSlot bool
}

func (p *authenticatedPrecheckSyntheticProbe) Probe(ctx context.Context, check agentpreflight.CheckID, request agentpreflight.Request) (agentpreflight.Result, error) {
	p.checks = append(p.checks, check)
	if check == agentpreflight.CheckDatabaseConnectivity {
		connection, err := p.resolver.ResolveDatabaseConnection(ctx, request.Binding)
		if err != nil {
			return agentpreflight.Result{}, err
		}
		defer credential.Zero(connection.Username)
		defer credential.Zero(connection.Password)
		if connection.Port < 1 || string(connection.Username) != p.expectedUser || len(connection.Password) == 0 {
			return agentpreflight.Result{}, errors.New("合成数据库槽位无效")
		}
		p.resolvedSlot = true
		return agentpreflight.Result{Check: check, Status: agentpreflight.StatusPassed, EvidenceCode: "DATABASE_CONNECTED"}, nil
	}
	switch check {
	case agentpreflight.CheckNodeResource:
		if request.ResourceRequirement == nil {
			return agentpreflight.Result{Check: check, Status: agentpreflight.StatusUnknown, EvidenceCode: "NODE_RESOURCE_UNAVAILABLE"}, nil
		}
		ready, known := request.ResourceRequirement.Qualification()
		if !known || !ready {
			return agentpreflight.Result{}, agentpreflight.ErrInvalidRequest
		}
		return agentpreflight.Result{Check: check, Status: agentpreflight.StatusPassed, EvidenceCode: "NODE_RESOURCE_READY"}, nil
	case agentpreflight.CheckObjectAccess:
		return agentpreflight.Result{Check: check, Status: agentpreflight.StatusPassed, EvidenceCode: "OBJECT_ACCESSIBLE"}, nil
	case agentpreflight.CheckToolEnvironment, agentpreflight.CheckOutputPath, agentpreflight.CheckOutputEmpty, agentpreflight.CheckAvailableSpace:
		return agentpreflight.Result{Check: check, Status: agentpreflight.StatusPassed, EvidenceCode: "SYNTHETIC_OK"}, nil
	default:
		return agentpreflight.Result{}, agentpreflight.ErrInvalidRequest
	}
}

type authenticatedPrecheckBrowserIdentity struct{}

func (authenticatedPrecheckBrowserIdentity) AuthenticateBrowser(*http.Request) (identity.Principal, error) {
	return identity.Principal{Type: identity.BrowserPrincipal, ID: "subject-1"}, nil
}

func (authenticatedPrecheckBrowserIdentity) AuthenticateAgent(*http.Request) (identity.Principal, error) {
	return identity.Principal{}, identity.ErrUnauthenticated
}

type authenticatedPrecheckAuthorizer struct{}

func (authenticatedPrecheckAuthorizer) Authorize(_ context.Context, principal identity.Principal, scope identity.Scope, objectID string) error {
	if principal.Type != identity.BrowserPrincipal || principal.ID != "subject-1" {
		return errors.New("synthetic authorization denied")
	}
	if ((scope == identity.ScopeDataSourceRead || scope == identity.ScopeDataSourceUse) && objectID == "source-1") ||
		((scope == identity.ScopeNodeUse || scope == identity.ScopeNodeManage) && objectID == "node-1") {
		return nil
	}
	return errors.New("synthetic authorization denied")
}

func (authenticatedPrecheckAuthorizer) AuthorizeRole(_ context.Context, principal identity.Principal, role identity.Role) error {
	if principal.Type == identity.BrowserPrincipal && principal.ID == "subject-1" && role == identity.RoleNodeAdmin {
		return nil
	}
	return errors.New("synthetic role denied")
}
