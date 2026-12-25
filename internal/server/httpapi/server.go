package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"ldp/internal/buildinfo"
	"ldp/internal/identifier"
	"ldp/internal/logretention"
	"ldp/internal/logstream"
	"ldp/internal/server/auditquery"
	"ldp/internal/server/identity"
	"ldp/internal/server/logquery"
)

// Server 处理浏览器请求与服务状态，机器入口另行装配。
type Server struct {
	build                buildinfo.Info
	provider             identity.Provider
	authorizer           identity.Authorizer
	roles                identity.RoleAuthorizer
	dataSource           DataSourceReader
	creator              DataSourceCreator
	stateChanger         DataSourceStateChanger
	deleter              DataSourceDeleter
	connectionTests      DataSourceConnectionTestStore
	updater              DataSourceUpdater
	credentials          DataSourceCredentialReferenceReader
	drafts               ExportDraftStore
	prechecks            ExportPrecheckStore
	tasks                TaskStore
	overview             OverviewReader
	permissions          PermissionStore
	logRetention         *logretention.Service
	schedulingPolicy     SchedulingPolicyStore
	schedulingTiming     SchedulingTimingStore
	schedulingCandidates SchedulingCandidateStore
	securityPolicy       SecurityPolicyReader
	toolCompatibility    ToolCompatibilityReader
	logQuery             *logquery.Service
	auditQuery           *auditquery.Service
	cancellations        TaskCancellationStore
	logs                 *logstream.PersistentStore
	nodes                ExecutionNodeReader
	nodeManagement       ExecutionNodeManagementStore
	nodeEnvironment      ExecutionNodeEnvironmentStore
	nodeDeleter          ExecutionNodeDeleter
	nodeCandidates       ExecutionNodeCandidateReader
	agentProtocol        AgentProtocolStore
	agentPrechecks       AgentPrecheckStore
	generator            ExportCommandGenerator
	// generalGenerator 服务泛化能力切片（full-csv/ddl/ddl-csv）；缺失时泛化请求失败关闭。
	generalGenerator ExportCommandGenerator
	// 普通导入只复用平台生命周期，使用独立配置存储入口、参数目录与预检查。
	directLoads           DirectLoadDraftStore
	directLoadGenerator   DirectLoadCommandGenerator
	normalImports         NormalImportDraftStore
	normalImportGenerator NormalImportCommandGenerator
	precheckTTL           time.Duration
	connectionTestTTL     time.Duration

	heartbeatTTL       time.Duration
	encryptor          CredentialEncryptor
	storageCredentials StorageCredentialStore
	templates          ExportTemplateStore
	csrf               CSRFValidator
	keyID              string
	requestIDGenerator func() (string, error)
}

// Dependencies 向 HTTP 装配注入认证、授权及领域端口，不提供运行时认证绕过；关键依赖缺失时失败关闭。
type Dependencies struct {
	// Logger 由运行入口提供，仅记录当前请求的安全诊断。
	Logger          *slog.Logger
	Identity        identity.Provider
	Authorizer      identity.Authorizer
	Roles           identity.RoleAuthorizer
	DataSources     DataSourceReader
	Creator         DataSourceCreator
	StateChanger    DataSourceStateChanger
	Deleter         DataSourceDeleter
	ConnectionTests DataSourceConnectionTestStore
	Updater         DataSourceUpdater
	CredentialRefs  DataSourceCredentialReferenceReader
	Drafts          ExportDraftStore
	Prechecks       ExportPrecheckStore
	Tasks           TaskStore
	// Overview 只提供首页只读聚合，不授予任何任务执行或节点操作权限。
	Overview OverviewReader
	// AccessControl 只管理已认证主体的授权，不创建认证账号或改变会话。
	AccessControl PermissionStore
	// LogRetention 是浏览器与普通日志清理器共用的实际策略所有者。
	LogRetention *logretention.Service
	// SchedulingPolicy 在领取使用的同一 SQLite 边界内保存实际并发约束。
	SchedulingPolicy SchedulingPolicyStore
	// SchedulingTiming 提供时间设置事务与各资格读取共用的实际心跳阈值。
	SchedulingTiming SchedulingTimingStore
	// SchedulingCandidates 保存候选顺序；只改变任务选择列表，不自动分配节点。
	SchedulingCandidates SchedulingCandidateStore
	// SecurityPolicy 只提供当前进程的非秘密安全状态，不包含写入或密钥材料。
	SecurityPolicy SecurityPolicyReader
	// ToolCompatibility 提供实际内置工具目录，不接收发布或节点安装操作。
	ToolCompatibility ToolCompatibilityReader
	// LogQuery 仅提供授权内的持久任务日志查询，不使用内存投影代替分段证据。
	LogQuery *logquery.Service
	// AuditQuery 只提供显式审计能力下的结构化安全投影。
	AuditQuery    *auditquery.Service
	Cancellations TaskCancellationStore
	Executions    AuthenticatedAgentExecutionStore
	// PersistentLogs 保存已二次脱敏并 fsync 的任务日志段。
	PersistentLogs         *logstream.PersistentStore
	Nodes                  ExecutionNodeReader
	NodeManagement         ExecutionNodeManagementStore
	NodeEnvironment        ExecutionNodeEnvironmentStore
	NodeDeleter            ExecutionNodeDeleter
	NodeCandidates         ExecutionNodeCandidateReader
	AgentProtocol          AgentProtocolStore
	AgentEnvironmentChecks AgentExecutionNodeEnvironmentCheckStore
	AgentPrechecks         AgentPrecheckStore
	PrecheckSecrets        AgentPrecheckSecretStore
	AgentConnectionTests   AgentDataSourceConnectionTestStore
	ConnectionTestSecrets  AgentDataSourceConnectionTestSecretStore
	// StorageCredentials 是对象存储凭据（EX-I6 存储凭据槽位）的持久化边界。
	StorageCredentials StorageCredentialStore
	// Templates 是已接入两类任务的配置模板持久化边界，历史导出端口名称保持兼容。
	Templates ExportTemplateStore
	Generator ExportCommandGenerator
	// GeneralizedGenerator 服务 EX-I2 起的泛化能力切片；缺失时泛化请求失败关闭，冻结单表 CSV 不受影响。
	GeneralizedGenerator ExportCommandGenerator
	// NormalImportDrafts 与 NormalImportGenerator 不从导出能力隐式推导。
	// DirectLoadDrafts 与 DirectLoadGenerator 只用于独立旁路草稿和命令，不授予真实执行。
	DirectLoadDrafts      DirectLoadDraftStore
	DirectLoadGenerator   DirectLoadCommandGenerator
	NormalImportDrafts    NormalImportDraftStore
	NormalImportGenerator NormalImportCommandGenerator
	PrecheckTTL           time.Duration
	ConnectionTestTTL     time.Duration

	HeartbeatTTL    time.Duration
	Encryptor       CredentialEncryptor
	Decryptor       CredentialDecryptor
	CSRF            CSRFValidator
	CredentialKeyID string
	// RequestIDGenerator 仅供合成测试注入熵源故障；生产为 nil 时固定使用安全 UUIDv4 生成器。
	RequestIDGenerator func() (string, error)
}

func NewHandler(build buildinfo.Info) http.Handler {
	return NewHandlerWithDependencies(build, Dependencies{})
}

// NewHandlerWithIdentity exists for integration tests and future deployment
// adapters. Passing nil is the production default until a real identity source
// is selected and configured.
func NewHandlerWithIdentity(build buildinfo.Info, provider identity.Provider) http.Handler {
	return NewHandlerWithDependencies(build, Dependencies{Identity: provider})
}

// NewHandlerWithDependencies 用于正式组合根和隔离集成测试，单独提供身份源不会授予对象访问权。
func NewHandlerWithDependencies(build buildinfo.Info, dependencies Dependencies) http.Handler {
	requestIDGenerator := dependencies.RequestIDGenerator
	if requestIDGenerator == nil {
		requestIDGenerator = identifier.NewUUIDV4
	}
	server := &Server{
		build:             build,
		provider:          dependencies.Identity,
		authorizer:        dependencies.Authorizer,
		roles:             dependencies.Roles,
		dataSource:        dependencies.DataSources,
		creator:           dependencies.Creator,
		stateChanger:      dependencies.StateChanger,
		deleter:           dependencies.Deleter,
		connectionTests:   dependencies.ConnectionTests,
		updater:           dependencies.Updater,
		credentials:       dependencies.CredentialRefs,
		drafts:            dependencies.Drafts,
		prechecks:         dependencies.Prechecks,
		tasks:             dependencies.Tasks,
		cancellations:     dependencies.Cancellations,
		logs:              dependencies.PersistentLogs,
		nodes:             dependencies.Nodes,
		nodeManagement:    dependencies.NodeManagement,
		nodeEnvironment:   dependencies.NodeEnvironment,
		nodeDeleter:       dependencies.NodeDeleter,
		nodeCandidates:    dependencies.NodeCandidates,
		agentProtocol:     dependencies.AgentProtocol,
		agentPrechecks:    dependencies.AgentPrechecks,
		generator:         dependencies.Generator,
		generalGenerator:  dependencies.GeneralizedGenerator,
		precheckTTL:       dependencies.PrecheckTTL,
		connectionTestTTL: dependencies.ConnectionTestTTL,

		heartbeatTTL:       dependencies.HeartbeatTTL,
		encryptor:          dependencies.Encryptor,
		storageCredentials: dependencies.StorageCredentials,
		templates:          dependencies.Templates,
		csrf:               dependencies.CSRF,
		keyID:              dependencies.CredentialKeyID,
		requestIDGenerator: requestIDGenerator,
	}
	if server.cancellations == nil {
		if cancellationStore, ok := dependencies.Tasks.(TaskCancellationStore); ok {
			server.cancellations = cancellationStore
		}
	}
	server.directLoads = dependencies.DirectLoadDrafts
	server.directLoadGenerator = dependencies.DirectLoadGenerator
	server.normalImports = dependencies.NormalImportDrafts
	server.normalImportGenerator = dependencies.NormalImportGenerator
	server.overview = dependencies.Overview
	server.permissions = dependencies.AccessControl
	server.logRetention = dependencies.LogRetention
	server.schedulingPolicy = dependencies.SchedulingPolicy
	server.schedulingTiming = dependencies.SchedulingTiming
	server.schedulingCandidates = dependencies.SchedulingCandidates
	server.securityPolicy = dependencies.SecurityPolicy
	server.toolCompatibility = dependencies.ToolCompatibility
	server.logQuery = dependencies.LogQuery
	server.auditQuery = dependencies.AuditQuery
	machine := &machineAPI{
		provider:               server.provider,
		authorizer:             server.authorizer,
		connectionTests:        server.connectionTests,
		executions:             dependencies.Executions,
		logs:                   server.logs,
		agentProtocol:          server.agentProtocol,
		agentEnvironmentChecks: dependencies.AgentEnvironmentChecks,
		agentPrechecks:         server.agentPrechecks,
		precheckSecrets:        dependencies.PrecheckSecrets,
		agentConnectionTests:   dependencies.AgentConnectionTests,
		connectionTestSecrets:  dependencies.ConnectionTestSecrets,
		precheckTTL:            server.precheckTTL,
		connectionTestTTL:      server.connectionTestTTL,
		heartbeatTTL:           server.heartbeatTTL,
		decryptor:              dependencies.Decryptor,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", server.health)
	mux.HandleFunc("GET /readyz", server.ready)
	mux.HandleFunc("GET /version", server.version)
	// 浏览器与 Agent 认证域分别注册，避免一次性关联被既有机器认证提前阻断。
	if server.provider == nil {
		mux.HandleFunc("/api/v2/", server.browserUnavailable)
	} else {
		mux.HandleFunc("/api/v2/", server.browserAuthenticated)
	}
	if server.agentProtocol != nil || server.provider != nil {
		mux.HandleFunc("/agent/v2/", machine.agentEntry)
	} else {
		mux.HandleFunc("/agent/v2/", machine.agentUnavailable)
	}
	mux.HandleFunc("/", notFound)
	return securityHeaders(withRequestID(server.requestIDGenerator, dependencies.Logger, mux))
}

// parseIfMatchRevision 只接受 API 契约规定的强版本格式，避免将弱 ETag、
// 通配符或客户端自定义文本误当成并发控制依据。
func parseIfMatchRevision(value string) (int64, bool) {
	if len(value) < 7 || !strings.HasPrefix(value, `"rev-`) || !strings.HasSuffix(value, `"`) {
		return 0, false
	}
	revision, err := strconv.ParseInt(value[5:len(value)-1], 10, 64)
	if err != nil || revision < 1 {
		return 0, false
	}
	return revision, true
}

func normalizeName(displayName string) string { return strings.ToLower(strings.TrimSpace(displayName)) }

func createRequestDigest(request dataSourceCreateRequest) string {
	// 密码内容不进入摘要，避免持久化密码派生哈希形成新的敏感面；只记录是否提供密码。
	// sys 密码只以存在性参与摘要；sys 账号是非秘密连接标识，必须进入摘要以区分不同创建请求。
	sysPresence := "sys=false"
	if request.SysUser != "" || request.SysPassword != "" {
		sysPresence = "sys=true"
	}
	payload := fmt.Sprintf("%s|%s|%s|%s|%s|%d|%s|%s|%s|%s|password=true|%s|sysUser=%s", request.DisplayName, request.Environment, request.ConnectionKind, request.CompatibilityMode, request.Host, request.Port, request.ClusterName, request.TenantName, request.Username, request.DefaultDatabase, sysPresence, strings.TrimSpace(request.SysUser))
	digest := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(digest[:])
}

func newOpaqueID() string {
	value, err := identifier.NewUUIDV4()
	if err != nil {
		return ""
	}
	return value
}

func (s *Server) browserUnavailable(w http.ResponseWriter, _ *http.Request) {
	writeError(w, http.StatusServiceUnavailable, "AUTHENTICATION_NOT_CONFIGURED", "当前环境尚未配置浏览器身份认证", false)
}

func notFound(w http.ResponseWriter, _ *http.Request) {
	writeError(w, http.StatusNotFound, "NOT_FOUND", "请求的资源不存在", false)
}

func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
		"stage":  "G1",
	})
}

func (s *Server) ready(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ready",
		"scope":  "process-only",
		"stage":  "G1",
	})
}

func (s *Server) version(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.build)
}
