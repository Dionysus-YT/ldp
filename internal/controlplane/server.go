package controlplane

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"ob-data-orch/internal/agentpreflight"
	"ob-data-orch/internal/agentwire"
	"ob-data-orch/internal/auditquery"
	"ob-data-orch/internal/buildinfo"
	"ob-data-orch/internal/catalogresult"
	"ob-data-orch/internal/commandgen"
	"ob-data-orch/internal/credential"
	"ob-data-orch/internal/executionbudget"
	"ob-data-orch/internal/exportdomain"
	"ob-data-orch/internal/identifier"
	"ob-data-orch/internal/identity"
	"ob-data-orch/internal/importfiles"
	"ob-data-orch/internal/logquery"
	"ob-data-orch/internal/logretention"
	"ob-data-orch/internal/logstream"
	"ob-data-orch/internal/nodefacts"
	"ob-data-orch/internal/precheckcontract"
	"ob-data-orch/internal/servicelog"
	"ob-data-orch/internal/store"
)

// Server 装配隔离的浏览器与 Agent 固定接口，不在 HTTP 边界直接执行工具或解析秘密。
type Server struct {
	build                          buildinfo.Info
	provider                       identity.Provider
	authorizer                     identity.Authorizer
	roles                          identity.RoleAuthorizer
	dataSource                     DataSourceReader
	creator                        DataSourceCreator
	stateChanger                   DataSourceStateChanger
	deleter                        DataSourceDeleter
	connectionTests                DataSourceConnectionTestStore
	updater                        DataSourceUpdater
	credentials                    DataSourceCredentialReferenceReader
	drafts                         ExportDraftStore
	prechecks                      ExportPrecheckStore
	tasks                          ExportTaskStore
	overview                       OverviewReader
	permissions                    PermissionStore
	logRetention                   *logretention.Service
	schedulingPolicy               SchedulingPolicyStore
	schedulingTiming               SchedulingTimingStore
	schedulingCandidates           SchedulingCandidateStore
	securityPolicy                 SecurityPolicyReader
	toolCompatibility              ToolCompatibilityReader
	logQuery                       *logquery.Service
	auditQuery                     *auditquery.Service
	cancellations                  TaskCancellationStore
	executions                     AuthenticatedAgentExecutionStore
	logs                           *logstream.PersistentStore
	nodes                          ExecutionNodeReader
	nodeManagement                 ExecutionNodeManagementStore
	nodeEnvironment                ExecutionNodeEnvironmentStore
	nodeDeleter                    ExecutionNodeDeleter
	nodeCandidates                 ExecutionNodeCandidateReader
	agentProtocol                  AgentProtocolStore
	agentEnvironmentChecks         AgentExecutionNodeEnvironmentCheckStore
	agentPrechecks                 AgentPrecheckStore
	precheckSecrets                AgentPrecheckSecretStore
	agentConnectionTests           AgentDataSourceConnectionTestStore
	connectionTestSecrets          AgentDataSourceConnectionTestSecretStore
	agentJDBCConnectionTestEnabled bool
	realExecutionEnabled           bool
	generator                      ExportCommandGenerator
	// generalGenerator 服务泛化能力切片（full-csv/ddl/ddl-csv）；缺失时泛化请求失败关闭。
	generalGenerator ExportCommandGenerator
	// 普通导入只复用平台生命周期，使用独立配置存储入口、参数目录与真实能力门禁。
	directLoads                  DirectLoadDraftStore
	directLoadGenerator          DirectLoadCommandGenerator
	directLoadProbeEnabled       bool
	directLoadExecutionEnabled   bool
	normalImports                NormalImportDraftStore
	normalImportGenerator        NormalImportCommandGenerator
	normalImportExecutionEnabled bool
	precheckTTL                  time.Duration
	connectionTestTTL            time.Duration
	enrollmentTTL                time.Duration
	heartbeatTTL                 time.Duration
	encryptor                    CredentialEncryptor
	decryptor                    CredentialDecryptor
	storageCredentials           StorageCredentialStore
	templates                    ExportTemplateStore
	csrf                         CSRFValidator
	keyID                        string
	requestIDGenerator           func() (string, error)
}

type requestIDResponseWriter struct {
	http.ResponseWriter
	value     string
	status    int
	code      string
	message   safeErrorMessage
	retryable bool
	cause     error
	writeErr  error
}

// WriteHeader 保留最终 HTTP 状态，同时将原有写入交给底层响应。
func (w *requestIDResponseWriter) WriteHeader(status int) {
	if w.status == 0 && (status >= 200 || status == http.StatusSwitchingProtocols) {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

// Write 记录隐式的 200，保持底层的内容类型推断和写入语义。
func (w *requestIDResponseWriter) Write(content []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(content)
	if w.writeErr == nil {
		w.writeErr = err
		if err == nil && n != len(content) {
			w.writeErr = io.ErrShortWrite
		}
	}
	return n, err
}

// RequestID 返回入口已经生成的请求标识，使同一 HTTP 请求的响应、审计和幂等记录可以稳定关联。
func (w *requestIDResponseWriter) RequestID() string {
	return w.value
}

// Unwrap 保留底层 ResponseWriter，避免请求标识包装破坏标准库对底层响应能力的识别。
func (w *requestIDResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// DataSourceReader exposes only a non-sensitive data-source projection. The
// write API is deferred until credential encryption and audit are transactional.
type DataSourceReader interface {
	ListDataSourceSummaries(context.Context) ([]store.DataSourceSummary, error)
	GetDataSourceSummary(context.Context, string) (store.DataSourceSummary, error)
}

// DataSourceCreator is the transaction boundary that stores a source together
// with its encrypted credential, audit event, and idempotency record.
type DataSourceCreator interface {
	CreateDataSource(context.Context, store.DataSourceCreate) (store.DataSourceCreateResult, error)
}

// DataSourceStateChanger 将启停动作收敛为独立的原子存储边界。
// HTTP 层不能自行更新状态或绕过审计。
type DataSourceStateChanger interface {
	ChangeDataSourceState(context.Context, store.DataSourceStateChange) (store.DataSourceStateChangeResult, error)
}

// DataSourceDeleter 提供确定性的永久删除与归档存储边界。
// HTTP 层只能调用已明确选择的动作，不能把删除请求自动改写为归档。
type DataSourceDeleter interface {
	DeleteDataSource(context.Context, store.DataSourceDeletion) (store.DataSourceDeletionResult, error)
	ArchiveDataSource(context.Context, store.DataSourceArchive) (store.DataSourceDeletionResult, error)
}

// DataSourceUpdater 提供包含审计与可选凭据轮换的原子更新边界。
type DataSourceUpdater interface {
	UpdateDataSource(context.Context, store.DataSourceUpdate) (store.DataSourceUpdateResult, error)
}

// DataSourceConnectionTestStore 是节点绑定基础连接测试的浏览器持久化边界。
// 它只排队、冻结和读取安全投影；控制面不能借此直接连接数据库、启动 Java 或读取密码。
type DataSourceConnectionTestStore interface {
	RequestDataSourceConnectionTest(context.Context, store.DataSourceConnectionTestCreate) (store.DataSourceConnectionTestCreateResult, error)
	GetDataSourceConnectionTestRun(context.Context, string) (store.DataSourceConnectionTestRun, error)
}

// DataSourceCredentialReferenceReader 只向已授权写路径提供当前引用。
// 返回值不得进入响应、日志或错误信息。
type DataSourceCredentialReferenceReader interface {
	GetDataSourceCredentialReference(context.Context, string) (store.DataSourceCredentialReference, error)
}

// ExportTemplateStore 保留既有端口名称，以显式类型承载导出与普通导入的受控模板读写。
// 模板不保存凭据、节点、预检查、风险确认、命令、日志或结果；配置不可原地修改，只能改名或删除。
type ExportTemplateStore interface {
	CreateExportConfigTemplate(context.Context, store.ExportConfigTemplateCreate) (store.ExportConfigTemplateCreateResult, error)
	ListExportConfigTemplates(context.Context, string) ([]store.ExportConfigTemplate, error)
	GetAuthorizedExportConfigTemplate(context.Context, string, string) (store.ExportConfigTemplate, error)
	UpdateExportConfigTemplate(context.Context, store.ExportConfigTemplateUpdate) (int64, error)
	DeleteExportConfigTemplate(context.Context, string, string, int64, string, time.Time) error
}

// ExportDraftStore 组合草稿创建、读取和乐观锁更新能力。
type ExportDraftStore interface {
	CreateExportDraft(context.Context, store.ExportDraftCreate) (store.ExportDraftCreateResult, error)
	GetExportDraft(context.Context, string) (store.ExportDraft, error)
	UpdateDraft(context.Context, store.DraftUpdate) (int64, error)
}

// ExecutionNodeFact 是命令生成需要的最小、非敏感节点事实。
type ExecutionNodeFact struct {
	NodeID        string
	Platform      commandgen.Platform
	FactsVersion  string
	FactsRevision int64
}

// ExecutionNodeReader 只读取选中节点的生成事实，不执行任何节点操作。
type ExecutionNodeReader interface {
	GetExecutionNodeFact(context.Context, string) (ExecutionNodeFact, error)
}

// ExecutionNodeManagementStore 为浏览器节点管理提供受控的配置读写边界。
// 该接口不包含 Agent 关联、心跳、环境检查或任何远程操作，避免页面伪造机器事实。
type ExecutionNodeManagementStore interface {
	ListExecutionNodes(context.Context) ([]store.ExecutionNode, error)
	GetExecutionNode(context.Context, string) (store.ExecutionNode, error)
	CreateExecutionNode(context.Context, store.ExecutionNodeCreate) (store.ExecutionNodeCreateResult, error)
	UpdateExecutionNode(context.Context, store.ExecutionNodeUpdate) (int64, error)
}

// ExecutionNodeEnvironmentStore 收敛节点固定环境检查请求与启用状态转换。
// 它不向控制面提供远程连接、命令、文件或 Agent 身份写入能力。
type ExecutionNodeEnvironmentStore interface {
	RequestExecutionNodeEnvironmentCheck(context.Context, store.ExecutionNodeEnvironmentCheckRequest) (store.ExecutionNodeEnvironmentCheckRequestResult, error)
	EnableExecutionNode(context.Context, store.ExecutionNodeEnable) (int64, error)
}

// ExecutionNodeDeleter 将节点永久删除与历史证据保留收敛为同一个原子存储边界。
// HTTP 层只提交版本化删除意图，不能依据页面投影猜测节点是否被引用。
type ExecutionNodeDeleter interface {
	DeleteExecutionNode(context.Context, store.ExecutionNodeDeletion) (store.ExecutionNodeDeletionResult, error)
}

// ExecutionNodeCandidateReader 只提供草稿选择所需的最小节点安全投影。
// 它不提供目录、工具安装、Agent 凭据或任何可执行性结论。
type ExecutionNodeCandidateReader interface {
	ListExecutionNodeSummaries(context.Context) ([]store.ExecutionNodeSummary, error)
}

// AgentProtocolStore 是受认证机器身份、关联材料与当前心跳事实的唯一持久化边界。
// 它不接收浏览器身份、任务命令、数据库凭据、日志正文或任意机器操作。
type AgentProtocolStore interface {
	IssueAgentEnrollment(context.Context, store.AgentEnrollmentIssue) error
	ExchangeAgentEnrollment(context.Context, store.AgentEnrollmentExchange) (store.AgentEnrollmentResult, error)
	AuthenticateAgent(context.Context, []byte) (store.AgentIdentity, error)
	RecordAgentHeartbeat(context.Context, store.AgentHeartbeat) (int64, error)
}

// AgentExecutionNodeEnvironmentCheckStore 是 Agent 固定本机运行时检查的持久化边界。
// 它只返回待处理的不可解释标识并接收稳定结果码，绝不接收路径、命令、秘密或工具输出。
type AgentExecutionNodeEnvironmentCheckStore interface {
	GetPendingExecutionNodeEnvironmentCheck(context.Context, string, string) (store.PendingExecutionNodeEnvironmentCheck, bool, error)
	CompleteExecutionNodeEnvironmentCheck(context.Context, store.AgentExecutionNodeEnvironmentCheckCompletion) error
}

// AgentExecutionNodeEnvironmentCheckRefresher 是可选的心跳续接边界。
// 只有持久化实现具备该能力时，控制面才会在 Agent 事实版本变化后自动重新排队固定环境检查。
type AgentExecutionNodeEnvironmentCheckRefresher interface {
	EnsureCurrentExecutionNodeEnvironmentCheck(context.Context, store.ExecutionNodeEnvironmentCheckRefresh) (bool, error)
}

// AgentPrecheckStore 是受认证 Agent 固定预检查租约的持久化边界。
// 它只接受已冻结的预检查、固定检查结果和控制面时间，不能成为任意 Agent 操作通道。
type AgentPrecheckStore interface {
	ClaimNextPrecheck(context.Context, store.PrecheckClaimNext) (store.PrecheckLeaseGrant, bool, error)
	AcknowledgePrecheck(context.Context, store.PrecheckAcknowledgement) (store.PrecheckLeaseGrant, error)
	CompleteAgentPrecheck(context.Context, store.AgentPrecheckCompletion) (store.PrecheckCompletionResult, error)
}

// AgentPrecheckSecretStore 是固定预检查秘密槽位的持久化授权边界。
// HTTP 层只传递已认证的机器身份和受控租约字段，绝不读取 SQLite 密文或明文密码。
type AgentPrecheckSecretStore interface {
	ResolvePrecheckDatabaseConnection(context.Context, store.PrecheckSecretResolutionRequest) (store.EncryptedPrecheckDatabaseConnection, error)
	ResolvePrecheckStorageCredential(context.Context, store.PrecheckSecretResolutionRequest) (store.EncryptedExecutionStorageCredential, error)
	FinishPrecheckSecretResolution(context.Context, store.PrecheckSecretResolutionOutcome) error
}

// AgentDataSourceConnectionTestStore 是受认证 Agent 的独立基础连接测试租约边界。
// 它与 EXPORT_PREFLIGHT 分表、分状态和分回执，不能相互领取或复用完成结果。
type AgentDataSourceConnectionTestStore interface {
	ClaimNextDataSourceConnectionTest(context.Context, store.DataSourceConnectionTestClaimNext) (store.DataSourceConnectionTestLeaseGrant, bool, error)
	AcknowledgeDataSourceConnectionTest(context.Context, store.DataSourceConnectionTestAcknowledgement) (store.DataSourceConnectionTestLeaseGrant, error)
	CompleteAgentDataSourceConnectionTest(context.Context, store.AgentDataSourceConnectionTestCompletion) (store.DataSourceConnectionTestCompletionResult, error)
}

// AgentDataSourceConnectionTestSecretStore 只在已确认的基础连接测试租约内解析唯一数据库或 sys 槽位。
// 浏览器、普通数据源读取和预检查路径均不能调用它。
type AgentDataSourceConnectionTestSecretStore interface {
	ResolveDataSourceConnectionTestDatabaseConnection(context.Context, store.DataSourceConnectionTestSecretResolutionRequest) (store.EncryptedDataSourceConnectionTestDatabaseConnection, error)
	ResolveDataSourceConnectionTestSysCredential(context.Context, store.DataSourceConnectionTestSecretResolutionRequest) (store.EncryptedDataSourceConnectionTestDatabaseConnection, error)
	FinishDataSourceConnectionTestSecretResolution(context.Context, store.DataSourceConnectionTestSecretResolutionOutcome) error
}

// ExportCommandGenerator 约束预览与提交共用确定性命令生成器。
type ExportCommandGenerator interface {
	Generate(commandgen.Request) (commandgen.Result, error)
}

// ExportPrecheckStore 负责保存预检查绑定与读取其安全状态投影。
type ExportPrecheckStore interface {
	CreatePrecheck(context.Context, store.PrecheckCreate) (store.PrecheckCreateResult, error)
	GetPrecheckRun(context.Context, string) (store.PrecheckRun, error)
}

// ExportTaskStore 只暴露任务冻结、预检查读取和安全详情投影。
// HTTP 层不能自行绕过预检查条件拼装任务记录。
// EX-I8：派生操作（基于原配置新建/从头重新执行/从检查点继续）也经由该边界，
// 由仓储层在同一授权谓词与事务内复验冻结事实。
type ExportTaskStore interface {
	GetPrecheckRun(context.Context, string) (store.PrecheckRun, error)
	SubmitTaskIdempotent(context.Context, store.TaskSubmission, string, string) (store.TaskSubmissionResult, error)
	LookupTaskSubmission(context.Context, store.TaskSubmissionLookup) (store.TaskSubmissionResult, error)
	GetAuthorizedTaskSummary(context.Context, string, string) (store.TaskSummary, error)
	GetAuthorizedTaskDerivationSource(context.Context, string, string) (store.TaskDerivationSource, error)
	DeriveTaskFromCheckpoint(context.Context, store.CheckpointResumeDerivation) (store.CheckpointResumeResult, error)
	ListTaskSummaries(context.Context, store.TaskListQuery) ([]store.TaskListItem, error)
	CountAuthorizedTaskSummaries(context.Context, string) (int, error)
}

// TaskCancellationStore 是任务取消的事务边界；浏览器不能直接修改执行状态。
type TaskCancellationStore interface {
	RequestTaskCancellation(context.Context, store.TaskCancellationRequest) (store.TaskCancellationResult, error)
}

// AuthenticatedAgentExecutionStore 是正式机器凭据路径的受控任务领取、秘密槽位和事实投影边界。
// 它不接受浏览器输入、自由命令、自由路径或直接状态写入。
type AuthenticatedAgentExecutionStore interface {
	ClaimNextExecution(context.Context, store.ExecutionClaimNext) (store.ExecutionLeaseGrant, bool, error)
	RenewExecutionLease(context.Context, store.LeaseRenewal) error
	ResolveExecutionDatabaseConnection(context.Context, store.ExecutionSecretResolutionRequest) (store.EncryptedExecutionDatabaseConnection, error)
	// ResolveExecutionStorageCredential 在同一租约内解析对象存储任务的存储凭据信封；
	// 本地输出任务返回空结构（StorageCredentialID 为空）。
	ResolveExecutionStorageCredential(context.Context, store.ExecutionSecretResolutionRequest) (store.EncryptedExecutionStorageCredential, error)
	FinishExecutionSecretResolution(context.Context, store.ExecutionSecretResolutionOutcome) error
	PollExecutionControl(context.Context, store.ExecutionControlPoll) (store.ExecutionControl, error)
	AppendAuthenticatedExecutionEvent(context.Context, string, store.ExecutionEvent) (string, error)
}

// CredentialEncryptor keeps raw root-key material out of the HTTP package.
type CredentialEncryptor interface {
	Encrypt(string, credential.Reference, []byte) (credential.Envelope, error)
}

// StorageCredentialStore 是对象存储凭据（EX-I6 存储凭据槽位）的持久化边界。
// 它只接收已加密信封，绝不接收或返回 access-key/secret-key 明文。
type StorageCredentialStore interface {
	CreateStorageCredential(context.Context, store.StorageCredentialCreate) (store.StorageCredentialCreateResult, error)
	ListStorageCredentials(context.Context, string) ([]store.StorageCredential, error)
	GetStorageCredentialReference(context.Context, string) (store.StorageCredentialReference, error)
	RotateStorageCredential(context.Context, store.StorageCredentialRotate) (store.StorageCredential, error)
	DeleteStorageCredential(context.Context, store.StorageCredentialDeletion) error
}

// parseStorageCredentialAction 解析 /api/v1/storage-credentials/<id>[:rotate] 路径后缀。
func parseStorageCredentialAction(suffix string) (string, string, bool) {
	parts := strings.Split(suffix, ":")
	switch len(parts) {
	case 1:
		if parts[0] != "" && !strings.Contains(parts[0], "/") {
			return parts[0], "", true
		}
	case 2:
		if parts[0] != "" && parts[1] == "rotate" {
			return parts[0], "rotate", true
		}
	}
	return "", "", false
}

// storageCredentialWriteRequest 是创建/轮换的请求体。
// accessKey/secretKey 明文只存在于该请求体内存中，加密后立即清零，绝不进入响应、日志、审计或快照。
type storageCredentialWriteRequest struct {
	DisplayName string `json:"displayName"`
	Provider    string `json:"provider"`
	AccessKey   string `json:"accessKey"`
	SecretKey   string `json:"secretKey"`
}

func (r storageCredentialWriteRequest) validate() error {
	if strings.TrimSpace(r.DisplayName) == "" || len(r.DisplayName) > 256 {
		return errors.New("storage credential display name is invalid")
	}
	switch r.Provider {
	case "OSS", "S3", "COS", "OBS":
	default:
		return errors.New("storage credential provider is unsupported")
	}
	if r.AccessKey == "" || len(r.AccessKey) > 4096 || strings.ContainsAny(r.AccessKey, "\x00\r\n") {
		return errors.New("storage access key is invalid")
	}
	if r.SecretKey == "" || len(r.SecretKey) > 4096 || strings.ContainsAny(r.SecretKey, "\x00\r\n") {
		return errors.New("storage secret key is invalid")
	}
	return nil
}

// storageCredentialResponse 是存储凭据的安全投影：绝不含 access-key/secret-key 明文或信封材料。
type storageCredentialResponse struct {
	ID              string `json:"id"`
	DisplayName     string `json:"displayName"`
	Provider        string `json:"provider"`
	CurrentRevision int64  `json:"currentRevision"`
	Revision        int64  `json:"revision"`
	UpdatedAt       string `json:"updatedAt"`
}

func newStorageCredentialResponse(credential store.StorageCredential) storageCredentialResponse {
	return storageCredentialResponse{
		ID: credential.StorageCredentialID, DisplayName: credential.DisplayName, Provider: credential.Provider,
		CurrentRevision: credential.CurrentRevision, Revision: credential.Revision,
		UpdatedAt: credential.UpdatedAt.UTC().Format(time.RFC3339Nano),
	}
}

// encryptStorageSecrets 把请求体中的两个密钥明文加密为信封并在返回后清零副本。
func (s *Server) encryptStorageSecrets(storageCredentialID string, revision int64, request storageCredentialWriteRequest) (accessKey, secretKey store.EncryptedStorageSecret, err error) {
	if s.encryptor == nil || s.keyID == "" {
		return store.EncryptedStorageSecret{}, store.EncryptedStorageSecret{}, errors.New("credential encryption is unavailable")
	}
	accessPlaintext := []byte(request.AccessKey)
	secretPlaintext := []byte(request.SecretKey)
	defer credential.Zero(accessPlaintext)
	defer credential.Zero(secretPlaintext)
	accessEnvelope, err := s.encryptor.Encrypt(s.keyID, credential.Reference{
		CredentialID: newOpaqueID(), Revision: revision, SecretType: credential.StorageAccessKey, DataSourceID: storageCredentialID,
	}, accessPlaintext)
	if err != nil {
		return store.EncryptedStorageSecret{}, store.EncryptedStorageSecret{}, fmt.Errorf("encrypt storage access key: %w", err)
	}
	secretEnvelope, err := s.encryptor.Encrypt(s.keyID, credential.Reference{
		CredentialID: newOpaqueID(), Revision: revision, SecretType: credential.StorageSecretKey, DataSourceID: storageCredentialID,
	}, secretPlaintext)
	if err != nil {
		return store.EncryptedStorageSecret{}, store.EncryptedStorageSecret{}, fmt.Errorf("encrypt storage secret key: %w", err)
	}
	return store.EncryptedStorageSecret{CredentialID: accessEnvelope.Reference.CredentialID, Revision: revision, KeyID: accessEnvelope.KeyID, Nonce: accessEnvelope.Nonce, Ciphertext: accessEnvelope.Ciphertext},
		store.EncryptedStorageSecret{CredentialID: secretEnvelope.Reference.CredentialID, Revision: revision, KeyID: secretEnvelope.KeyID, Nonce: secretEnvelope.Nonce, Ciphertext: secretEnvelope.Ciphertext}, nil
}

// listStorageCredentials 返回当前主体拥有的存储凭据安全投影。
func (s *Server) listStorageCredentials(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if s.storageCredentials == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置对象存储凭据管理", false)
		return
	}
	credentials, err := s.storageCredentials.ListStorageCredentials(r.Context(), principal.ID)
	if err != nil {
		writeDependencyError(w, http.StatusInternalServerError, "STORAGE_CREDENTIAL_QUERY_FAILED", "对象存储凭据查询失败", true, err)
		return
	}
	items := make([]storageCredentialResponse, 0, len(credentials))
	for _, credential := range credentials {
		items = append(items, newStorageCredentialResponse(credential))
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "items": items})
}

// createStorageCredential 创建主体拥有的存储凭据：请求体密钥加密为信封后持久化。
// 与其他浏览器写操作同口径要求 CSRF；缺省失败关闭，不能因凭据对象独立而绕过安全上下文。
func (s *Server) createStorageCredential(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if s.storageCredentials == nil || s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置对象存储凭据管理", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	var request storageCredentialWriteRequest
	if !decodeBrowserJSON(w, r, &request) {
		return
	}
	if err := request.validate(); err != nil {
		writeError(w, http.StatusBadRequest, "REQUEST_INVALID", "请求字段无效", false)
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(key) < 16 || len(key) > 200 {
		writeError(w, http.StatusBadRequest, "IDEMPOTENCY_KEY_INVALID", "幂等键格式无效", false)
		return
	}
	storageCredentialID := newOpaqueID()
	accessKey, secretKey, err := s.encryptStorageSecrets(storageCredentialID, 1, request)
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "CREDENTIAL_ENCRYPTION_UNAVAILABLE", "凭据加密暂时不可用", true, err)
		return
	}
	now := time.Now().UTC()
	result, err := s.storageCredentials.CreateStorageCredential(r.Context(), store.StorageCredentialCreate{
		StorageCredentialID: storageCredentialID, OwnerSubjectID: principal.ID, DisplayName: strings.TrimSpace(request.DisplayName), Provider: request.Provider,
		AccessKey: accessKey, SecretKey: secretKey,
		RequestID: requestID(w), IdempotencyKey: key, RequestDigest: storageCredentialDigest(request), CreatedAt: now,
	})
	if err != nil {
		if errors.Is(err, store.ErrIdempotencyConflict) {
			writeError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "幂等键已用于不同请求", false)
			return
		}
		writeDependencyError(w, http.StatusInternalServerError, "STORAGE_CREDENTIAL_CREATE_FAILED", "对象存储凭据创建失败", true, err)
		return
	}
	reference, err := s.storageCredentials.GetStorageCredentialReference(r.Context(), result.StorageCredentialID)
	if err != nil {
		writeDependencyError(w, http.StatusInternalServerError, "STORAGE_CREDENTIAL_QUERY_FAILED", "对象存储凭据查询失败", true, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"requestId": requestID(w), "replayed": result.Replayed,
		"item": storageCredentialResponse{ID: reference.StorageCredentialID, DisplayName: strings.TrimSpace(request.DisplayName), Provider: reference.Provider, CurrentRevision: reference.Revision, Revision: reference.Revision, UpdatedAt: now.Format(time.RFC3339Nano)},
	})
}

// rotateStorageCredential 轮换凭据的两个密钥：新明文加密为新修订，旧修订标记 SUPERSEDED。
// 需要 CSRF、If-Match 乐观锁与幂等键；幂等键由仓储层写回执，缺失或格式无效在入口失败关闭。
func (s *Server) rotateStorageCredential(w http.ResponseWriter, r *http.Request, principal identity.Principal, storageCredentialID string) {
	if s.storageCredentials == nil || s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置对象存储凭据管理", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(key) < 16 || len(key) > 200 {
		writeError(w, http.StatusBadRequest, "IDEMPOTENCY_KEY_INVALID", "幂等键格式无效", false)
		return
	}
	reference, err := s.storageCredentials.GetStorageCredentialReference(r.Context(), storageCredentialID)
	if err != nil {
		if errors.Is(err, store.ErrStorageCredentialNotFound) {
			notFound(w, r)
			return
		}
		writeDependencyError(w, http.StatusInternalServerError, "STORAGE_CREDENTIAL_QUERY_FAILED", "对象存储凭据查询失败", true, err)
		return
	}
	if reference.OwnerSubjectID != principal.ID {
		notFound(w, r)
		return
	}
	expectedRevision, ok := parseIfMatchRevision(r.Header.Get("If-Match"))
	if !ok {
		writeError(w, http.StatusPreconditionFailed, "REVISION_REQUIRED", "需要有效的凭据版本号", false)
		return
	}
	var request storageCredentialWriteRequest
	if !decodeBrowserJSON(w, r, &request) {
		return
	}
	if err := request.validate(); err != nil {
		writeError(w, http.StatusBadRequest, "REQUEST_INVALID", "请求字段无效", false)
		return
	}
	newRevision := reference.Revision + 1
	accessKey, secretKey, err := s.encryptStorageSecrets(storageCredentialID, newRevision, request)
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "CREDENTIAL_ENCRYPTION_UNAVAILABLE", "凭据加密暂时不可用", true, err)
		return
	}
	now := time.Now().UTC()
	rotated, err := s.storageCredentials.RotateStorageCredential(r.Context(), store.StorageCredentialRotate{
		StorageCredentialID: storageCredentialID, ActorSubjectID: principal.ID, ExpectedRevision: expectedRevision,
		AccessKey: accessKey, SecretKey: secretKey,
		RequestID: requestID(w), IdempotencyKey: key, RequestDigest: storageCredentialDigest(request), UpdatedAt: now,
	})
	if err != nil {
		switch {
		case errors.Is(err, store.ErrStorageCredentialNotFound):
			notFound(w, r)
			return
		case errors.Is(err, store.ErrStorageCredentialForbidden):
			notFound(w, r)
			return
		case errors.Is(err, store.ErrIdempotencyConflict):
			writeError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "幂等键已用于不同轮换请求", false)
			return
		case errors.Is(err, store.ErrStorageCredentialRevision):
			writeError(w, http.StatusPreconditionFailed, "REVISION_CONFLICT", "凭据版本已变化，请刷新后重试", false)
			return
		default:
			writeDependencyError(w, http.StatusInternalServerError, "STORAGE_CREDENTIAL_ROTATE_FAILED", "对象存储凭据轮换失败", true, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "item": newStorageCredentialResponse(rotated)})
}

// deleteStorageCredential 删除主体拥有的凭据；历史任务快照只保留引用标识。
// 与其他浏览器写操作同口径要求 CSRF 与 If-Match 乐观锁。
func (s *Server) deleteStorageCredential(w http.ResponseWriter, r *http.Request, principal identity.Principal, storageCredentialID string) {
	if s.storageCredentials == nil || s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置对象存储凭据管理", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	reference, err := s.storageCredentials.GetStorageCredentialReference(r.Context(), storageCredentialID)
	if err != nil {
		if errors.Is(err, store.ErrStorageCredentialNotFound) {
			notFound(w, r)
			return
		}
		writeDependencyError(w, http.StatusInternalServerError, "STORAGE_CREDENTIAL_QUERY_FAILED", "对象存储凭据查询失败", true, err)
		return
	}
	if reference.OwnerSubjectID != principal.ID {
		notFound(w, r)
		return
	}
	expectedRevision, ok := parseIfMatchRevision(r.Header.Get("If-Match"))
	if !ok {
		writeError(w, http.StatusPreconditionFailed, "REVISION_REQUIRED", "需要有效的凭据版本号", false)
		return
	}
	if err := s.storageCredentials.DeleteStorageCredential(r.Context(), store.StorageCredentialDeletion{
		StorageCredentialID: storageCredentialID, ActorSubjectID: principal.ID, ExpectedRevision: expectedRevision,
		RequestID: requestID(w), DeletedAt: time.Now().UTC(),
	}); err != nil {
		switch {
		case errors.Is(err, store.ErrStorageCredentialNotFound), errors.Is(err, store.ErrStorageCredentialForbidden):
			notFound(w, r)
			return
		case errors.Is(err, store.ErrStorageCredentialRevision):
			writeError(w, http.StatusPreconditionFailed, "REVISION_CONFLICT", "凭据版本已变化，请刷新后重试", false)
			return
		default:
			writeDependencyError(w, http.StatusInternalServerError, "STORAGE_CREDENTIAL_DELETE_FAILED", "对象存储凭据删除失败", true, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "deleted": true})
}

// storageCredentialDigest 基于显示字段与密钥存在性生成幂等摘要。
// 密钥明文绝不进入摘要（与数据源密码同口径，避免持久化秘密派生哈希形成新的敏感面）。
func storageCredentialDigest(request storageCredentialWriteRequest) string {
	payload := fmt.Sprintf("%s|%s|accessKey=true|secretKey=true", strings.TrimSpace(request.DisplayName), request.Provider)
	digest := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(digest[:])
}

// CredentialDecryptor 仅供受控 Agent 秘密槽位解析使用。
// 它不映射为浏览器能力，也不向普通数据源读取路径开放明文。
type CredentialDecryptor interface {
	Decrypt(credential.Envelope) ([]byte, error)
}

// CSRFValidator is intentionally separate from authentication because a valid
// browser session alone must not authorize a state-changing request.
type CSRFValidator interface {
	ValidateCSRF(*http.Request) error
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
	Tasks           ExportTaskStore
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
	DirectLoadDrafts    DirectLoadDraftStore
	DirectLoadGenerator DirectLoadCommandGenerator
	// DirectLoadProbeEnabled 与 DirectLoadExecutionEnabled 分别控制旁路探针和执行，默认关闭。
	// 既有普通导入或导出开关不能替代这两个独立准入。
	DirectLoadProbeEnabled     bool
	DirectLoadExecutionEnabled bool
	NormalImportDrafts         NormalImportDraftStore
	NormalImportGenerator      NormalImportCommandGenerator
	// NormalImportExecutionEnabled 默认关闭，不能继承导出的真实执行授权。
	NormalImportExecutionEnabled bool
	PrecheckTTL                  time.Duration
	ConnectionTestTTL            time.Duration
	// AgentJDBCConnectionTestEnabled 仅在已授权的本机 G3 连接测试中签发 AGENT_JDBC 租约。
	// 默认 false 保持 G2 合成结果，且不影响真实工具执行门禁。
	AgentJDBCConnectionTestEnabled bool
	// RealExecutionEnabled 由部署装配提供；每次提交和机器操作仍复验自身资格。
	// 它不会绕过任务、租约、槽位、脱敏或 Agent 认证校验。
	RealExecutionEnabled bool
	EnrollmentTTL        time.Duration
	HeartbeatTTL         time.Duration
	Encryptor            CredentialEncryptor
	Decryptor            CredentialDecryptor
	CSRF                 CSRFValidator
	CredentialKeyID      string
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
	server := &Server{build: build, provider: dependencies.Identity, authorizer: dependencies.Authorizer, roles: dependencies.Roles, dataSource: dependencies.DataSources, creator: dependencies.Creator, stateChanger: dependencies.StateChanger, deleter: dependencies.Deleter, connectionTests: dependencies.ConnectionTests, updater: dependencies.Updater, credentials: dependencies.CredentialRefs, drafts: dependencies.Drafts, prechecks: dependencies.Prechecks, tasks: dependencies.Tasks, cancellations: dependencies.Cancellations, executions: dependencies.Executions, logs: dependencies.PersistentLogs, nodes: dependencies.Nodes, nodeManagement: dependencies.NodeManagement, nodeEnvironment: dependencies.NodeEnvironment, nodeDeleter: dependencies.NodeDeleter, nodeCandidates: dependencies.NodeCandidates, agentProtocol: dependencies.AgentProtocol, agentEnvironmentChecks: dependencies.AgentEnvironmentChecks, agentPrechecks: dependencies.AgentPrechecks, precheckSecrets: dependencies.PrecheckSecrets, agentConnectionTests: dependencies.AgentConnectionTests, connectionTestSecrets: dependencies.ConnectionTestSecrets, agentJDBCConnectionTestEnabled: dependencies.AgentJDBCConnectionTestEnabled, realExecutionEnabled: dependencies.RealExecutionEnabled, generator: dependencies.Generator, generalGenerator: dependencies.GeneralizedGenerator, precheckTTL: dependencies.PrecheckTTL, connectionTestTTL: dependencies.ConnectionTestTTL, enrollmentTTL: dependencies.EnrollmentTTL, heartbeatTTL: dependencies.HeartbeatTTL, encryptor: dependencies.Encryptor, decryptor: dependencies.Decryptor, storageCredentials: dependencies.StorageCredentials, templates: dependencies.Templates, csrf: dependencies.CSRF, keyID: dependencies.CredentialKeyID, requestIDGenerator: requestIDGenerator}
	if server.cancellations == nil {
		if cancellationStore, ok := dependencies.Tasks.(TaskCancellationStore); ok {
			server.cancellations = cancellationStore
		}
	}
	server.directLoads = dependencies.DirectLoadDrafts
	server.directLoadGenerator = dependencies.DirectLoadGenerator
	server.directLoadProbeEnabled = dependencies.RealExecutionEnabled && dependencies.DirectLoadProbeEnabled
	server.directLoadExecutionEnabled = server.directLoadProbeEnabled && dependencies.DirectLoadExecutionEnabled
	server.normalImports = dependencies.NormalImportDrafts
	server.normalImportGenerator = dependencies.NormalImportGenerator
	server.normalImportExecutionEnabled = dependencies.NormalImportExecutionEnabled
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
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", server.health)
	mux.HandleFunc("GET /readyz", server.ready)
	mux.HandleFunc("GET /version", server.version)
	// 浏览器与 Agent 认证域分别注册，避免一次性关联被既有机器认证提前阻断。
	if server.provider == nil {
		mux.HandleFunc("/api/", server.browserUnavailable)
	} else {
		mux.HandleFunc("/api/", server.browserAuthenticated)
	}
	if server.agentProtocol != nil || server.provider != nil {
		mux.HandleFunc("/agent/", server.agentEntry)
	} else {
		mux.HandleFunc("/agent/", server.agentUnavailable)
	}
	mux.HandleFunc("/", notFound)
	return securityHeaders(withRequestID(server.requestIDGenerator, dependencies.Logger, mux))
}

func parseDataSourceConnectionTestAction(path string) (string, bool) {
	const prefix = "/api/v1/data-sources/"
	const suffix = ":test-connection"
	if !strings.HasPrefix(path, prefix) || !strings.HasSuffix(path, suffix) {
		return "", false
	}
	dataSourceID := strings.TrimSuffix(strings.TrimPrefix(path, prefix), suffix)
	return dataSourceID, dataSourceID != "" && !strings.Contains(dataSourceID, "/")
}

// validDataSourceConnectionTestPathID 限制测试状态资源只接受不含路径语义的服务端标识。
// 这避免查询路径被误解释为节点、命令或本地文件位置。
func validDataSourceConnectionTestPathID(value string) bool {
	return validAgentPrecheckPathID(value)
}

// parseExecutionNodeEnrollmentAction 只识别受控的一次性关联材料签发动作。
// 它不把节点详情路径或其他后缀解释为可执行的 Agent 管理命令。
func parseExecutionNodeEnrollmentAction(path string) (string, bool) {
	const prefix = "/api/v1/execution-nodes/"
	const suffix = ":enrollments"
	if !strings.HasPrefix(path, prefix) || !strings.HasSuffix(path, suffix) {
		return "", false
	}
	nodeID := strings.TrimSuffix(strings.TrimPrefix(path, prefix), suffix)
	return nodeID, nodeID != "" && !strings.Contains(nodeID, "/")
}

// parseExecutionNodeEnvironmentAction 只识别固定环境检查和启用两个已登记动作。
// 路径后缀不能变成通用的 Agent 控制、远程命令或文件操作入口。
func parseExecutionNodeEnvironmentAction(path string) (string, string, bool) {
	const prefix = "/api/v1/execution-nodes/"
	for suffix, action := range map[string]string{":environment-check": "environment-check", ":enable": "enable"} {
		if strings.HasPrefix(path, prefix) && strings.HasSuffix(path, suffix) {
			nodeID := strings.TrimSuffix(strings.TrimPrefix(path, prefix), suffix)
			if nodeID != "" && !strings.Contains(nodeID, "/") {
				return nodeID, action, true
			}
		}
	}
	return "", "", false
}

// parseDataSourceStateAction 只识别已登记的启停动作，避免把路径后缀解释成通用命令。
func parseDataSourceStateAction(path string) (string, string, bool) {
	const prefix = "/api/v1/data-sources/"
	for suffix, targetState := range map[string]string{":disable": "DISABLED", ":enable": "ENABLED"} {
		if strings.HasPrefix(path, prefix) && strings.HasSuffix(path, suffix) {
			dataSourceID := strings.TrimSuffix(strings.TrimPrefix(path, prefix), suffix)
			if dataSourceID != "" && !strings.Contains(dataSourceID, "/") {
				return dataSourceID, targetState, true
			}
		}
	}
	return "", "", false
}

// parseDataSourceArchiveAction 只识别数据源的显式归档动作。
// 它不允许 DELETE 路径或任意后缀被解释为归档。
func parseDataSourceArchiveAction(path string) (string, bool) {
	const prefix = "/api/v1/data-sources/"
	const suffix = ":archive"
	if !strings.HasPrefix(path, prefix) || !strings.HasSuffix(path, suffix) {
		return "", false
	}
	dataSourceID := strings.TrimSuffix(strings.TrimPrefix(path, prefix), suffix)
	return dataSourceID, dataSourceID != "" && !strings.Contains(dataSourceID, "/")
}

type dataSourceCreateRequest struct {
	DisplayName       string `json:"displayName"`
	Environment       string `json:"environment"`
	ConnectionKind    string `json:"connectionKind"`
	CompatibilityMode string `json:"compatibilityMode"`
	Host              string `json:"host"`
	Port              int    `json:"port"`
	ClusterName       string `json:"clusterName"`
	TenantName        string `json:"tenantName"`
	Username          string `json:"username"`
	DefaultDatabase   string `json:"defaultDatabase"`
	Password          string `json:"password"`
	// SysUser/SysPassword 是可选的 sys 凭据（参考 ODC 数据源高级设置）；
	// 两者要么同时提供（创建 SYS_PASSWORD 加密修订），要么同时为空（不配置 sys 凭据）。
	SysUser     string `json:"sysUser"`
	SysPassword string `json:"sysPassword"`
}

// dataSourceUpdateRequest 使用指针与 RawMessage 保留 PATCH 的字段存在语义。
// 密码仅用于本次加密，不能被写回请求结构或安全响应。
type dataSourceUpdateRequest struct {
	DisplayName       *string         `json:"displayName"`
	Environment       *string         `json:"environment"`
	ConnectionKind    *string         `json:"connectionKind"`
	CompatibilityMode *string         `json:"compatibilityMode"`
	Host              *string         `json:"host"`
	Port              *int            `json:"port"`
	ClusterName       *string         `json:"clusterName"`
	TenantName        *string         `json:"tenantName"`
	Username          *string         `json:"username"`
	DefaultDatabase   json.RawMessage `json:"defaultDatabase"`
	Password          *string         `json:"password"`
	// SysUser/SysPassword 是可选的 sys 凭据（参考 ODC 数据源高级设置）：
	// 缺省表示保持现状；两者同空表示清除；两者同非空表示设置/轮换。
	SysUser     *string `json:"sysUser"`
	SysPassword *string `json:"sysPassword"`
}

// normalizeDataSourceCreateRequest 只修剪非秘密结构化字段；密码原文保持原样进入短生命周期加密流程。
func normalizeDataSourceCreateRequest(request *dataSourceCreateRequest) {
	request.DisplayName = strings.TrimSpace(request.DisplayName)
	request.Environment = strings.TrimSpace(request.Environment)
	request.ConnectionKind = strings.TrimSpace(request.ConnectionKind)
	request.CompatibilityMode = strings.TrimSpace(request.CompatibilityMode)
	request.Host = strings.TrimSpace(request.Host)
	request.ClusterName = strings.TrimSpace(request.ClusterName)
	request.TenantName = strings.TrimSpace(request.TenantName)
	request.Username = strings.TrimSpace(request.Username)
	request.DefaultDatabase = strings.TrimSpace(request.DefaultDatabase)
	request.SysUser = strings.TrimSpace(request.SysUser)
}

// normalizeDataSourceUpdateRequest 保留 PATCH 字段存在语义，只修剪已提交的非秘密字段。
func normalizeDataSourceUpdateRequest(request *dataSourceUpdateRequest) {
	trim := func(value **string) {
		if *value == nil {
			return
		}
		trimmed := strings.TrimSpace(**value)
		*value = &trimmed
	}
	trim(&request.DisplayName)
	trim(&request.Environment)
	trim(&request.ConnectionKind)
	trim(&request.CompatibilityMode)
	trim(&request.Host)
	trim(&request.ClusterName)
	trim(&request.TenantName)
	trim(&request.Username)
	trim(&request.SysUser)
}

// validateDataSourceCreateRequest 把浏览器可修正的结构化字段错误绑定到表单字段。
func validateDataSourceCreateRequest(request dataSourceCreateRequest, passwordProvided, sysPasswordProvided bool) []fieldErrorResponse {
	fieldErrors := validateDataSourceWriteFields(dataSourceWritableFields{
		DisplayName:       request.DisplayName,
		Environment:       request.Environment,
		ConnectionKind:    request.ConnectionKind,
		CompatibilityMode: request.CompatibilityMode,
		Host:              request.Host,
		Port:              request.Port,
		ClusterName:       request.ClusterName,
		TenantName:        request.TenantName,
		Username:          request.Username,
		DefaultDatabase:   request.DefaultDatabase,
		SysUser:           request.SysUser,
	})
	if !passwordProvided {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "password", Code: "PASSWORD_REQUIRED", Message: "请输入数据源密码"})
	}
	if (request.SysUser == "") != !sysPasswordProvided {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "sysPassword", Code: "SYS_CREDENTIAL_REQUIRED_PAIR", Message: "sys 账号与密码必须同时提供或同时留空"})
	}
	return fieldErrors
}

// validateMergedDataSourceUpdate 校验 PATCH 合并后的最终普通字段；密码缺失仍表示保留现状。
func validateMergedDataSourceUpdate(summary store.DataSourceSummary) []fieldErrorResponse {
	return validateDataSourceWriteFields(dataSourceWritableFields{
		DisplayName:       summary.DisplayName,
		Environment:       summary.Environment,
		ConnectionKind:    summary.ConnectionKind,
		CompatibilityMode: summary.CompatibilityMode,
		Host:              summary.Host,
		Port:              summary.Port,
		ClusterName:       summary.ClusterName,
		TenantName:        summary.TenantName,
		Username:          summary.Username,
		DefaultDatabase:   summary.DefaultDatabase,
		SysUser:           summary.SysUser,
	})
}

type dataSourceWritableFields struct {
	DisplayName       string
	Environment       string
	ConnectionKind    string
	CompatibilityMode string
	Host              string
	Port              int
	ClusterName       string
	TenantName        string
	Username          string
	DefaultDatabase   string
	SysUser           string
}

func validateDataSourceWriteFields(fields dataSourceWritableFields) []fieldErrorResponse {
	fieldErrors := make([]fieldErrorResponse, 0, 8)
	if fields.DisplayName == "" || len(fields.DisplayName) > 200 {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "displayName", Code: "DATA_SOURCE_NAME_INVALID", Message: "请输入不超过 200 个字符的数据源名称"})
	}
	if fields.Environment != "DEVELOPMENT" && fields.Environment != "TEST" && fields.Environment != "STAGING" && fields.Environment != "PRODUCTION" {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "environment", Code: "DATA_SOURCE_ENVIRONMENT_INVALID", Message: "请选择有效的数据源环境"})
	}
	if fields.ConnectionKind != "ODP" && fields.ConnectionKind != "OBSERVER_DIRECT" {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "connectionKind", Code: "DATA_SOURCE_CONNECTION_KIND_INVALID", Message: "请选择通过 ODP 连接或直连 OBServer"})
	}
	if fields.CompatibilityMode != "MYSQL" && fields.CompatibilityMode != "ORACLE" {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "compatibilityMode", Code: "DATA_SOURCE_COMPATIBILITY_MODE_INVALID", Message: "请选择 OceanBase MySQL 或 OceanBase Oracle"})
	}
	if fields.Host == "" || len(fields.Host) > 255 {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "host", Code: "DATA_SOURCE_HOST_INVALID", Message: "请输入不超过 255 个字符的连接地址"})
	}
	if fields.Port < 1 || fields.Port > 65535 {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "port", Code: "DATA_SOURCE_PORT_INVALID", Message: "SQL 端口必须是 1 到 65535 之间的整数"})
	}
	if len(fields.ClusterName) > 255 {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "clusterName", Code: "DATA_SOURCE_CLUSTER_INVALID", Message: "集群名不能超过 255 个字符"})
	}
	if fields.ConnectionKind == "OBSERVER_DIRECT" && fields.ClusterName != "" {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "clusterName", Code: "DATA_SOURCE_CLUSTER_INVALID", Message: "直连 OBServer 不填写 ODP 集群名"})
	}
	if fields.TenantName == "" || len(fields.TenantName) > 255 {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "tenantName", Code: "DATA_SOURCE_TENANT_INVALID", Message: "请输入不超过 255 个字符的租户名称"})
	}
	if fields.Username == "" || len(fields.Username) > 512 {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "username", Code: "DATA_SOURCE_USERNAME_INVALID", Message: "请输入不超过 512 个字符的用户名"})
	}
	if len(fields.DefaultDatabase) > 512 || (fields.CompatibilityMode == "ORACLE" && fields.DefaultDatabase != "") {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "defaultDatabase", Code: "DATA_SOURCE_DEFAULT_DATABASE_INVALID", Message: "默认数据库仅适用于 MySQL 模式，且不能超过 512 个字符"})
	}
	if len(fields.SysUser) > 256 {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "sysUser", Code: "DATA_SOURCE_SYS_USER_INVALID", Message: "sys 账号不能超过 256 个字符"})
	}
	return fieldErrors
}

// executionNodeWriteRequest 只接收节点管理员在注册时声明的固定本机配置。
// Agent 会在首次关联后本机复核；心跳、资源采样和检查结论仍不能由浏览器写入。
type executionNodeWriteRequest struct {
	BudgetPolicy *executionbudget.Policy `json:"budgetPolicy,omitempty"`
	DisplayName  string                  `json:"displayName"`
	Platform     string                  `json:"platform"`
	AllowedRoots []string                `json:"allowedRoots"`
	ToolHome     string                  `json:"toolHome"`
	JavaPath     string                  `json:"javaPath"`
}

// createDataSource 从不渲染或持久化密码本身。
// 幂等摘要只记录是否提供过密码，避免保留由密码派生的哈希。
func (s *Server) createDataSource(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if s.creator == nil || s.encryptor == nil || s.csrf == nil || s.roles == nil || strings.TrimSpace(s.keyID) == "" {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置数据源创建依赖", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	if identity.HasRole(r.Context(), s.roles, principal, identity.RoleDataSourceAdmin) != nil {
		writeError(w, http.StatusForbidden, "ROLE_REQUIRED", "当前身份不具备数据源管理能力", false)
		return
	}
	idempotencyKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(idempotencyKey) < 16 || len(idempotencyKey) > 200 {
		writeError(w, http.StatusBadRequest, "IDEMPOTENCY_KEY_INVALID", "幂等键格式无效", false)
		return
	}
	var request dataSourceCreateRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || decoder.Decode(&struct{}{}) != io.EOF {
		writeError(w, http.StatusBadRequest, "REQUEST_INVALID", "请求字段无效", false)
		return
	}
	normalizeDataSourceCreateRequest(&request)
	password := []byte(request.Password)
	request.Password = ""
	defer credential.Zero(password)
	sysPassword := []byte(request.SysPassword)
	request.SysPassword = ""
	defer credential.Zero(sysPassword)
	if fieldErrors := validateDataSourceCreateRequest(request, len(password) > 0, len(sysPassword) > 0); len(fieldErrors) > 0 {
		writeErrorWithFields(w, http.StatusUnprocessableEntity, "DATA_SOURCE_FIELDS_INVALID", "数据源字段不符合要求", false, fieldErrors)
		return
	}
	if len(password) == 0 {
		writeErrorWithFields(w, http.StatusUnprocessableEntity, "PASSWORD_REQUIRED", "密码不能为空", false, []fieldErrorResponse{{Field: "password", Code: "PASSWORD_REQUIRED", Message: "密码不能为空"}})
		return
	}
	// 可选的 sys 凭据必须成对提供（参考 ODC 数据源高级设置）。
	if (request.SysUser == "") != (request.SysPassword == "") {
		writeErrorWithFields(w, http.StatusUnprocessableEntity, "SYS_CREDENTIAL_REQUIRED_PAIR", "sys 账号与密码必须同时提供或同时留空", false, []fieldErrorResponse{{Field: "sysPassword", Code: "SYS_CREDENTIAL_REQUIRED_PAIR", Message: "sys 账号与密码必须同时提供或同时留空"}})
		return
	}
	dataSourceID, credentialID, err := newOpaqueID(), newOpaqueID(), error(nil)
	if dataSourceID == "" || credentialID == "" {
		err = errors.New("generate identifier")
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "IDENTIFIER_UNAVAILABLE", "服务暂时不可用", true, err)
		return
	}
	// 可选的 sys 凭据加密（AAD 绑定 dataSourceID，与解密时一致）。
	var sysEnvelope *credential.Envelope
	var sysCredentialID string
	if request.SysUser != "" {
		sysCredentialID = newOpaqueID()
		if sysCredentialID == "" {
			writeError(w, http.StatusServiceUnavailable, "IDENTIFIER_UNAVAILABLE", "服务暂时不可用", true)
			return
		}
		encrypted, encryptErr := s.encryptor.Encrypt(s.keyID, credential.Reference{CredentialID: sysCredentialID, Revision: 1, SecretType: credential.SysPassword, DataSourceID: dataSourceID}, sysPassword)
		if encryptErr != nil {
			writeDependencyError(w, http.StatusServiceUnavailable, "CREDENTIAL_ENCRYPTION_UNAVAILABLE", "凭据安全上下文不可用", true, encryptErr)
			return
		}
		defer credential.Zero(encrypted.Nonce)
		defer credential.Zero(encrypted.Ciphertext)
		sysEnvelope = &encrypted
	}
	envelope, err := s.encryptor.Encrypt(s.keyID, credential.Reference{CredentialID: credentialID, Revision: 1, SecretType: credential.DatabasePassword, DataSourceID: dataSourceID}, password)
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "CREDENTIAL_ENCRYPTION_UNAVAILABLE", "凭据安全上下文不可用", true, err)
		return
	}
	defer credential.Zero(envelope.Nonce)
	defer credential.Zero(envelope.Ciphertext)
	// 可选的 sys 凭据信封（创建时修订恒为 1）。
	var sysPasswordEnvelope *store.EncryptedDataSourcePassword
	if sysEnvelope != nil {
		sysPasswordEnvelope = &store.EncryptedDataSourcePassword{CredentialID: sysCredentialID, Revision: 1, KeyID: sysEnvelope.KeyID, Nonce: sysEnvelope.Nonce, Ciphertext: sysEnvelope.Ciphertext}
	}
	result, err := s.creator.CreateDataSource(r.Context(), store.DataSourceCreate{
		DataSourceID: dataSourceID, CredentialID: credentialID, CreatorSubjectID: principal.ID,
		DisplayName: request.DisplayName, NormalizedName: normalizeName(request.DisplayName),
		Environment: request.Environment, ConnectionKind: request.ConnectionKind, CompatibilityMode: request.CompatibilityMode,
		Host: request.Host, Port: request.Port, ClusterName: request.ClusterName, TenantName: request.TenantName, Username: request.Username, DefaultDatabase: request.DefaultDatabase,
		KeyID: envelope.KeyID, Nonce: envelope.Nonce, Ciphertext: envelope.Ciphertext,
		SysUser: request.SysUser, SysPassword: sysPasswordEnvelope,
		RequestID: requestID(w), IdempotencyKey: idempotencyKey, RequestDigest: createRequestDigest(request), CreatedAt: time.Now().UTC(),
	})
	if errors.Is(err, store.ErrIdempotencyConflict) {
		writeError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "幂等键已用于不同请求", false)
		return
	}
	if errors.Is(err, store.ErrDataSourceNameUnavailable) {
		writeDataSourceNameUnavailable(w)
		return
	}
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "DATA_SOURCE_CREATE_REJECTED", "数据源字段不符合要求", false)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"requestId": requestID(w), "id": result.DataSourceID, "replayed": result.Replayed})
}

// updateDataSource 先完成对象授权与当前安全摘要读取，再合并 PATCH 字段。
// 密码轮换产生新的加密 revision；缺失密码严格表示保持现有凭据不变。
func (s *Server) updateDataSource(w http.ResponseWriter, r *http.Request, principal identity.Principal, dataSourceID string) {
	if s.dataSource == nil || s.updater == nil || s.authorizer == nil || s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置数据源更新依赖", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	expectedRevision, ok := parseIfMatchRevision(r.Header.Get("If-Match"))
	if !ok {
		writeError(w, http.StatusBadRequest, "REVISION_REQUIRED", "需要有效的数据版本号", false)
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeDataSourceWrite, dataSourceID) != nil {
		notFound(w, r)
		return
	}
	current, err := s.dataSource.GetDataSourceSummary(r.Context(), dataSourceID)
	if errors.Is(err, store.ErrDataSourceNotFound) {
		notFound(w, r)
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "DATA_SOURCE_QUERY_UNAVAILABLE", "数据源暂时不可用", true, err)
		return
	}
	var request dataSourceUpdateRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || decoder.Decode(&struct{}{}) != io.EOF {
		writeError(w, http.StatusBadRequest, "REQUEST_INVALID", "请求字段无效", false)
		return
	}
	normalizeDataSourceUpdateRequest(&request)
	if !request.hasChanges() {
		writeError(w, http.StatusUnprocessableEntity, "UPDATE_EMPTY", "至少需要更新一个数据源字段", false)
		return
	}
	merged, err := request.merge(current)
	if err != nil {
		writeErrorWithFields(w, http.StatusUnprocessableEntity, "DATA_SOURCE_FIELDS_INVALID", "数据源字段不符合要求", false, dataSourceMergeFieldErrors(err))
		return
	}
	if fieldErrors := validateMergedDataSourceUpdate(merged); len(fieldErrors) > 0 {
		writeErrorWithFields(w, http.StatusUnprocessableEntity, "DATA_SOURCE_FIELDS_INVALID", "数据源字段不符合要求", false, fieldErrors)
		return
	}
	update := store.DataSourceUpdate{
		DataSourceID: dataSourceID, ActorSubjectID: principal.ID, ExpectedRevision: expectedRevision,
		DisplayName: merged.DisplayName, NormalizedName: normalizeName(merged.DisplayName), Environment: merged.Environment,
		ConnectionKind: merged.ConnectionKind, CompatibilityMode: merged.CompatibilityMode, Host: merged.Host,
		Port: merged.Port, ClusterName: merged.ClusterName, TenantName: merged.TenantName, Username: merged.Username, DefaultDatabase: merged.DefaultDatabase,
		SysUser:   merged.SysUser,
		RequestID: requestID(w), UpdatedAt: time.Now().UTC(),
	}
	if request.Password != nil {
		if s.credentials == nil || s.encryptor == nil || strings.TrimSpace(s.keyID) == "" {
			writeError(w, http.StatusServiceUnavailable, "CREDENTIAL_UPDATE_NOT_CONFIGURED", "当前环境尚未配置凭据轮换依赖", false)
			return
		}
		password := []byte(*request.Password)
		*request.Password = ""
		defer credential.Zero(password)
		if len(password) == 0 {
			writeErrorWithFields(w, http.StatusUnprocessableEntity, "PASSWORD_REQUIRED", "密码不能为空", false, []fieldErrorResponse{{Field: "password", Code: "PASSWORD_REQUIRED", Message: "密码不能为空"}})
			return
		}
		reference, refErr := s.credentials.GetDataSourceCredentialReference(r.Context(), dataSourceID)
		if errors.Is(refErr, store.ErrDataSourceNotFound) {
			notFound(w, r)
			return
		}
		if refErr != nil {
			writeDependencyError(w, http.StatusServiceUnavailable, "CREDENTIAL_REFERENCE_UNAVAILABLE", "凭据引用暂时不可用", true, refErr)
			return
		}
		envelope, encryptErr := s.encryptor.Encrypt(s.keyID, credential.Reference{CredentialID: reference.CredentialID, Revision: reference.Revision + 1, SecretType: credential.DatabasePassword, DataSourceID: dataSourceID}, password)
		if encryptErr != nil {
			writeDependencyError(w, http.StatusServiceUnavailable, "CREDENTIAL_ENCRYPTION_UNAVAILABLE", "凭据安全上下文不可用", true, encryptErr)
			return
		}
		defer credential.Zero(envelope.Nonce)
		defer credential.Zero(envelope.Ciphertext)
		update.Password = &store.EncryptedDataSourcePassword{CredentialID: envelope.Reference.CredentialID, Revision: envelope.Reference.Revision, KeyID: envelope.KeyID, Nonce: envelope.Nonce, Ciphertext: envelope.Ciphertext}
	}
	// 可选的 sys 凭据更新（参考 ODC 数据源高级设置）：账号与密码同空表示清除，同非空表示设置/轮换。
	if request.SysUser != nil || request.SysPassword != nil {
		if s.credentials == nil || s.encryptor == nil || strings.TrimSpace(s.keyID) == "" {
			writeError(w, http.StatusServiceUnavailable, "CREDENTIAL_UPDATE_NOT_CONFIGURED", "当前环境尚未配置凭据轮换依赖", false)
			return
		}
		if merged.SysUser == "" && *request.SysPassword == "" {
			// 清除 sys 凭据：账号已由 merge 置空，仓储将 ACTIVE 的 sys 修订标记 REVOKED。
			update.ClearSysCredential = true
		} else {
			sysPassword := []byte(*request.SysPassword)
			*request.SysPassword = ""
			defer credential.Zero(sysPassword)
			if len(sysPassword) == 0 {
				writeErrorWithFields(w, http.StatusUnprocessableEntity, "PASSWORD_REQUIRED", "密码不能为空", false, []fieldErrorResponse{{Field: "sysPassword", Code: "PASSWORD_REQUIRED", Message: "密码不能为空"}})
				return
			}
			// 复用当前 sys 凭据版本以轮换，未配置过则新建凭据标识。
			sysCredentialID := current.SysCredentialID
			if sysCredentialID == "" {
				sysCredentialID = newOpaqueID()
				if sysCredentialID == "" {
					writeError(w, http.StatusServiceUnavailable, "IDENTIFIER_UNAVAILABLE", "服务暂时不可用", true)
					return
				}
			}
			sysEnvelope, encryptErr := s.encryptor.Encrypt(s.keyID, credential.Reference{CredentialID: sysCredentialID, Revision: current.SysCredentialRevision + 1, SecretType: credential.SysPassword, DataSourceID: dataSourceID}, sysPassword)
			if encryptErr != nil {
				writeDependencyError(w, http.StatusServiceUnavailable, "CREDENTIAL_ENCRYPTION_UNAVAILABLE", "凭据安全上下文不可用", true, encryptErr)
				return
			}
			defer credential.Zero(sysEnvelope.Nonce)
			defer credential.Zero(sysEnvelope.Ciphertext)
			update.SysUser = merged.SysUser
			update.SysPassword = &store.EncryptedDataSourcePassword{CredentialID: sysCredentialID, Revision: sysEnvelope.Reference.Revision, KeyID: sysEnvelope.KeyID, Nonce: sysEnvelope.Nonce, Ciphertext: sysEnvelope.Ciphertext}
		}
	}
	result, err := s.updater.UpdateDataSource(r.Context(), update)
	if errors.Is(err, store.ErrDataSourceNotFound) {
		notFound(w, r)
		return
	}
	if errors.Is(err, store.ErrRevisionConflict) {
		writeError(w, http.StatusPreconditionFailed, "DATA_SOURCE_REVISION_CONFLICT", "数据源已发生变化，请刷新后重试", false)
		return
	}
	if errors.Is(err, store.ErrDataSourceNameUnavailable) {
		writeDataSourceNameUnavailable(w)
		return
	}
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "DATA_SOURCE_UPDATE_REJECTED", "数据源字段不符合要求", false)
		return
	}
	if refreshed, refreshErr := s.dataSource.GetDataSourceSummary(r.Context(), dataSourceID); refreshErr == nil && refreshed.Revision == result.Revision {
		writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "item": newDataSourceDetailResponse(refreshed, true)})
		return
	}
	current.DisplayName, current.Environment, current.ConnectionKind, current.CompatibilityMode = merged.DisplayName, merged.Environment, merged.ConnectionKind, merged.CompatibilityMode
	current.Host, current.Port, current.ClusterName, current.TenantName, current.Username, current.DefaultDatabase = merged.Host, merged.Port, merged.ClusterName, merged.TenantName, merged.Username, merged.DefaultDatabase
	current.Revision, current.CredentialRevision = result.Revision, result.CredentialRevision
	if result.ConnectionTestInvalidated {
		current.State = "DISABLED"
		current.LastTestStatus = ""
		current.LastTestedAt = nil
		current.LastTestSafeSummaryJSON = ""
	}
	// PATCH 已完成同一对象的管理范围校验，因此成功响应复用可回显业务用户名的详情投影。
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "item": newDataSourceDetailResponse(current, true)})
}

func (r dataSourceUpdateRequest) hasChanges() bool {
	return r.DisplayName != nil || r.Environment != nil || r.ConnectionKind != nil || r.CompatibilityMode != nil || r.Host != nil || r.Port != nil || r.ClusterName != nil || r.TenantName != nil || r.Username != nil || r.DefaultDatabase != nil || r.Password != nil || r.SysUser != nil || r.SysPassword != nil
}

func (r dataSourceUpdateRequest) merge(current store.DataSourceSummary) (store.DataSourceSummary, error) {
	merged := current
	if r.DisplayName != nil {
		merged.DisplayName = *r.DisplayName
	}
	if r.Environment != nil {
		merged.Environment = *r.Environment
	}
	if r.ConnectionKind != nil {
		merged.ConnectionKind = *r.ConnectionKind
	}
	if r.CompatibilityMode != nil {
		merged.CompatibilityMode = *r.CompatibilityMode
	}
	if r.Host != nil {
		merged.Host = *r.Host
	}
	if r.Port != nil {
		merged.Port = *r.Port
	}
	if r.ClusterName != nil {
		merged.ClusterName = *r.ClusterName
	}
	if r.TenantName != nil {
		merged.TenantName = *r.TenantName
	}
	if r.Username != nil {
		merged.Username = *r.Username
	}
	if r.DefaultDatabase != nil {
		var value *string
		if err := json.Unmarshal(r.DefaultDatabase, &value); err != nil {
			return store.DataSourceSummary{}, errors.New("default database must be string or null")
		}
		if value == nil {
			merged.DefaultDatabase = ""
		} else {
			merged.DefaultDatabase = *value
		}
	}
	// 可选的 sys 凭据（参考 ODC 数据源高级设置）：账号与密码必须同时更新；合并后的账号空值表示清除。
	if (r.SysUser == nil) != (r.SysPassword == nil) {
		return store.DataSourceSummary{}, errors.New("sys credential must be updated as a pair")
	}
	if r.SysUser != nil {
		merged.SysUser = strings.TrimSpace(*r.SysUser)
	}
	return merged, nil
}

func dataSourceMergeFieldErrors(err error) []fieldErrorResponse {
	if err != nil && strings.Contains(err.Error(), "default database") {
		return []fieldErrorResponse{{Field: "defaultDatabase", Code: "DATA_SOURCE_DEFAULT_DATABASE_INVALID", Message: "默认数据库必须是字符串或 null"}}
	}
	return []fieldErrorResponse{{Field: "sysPassword", Code: "SYS_CREDENTIAL_REQUIRED_PAIR", Message: "sys 账号与密码必须同时提供或同时留空"}}
}

// decodeBrowserJSON 统一约束非草稿写请求的体积和字段集合。
func decodeBrowserJSON(w http.ResponseWriter, r *http.Request, target any) bool {
	if err := decodeRequestJSON(w, r, target, 1<<20); err != nil {
		writeDependencyError(w, http.StatusBadRequest, "REQUEST_INVALID", "请求字段无效", false, err)
		return false
	}
	return true
}

// changeDataSourceState 执行幂等的启停动作。对象授权先于存储读取，
// 因此无权主体无法通过状态接口枚举数据源是否存在。
func (s *Server) changeDataSourceState(w http.ResponseWriter, r *http.Request, principal identity.Principal, dataSourceID, targetState string) {
	if s.stateChanger == nil || s.authorizer == nil || s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置数据源状态依赖", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	expectedRevision, ok := parseIfMatchRevision(r.Header.Get("If-Match"))
	if !ok {
		writeError(w, http.StatusBadRequest, "REVISION_REQUIRED", "需要有效的数据版本号", false)
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeDataSourceWrite, dataSourceID) != nil {
		notFound(w, r)
		return
	}
	result, err := s.stateChanger.ChangeDataSourceState(r.Context(), store.DataSourceStateChange{
		DataSourceID: dataSourceID, ActorSubjectID: principal.ID, TargetState: targetState, ExpectedRevision: expectedRevision,
		RequestID: requestID(w), ChangedAt: time.Now().UTC(),
	})
	if errors.Is(err, store.ErrDataSourceNotFound) {
		notFound(w, r)
		return
	}
	if errors.Is(err, store.ErrRevisionConflict) {
		writeError(w, http.StatusConflict, "DATA_SOURCE_STATE_CONFLICT", "数据源状态已发生变化，请刷新后重试", true)
		return
	}
	if errors.Is(err, store.ErrDataSourceConnectionTestRequired) {
		writeError(w, http.StatusUnprocessableEntity, "DATA_SOURCE_CONNECTION_TEST_REQUIRED", "当前连接配置尚未通过基础连接测试，不能启用", false)
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "DATA_SOURCE_STATE_UNAVAILABLE", "数据源状态暂时不可用", true, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"requestId": requestID(w), "id": dataSourceID, "state": result.State,
		"revision": result.Revision, "replayed": result.Replayed,
	})
}

// deleteDataSource 只执行永久删除；历史引用会在事务内再次核验并返回当前资格冲突。
// 调用方如需保留引用历史，必须明确请求 archiveDataSource。
func (s *Server) deleteDataSource(w http.ResponseWriter, r *http.Request, principal identity.Principal, dataSourceID string) {
	if s.deleter == nil || s.authorizer == nil || s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置数据源删除依赖", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	expectedRevision, ok := parseIfMatchRevision(r.Header.Get("If-Match"))
	if !ok {
		writeError(w, http.StatusBadRequest, "REVISION_REQUIRED", "需要有效的数据版本号", false)
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeDataSourceWrite, dataSourceID) != nil {
		notFound(w, r)
		return
	}
	result, err := s.deleter.DeleteDataSource(r.Context(), store.DataSourceDeletion{
		DataSourceID: dataSourceID, ActorSubjectID: principal.ID, ExpectedRevision: expectedRevision,
		RequestID: requestID(w), DeletedAt: time.Now().UTC(),
	})
	if errors.Is(err, store.ErrDataSourceNotFound) {
		notFound(w, r)
		return
	}
	if errors.Is(err, store.ErrRevisionConflict) {
		writeError(w, http.StatusPreconditionFailed, "DATA_SOURCE_REVISION_CONFLICT", "数据源已发生变化，请刷新后重试", false)
		return
	}
	if errors.Is(err, store.ErrDataSourceDeleteIneligible) {
		s.writeDataSourceLifecycleConflict(w, r, dataSourceID, "DATA_SOURCE_DELETE_INELIGIBLE", "数据源存在未完成或状态待核对的任务，请等待任务结束后删除")
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "DATA_SOURCE_DELETE_UNAVAILABLE", "数据源删除暂时不可用", true, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"requestId": requestID(w), "id": dataSourceID, "outcome": result.Outcome, "revision": result.Revision,
	})
}

// archiveDataSource 只执行显式归档；无历史引用时拒绝，不能将归档变成隐藏的软删除。
func (s *Server) archiveDataSource(w http.ResponseWriter, r *http.Request, principal identity.Principal, dataSourceID string) {
	if s.deleter == nil || s.authorizer == nil || s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置数据源归档依赖", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	expectedRevision, ok := parseIfMatchRevision(r.Header.Get("If-Match"))
	if !ok {
		writeError(w, http.StatusBadRequest, "REVISION_REQUIRED", "需要有效的数据版本号", false)
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeDataSourceWrite, dataSourceID) != nil {
		notFound(w, r)
		return
	}
	result, err := s.deleter.ArchiveDataSource(r.Context(), store.DataSourceArchive{
		DataSourceID: dataSourceID, ActorSubjectID: principal.ID, ExpectedRevision: expectedRevision,
		RequestID: requestID(w), ArchivedAt: time.Now().UTC(),
	})
	if errors.Is(err, store.ErrDataSourceNotFound) {
		notFound(w, r)
		return
	}
	if errors.Is(err, store.ErrRevisionConflict) {
		writeError(w, http.StatusPreconditionFailed, "DATA_SOURCE_REVISION_CONFLICT", "数据源已发生变化，请刷新后重试", false)
		return
	}
	if errors.Is(err, store.ErrDataSourceArchiveIneligible) {
		s.writeDataSourceLifecycleConflict(w, r, dataSourceID, "DATA_SOURCE_ARCHIVE_INELIGIBLE", "数据源没有需要保留的历史引用，请永久删除")
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "DATA_SOURCE_ARCHIVE_UNAVAILABLE", "数据源归档暂时不可用", true, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"requestId": requestID(w), "id": dataSourceID, "outcome": result.Outcome, "revision": result.Revision,
	})
}

// writeDataSourceLifecycleConflict 返回已获管理范围主体的最新动作资格。
// 资格不包含历史对象标识，浏览器必须刷新列表而非用旧投影重试。
func (s *Server) writeDataSourceLifecycleConflict(w http.ResponseWriter, r *http.Request, dataSourceID, code string, message safeErrorMessage) {
	if s.dataSource == nil {
		writeError(w, http.StatusConflict, code, message, false)
		return
	}
	summary, err := s.dataSource.GetDataSourceSummary(r.Context(), dataSourceID)
	if err != nil {
		writeError(w, http.StatusConflict, code, message, false)
		return
	}
	setHTTPFailure(w, code, message, false, nil)
	writeJSON(w, http.StatusConflict, map[string]any{
		"requestId": requestID(w), "code": code, "message": message, "retryable": false,
		"fieldErrors": []fieldErrorResponse{}, "safeDetails": map[string]any{},
		"lifecycleEligibility": newDataSourceLifecycleEligibilityResponse(summary.LifecycleEligibility),
	})
}

// dataSourceConnectionTestRequest 只允许浏览器选择一个已授权节点。
// 连接地址、用户名、密码、URL、命令和任意 SQL 都不能通过该请求进入 Agent 协议。
type dataSourceConnectionTestRequest struct {
	NodeID string `json:"nodeId"`
}

// testDataSourceConnection 在短事务中冻结一次节点绑定的测试意图。
// 控制面只做授权、版本、幂等与租约协调，绝不在此路径连接数据库或读取明文凭据。
func (s *Server) testDataSourceConnection(w http.ResponseWriter, r *http.Request, principal identity.Principal, dataSourceID string) {
	if s.connectionTests == nil || s.authorizer == nil || s.csrf == nil || s.connectionTestTTL <= 0 || s.heartbeatTTL <= 0 {
		writeError(w, http.StatusServiceUnavailable, "AGENT_CONNECTION_TEST_UNAVAILABLE", "当前环境尚未配置节点侧连接测试", true)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeDataSourceWrite, dataSourceID) != nil {
		notFound(w, r)
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(key) < 16 || len(key) > 200 {
		writeError(w, http.StatusBadRequest, "IDEMPOTENCY_KEY_INVALID", "幂等键格式无效", false)
		return
	}
	expectedRevision, ok := parseIfMatchRevision(r.Header.Get("If-Match"))
	if !ok {
		writeError(w, http.StatusBadRequest, "REVISION_REQUIRED", "需要有效的数据版本号", false)
		return
	}
	var request dataSourceConnectionTestRequest
	if !decodeBrowserJSON(w, r, &request) {
		return
	}
	request.NodeID = strings.TrimSpace(request.NodeID)
	if !validDataSourceConnectionTestPathID(request.NodeID) {
		writeErrorWithFields(w, http.StatusUnprocessableEntity, "AGENT_CONNECTION_TEST_FIELDS_INVALID", "连接测试节点不可用", false, []fieldErrorResponse{{Field: "nodeId", Code: "CONNECTION_TEST_NODE_REQUIRED", Message: "请选择一个可用的执行节点"}})
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeNodeUse, request.NodeID) != nil {
		notFound(w, r)
		return
	}
	connectionTestID := newOpaqueID()
	if connectionTestID == "" {
		writeError(w, http.StatusServiceUnavailable, "IDENTIFIER_UNAVAILABLE", "服务暂时不可用", true)
		return
	}
	now := time.Now().UTC()
	verificationSource := "G2_SYNTHETIC"
	if s.agentJDBCConnectionTestEnabled {
		verificationSource = "AGENT_JDBC"
	}
	heartbeatTTL, policyAvailable := s.heartbeatTimeoutForRequest(w, r)
	if !policyAvailable {
		return
	}
	result, err := s.connectionTests.RequestDataSourceConnectionTest(r.Context(), store.DataSourceConnectionTestCreate{
		ConnectionTestID: connectionTestID, DataSourceID: dataSourceID, CreatorSubjectID: principal.ID,
		ExpectedDataSourceRevision: expectedRevision, NodeID: request.NodeID, VerificationSource: verificationSource,
		RequestID: requestID(w), IdempotencyKey: key, RequestDigest: dataSourceConnectionTestCreateDigest(dataSourceID, expectedRevision, request.NodeID),
		CreatedAt: now, HeartbeatFreshAfter: now.Add(-heartbeatTTL), ValidUntil: now.Add(s.connectionTestTTL),
	})
	if errors.Is(err, store.ErrDataSourceNotFound) || errors.Is(err, store.ErrExecutionNodeNotFound) {
		notFound(w, r)
		return
	}
	if errors.Is(err, store.ErrRevisionConflict) {
		writeError(w, http.StatusPreconditionFailed, "DATA_SOURCE_REVISION_CONFLICT", "数据源已发生变化，请刷新后重试", false)
		return
	}
	if errors.Is(err, store.ErrIdempotencyConflict) {
		writeError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "幂等键已用于不同请求", false)
		return
	}
	if errors.Is(err, store.ErrDataSourceConnectionTestInvalid) || errors.Is(err, store.ErrDataSourceConnectionTestLeaseRejected) {
		writeErrorWithFields(w, http.StatusUnprocessableEntity, "AGENT_CONNECTION_TEST_NODE_UNAVAILABLE", "所选执行节点当前无法接收连接测试", false, []fieldErrorResponse{{Field: "nodeId", Code: "CONNECTION_TEST_NODE_UNAVAILABLE", Message: "请选择已关联且在线的空闲执行节点"}})
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "AGENT_CONNECTION_TEST_UNAVAILABLE", "当前无法创建节点侧连接测试", true, err)
		return
	}
	run, err := s.connectionTests.GetDataSourceConnectionTestRun(r.Context(), result.ConnectionTestID)
	if err != nil || run.DataSourceID != dataSourceID || run.NodeID != request.NodeID {
		writeDependencyError(w, http.StatusServiceUnavailable, "AGENT_CONNECTION_TEST_UNAVAILABLE", "当前无法核对连接测试状态", true, err)
		return
	}
	status := http.StatusAccepted
	if result.Replayed {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]any{"requestId": requestID(w), "item": newDataSourceConnectionTestResponse(run), "replayed": result.Replayed})
}

// getDataSourceConnectionTest 仅返回当前数据源范围内的无秘密测试投影。
// 单节点结果不会经此接口推导其他节点、对象权限、性能或导出任务可行性。
func (s *Server) getDataSourceConnectionTest(w http.ResponseWriter, r *http.Request, principal identity.Principal, connectionTestID string) {
	if s.connectionTests == nil || s.authorizer == nil {
		writeError(w, http.StatusServiceUnavailable, "AGENT_CONNECTION_TEST_UNAVAILABLE", "当前环境尚未配置节点侧连接测试", true)
		return
	}
	run, err := s.connectionTests.GetDataSourceConnectionTestRun(r.Context(), connectionTestID)
	if errors.Is(err, store.ErrDataSourceNotFound) {
		notFound(w, r)
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "AGENT_CONNECTION_TEST_UNAVAILABLE", "当前无法读取连接测试状态", true, err)
		return
	}
	if run.OperationKind != "" && run.OperationKind != "CONNECTION_TEST" {
		notFound(w, r)
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeDataSourceRead, run.DataSourceID) != nil {
		notFound(w, r)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "item": newDataSourceConnectionTestResponse(run)})
}

func dataSourceConnectionTestCreateDigest(dataSourceID string, revision int64, nodeID string) string {
	payload := fmt.Sprintf("%s|%d|%s|DATA_SOURCE_CONNECTION_TEST", dataSourceID, revision, nodeID)
	digest := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(digest[:])
}

// parseTaskReadPath 只将固定读取后缀解释为任务只读投影。
// 任务标识和资源后缀必须分别完整匹配，避免路径被扩展成任意子资源入口。
func parseTaskReadPath(path string) (string, string, bool) {
	const prefix = "/api/v1/tasks/"
	value := strings.TrimPrefix(path, prefix)
	if value == "" || value == path {
		return "", "", false
	}
	for suffix, projection := range map[string]string{
		"/snapshot":         "snapshot",
		"/command-evidence": "command-evidence",
		"/execution":        "execution",
		"/logs/stream":      "logs-stream",
		"/operations":       "operations",
		"/logs":             "logs",
	} {
		if strings.HasSuffix(value, suffix) {
			taskID := strings.TrimSuffix(value, suffix)
			return taskID, projection, taskID != "" && !strings.Contains(taskID, "/")
		}
	}
	return value, "overview", !strings.Contains(value, "/")
}

// taskOverviewResponse 是任务详情页头所需的最小不可变标识，不混入配置、命令或执行状态。
// EX-I8：派生关系只下发来源任务标识与派生方式，不展开来源任务的其他事实。
type taskOverviewResponse struct {
	DerivedTasks     []taskRelationResponse `json:"derivedTasks,omitempty"`
	DerivedTaskCount int                    `json:"derivedTaskCount,omitempty"`
	// Presentation 复用列表的安全展示投影与服务端操作资格，不返回配置或凭据。
	Presentation   *taskListResponse `json:"presentation,omitempty"`
	ID             string            `json:"id"`
	Type           string            `json:"type"`
	DataSourceID   string            `json:"dataSourceId"`
	NodeID         string            `json:"nodeId"`
	PrecheckID     string            `json:"precheckId"`
	SubmittedAt    string            `json:"submittedAt"`
	ParentTaskID   string            `json:"parentTaskId,omitempty"`
	DerivationKind string            `json:"derivationKind,omitempty"`
}

// validTaskPathID 只接受任务路径标识的受限形态。
func validTaskPathID(value string) bool {
	return value != "" && !strings.Contains(value, "/") && !strings.Contains(value, ":")
}

// taskSnapshotResponse 只返回已实现导出格式可安全解释的冻结配置事实。
// 五步字段走白名单，路径仅创建者可见；凭据只标记脱敏，完整原始快照及引用不下发。
// 历史快照的字段来源未记录，保持 UNKNOWN，不按当前配置补造。
type taskSnapshotResponse struct {
	Groups            []store.TaskSnapshotGroup `json:"groups,omitempty"`
	Type              string                    `json:"type"`
	SnapshotVersion   string                    `json:"snapshotVersion"`
	DataSourceID      string                    `json:"dataSourceId"`
	NodeID            string                    `json:"nodeId"`
	PrecheckID        string                    `json:"precheckId"`
	ObjectSummary     string                    `json:"objectSummary,omitempty"`
	Format            string                    `json:"format"`
	ConfigFingerprint string                    `json:"configFingerprint"`
	ToolVersion       string                    `json:"toolVersion"`
	MetadataVersion   string                    `json:"metadataVersion"`
	CapabilityVersion string                    `json:"capabilityVersion"`
	ParentTaskID      string                    `json:"parentTaskId,omitempty"`
	DerivedFromTaskID string                    `json:"derivedFromTaskId,omitempty"`
	TemplateID        string                    `json:"templateId,omitempty"`
}

// taskCommandEvidenceResponse 只允许浏览器读取提交时冻结的脱敏计划命令。
// 实际启动 argv、秘密槽位和未验证的进程载荷不能通过该接口返回。
type taskCommandEvidenceResponse struct {
	Kind      string `json:"kind"`
	Command   string `json:"command"`
	Redaction string `json:"redaction"`
}

// taskExecutionResponse 只携带平台已经确认的执行状态和时间事实。
// 阶段、进度和结果解析尚无可靠映射时必须显式标为 UNAVAILABLE。
// EX-I8：ResultSummary 只投影 Agent 观察到的文件/字节/检查点事实，不含路径原文、内容或秘密。
type taskExecutionResponse struct {
	SchedulingWaitReason   string                      `json:"schedulingWaitReason,omitempty"`
	Progress               *store.TaskProgress         `json:"progress,omitempty"`
	State                  string                      `json:"state"`
	ExecutionID            string                      `json:"executionId,omitempty"`
	ReconciliationRequired bool                        `json:"reconciliationRequired"`
	StageEvidence          string                      `json:"stageEvidence"`
	ProgressEvidence       string                      `json:"progressEvidence"`
	StartedAt              string                      `json:"startedAt,omitempty"`
	FinishedAt             string                      `json:"finishedAt,omitempty"`
	UpdatedAt              string                      `json:"updatedAt"`
	ExitCode               *int                        `json:"exitCode,omitempty"`
	ElapsedMilliseconds    *int64                      `json:"elapsedMs,omitempty"`
	ErrorCode              string                      `json:"errorCode,omitempty"`
	ErrorSummary           string                      `json:"errorSummary,omitempty"`
	CancelAvailable        bool                        `json:"cancelAvailable"`
	CancelRequested        bool                        `json:"cancelRequested"`
	CancelDeadline         string                      `json:"cancelDeadline,omitempty"`
	PlannedActualMatch     string                      `json:"plannedActualMatch,omitempty"`
	OutputLocation         *taskOutputLocationResponse `json:"outputLocation,omitempty"`
	ResultSummary          *taskResultSummaryResponse  `json:"resultSummary,omitempty"`
}

// taskCancellationResponse 是取消请求的最小无秘密回执。
type taskCancellationResponse struct {
	TaskID                string `json:"taskId"`
	ExecutionID           string `json:"executionId,omitempty"`
	State                 string `json:"state"`
	CancellationRequestID string `json:"cancellationRequestId,omitempty"`
	CancellationDeadline  string `json:"cancellationDeadline,omitempty"`
	CancelRequested       bool   `json:"cancelRequested"`
	Replayed              bool   `json:"replayed"`
}

// taskOutputLocationResponse 是任务输出位置的授权投影；Value 只在创建者范围内返回。
type taskOutputLocationResponse struct {
	Kind      string `json:"kind"`
	Value     string `json:"value,omitempty"`
	Redaction string `json:"redaction"`
}

// taskResultSummaryResponse 是任务级结果摘要的安全投影。
type taskResultSummaryResponse struct {
	Result            string                   `json:"result"`
	FileCount         *uint64                  `json:"fileCount"`
	TotalBytes        *uint64                  `json:"totalBytes"`
	Files             []taskResultFileResponse `json:"files"`
	CheckpointPresent bool                     `json:"checkpointPresent"`
	ObservedAt        string                   `json:"observedAt"`
}

// taskResultFileResponse 是单个结果文件的相对路径与字节数；相对路径不含节点绝对路径前缀。
type taskResultFileResponse struct {
	Path string `json:"path"`
	Size uint64 `json:"size"`
}

// newTaskResultSummaryResponse 只把本地核验结果投影为具体数量；远端当前只证明工具完成。
// 未知输出类型不展示结果摘要，历史 0/空列表不能被解释成已逐项验证。
func newTaskResultSummaryResponse(summary *store.ExecutionResultSummary, output *store.TaskOutputLocation, taskType string) *taskResultSummaryResponse {
	if summary == nil {
		return nil
	}
	response := &taskResultSummaryResponse{Result: summary.Result, CheckpointPresent: summary.CheckpointPresent, ObservedAt: summary.ObservedAt.UTC().Format(time.RFC3339Nano)}
	kind := ""
	if output != nil {
		kind = output.Kind
	}
	// 两类导入不产生导出位置；保留其既有完成证据，浏览器只展示导入结论。
	if output == nil && (taskType == "OBLOADER_NORMAL_IMPORT" || taskType == "OBLOADER_DIRECT_LOAD") {
		kind = "LOCAL"
	}
	switch kind {
	case "OSS", "S3", "COS", "OBS":
		response.CheckpointPresent = false
		return response
	case "LOCAL":
		response.FileCount, response.TotalBytes = &summary.FileCount, &summary.TotalBytes
		response.Files = make([]taskResultFileResponse, 0, len(summary.Files))
		for _, file := range summary.Files {
			response.Files = append(response.Files, taskResultFileResponse{Path: file.Path, Size: file.Size})
		}
		return response
	default:
		return nil
	}
}

// executionErrorSummary 把固定错误码转换为稳定中文摘要，绝不把工具原始错误写入响应。
func executionErrorSummary(code string) string {
	switch code {
	case store.ExecutionErrorStartRejected:
		return "Agent 未能启动受控 OBDUMPER 进程。"
	case store.ExecutionErrorProcessExitNonZero:
		return "受控 OBDUMPER 进程返回了非零退出码。"
	case store.ExecutionErrorProcessWaitFailed:
		return "进程回收或脱敏输出采集未完成。"
	case store.ExecutionErrorToolFailed:
		return "OBDUMPER 已报告失败终态。"
	case store.ExecutionErrorResultVerification:
		return "进程已结束，但输出结果未通过平台核验。"
	case store.ExecutionErrorEvidenceUnavailable:
		return "执行证据不完整，需要人工核对。"
	case store.ExecutionErrorCancelledByRequest:
		return "任务已按用户请求取消。"
	case store.ExecutionErrorCancelTimeout:
		return "取消请求在规定时间内未完成，需要人工核对。"
	case store.ExecutionErrorCancelFailed:
		return "受控进程树未能完成终止，需要人工核对。"
	default:
		return ""
	}
}

// executionElapsedMilliseconds 只在开始和结束时间都可信时返回耗时，未知时保持缺省。
func executionElapsedMilliseconds(startedAt, finishedAt time.Time) *int64 {
	if startedAt.IsZero() || finishedAt.IsZero() || finishedAt.Before(startedAt) {
		return nil
	}
	value := finishedAt.Sub(startedAt).Milliseconds()
	return &value
}

// loadAuthorizedTaskSummary 对每个任务只读投影重新执行服务端范围校验。
// 请求之间不能复用浏览器端的“已授权”结论，避免权限变更后继续泄露冻结事实。
func (s *Server) loadAuthorizedTaskSummary(w http.ResponseWriter, r *http.Request, principal identity.Principal, taskID string) (store.TaskSummary, bool) {
	if s.tasks == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置任务查询依赖", false)
		return store.TaskSummary{}, false
	}
	summary, err := s.readTaskSummary(r.Context(), principal, taskID)
	if errors.Is(err, store.ErrDataSourceNotFound) {
		notFound(w, r)
		return store.TaskSummary{}, false
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "TASK_QUERY_UNAVAILABLE", "任务暂时不可用", true, err)
		return store.TaskSummary{}, false
	}
	return summary, true
}

// getTask 只返回任务详情页头的最小安全标识。
func (s *Server) getTask(w http.ResponseWriter, r *http.Request, principal identity.Principal, taskID string) {
	summary, ok := s.loadAuthorizedTaskSummary(w, r, principal, taskID)
	if !ok {
		return
	}
	response := taskOverviewResponse{
		ID: summary.TaskID, Type: projectedTaskType(summary), DataSourceID: summary.DataSourceID, NodeID: summary.NodeID,
		PrecheckID: summary.PrecheckID, SubmittedAt: summary.SubmittedAt.Format(time.RFC3339Nano),
		ParentTaskID: summary.ParentTaskID, DerivationKind: summary.DerivationKind,
	}
	if reader, supported := s.tasks.(interface {
		ListTaskSummaries(context.Context, store.TaskListQuery) ([]store.TaskListItem, error)
	}); supported {
		items, err := reader.ListTaskSummaries(r.Context(), store.TaskListQuery{TaskID: taskID, SubjectID: principal.ID, GlobalRead: s.hasGlobalTaskRead(r.Context(), principal), Limit: 1})
		if err != nil {
			writeDependencyError(w, http.StatusServiceUnavailable, "TASK_QUERY_UNAVAILABLE", "任务概览暂时不可读取", true, err)
			return
		}
		if len(items) != 1 {
			notFound(w, r)
			return
		}
		presentation := s.taskListProjection(items[0], principal.ID)
		response.Presentation = &presentation
	}
	if reader, supported := s.tasks.(interface {
		CountFilteredTaskSummaries(context.Context, store.TaskListQuery) (int, error)
		ListTaskSummaries(context.Context, store.TaskListQuery) ([]store.TaskListItem, error)
	}); supported {
		query := store.TaskListQuery{ParentTaskID: taskID, SubjectID: principal.ID, GlobalRead: s.hasGlobalTaskRead(r.Context(), principal), Limit: 100}
		count, err := reader.CountFilteredTaskSummaries(r.Context(), query)
		if err != nil {
			writeDependencyError(w, 503, "TASK_RELATIONS_UNAVAILABLE", "派生关系暂时不可读取", true, err)
			return
		}
		if count > 0 {
			items, err := reader.ListTaskSummaries(r.Context(), query)
			if err != nil {
				writeDependencyError(w, 503, "TASK_RELATIONS_UNAVAILABLE", "派生关系暂时不可读取", true, err)
				return
			}
			if len(items) > 100 {
				items = items[:100]
			}
			for _, item := range items {
				response.DerivedTasks = append(response.DerivedTasks, taskRelationResponse{ID: item.TaskID, DisplayName: taskDisplayName(item.Database, item.Table, item.ScopeKind), State: item.State})
			}
			response.DerivedTaskCount = count
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "item": response})
}

// getTaskSnapshot 返回已提交配置的最小安全快照，不把 SQLite 中的完整 JSON 透传给浏览器。
func (s *Server) getTaskSnapshot(w http.ResponseWriter, r *http.Request, principal identity.Principal, taskID string) {
	summary, ok := s.loadAuthorizedTaskSummary(w, r, principal, taskID)
	if !ok {
		return
	}
	var groups []store.TaskSnapshotGroup
	if reader, supported := s.tasks.(interface {
		GetAuthorizedTaskSnapshotGroups(context.Context, string, string, bool) ([]store.TaskSnapshotGroup, error)
	}); supported {
		var err error
		groups, err = reader.GetAuthorizedTaskSnapshotGroups(r.Context(), taskID, principal.ID, s.hasGlobalTaskRead(r.Context(), principal))
		if err != nil {
			writeDependencyError(w, http.StatusServiceUnavailable, "TASK_SNAPSHOT_UNAVAILABLE", "冻结配置暂时不可读取", true, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "item": taskSnapshotResponse{
		Groups: groups,
		Type:   projectedTaskType(summary), SnapshotVersion: summary.SnapshotVersion, DataSourceID: summary.DataSourceID, NodeID: summary.NodeID, PrecheckID: summary.PrecheckID,
		ObjectSummary: taskObjectSummary(summary.Database, summary.Table), Format: summary.Format,
		ConfigFingerprint: summary.ConfigFingerprint, ToolVersion: summary.ToolVersion, MetadataVersion: summary.MetadataVersion,
		CapabilityVersion: summary.CapabilityVersion,
	}})
}

// getTaskCommandEvidence 返回默认脱敏的计划命令；实际命令证据尚未建立，不能伪造或回退为执行 argv。
func (s *Server) getTaskCommandEvidence(w http.ResponseWriter, r *http.Request, principal identity.Principal, taskID string) {
	summary, ok := s.loadAuthorizedTaskSummary(w, r, principal, taskID)
	if !ok {
		return
	}
	if !safePlannedCommandEvidence(summary.PlannedCommandRedacted) {
		writeError(w, http.StatusServiceUnavailable, "TASK_COMMAND_EVIDENCE_UNAVAILABLE", "任务命令证据不符合展示安全规则", false)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "item": taskCommandEvidenceResponse{
		Kind: "PLANNED", Command: summary.PlannedCommandRedacted, Redaction: "PASSWORD_ONLY",
	}})
}

// safePlannedCommandEvidence 在控制面输出前再次验证密码占位符。
// 即使历史任务记录被意外污染，也不能把 `-p` 的实际值或长参数密码形式发送到浏览器。
func safePlannedCommandEvidence(command string) bool {
	if len(command) == 0 || len(command) > 64<<10 {
		return false
	}
	fields := strings.Fields(command)
	for index := 0; index < len(fields); index++ {
		field := fields[index]
		if strings.HasPrefix(strings.ToLower(field), "--password") || strings.HasPrefix(strings.ToLower(field), "password=") {
			return false
		}
		if field == "-p" {
			// Linux 唯一生成器会为通配符加单引号；只认可这两种精确占位形态，不能放宽为任意带引号的值。
			if index+1 >= len(fields) || fields[index+1] != "******" && fields[index+1] != "'******'" {
				return false
			}
			index++
			continue
		}
		if strings.HasPrefix(field, "-p") {
			return false
		}
	}
	return true
}

// getTaskExecution 返回可复核的状态投影，不解析或返回进程事件与结果摘要原文。
func (s *Server) getTaskExecution(w http.ResponseWriter, r *http.Request, principal identity.Principal, taskID string) {
	summary, ok := s.loadAuthorizedTaskSummary(w, r, principal, taskID)
	if !ok {
		return
	}
	stage, progress := taskProgressEvidence(summary.Progress)
	response := taskExecutionResponse{
		SchedulingWaitReason: summary.SchedulingWaitReason,
		State:                summary.State, ExecutionID: summary.ExecutionID, ReconciliationRequired: summary.ReconciliationRequired,
		StageEvidence: stage, ProgressEvidence: progress, Progress: summary.Progress, StartedAt: optionalTaskTime(summary.StartedAt),
		FinishedAt: optionalTaskTime(summary.FinishedAt), UpdatedAt: summary.UpdatedAt.Format(time.RFC3339Nano),
		ElapsedMilliseconds: executionElapsedMilliseconds(summary.StartedAt, summary.FinishedAt),
		ResultSummary:       newTaskResultSummaryResponse(summary.ResultSummary, summary.OutputLocation, summary.TaskType),
		CancelAvailable:     s.realExecutionEnabled && !summary.ReconciliationRequired && (summary.State == "WAITING_SCHEDULE" || summary.State == "STARTING" || summary.State == "RUNNING"),
		CancelRequested:     summary.CancellationRequested || summary.State == "CANCELLING",
	}
	if !summary.CancellationDeadline.IsZero() {
		response.CancelDeadline = summary.CancellationDeadline.Format(time.RFC3339Nano)
	}
	if summary.ProcessEvidence != nil {
		response.ExitCode = summary.ProcessEvidence.ExitCode
		response.PlannedActualMatch = summary.ProcessEvidence.PlannedActualMatch
		response.ErrorCode = summary.ProcessEvidence.ErrorCode
		response.ErrorSummary = executionErrorSummary(summary.ProcessEvidence.ErrorCode)
	}
	if response.ErrorCode == "" && summary.State == "FAILED" {
		response.ErrorCode = store.ExecutionErrorEvidenceUnavailable
		response.ErrorSummary = executionErrorSummary(response.ErrorCode)
	}
	if summary.OutputLocation != nil {
		response.OutputLocation = &taskOutputLocationResponse{Kind: summary.OutputLocation.Kind, Value: summary.OutputLocation.Value, Redaction: summary.OutputLocation.Redaction}
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "item": response})
}

// cancelTask 创建一次可重放、自动失效的取消意图；真实进程终止由 Agent 在租约内完成。
func (s *Server) cancelTask(w http.ResponseWriter, r *http.Request, principal identity.Principal, taskID string) {
	if s.cancellations == nil || !s.realExecutionEnabled || s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "CANCEL_NOT_CONFIGURED", "当前环境未配置真实执行取消能力", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(key) < 16 || len(key) > 200 {
		writeError(w, http.StatusBadRequest, "IDEMPOTENCY_KEY_INVALID", "幂等键格式无效", false)
		return
	}
	executionID, err := identifier.NewUUIDV4()
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "REQUEST_ID_UNAVAILABLE", "请求标识暂时不可用", true, err)
		return
	}
	digestBytes := sha256.Sum256([]byte("CANCEL_EXPORT_TASK|" + taskID))
	now := time.Now().UTC()
	result, err := s.cancellations.RequestTaskCancellation(r.Context(), store.TaskCancellationRequest{
		TaskID: taskID, SubjectID: principal.ID, RequestID: requestID(w), IdempotencyKey: key,
		RequestDigest: hex.EncodeToString(digestBytes[:]), ExecutionID: executionID, Now: now, Deadline: now.Add(30 * time.Second),
	})
	switch {
	case errors.Is(err, store.ErrDataSourceNotFound):
		notFound(w, r)
		return
	case errors.Is(err, store.ErrIdempotencyConflict):
		writeError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "幂等键对应的请求内容不一致", false)
		return
	case errors.Is(err, store.ErrEventRejected):
		writeError(w, http.StatusConflict, "TASK_CANCELLATION_REJECTED", "任务当前状态不允许取消", false)
		return
	case err != nil:
		writeDependencyError(w, http.StatusServiceUnavailable, "TASK_CANCELLATION_UNAVAILABLE", "取消请求暂时不可用", true, err)
		return
	}
	response := taskCancellationResponse{TaskID: result.TaskID, ExecutionID: result.ExecutionID, State: result.State, CancellationRequestID: result.CancellationRequestID, CancelRequested: result.CancelRequested, Replayed: result.Replayed}
	if !result.CancellationDeadline.IsZero() {
		response.CancellationDeadline = result.CancellationDeadline.Format(time.RFC3339Nano)
	}
	status := http.StatusOK
	if result.State == "CANCELLING" {
		status = http.StatusAccepted
	}
	writeJSON(w, status, map[string]any{"requestId": requestID(w), "item": response})
}

// taskDerivationRequest 是派生草稿操作的请求体：只接受两种受控派生方式。
type taskDerivationRequest struct {
	Derivation string `json:"derivation"`
}

// rebuildTaskDraft 从已确认终态的冻结快照重建 v6 草稿，按领域规则区分可编辑新建与从头执行。
// 不复制凭据明文、预检查结果、风险确认、日志或执行事实；提交时仍按当前工具版本与参数元数据重新校验，
// 并生成新的预检查与风险确认。
func (s *Server) rebuildTaskDraft(w http.ResponseWriter, r *http.Request, principal identity.Principal, taskID string) {
	if s.tasks == nil || s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置任务派生依赖", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(key) < 16 || len(key) > 200 {
		writeError(w, http.StatusBadRequest, "IDEMPOTENCY_KEY_INVALID", "幂等键格式无效", false)
		return
	}
	var request taskDerivationRequest
	if !decodeBrowserJSON(w, r, &request) {
		return
	}
	if request.Derivation != "REBUILD_FROM_CONFIG" && request.Derivation != "RERUN_FROM_SCRATCH" {
		writeError(w, http.StatusBadRequest, "REQUEST_INVALID", "派生方式无效", false)
		return
	}
	source, err := s.tasks.GetAuthorizedTaskDerivationSource(r.Context(), taskID, principal.ID)
	if err != nil {
		if errors.Is(err, store.ErrDataSourceNotFound) {
			notFound(w, r)
			return
		}
		writeDependencyError(w, http.StatusServiceUnavailable, "TASK_QUERY_UNAVAILABLE", "任务暂时不可用", true, err)
		return
	}
	if source.TaskType == "OBLOADER_DIRECT_LOAD" {
		s.rebuildDirectLoadDraft(w, r, principal, source, request.Derivation, key)
		return
	}
	if source.TaskType == "OBLOADER_NORMAL_IMPORT" {
		s.rebuildNormalImportDraft(w, r, principal, source, request.Derivation, key)
		return
	}
	if s.drafts == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置导出草稿依赖", false)
		return
	}
	if source.TaskType != "" && source.TaskType != "OBDUMPER_EXPORT" || !exportdomain.CanDeriveTaskDraft(source.State, source.ReconciliationRequired, request.Derivation) {
		writeError(w, http.StatusUnprocessableEntity, "TASK_DERIVATION_UNAVAILABLE", "当前任务状态不允许此派生操作", false)
		return
	}
	if source.SnapshotVersion != "v2" {
		writeError(w, http.StatusUnprocessableEntity, "TASK_DERIVATION_UNSUPPORTED", "该任务快照版本不支持派生草稿", false)
		return
	}
	var stored struct {
		Config *store.ExportConfig `json:"config"`
	}
	if err := json.Unmarshal([]byte(source.SnapshotJSON), &stored); err != nil || stored.Config == nil {
		writeError(w, http.StatusServiceUnavailable, "TASK_SNAPSHOT_UNAVAILABLE", "任务快照暂时不可用", true)
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeDataSourceUse, source.DataSourceID) != nil || identity.Can(r.Context(), s.authorizer, principal, identity.ScopeNodeUse, source.NodeID) != nil {
		notFound(w, r)
		return
	}
	writeRequest := exportDraftWriteRequest{ConfigVersion: "v6", DataSourceID: source.DataSourceID, NodeID: source.NodeID, Config: stored.Config}
	normalized, err := normalizeExportDraftRequest(writeRequest)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "EXPORT_DRAFT_REJECTED", "来源任务配置不符合当前可派生边界", false)
		return
	}
	preview, _, _, err := s.generateNewExportDraft(r.Context(), normalized)
	if errors.Is(err, errGeneralizedGeneratorUnavailable) {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置泛化导出能力", false)
		return
	}
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "EXPORT_DRAFT_REJECTED", "来源任务配置不符合当前可派生边界", false)
		return
	}
	configVersion, configJSON, structured, err := buildDraftPersistence(writeRequest, normalized)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "EXPORT_DRAFT_REJECTED", "来源任务配置不符合当前可派生边界", false)
		return
	}
	draftID := newOpaqueID()
	if draftID == "" {
		writeError(w, http.StatusServiceUnavailable, "IDENTIFIER_UNAVAILABLE", "服务暂时不可用", true)
		return
	}
	now := time.Now().UTC()
	created, err := s.drafts.CreateExportDraft(r.Context(), store.ExportDraftCreate{
		ExportDraft: store.ExportDraft{
			DraftID: draftID, OwnerSubjectID: principal.ID, DataSourceID: source.DataSourceID, NodeID: source.NodeID,
			ToolVersion: preview.ToolVersion, MetadataVersion: preview.MetadataVersion, CapabilityVersion: preview.CapabilityVersion,
			ConfigVersion: configVersion, ConfigJSON: configJSON, ConfigFingerprint: preview.ConfigFingerprint, InvalidationJSON: `{}`,
			ObjectScopeJSON: structured.ObjectScopeJSON, ContentSelectionJSON: structured.ContentSelectionJSON, DataFormatJSON: structured.DataFormatJSON,
			OutputConfigJSON: structured.OutputConfigJSON, PerformanceConfigJSON: structured.PerformanceConfigJSON,
			FilterConfigJSON: structured.FilterConfigJSON, DDLBehaviorJSON: structured.DDLBehaviorJSON,
			SourceTaskID: source.TaskID, SourceDerivation: request.Derivation,
			CreatedAt: now, UpdatedAt: now,
		},
		RequestID: requestID(w), IdempotencyKey: key, RequestDigest: taskDerivationDigest(taskID, request.Derivation),
	})
	if err != nil {
		if errors.Is(err, store.ErrIdempotencyConflict) {
			writeError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "幂等键已用于不同请求", false)
			return
		}
		if errors.Is(err, store.ErrDataSourceNotFound) {
			writeError(w, http.StatusUnprocessableEntity, "DERIVED_DRAFT_SOURCE_UNAVAILABLE", "数据源或执行节点当前不可用于新草稿，请先恢复其可用性", false)
			return
		}
		writeDependencyError(w, http.StatusServiceUnavailable, "DERIVED_DRAFT_CREATE_FAILED", "派生草稿创建失败", true, err)
		return
	}
	status := http.StatusCreated
	if created.Replayed {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]any{"requestId": requestID(w), "draftId": created.DraftID, "sourceTaskId": source.TaskID, "derivation": request.Derivation, "taskType": "OBDUMPER_EXPORT", "replayed": created.Replayed})
}

// resumeTaskFromCheckpoint 从失败导出任务的冻结快照创建检查点继续任务（EX-I8）：
// 新任务继承原快照并追加官方 --retry，不重新执行预检查（检查点内含继续语义）。
// 资格条件由仓储层复验：失败终态 + dump.ckpt 存在 + 原预检查曾成功完成。
func (s *Server) resumeTaskFromCheckpoint(w http.ResponseWriter, r *http.Request, principal identity.Principal, taskID string) {
	if s.tasks == nil || s.csrf == nil || !s.realExecutionEnabled {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置任务派生依赖", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(key) < 16 || len(key) > 200 {
		writeError(w, http.StatusBadRequest, "IDEMPOTENCY_KEY_INVALID", "幂等键格式无效", false)
		return
	}
	derivedTaskID := newOpaqueID()
	if derivedTaskID == "" {
		writeError(w, http.StatusServiceUnavailable, "IDENTIFIER_UNAVAILABLE", "服务暂时不可用", true)
		return
	}
	now := time.Now().UTC()
	result, err := s.tasks.DeriveTaskFromCheckpoint(r.Context(), store.CheckpointResumeDerivation{
		TaskID: derivedTaskID, CreatorSubjectID: principal.ID, AuditActorID: principal.ID, SourceTaskID: taskID,
		RequestID: requestID(w), IdempotencyKey: key, RequestDigest: taskDerivationDigest(taskID, "CHECKPOINT_RESUME"), Now: now,
	})
	if err != nil {
		switch {
		case errors.Is(err, store.ErrDataSourceNotFound):
			notFound(w, r)
		case errors.Is(err, store.ErrCheckpointResumeUnavailable):
			writeError(w, http.StatusUnprocessableEntity, "CHECKPOINT_RESUME_UNAVAILABLE", "不满足检查点继续条件：任务不是失败终态，或输出目录没有可读 dump.ckpt，或快照已携带 --retry", false)
		case errors.Is(err, store.ErrPrecheckInvalid):
			writeError(w, http.StatusUnprocessableEntity, "CHECKPOINT_PRECHECK_UNAVAILABLE", "原预检查已失效，不能从检查点继续", false)
		case errors.Is(err, store.ErrIdempotencyConflict):
			writeError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "幂等键已用于不同请求", false)
		default:
			writeDependencyError(w, http.StatusServiceUnavailable, "TASK_DERIVATION_UNAVAILABLE", "检查点继续暂时不可用", true, err)
		}
		return
	}
	status := http.StatusCreated
	if result.Replayed {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]any{"requestId": requestID(w), "id": result.TaskID, "parentTaskId": taskID, "derivationKind": "CHECKPOINT_RESUME", "replayed": result.Replayed, "realExecutionEnabled": s.realExecutionEnabled})
}

// taskDerivationDigest 基于来源任务与派生方式生成幂等摘要（不含任何敏感字段）。
func taskDerivationDigest(taskID, derivation string) string {
	digest := sha256.Sum256([]byte(taskID + "|" + derivation))
	return hex.EncodeToString(digest[:])
}

const taskListDefaultPageSize = 10

type taskListCursor struct {
	SubjectDigest string `json:"subjectDigest"`
	SubmittedAt   string `json:"submittedAt"`
	TaskID        string `json:"taskId"`
}

// taskListResponse 是任务中心允许展示的最小字段集合。
// 阶段和进度没有可靠证据时只返回 UNAVAILABLE，不能从状态或时间猜测百分比。
type taskListResponse struct {
	Progress               *store.TaskProgress `json:"progress,omitempty"`
	ID                     string              `json:"id"`
	Type                   string              `json:"type"`
	DataSourceID           string              `json:"dataSourceId"`
	ObjectSummary          string              `json:"objectSummary,omitempty"`
	State                  string              `json:"state"`
	StageEvidence          string              `json:"stageEvidence"`
	ProgressEvidence       string              `json:"progressEvidence"`
	ReconciliationRequired bool                `json:"reconciliationRequired"`
	NodeID                 string              `json:"nodeId"`
	OwnedByCurrentUser     bool                `json:"ownedByCurrentUser"`
	SubmittedAt            string              `json:"submittedAt"`
	StartedAt              string              `json:"startedAt,omitempty"`
	FinishedAt             string              `json:"finishedAt,omitempty"`
	UpdatedAt              string              `json:"updatedAt"`
	// 以下为任务中心展示事实（DEC-050）：名称来自提交时冻结的展示事实，空值表示历史名称不可用。
	DisplayName       string   `json:"displayName"`
	DataSourceName    string   `json:"dataSourceName,omitempty"`
	DataSourceDeleted bool     `json:"dataSourceDeleted"`
	Environment       string   `json:"environment,omitempty"`
	NodeName          string   `json:"nodeName,omitempty"`
	NodeDeleted       bool     `json:"nodeDeleted"`
	CreatorName       string   `json:"creatorName,omitempty"`
	CancelRequested   bool     `json:"cancelRequested"`
	AvailableActions  []string `json:"availableActions"`
}

// listTasks 只返回当前主体拥有或按数据源明确授权的任务。
// 总页数同样仅基于该授权范围计算，不能作为全局任务数量或无权对象发现通道。
func (s *Server) listTasks(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if s.tasks == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置任务查询依赖", false)
		return
	}
	pageSize, ok := taskListPageSize(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "TASK_PAGE_SIZE_INVALID", "任务列表每页条数无效", false)
		return
	}
	query := store.TaskListQuery{SubjectID: principal.ID, Limit: pageSize, NodeID: r.URL.Query().Get("nodeId"), OwnedOnly: r.URL.Query().Get("scope") == "MINE"}
	query.GlobalRead = !query.OwnedOnly && s.hasGlobalTaskRead(r.Context(), principal)
	if r.URL.Query().Get("scope") == "ALL" && !query.GlobalRead {
		writeError(w, http.StatusForbidden, "TASK_SCOPE_DENIED", "当前身份无权读取全部任务", false)
		return
	}
	if len(r.URL.Query()["nodeId"]) > 1 || len(r.URL.Query()["scope"]) > 1 || len(query.NodeID) > 256 || strings.ContainsAny(query.NodeID, "/\\\r\n") || (r.URL.Query().Get("scope") != "" && r.URL.Query().Get("scope") != "ALL" && !query.OwnedOnly) {
		writeError(w, http.StatusBadRequest, "TASK_FILTER_INVALID", "任务查询范围无效", false)
		return
	}
	if err := parseTaskListFilters(r.URL.Query(), &query); err != nil {
		writeError(w, http.StatusBadRequest, "TASK_FILTER_INVALID", "任务筛选条件无效", false)
		return
	}
	if err := authorizeTaskCreatorFilter(&query); err != nil {
		writeError(w, http.StatusForbidden, "TASK_SCOPE_DENIED", "当前身份无权按其他创建人筛选", false)
		return
	}
	cursorSubject := taskListFilterDigestSubject(query)
	if cursorValue := strings.TrimSpace(r.URL.Query().Get("cursor")); cursorValue != "" {
		cursor, ok := decodeTaskListCursor(cursorValue, cursorSubject)
		if !ok {
			writeError(w, http.StatusBadRequest, "CURSOR_INVALID", "任务列表游标无效", false)
			return
		}
		query.BeforeSubmitted = cursor.BeforeSubmitted
		query.BeforeTaskID = cursor.BeforeTaskID
	}
	// 计数与列表共用同一授权及筛选谓词；缺少筛选计数能力的依赖失败关闭，不回退为未筛选总数。
	filtered, available := s.tasks.(interface {
		CountFilteredTaskSummaries(context.Context, store.TaskListQuery) (int, error)
	})
	if !available {
		writeError(w, http.StatusServiceUnavailable, "TASK_QUERY_UNAVAILABLE", "任务筛选暂时不可用", true)
		return
	}
	totalTasks, err := filtered.CountFilteredTaskSummaries(r.Context(), query)
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "TASK_QUERY_UNAVAILABLE", "任务列表暂时不可用", true, err)
		return
	}
	items, err := s.tasks.ListTaskSummaries(r.Context(), query)
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "TASK_QUERY_UNAVAILABLE", "任务列表暂时不可用", true, err)
		return
	}
	nextCursor := ""
	if len(items) > pageSize {
		last := items[pageSize-1]
		nextCursor = encodeTaskListCursor(cursorSubject, last.SubmittedAt, last.TaskID)
		items = items[:pageSize]
	}
	responses := make([]taskListResponse, 0, len(items))
	for _, item := range items {
		responses = append(responses, s.taskListProjection(item, principal.ID))
	}
	var nextCursorResponse any
	if nextCursor != "" {
		nextCursorResponse = nextCursor
	}
	totalPages := totalTasks / pageSize
	if totalTasks%pageSize != 0 {
		totalPages++
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "items": responses, "nextCursor": nextCursorResponse, "totalPages": totalPages})
}

// taskListPageSize 只接受经过产品确认的有限页大小，避免读取接口退化为无界数据枚举。
func taskListPageSize(r *http.Request) (int, bool) {
	values, present := r.URL.Query()["limit"]
	if !present {
		return taskListDefaultPageSize, true
	}
	if len(values) != 1 {
		return 0, false
	}
	limit, err := strconv.Atoi(strings.TrimSpace(values[0]))
	if err != nil {
		return 0, false
	}
	switch limit {
	case 10, 20, 50:
		return limit, true
	default:
		return 0, false
	}
}

func decodeTaskListCursor(value, subjectID string) (store.TaskListQuery, bool) {
	if len(value) > 2048 {
		return store.TaskListQuery{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || len(raw) > 1024 {
		return store.TaskListQuery{}, false
	}
	var cursor taskListCursor
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cursor); err != nil {
		return store.TaskListQuery{}, false
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return store.TaskListQuery{}, false
	}
	submittedAt, err := time.Parse(time.RFC3339Nano, cursor.SubmittedAt)
	if err != nil || subtle.ConstantTimeCompare([]byte(cursor.SubjectDigest), []byte(taskListSubjectDigest(subjectID))) != 1 ||
		strings.TrimSpace(cursor.TaskID) == "" || strings.ContainsAny(cursor.TaskID, "/\\") {
		return store.TaskListQuery{}, false
	}
	return store.TaskListQuery{BeforeSubmitted: submittedAt.UTC(), BeforeTaskID: cursor.TaskID}, true
}

func encodeTaskListCursor(subjectID string, submittedAt time.Time, taskID string) string {
	raw, err := json.Marshal(taskListCursor{SubjectDigest: taskListSubjectDigest(subjectID), SubmittedAt: submittedAt.UTC().Format(time.RFC3339Nano), TaskID: taskID})
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func taskListSubjectDigest(subjectID string) string {
	digest := sha256.Sum256([]byte("task-list-cursor-v1|" + subjectID))
	return hex.EncodeToString(digest[:])
}

func taskObjectSummary(database, table string) string {
	if database == "" {
		return table
	}
	if table == "" {
		return database
	}
	return database + "." + table
}

func optionalTaskTime(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.UTC().Format(time.RFC3339Nano)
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

// newOpaqueSecret 生成只用于一次性关联或机器身份的高熵 URL 安全字节序列。
// 调用方必须在摘要或响应完成后清零返回缓冲，不能把它加入审计、日志或持久化模型。
func newOpaqueSecret() []byte {
	randomBytes := make([]byte, 32)
	if _, err := rand.Read(randomBytes); err != nil {
		return nil
	}
	encoded := make([]byte, base64.RawURLEncoding.EncodedLen(len(randomBytes)))
	base64.RawURLEncoding.Encode(encoded, randomBytes)
	credential.Zero(randomBytes)
	return encoded
}

// getDataSource 先验证读取范围，再将不存在与超出读取范围统一映射为 404。
// 业务用户名只有在同一对象的管理范围已确认时才会进入详情投影。
func (s *Server) getDataSource(w http.ResponseWriter, r *http.Request, principal identity.Principal, dataSourceID string) {
	if s.dataSource == nil || s.authorizer == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置数据源 API 依赖", false)
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeDataSourceRead, dataSourceID) != nil {
		notFound(w, r)
		return
	}
	// 读取范围不能推定为管理范围。拒绝或无法确认管理范围时失败关闭为不回显用户名。
	includeUsername := identity.Can(r.Context(), s.authorizer, principal, identity.ScopeDataSourceWrite, dataSourceID) == nil
	summary, err := s.dataSource.GetDataSourceSummary(r.Context(), dataSourceID)
	if errors.Is(err, store.ErrDataSourceNotFound) {
		notFound(w, r)
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "DATA_SOURCE_QUERY_UNAVAILABLE", "数据源暂时不可用", true, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "item": newDataSourceDetailResponse(summary, includeUsername)})
}

// agentEnrollmentExchangeRequest 仅承载一次性关联所需的固定字段。
// 原始关联材料和机器凭据只在处理期间短时存在，绝不写入日志、审计或响应。
type agentEnrollmentExchangeRequest struct {
	RequestID          string `json:"requestId"`
	EnrollmentID       string `json:"enrollmentId"`
	EnrollmentMaterial string `json:"enrollmentMaterial"`
	AgentID            string `json:"agentId"`
	NodeID             string `json:"nodeId"`
	MachineCredential  string `json:"machineCredential"`
	ProtocolVersion    string `json:"protocolVersion"`
}

// agentHeartbeatRequest 是严格的 Agent 心跳信封。
// payload 只接受已登记的环境与容量摘要，不能退化为任意机器事实或远程操作指令。
type agentHeartbeatRequest struct {
	ProtocolVersion string                `json:"protocolVersion"`
	AgentID         string                `json:"agentId"`
	NodeID          string                `json:"nodeId"`
	BootID          string                `json:"bootId"`
	RequestID       string                `json:"requestId"`
	SentAt          string                `json:"sentAt"`
	PayloadType     string                `json:"payloadType"`
	Payload         agentHeartbeatPayload `json:"payload"`
}

// agentHeartbeatPayload 是本轮允许持久化的最小环境事实。
// 安装版本和无秘密诊断仅作只读事实；路径、命令、数据库及对象结果仍不在心跳中。
type agentHeartbeatPayload struct {
	Host                       *nodefacts.HostInventory        `json:"host,omitempty"`
	StartedAt                  *time.Time                      `json:"startedAt,omitempty"`
	RuntimeVersions            *nodefacts.RuntimeVersions      `json:"runtimeVersions,omitempty"`
	ExecutionObservation       *nodefacts.ExecutionObservation `json:"executionObservation,omitempty"`
	LogQueue                   *nodefacts.LogQueue             `json:"logQueue,omitempty"`
	MemoryTotalBytes           uint64                          `json:"memoryTotalBytes,omitempty"`
	MemoryAvailableBytes       uint64                          `json:"memoryAvailableBytes,omitempty"`
	OperatingSystem            string                          `json:"operatingSystem"`
	Architecture               string                          `json:"architecture"`
	AgentVersion               string                          `json:"agentVersion"`
	ObservedAt                 string                          `json:"observedAt"`
	CapacityTotal              int                             `json:"capacityTotal"`
	CapacityUsed               int                             `json:"capacityUsed"`
	CPUUsagePercent            *int                            `json:"cpuUsagePercent,omitempty"`
	MemoryUsagePercent         *int                            `json:"memoryUsagePercent,omitempty"`
	RuntimeConfigurationDigest string                          `json:"runtimeConfigurationDigest,omitempty"`
	DataRootUsages             []agentDataRootUsagePayload     `json:"dataRootUsages,omitempty"`
}

type agentDataRootUsagePayload struct {
	RootDigest     string `json:"rootDigest"`
	TotalBytes     uint64 `json:"totalBytes"`
	AvailableBytes uint64 `json:"availableBytes"`
}

// agentExecutionNodeEnvironmentCheckCompletionRequest 只承载固定本机运行时检查的稳定结果。
// 它不接受路径、命令、工具输出、连接参数或任意可扩展检查字段。
type agentExecutionNodeEnvironmentCheckCompletionRequest struct {
	agentPrecheckEnvelope
	Payload agentExecutionNodeEnvironmentCheckCompletionPayload `json:"payload"`
}

type agentExecutionNodeEnvironmentCheckCompletionPayload struct {
	Inspection    *nodefacts.RuntimeInspection `json:"inspection,omitempty"`
	FactsRevision int64                        `json:"factsRevision"`
	Status        string                       `json:"status"`
	Code          string                       `json:"code"`
}

// exchangeAgentEnrollment 原子消费一次性关联材料，并只返回不含机器凭据的绑定结果。
func (s *Server) exchangeAgentEnrollment(w http.ResponseWriter, r *http.Request) {
	if s.agentProtocol == nil {
		writeError(w, http.StatusServiceUnavailable, "AGENT_ENROLLMENT_NOT_CONFIGURED", "当前环境尚未配置 Agent 关联", false)
		return
	}
	var request agentEnrollmentExchangeRequest
	if !decodeAgentJSON(w, r, &request) {
		return
	}
	if request.ProtocolVersion != agentwire.Version {
		writeError(w, http.StatusBadRequest, "AGENT_PROTOCOL_VERSION_UNSUPPORTED", "Agent 协议版本不受支持", false)
		return
	}
	material := []byte(request.EnrollmentMaterial)
	machineCredential := []byte(request.MachineCredential)
	request.EnrollmentMaterial = ""
	request.MachineCredential = ""
	defer credential.Zero(material)
	defer credential.Zero(machineCredential)
	if len(material) < 32 || len(machineCredential) < 32 {
		writeError(w, http.StatusBadRequest, "AGENT_ENROLLMENT_INVALID", "Agent 关联请求无效", false)
		return
	}
	materialDigest := sha256.Sum256(material)
	credentialDigest := sha256.Sum256(machineCredential)
	result, err := s.agentProtocol.ExchangeAgentEnrollment(r.Context(), store.AgentEnrollmentExchange{
		EnrollmentID: request.EnrollmentID, NodeID: request.NodeID, AgentID: request.AgentID, RequestID: request.RequestID,
		ProtocolVersion: request.ProtocolVersion, EnrollmentMaterialDigest: materialDigest[:], CredentialDigest: credentialDigest[:], ExchangedAt: time.Now().UTC(),
	})
	if errors.Is(err, store.ErrEnrollmentRejected) || errors.Is(err, store.ErrAgentAlreadyAssociated) {
		writeError(w, http.StatusUnauthorized, "AGENT_ENROLLMENT_REJECTED", "Agent 关联请求已被拒绝", false)
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "AGENT_ENROLLMENT_UNAVAILABLE", "Agent 关联暂时不可用", true, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"requestId": requestID(w), "serverTime": time.Now().UTC().Format(time.RFC3339Nano), "status": "ENROLLED",
		"payload": map[string]any{"agentId": result.AgentID, "nodeId": result.NodeID, "protocolVersion": agentwire.Version, "replayed": result.Replayed, "realExecutionEnabled": false,
			"runtimeConfiguration": map[string]any{"platform": result.RuntimeConfiguration.Platform, "toolHome": result.RuntimeConfiguration.ToolHome, "javaPath": result.RuntimeConfiguration.JavaPath, "allowedRoots": result.RuntimeConfiguration.AllowedRoots, "revision": result.RuntimeConfiguration.Revision, "digest": result.RuntimeConfiguration.Digest}},
	})
}

// recordAgentHeartbeat 先验证 Bearer 机器凭据，再交叉校验信封中的 Agent 与节点绑定。
// 它只形成当前在线和只读机器事实，不会把环境状态写成正常、启用节点或开放任务领取。
func (s *Server) recordAgentHeartbeat(w http.ResponseWriter, r *http.Request) {
	if s.agentProtocol == nil {
		writeError(w, http.StatusServiceUnavailable, "AGENT_AUTHENTICATION_NOT_CONFIGURED", "当前环境尚未配置 Agent 机器认证", false)
		return
	}
	credentialDigest, ok := agentCredentialDigest(r)
	if !ok {
		writeError(w, http.StatusUnauthorized, "AGENT_AUTHENTICATION_FAILED", "Agent 机器认证失败", false)
		return
	}
	identity, err := s.agentProtocol.AuthenticateAgent(r.Context(), credentialDigest)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "AGENT_AUTHENTICATION_FAILED", "Agent 机器认证失败", false)
		return
	}
	var request agentHeartbeatRequest
	if !decodeAgentJSON(w, r, &request) {
		return
	}
	if request.ProtocolVersion != agentwire.Version || request.PayloadType != "HEARTBEAT" || request.AgentID != identity.AgentID || request.NodeID != identity.NodeID || request.ProtocolVersion != identity.ProtocolVersion {
		writeError(w, http.StatusUnauthorized, "AGENT_HEARTBEAT_REJECTED", "Agent 心跳请求已被拒绝", false)
		return
	}
	if _, err := time.Parse(time.RFC3339Nano, request.SentAt); err != nil {
		writeError(w, http.StatusBadRequest, "AGENT_REQUEST_INVALID", "Agent 请求无效", false)
		return
	}
	observedAt, err := time.Parse(time.RFC3339Nano, request.Payload.ObservedAt)
	if err != nil {
		writeError(w, http.StatusBadRequest, "AGENT_REQUEST_INVALID", "Agent 请求无效", false)
		return
	}
	now := time.Now().UTC()
	factsRevision, err := s.agentProtocol.RecordAgentHeartbeat(r.Context(), store.AgentHeartbeat{
		AgentID: request.AgentID, NodeID: request.NodeID, ProtocolVersion: request.ProtocolVersion, BootID: request.BootID,
		RequestID: request.RequestID, ObservedAt: observedAt.UTC(), ReceivedAt: now, CapacityTotal: request.Payload.CapacityTotal,
		CapacityUsed: request.Payload.CapacityUsed, Facts: store.AgentEnvironmentFacts{
			Host:      request.Payload.Host,
			StartedAt: request.Payload.StartedAt, RuntimeVersions: request.Payload.RuntimeVersions,
			ExecutionObservation: request.Payload.ExecutionObservation, LogQueue: request.Payload.LogQueue,
			OperatingSystem: request.Payload.OperatingSystem, Architecture: request.Payload.Architecture, AgentVersion: request.Payload.AgentVersion,
			ObservedAt: observedAt.UTC(), CPUUsagePercent: request.Payload.CPUUsagePercent, MemoryUsagePercent: request.Payload.MemoryUsagePercent,
			MemoryTotalBytes: request.Payload.MemoryTotalBytes, MemoryAvailableBytes: request.Payload.MemoryAvailableBytes,
			RuntimeConfigurationDigest: request.Payload.RuntimeConfigurationDigest, DataRootUsages: agentDataRootUsages(request.Payload.DataRootUsages),
		},
	})
	if errors.Is(err, store.ErrAgentHeartbeatRejected) {
		writeError(w, http.StatusUnauthorized, "AGENT_HEARTBEAT_REJECTED", "Agent 心跳请求已被拒绝", false)
		return
	}
	if errors.Is(err, store.ErrAgentHeartbeatConflict) {
		writeError(w, http.StatusConflict, "AGENT_HEARTBEAT_CONFLICT", "Agent 心跳请求与此前请求冲突", false)
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "AGENT_REQUEST_INVALID", "Agent 请求无效", false)
		return
	}
	servicelog.Event(r.Context(), slog.LevelDebug, "heartbeat", "agent.heartbeat_accepted", "已接受 Agent 心跳",
		slog.String("agent_request_id", request.RequestID), slog.String("agent_id", identity.AgentID), slog.String("node_id", identity.NodeID),
		slog.String("boot_id", request.BootID))
	environmentCheckID := ""
	versionProbeAllowed := false
	if s.agentEnvironmentChecks != nil {
		if refresher, ok := s.agentEnvironmentChecks.(AgentExecutionNodeEnvironmentCheckRefresher); ok {
			checkID := newOpaqueID()
			if checkID == "" {
				writeError(w, http.StatusServiceUnavailable, "IDENTIFIER_UNAVAILABLE", "服务暂时不可用", true)
				return
			}
			if _, refreshErr := refresher.EnsureCurrentExecutionNodeEnvironmentCheck(r.Context(), store.ExecutionNodeEnvironmentCheckRefresh{
				NodeID: identity.NodeID, AgentID: identity.AgentID, CheckID: checkID, RequestID: request.RequestID,
				FactsRevision: factsRevision, RequestedAt: now,
			}); refreshErr != nil {
				writeDependencyError(w, http.StatusServiceUnavailable, "AGENT_ENVIRONMENT_CHECK_UNAVAILABLE", "节点环境检查暂时不可用", true, refreshErr)
				return
			}
		}
		pending, found, pendingErr := s.agentEnvironmentChecks.GetPendingExecutionNodeEnvironmentCheck(r.Context(), identity.AgentID, identity.NodeID)
		if pendingErr != nil {
			writeDependencyError(w, http.StatusServiceUnavailable, "AGENT_ENVIRONMENT_CHECK_UNAVAILABLE", "节点环境检查暂时不可用", true, pendingErr)
			return
		}
		if found {
			environmentCheckID = pending.CheckID
			versionProbeAllowed = pending.VersionProbeAllowed
		}
	}
	payload := map[string]any{"factsRevision": factsRevision, "environmentStatus": "NOT_CHECKED", "environmentCheckId": environmentCheckID, "realExecutionEnabled": false}
	if versionProbeAllowed {
		payload["environmentVersionProbeAllowed"] = true
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"requestId": requestID(w), "serverTime": now.Format(time.RFC3339Nano), "status": "ACCEPTED",
		"payload": payload,
	})
}

func agentDataRootUsages(values []agentDataRootUsagePayload) []store.AgentDataRootUsage {
	if len(values) == 0 {
		return nil
	}
	result := make([]store.AgentDataRootUsage, 0, len(values))
	for _, value := range values {
		result = append(result, store.AgentDataRootUsage{RootDigest: value.RootDigest, TotalBytes: value.TotalBytes, AvailableBytes: value.AvailableBytes})
	}
	return result
}

// agentCredentialDigest 从 Bearer 头短时计算机器凭据摘要，避免把原始材料传入业务或日志层。
func agentCredentialDigest(r *http.Request) ([]byte, bool) {
	parts := strings.Fields(r.Header.Get("Authorization"))
	if len(parts) != 2 || parts[0] != "Bearer" || len(parts[1]) < 32 {
		return nil, false
	}
	value := []byte(parts[1])
	defer credential.Zero(value)
	digest := sha256.Sum256(value)
	return append([]byte(nil), digest[:]...), true
}

// agentPrecheckEnvelope 是受认证固定预检查共用的严格机器信封。
// 载荷由每个动作的专用类型承载，不能借此接收自由 JSON 或任意 Agent 指令。
type agentPrecheckEnvelope struct {
	ProtocolVersion string `json:"protocolVersion"`
	AgentID         string `json:"agentId"`
	NodeID          string `json:"nodeId"`
	BootID          string `json:"bootId"`
	RequestID       string `json:"requestId"`
	SentAt          string `json:"sentAt"`
	PayloadType     string `json:"payloadType"`
}

// agentPrecheckClaimNextRequest 只允许受认证 Agent 原子领取自身的下一条固定预检查。
// 载荷没有预检查或租约标识、路径、命令、SQL 或秘密，防止本机输入扩展为任意远程操作。
type agentPrecheckClaimNextRequest struct {
	agentPrecheckEnvelope
	Payload agentPrecheckClaimNextPayload `json:"payload"`
}

type agentPrecheckClaimNextPayload struct {
	Capability string `json:"capability"`
}

// agentPrecheckAcknowledgementRequest 只确认当前租约和服务端摘要。
type agentPrecheckAcknowledgementRequest struct {
	agentPrecheckEnvelope
	Payload agentPrecheckAcknowledgementPayload `json:"payload"`
}

type agentPrecheckAcknowledgementPayload struct {
	LeaseID       string `json:"leaseId"`
	LeaseEpoch    int64  `json:"leaseEpoch"`
	BindingDigest string `json:"bindingDigest"`
}

// agentPrecheckSecretResolveRequest 只允许 Agent 在已确认租约中请求固定数据库或存储秘密槽位。
// 请求体不含凭据引用、用户名、密码、路径、SQL 或命令，所有实际绑定均由控制面重读。
type agentPrecheckSecretResolveRequest struct {
	agentPrecheckEnvelope
	Payload agentPrecheckSecretResolvePayload `json:"payload"`
}

type agentPrecheckSecretResolvePayload struct {
	LeaseID       string `json:"leaseId"`
	LeaseEpoch    int64  `json:"leaseEpoch"`
	BindingDigest string `json:"bindingDigest"`
	Slot          string `json:"slot"`
}

// agentPrecheckCompletionRequest 只接收冻结用途对应的固定检查结果。
// 整体成功状态由服务端从每项结果派生，Agent 不能在请求体中声明成功。
type agentPrecheckCompletionRequest struct {
	agentPrecheckEnvelope
	Payload agentPrecheckCompletionPayload `json:"payload"`
}

type agentPrecheckCompletionPayload struct {
	DirectLoadConfigFingerprint string                       `json:"directLoadConfigFingerprint,omitempty"`
	InputManifest               *importfiles.Manifest        `json:"inputManifest,omitempty"`
	LeaseID                     string                       `json:"leaseId"`
	LeaseEpoch                  int64                        `json:"leaseEpoch"`
	BindingDigest               string                       `json:"bindingDigest"`
	Results                     []agentPrecheckResultPayload `json:"results"`
}

type agentPrecheckResultPayload struct {
	Check        agentpreflight.CheckID `json:"check"`
	Status       agentpreflight.Status  `json:"status"`
	EvidenceCode string                 `json:"evidenceCode"`
}

// agentConnectionTestEnvelope 是基础连接测试独立使用的严格机器信封。
// 它不复用 EXPORT_PREFLIGHT 载荷类型，避免对象、路径或工具检查字段进入基础连接测试。
type agentConnectionTestEnvelope struct {
	ProtocolVersion string `json:"protocolVersion"`
	AgentID         string `json:"agentId"`
	NodeID          string `json:"nodeId"`
	BootID          string `json:"bootId"`
	RequestID       string `json:"requestId"`
	SentAt          string `json:"sentAt"`
	PayloadType     string `json:"payloadType"`
}

// agentConnectionTestClaimNextRequest 不允许 Agent 提供测试标识、租约或连接输入。
// 控制面只会领取已经冻结到当前 Agent 和节点的下一条基础连接测试。
type agentConnectionTestClaimNextRequest struct {
	agentConnectionTestEnvelope
	Payload agentConnectionTestClaimNextPayload `json:"payload"`
}

type agentConnectionTestClaimNextPayload struct {
	Capability string `json:"capability"`
}

// agentConnectionTestAcknowledgementRequest 只确认当前租约和绑定摘要。
type agentConnectionTestAcknowledgementRequest struct {
	agentConnectionTestEnvelope
	Payload agentConnectionTestLeasePayload `json:"payload"`
}

// agentConnectionTestSecretResolveRequest 只能请求基础连接测试唯一的 DATABASE_CONNECTION 槽位。
// 请求体不能包含凭据引用、URL、SQL、路径、命令或秘密原文。
type agentConnectionTestSecretResolveRequest struct {
	agentConnectionTestEnvelope
	Payload agentConnectionTestSecretPayload `json:"payload"`
}

type agentConnectionTestLeasePayload struct {
	LeaseID       string `json:"leaseId"`
	LeaseEpoch    int64  `json:"leaseEpoch"`
	BindingDigest string `json:"bindingDigest"`
}

type agentConnectionTestSecretPayload struct {
	LeaseID       string `json:"leaseId"`
	LeaseEpoch    int64  `json:"leaseEpoch"`
	BindingDigest string `json:"bindingDigest"`
	Slot          string `json:"slot"`
}

// agentConnectionTestCompletionRequest 只接收固定的基础连接测试结论。
// Agent 不能提交 JDBC 原始异常、连接信息、任意成功布尔值或其他自由文本。
type agentConnectionTestCompletionRequest struct {
	agentConnectionTestEnvelope
	Payload agentConnectionTestCompletionPayload `json:"payload"`
}

type agentConnectionTestCompletionPayload struct {
	LeaseID       string `json:"leaseId"`
	LeaseEpoch    int64  `json:"leaseEpoch"`
	BindingDigest string `json:"bindingDigest"`
	Status        string `json:"status"`
	EvidenceCode  string `json:"evidenceCode"`
	// SysVerificationStatus/SysEvidenceCode 是可选的 sys 凭据验证结果（与数据库结果相互独立）。
	SysVerificationStatus string                `json:"sysVerificationStatus"`
	SysEvidenceCode       string                `json:"sysEvidenceCode"`
	CatalogObjects        []string              `json:"catalogObjects"`
	CatalogGroups         []catalogresult.Group `json:"catalogGroups"`
	CatalogTruncated      bool                  `json:"catalogTruncated"`
}

// authenticatedPrecheckAgent 使用独立机器凭据认证预检查请求。
// 浏览器身份、关联材料和任意请求头都不能代替已登记机器身份。
func (s *Server) authenticatedPrecheckAgent(w http.ResponseWriter, r *http.Request) (store.AgentIdentity, bool) {
	if s.agentProtocol == nil || s.agentPrechecks == nil || s.precheckTTL <= 0 {
		writeError(w, http.StatusServiceUnavailable, "AGENT_PRECHECK_NOT_CONFIGURED", "当前环境尚未配置受认证 Agent 预检查", false)
		return store.AgentIdentity{}, false
	}
	credentialDigest, ok := agentCredentialDigest(r)
	if !ok {
		writeError(w, http.StatusUnauthorized, "AGENT_AUTHENTICATION_FAILED", "Agent 机器认证失败", false)
		return store.AgentIdentity{}, false
	}
	machine, err := s.agentProtocol.AuthenticateAgent(r.Context(), credentialDigest)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "AGENT_AUTHENTICATION_FAILED", "Agent 机器认证失败", false)
		return store.AgentIdentity{}, false
	}
	return machine, true
}

func validPrecheckEnvelope(machine store.AgentIdentity, envelope agentPrecheckEnvelope, payloadType string) bool {
	if envelope.ProtocolVersion != agentwire.Version || envelope.ProtocolVersion != machine.ProtocolVersion || envelope.PayloadType != payloadType ||
		envelope.AgentID != machine.AgentID || envelope.NodeID != machine.NodeID ||
		!validAgentPrecheckOpaque(envelope.BootID) || !validAgentPrecheckOpaque(envelope.RequestID) {
		return false
	}
	_, err := time.Parse(time.RFC3339Nano, envelope.SentAt)
	return err == nil
}

func validAgentPrecheckOpaque(value string) bool {
	return strings.TrimSpace(value) != "" && len(value) <= 256 && !strings.ContainsRune(value, 0)
}

func validAgentPrecheckPathID(value string) bool {
	return validAgentPrecheckOpaque(value) && !strings.ContainsAny(value, "/\\?#:")
}

func validAgentPrecheckDigest(value string) bool {
	if len(value) != 64 {
		return false
	}
	decoded, err := hex.DecodeString(value)
	if err != nil || len(decoded) != sha256.Size {
		return false
	}
	return value == strings.ToLower(value)
}

// authenticatedExecutionNodeEnvironmentCheckAgent 使用机器凭据认证固定环境检查回执。
// 它不复用预检查依赖，避免“节点启用前检查”被错误绑定到某个导出草稿或秘密槽位。
func (s *Server) authenticatedExecutionNodeEnvironmentCheckAgent(w http.ResponseWriter, r *http.Request) (store.AgentIdentity, bool) {
	if s.agentProtocol == nil || s.agentEnvironmentChecks == nil {
		writeError(w, http.StatusServiceUnavailable, "AGENT_ENVIRONMENT_CHECK_NOT_CONFIGURED", "当前环境尚未配置受认证 Agent 环境检查", false)
		return store.AgentIdentity{}, false
	}
	credentialDigest, ok := agentCredentialDigest(r)
	if !ok {
		writeError(w, http.StatusUnauthorized, "AGENT_AUTHENTICATION_FAILED", "Agent 机器认证失败", false)
		return store.AgentIdentity{}, false
	}
	machine, err := s.agentProtocol.AuthenticateAgent(r.Context(), credentialDigest)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "AGENT_AUTHENTICATION_FAILED", "Agent 机器认证失败", false)
		return store.AgentIdentity{}, false
	}
	return machine, true
}

// completeAuthenticatedExecutionNodeEnvironmentCheck 持久化当前 Agent 对唯一固定运行时检查的结果。
// 检查项和证据码均为协议常量；只接收固化路径事实，拒绝命令、异常文本或自由结果字段。
func (s *Server) completeAuthenticatedExecutionNodeEnvironmentCheck(w http.ResponseWriter, r *http.Request, checkID string) {
	machine, ok := s.authenticatedExecutionNodeEnvironmentCheckAgent(w, r)
	if !ok {
		return
	}
	var request agentExecutionNodeEnvironmentCheckCompletionRequest
	if !decodeAgentJSON(w, r, &request) {
		return
	}
	if !validPrecheckEnvelope(machine, request.agentPrecheckEnvelope, "EXECUTION_NODE_ENVIRONMENT_CHECK_COMPLETE") ||
		!validAgentPrecheckPathID(checkID) || request.Payload.FactsRevision < 1 ||
		!validExecutionNodeEnvironmentCheckResult(request.Payload.Status, request.Payload.Code) || nodefacts.ValidateInspection(request.Payload.Inspection) != nil {
		writeError(w, http.StatusBadRequest, "AGENT_REQUEST_INVALID", "Agent 请求无效", false)
		return
	}
	err := s.agentEnvironmentChecks.CompleteExecutionNodeEnvironmentCheck(r.Context(), store.AgentExecutionNodeEnvironmentCheckCompletion{
		Inspection: request.Payload.Inspection,
		NodeID:     machine.NodeID, AgentID: machine.AgentID, CheckID: checkID, FactsRevision: request.Payload.FactsRevision,
		Status: request.Payload.Status, Code: request.Payload.Code, RequestID: request.RequestID, CompletedAt: time.Now().UTC(),
	})
	if errors.Is(err, store.ErrExecutionNodeEnvironmentCheckRequired) {
		writeError(w, http.StatusConflict, "ENVIRONMENT_CHECK_REJECTED", "节点环境检查已失效，请等待下一次心跳", false)
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "AGENT_ENVIRONMENT_CHECK_UNAVAILABLE", "节点环境检查暂时不可用", true, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"requestId": requestID(w), "serverTime": time.Now().UTC().Format(time.RFC3339Nano), "status": "ENVIRONMENT_CHECK_COMPLETED",
		"payload": map[string]any{"realExecutionEnabled": false},
	})
}

func validExecutionNodeEnvironmentCheckResult(status, code string) bool {
	return (status == "PASSED" && code == "TOOL_RUNTIME_READY") ||
		(status == "FAILED" && (code == "TOOL_RUNTIME_INVALID" || code == "TOOL_RUNTIME_UNAVAILABLE"))
}

// agentPrecheckRequestDigest 对已验证的机器信封和固定载荷生成稳定摘要。
// 摘要让同一个 requestId 只能安全重放完全相同的操作，不能跨操作或改变绑定复用。
func agentPrecheckRequestDigest(operation string, envelope agentPrecheckEnvelope, precheckID string, payload any) string {
	raw, err := json.Marshal(struct {
		Operation       string `json:"operation"`
		ProtocolVersion string `json:"protocolVersion"`
		AgentID         string `json:"agentId"`
		NodeID          string `json:"nodeId"`
		BootID          string `json:"bootId"`
		RequestID       string `json:"requestId"`
		SentAt          string `json:"sentAt"`
		PayloadType     string `json:"payloadType"`
		PrecheckID      string `json:"precheckId"`
		Payload         any    `json:"payload"`
	}{
		Operation: operation, ProtocolVersion: envelope.ProtocolVersion, AgentID: envelope.AgentID,
		NodeID: envelope.NodeID, BootID: envelope.BootID, RequestID: envelope.RequestID,
		SentAt: envelope.SentAt, PayloadType: envelope.PayloadType, PrecheckID: precheckID, Payload: payload,
	})
	if err != nil {
		return ""
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

// writeAgentPrecheckResponse 保持 Agent 客户端可验证的严格响应信封。
// 载荷只包含当前动作的最小安全投影，避免将内部租约、错误或秘密扩散到 Agent 状态文件。
func writeAgentPrecheckResponse(w http.ResponseWriter, status string, payload any) {
	writeJSON(w, http.StatusOK, map[string]any{
		"requestId": requestID(w), "serverTime": time.Now().UTC().Format(time.RFC3339Nano), "status": status, "payload": payload,
	})
}

func writeAgentPrecheckStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrIdempotencyConflict):
		writeError(w, http.StatusConflict, "PRECHECK_REQUEST_CONFLICT", "预检查请求与此前请求冲突", false)
	case errors.Is(err, store.ErrPrecheckLeaseExpired):
		writeError(w, http.StatusConflict, "PRECHECK_LEASE_EXPIRED", "预检查租约已过期", false)
	case errors.Is(err, store.ErrPrecheckLeaseRejected), errors.Is(err, store.ErrPrecheckInvalid):
		writeError(w, http.StatusConflict, "PRECHECK_LEASE_REJECTED", "预检查租约无效", false)
	default:
		writeDependencyError(w, http.StatusServiceUnavailable, "PRECHECK_PROTOCOL_UNAVAILABLE", "预检查协议暂时不可用", true, err)
	}
}

// authenticatedConnectionTestAgent 使用独立租约依赖校验基础连接测试的机器身份。
// 浏览器身份、关联材料和任意请求头都不能替代已经登记的 Agent 机器凭据。
func (s *Server) authenticatedConnectionTestAgent(w http.ResponseWriter, r *http.Request) (store.AgentIdentity, bool) {
	if s.agentProtocol == nil || s.agentConnectionTests == nil || s.connectionTestTTL <= 0 {
		writeError(w, http.StatusServiceUnavailable, "AGENT_CONNECTION_TEST_NOT_CONFIGURED", "当前环境尚未配置受认证 Agent 连接测试", false)
		return store.AgentIdentity{}, false
	}
	credentialDigest, ok := agentCredentialDigest(r)
	if !ok {
		writeError(w, http.StatusUnauthorized, "AGENT_AUTHENTICATION_FAILED", "Agent 机器认证失败", false)
		return store.AgentIdentity{}, false
	}
	machine, err := s.agentProtocol.AuthenticateAgent(r.Context(), credentialDigest)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "AGENT_AUTHENTICATION_FAILED", "Agent 机器认证失败", false)
		return store.AgentIdentity{}, false
	}
	return machine, true
}

// validConnectionTestEnvelope 将基础连接测试限定为当前已认证 Agent 的固定信封。
// sentAt 仅用于协议可审计性，租约和过期判定一律使用控制面时钟。
func validConnectionTestEnvelope(machine store.AgentIdentity, envelope agentConnectionTestEnvelope, payloadType string) bool {
	if envelope.ProtocolVersion != agentwire.Version || envelope.ProtocolVersion != machine.ProtocolVersion || envelope.PayloadType != payloadType ||
		envelope.AgentID != machine.AgentID || envelope.NodeID != machine.NodeID ||
		!validAgentPrecheckOpaque(envelope.BootID) || !validAgentPrecheckOpaque(envelope.RequestID) {
		return false
	}
	_, err := time.Parse(time.RFC3339Nano, envelope.SentAt)
	return err == nil
}

// agentConnectionTestRequestDigest 让相同 requestId 只能重放完全相同的基础连接测试动作。
// 操作、测试标识和载荷均进入摘要，防止跨动作、跨租约或跨绑定复用。
func agentConnectionTestRequestDigest(operation string, envelope agentConnectionTestEnvelope, connectionTestID string, payload any) string {
	raw, err := json.Marshal(struct {
		Operation        string `json:"operation"`
		ProtocolVersion  string `json:"protocolVersion"`
		AgentID          string `json:"agentId"`
		NodeID           string `json:"nodeId"`
		BootID           string `json:"bootId"`
		RequestID        string `json:"requestId"`
		SentAt           string `json:"sentAt"`
		PayloadType      string `json:"payloadType"`
		ConnectionTestID string `json:"connectionTestId"`
		Payload          any    `json:"payload"`
	}{
		Operation: operation, ProtocolVersion: envelope.ProtocolVersion, AgentID: envelope.AgentID, NodeID: envelope.NodeID,
		BootID: envelope.BootID, RequestID: envelope.RequestID, SentAt: envelope.SentAt, PayloadType: envelope.PayloadType,
		ConnectionTestID: connectionTestID, Payload: payload,
	})
	if err != nil {
		return ""
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

// writeAgentConnectionTestResponse 固定 Agent 响应信封，避免 Agent 客户端接受无结构或带秘密的响应。
func writeAgentConnectionTestResponse(w http.ResponseWriter, status string, payload any) {
	writeJSON(w, http.StatusOK, map[string]any{
		"requestId": requestID(w), "serverTime": time.Now().UTC().Format(time.RFC3339Nano), "status": status, "payload": payload,
	})
}

func writeAgentConnectionTestStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrIdempotencyConflict):
		writeError(w, http.StatusConflict, "CONNECTION_TEST_REQUEST_CONFLICT", "连接测试请求与此前请求冲突", false)
	case errors.Is(err, store.ErrDataSourceConnectionTestLeaseExpired):
		writeError(w, http.StatusConflict, "CONNECTION_TEST_LEASE_EXPIRED", "连接测试租约已过期", false)
	case errors.Is(err, store.ErrDataSourceConnectionTestLeaseRejected), errors.Is(err, store.ErrDataSourceConnectionTestInvalid):
		writeError(w, http.StatusConflict, "CONNECTION_TEST_LEASE_REJECTED", "连接测试租约无效", false)
	default:
		writeDependencyError(w, http.StatusServiceUnavailable, "CONNECTION_TEST_PROTOCOL_UNAVAILABLE", "连接测试协议暂时不可用", true, err)
	}
}

// claimNextAuthenticatedPrecheck 在单个服务端事务内选择并领取当前机器的下一条固定预检查。
// 请求不能指定预检查或租约；领取只写入 SQLite 租约与回执，不请求秘密、不连接数据库且不启动任何工具。
func (s *Server) claimNextAuthenticatedPrecheck(w http.ResponseWriter, r *http.Request) {
	machine, ok := s.authenticatedPrecheckAgent(w, r)
	if !ok {
		return
	}
	var request agentPrecheckClaimNextRequest
	if !decodeAgentJSON(w, r, &request) {
		return
	}
	if !validPrecheckEnvelope(machine, request.agentPrecheckEnvelope, "EXPORT_PREFLIGHT_CLAIM_NEXT") || request.Payload.Capability != string(agentpreflight.CapabilityExportPreflight) {
		writeError(w, http.StatusBadRequest, "AGENT_REQUEST_INVALID", "Agent 请求无效", false)
		return
	}
	leaseID, err := identifier.NewUUIDV4()
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "PRECHECK_PROTOCOL_UNAVAILABLE", "预检查协议暂时不可用", true, err)
		return
	}
	now := time.Now().UTC()
	grant, found, err := s.agentPrechecks.ClaimNextPrecheck(r.Context(), store.PrecheckClaimNext{
		AgentID: machine.AgentID, NodeID: machine.NodeID, LeaseID: leaseID, RequestID: request.RequestID,
		RequestDigest: agentPrecheckRequestDigest("CLAIM_NEXT", request.agentPrecheckEnvelope, "", request.Payload), LeaseTTL: s.precheckTTL, Now: now,
	})
	if err != nil {
		writeAgentPrecheckStoreError(w, err)
		return
	}
	if !found {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeAgentPrecheckResponse(w, "PRECHECK_CLAIMED", map[string]any{
		"precheckId": grant.PrecheckID, "leaseId": grant.LeaseID, "leaseEpoch": grant.LeaseEpoch,
		"expiresAt": grant.ExpiresAt.Format(time.RFC3339Nano),
		"binding": map[string]any{
			"precheckId": grant.Binding.PrecheckID, "nodeId": grant.Binding.NodeID, "draftRevision": grant.Binding.DraftRevision,
			"configFingerprint": grant.Binding.ConfigFingerprint, "credentialRevision": grant.Binding.CredentialRevision,
			"nodeFactsVersion": grant.Binding.NodeFactsRevision,
		},
		"bindingDigest": grant.Binding.BindingDigest,
		// EX-I6：检查清单按冻结草稿的输出类型派生——本地保持冻结六项，对象存储使用存储形态清单。
		"checkSet":             precheckChecksForContext(grant.ExecutionContext),
		"realExecutionEnabled": false,
		"executionContext":     precheckExecutionContextPayload(grant.ExecutionContext),
	})
}

// precheckExecutionContextPayload 把持久化上下文投影为 Agent 协议载荷；
// 对象存储输出附带受控存储目标段（不含密钥），本地输出缺省。
func precheckExecutionContextPayload(context store.PrecheckExecutionContext) map[string]any {
	if context.DirectLoad != nil {
		return map[string]any{"directLoad": context.DirectLoad, "checkKind": context.CheckKind, "compatibilityMode": context.CompatibilityMode, "database": context.Database, "contentKind": context.ContentKind, "targetPlatform": context.TargetPlatform, "allowedRoots": context.AllowedRoots, "resourceRequirement": context.ResourceRequirement}
	}
	if context.NormalImport != nil {
		return map[string]any{"normalImport": context.NormalImport, "checkKind": context.CheckKind, "compatibilityMode": context.CompatibilityMode, "database": context.Database, "contentKind": context.ContentKind, "targetPlatform": context.TargetPlatform, "allowedRoots": context.AllowedRoots, "resourceRequirement": context.ResourceRequirement}
	}
	payload := map[string]any{
		"compatibilityMode": context.CompatibilityMode,
		"database":          context.Database, "objects": context.Objects, "objectTypes": context.ObjectTypes,
		"contentKind": context.ContentKind,
		"outputPath":  context.OutputPath, "targetPlatform": context.TargetPlatform,
		"logPath": context.LogPath, "skipCheckDir": context.SkipCheckDir,
		"allowedRoots": context.AllowedRoots, "outputKind": context.OutputKind,
		"resourceRequirement": context.ResourceRequirement,
	}
	if len(context.IncludeColumnNames) > 0 {
		payload["includeColumnNames"] = context.IncludeColumnNames
	}
	if len(context.ExcludeColumnNames) > 0 {
		payload["excludeColumnNames"] = context.ExcludeColumnNames
	}
	if len(context.Partitions) > 0 {
		payload["partitions"] = context.Partitions
	}
	// 未启用时省略新字段，保持历史预检查租约的协议形状。
	if context.WeakRead {
		payload["weakRead"] = true
	}
	if context.EnableHiddenPk {
		payload["enableHiddenPk"] = true
	}
	if context.AddExtraMessage {
		payload["addExtraMessage"] = true
	}
	if context.StorageTarget != nil {
		payload["storageTarget"] = map[string]any{
			"provider": context.StorageTarget.Provider, "uri": context.StorageTarget.URI,
			"endpoint": context.StorageTarget.Endpoint, "tmpPath": context.StorageTarget.TmpPath,
		}
	}
	return payload
}

// acknowledgeAuthenticatedPrecheck 持久化 Agent 对当前租约和固定检查集的确认。
// 不确认的租约不能提交检查结果，避免响应丢失后将未知绑定误当成可完成。
func (s *Server) acknowledgeAuthenticatedPrecheck(w http.ResponseWriter, r *http.Request, precheckID string) {
	machine, ok := s.authenticatedPrecheckAgent(w, r)
	if !ok {
		return
	}
	var request agentPrecheckAcknowledgementRequest
	if !decodeAgentJSON(w, r, &request) {
		return
	}
	if !validPrecheckEnvelope(machine, request.agentPrecheckEnvelope, "EXPORT_PREFLIGHT_ACKNOWLEDGE_LEASE") || !validAgentPrecheckPathID(precheckID) ||
		!validAgentPrecheckOpaque(request.Payload.LeaseID) || request.Payload.LeaseEpoch < 1 || !validAgentPrecheckDigest(request.Payload.BindingDigest) {
		writeError(w, http.StatusBadRequest, "AGENT_REQUEST_INVALID", "Agent 请求无效", false)
		return
	}
	_, err := s.agentPrechecks.AcknowledgePrecheck(r.Context(), store.PrecheckAcknowledgement{
		AgentID: machine.AgentID, PrecheckID: precheckID, LeaseID: request.Payload.LeaseID, LeaseEpoch: request.Payload.LeaseEpoch,
		BindingDigest: request.Payload.BindingDigest, RequestID: request.RequestID,
		RequestDigest: agentPrecheckRequestDigest("ACKNOWLEDGE", request.agentPrecheckEnvelope, precheckID, request.Payload), Now: time.Now().UTC(),
	})
	if err != nil {
		writeAgentPrecheckStoreError(w, err)
		return
	}
	writeAgentPrecheckResponse(w, "PRECHECK_LEASE_ACKNOWLEDGED", map[string]any{"realExecutionEnabled": false})
}

// resolveAuthenticatedPrecheckSecret 在已确认短租约中返回受控数据库或存储秘密槽位。
// 槽位仅以短时字节在 HTTPS 响应中存在；本函数不缓存明文，也不会把它写入审计、错误或 SQLite。
func (s *Server) resolveAuthenticatedPrecheckSecret(w http.ResponseWriter, r *http.Request, precheckID string) {
	machine, ok := s.authenticatedPrecheckAgent(w, r)
	if !ok {
		return
	}
	if s.precheckSecrets == nil || s.decryptor == nil {
		writeError(w, http.StatusServiceUnavailable, "PRECHECK_SECRET_RESOLUTION_NOT_CONFIGURED", "当前环境尚未配置预检查秘密槽位", false)
		return
	}
	var request agentPrecheckSecretResolveRequest
	if !decodeAgentJSON(w, r, &request) {
		return
	}
	if !validPrecheckEnvelope(machine, request.agentPrecheckEnvelope, "EXPORT_PREFLIGHT_RESOLVE_SECRET_SLOTS") ||
		!validAgentPrecheckPathID(precheckID) || !validAgentPrecheckOpaque(request.Payload.LeaseID) ||
		request.Payload.LeaseEpoch < 1 || !validAgentPrecheckDigest(request.Payload.BindingDigest) ||
		(request.Payload.Slot != "DATABASE_CONNECTION" && request.Payload.Slot != "STORAGE_CREDENTIAL") {
		writeError(w, http.StatusBadRequest, "AGENT_REQUEST_INVALID", "Agent 请求无效", false)
		return
	}
	if request.Payload.Slot == "STORAGE_CREDENTIAL" {
		s.resolveAuthenticatedPrecheckStorageCredential(w, r, precheckID, machine, request)
		return
	}
	now := time.Now().UTC()
	requestDigest := agentPrecheckRequestDigest("RESOLVE_SECRET", request.agentPrecheckEnvelope, precheckID, request.Payload)
	encrypted, err := s.precheckSecrets.ResolvePrecheckDatabaseConnection(r.Context(), store.PrecheckSecretResolutionRequest{
		AgentID: machine.AgentID, PrecheckID: precheckID, LeaseID: request.Payload.LeaseID,
		LeaseEpoch: request.Payload.LeaseEpoch, BindingDigest: request.Payload.BindingDigest,
		RequestID: request.RequestID, RequestDigest: requestDigest, Now: now,
	})
	if err != nil {
		writeAgentPrecheckStoreError(w, err)
		return
	}
	defer encrypted.Destroy()
	if encrypted.CheckKind == "DIRECT_LOAD_PREFLIGHT" && !s.directLoadProbeEnabled {
		writeAgentPrecheckStoreError(w, store.ErrPrecheckLeaseRejected)
		return
	}
	finish := func(succeeded bool) error {
		return s.precheckSecrets.FinishPrecheckSecretResolution(r.Context(), store.PrecheckSecretResolutionOutcome{
			AgentID: machine.AgentID, PrecheckID: precheckID, LeaseID: request.Payload.LeaseID,
			LeaseEpoch: request.Payload.LeaseEpoch, BindingDigest: request.Payload.BindingDigest,
			RequestID: request.RequestID, RequestDigest: requestDigest, Succeeded: succeeded, Now: time.Now().UTC(),
		})
	}
	owner := identity.Principal{Type: identity.BrowserPrincipal, ID: encrypted.OwnerSubjectID}
	dataSourceAuthorizationErr := identity.Can(r.Context(), s.authorizer, owner, identity.ScopeDataSourceUse, encrypted.DataSourceID)
	nodeAuthorizationErr := identity.Can(r.Context(), s.authorizer, owner, identity.ScopeNodeUse, encrypted.NodeID)
	if identity.Validate(owner, identity.BrowserPrincipal) != nil || dataSourceAuthorizationErr != nil || nodeAuthorizationErr != nil {
		if finishErr := finish(false); finishErr != nil {
			writeAgentPrecheckStoreError(w, finishErr)
			return
		}
		writeAgentPrecheckStoreError(w, store.ErrPrecheckLeaseRejected)
		return
	}
	plaintext, decryptErr := s.decryptor.Decrypt(credential.Envelope{
		FormatVersion: credential.FormatVersion,
		KeyID:         encrypted.KeyID,
		Reference: credential.Reference{
			CredentialID: encrypted.CredentialID,
			Revision:     encrypted.Revision,
			SecretType:   credential.DatabasePassword,
			DataSourceID: encrypted.DataSourceID,
		},
		Nonce:      encrypted.Nonce,
		Ciphertext: encrypted.Ciphertext,
	})
	if decryptErr != nil {
		finishErr := finish(false)
		if finishErr != nil {
			writeAgentPrecheckStoreError(w, finishErr)
			return
		}
		writeDependencyError(w, http.StatusServiceUnavailable, "PRECHECK_SECRET_RESOLUTION_UNAVAILABLE", "预检查秘密槽位暂时不可用", true, decryptErr)
		return
	}
	defer credential.Zero(plaintext)
	sysPlaintext, sysErr := s.decryptExportSysCredential(encrypted.SysCredential, encrypted.DataSourceID)
	if sysErr != nil {
		_ = finish(false)
		writeDependencyError(w, http.StatusServiceUnavailable, "PRECHECK_SECRET_RESOLUTION_UNAVAILABLE", "预检查秘密槽位暂时不可用", true, sysErr)
		return
	}
	defer credential.Zero(sysPlaintext)
	if err := finish(true); err != nil {
		writeAgentPrecheckStoreError(w, err)
		return
	}
	writeAgentPrecheckResponse(w, "PRECHECK_SECRET_SLOTS_RESOLVED", map[string]any{
		"agentRequestId":       request.RequestID,
		"precheckId":           precheckID,
		"leaseId":              request.Payload.LeaseID,
		"leaseEpoch":           request.Payload.LeaseEpoch,
		"bindingDigest":        request.Payload.BindingDigest,
		"slot":                 "DATABASE_CONNECTION",
		"connection":           exportConnectionPayload(encrypted.Host, encrypted.Port, encrypted.Username, plaintext, encrypted.SysCredential, sysPlaintext),
		"realExecutionEnabled": false,
	})
}

// resolveAuthenticatedPrecheckStorageCredential 只在受控 STORAGE_AUTH 阶段返回对象存储密钥对。
// 它独立于数据库槽位创建请求回执；每个槽位只解密自己的信封，并在响应写出前重新验证所有者、数据源与节点范围。
func (s *Server) resolveAuthenticatedPrecheckStorageCredential(w http.ResponseWriter, r *http.Request, precheckID string, machine store.AgentIdentity, request agentPrecheckSecretResolveRequest) {
	now := time.Now().UTC()
	requestDigest := agentPrecheckRequestDigest("RESOLVE_SECRET", request.agentPrecheckEnvelope, precheckID, request.Payload)
	encrypted, err := s.precheckSecrets.ResolvePrecheckStorageCredential(r.Context(), store.PrecheckSecretResolutionRequest{
		AgentID: machine.AgentID, PrecheckID: precheckID, LeaseID: request.Payload.LeaseID,
		LeaseEpoch: request.Payload.LeaseEpoch, BindingDigest: request.Payload.BindingDigest,
		RequestID: request.RequestID, RequestDigest: requestDigest, Now: now,
	})
	if err != nil {
		writeAgentPrecheckStoreError(w, err)
		return
	}
	defer encrypted.Destroy()
	finish := func(succeeded bool) error {
		return s.precheckSecrets.FinishPrecheckSecretResolution(r.Context(), store.PrecheckSecretResolutionOutcome{
			AgentID: machine.AgentID, PrecheckID: precheckID, LeaseID: request.Payload.LeaseID,
			LeaseEpoch: request.Payload.LeaseEpoch, BindingDigest: request.Payload.BindingDigest,
			RequestID: request.RequestID, RequestDigest: requestDigest, Succeeded: succeeded, Now: time.Now().UTC(),
		})
	}
	owner := identity.Principal{Type: identity.BrowserPrincipal, ID: encrypted.OwnerSubjectID}
	dataSourceAuthorizationErr := identity.Can(r.Context(), s.authorizer, owner, identity.ScopeDataSourceUse, encrypted.DataSourceID)
	nodeAuthorizationErr := identity.Can(r.Context(), s.authorizer, owner, identity.ScopeNodeUse, encrypted.NodeID)
	if identity.Validate(owner, identity.BrowserPrincipal) != nil || dataSourceAuthorizationErr != nil || nodeAuthorizationErr != nil {
		if finishErr := finish(false); finishErr != nil {
			writeAgentPrecheckStoreError(w, finishErr)
			return
		}
		writeAgentPrecheckStoreError(w, store.ErrPrecheckLeaseRejected)
		return
	}
	accessKey, decryptErr := s.decryptor.Decrypt(credential.Envelope{
		FormatVersion: credential.FormatVersion,
		KeyID:         encrypted.AccessKeyKeyID,
		Reference: credential.Reference{
			CredentialID: encrypted.AccessKeyCredentialID,
			Revision:     encrypted.Revision,
			SecretType:   credential.StorageAccessKey,
			DataSourceID: encrypted.StorageCredentialID,
		},
		Nonce: encrypted.AccessKeyNonce, Ciphertext: encrypted.AccessKeyCiphertext,
	})
	if decryptErr != nil {
		if finishErr := finish(false); finishErr != nil {
			writeAgentPrecheckStoreError(w, finishErr)
			return
		}
		writeDependencyError(w, http.StatusServiceUnavailable, "PRECHECK_SECRET_RESOLUTION_UNAVAILABLE", "预检查秘密槽位暂时不可用", true, decryptErr)
		return
	}
	defer credential.Zero(accessKey)
	secretKey, decryptErr := s.decryptor.Decrypt(credential.Envelope{
		FormatVersion: credential.FormatVersion,
		KeyID:         encrypted.SecretKeyKeyID,
		Reference: credential.Reference{
			CredentialID: encrypted.SecretKeyCredentialID,
			Revision:     encrypted.Revision,
			SecretType:   credential.StorageSecretKey,
			DataSourceID: encrypted.StorageCredentialID,
		},
		Nonce: encrypted.SecretKeyNonce, Ciphertext: encrypted.SecretKeyCiphertext,
	})
	if decryptErr != nil {
		if finishErr := finish(false); finishErr != nil {
			writeAgentPrecheckStoreError(w, finishErr)
			return
		}
		writeDependencyError(w, http.StatusServiceUnavailable, "PRECHECK_SECRET_RESOLUTION_UNAVAILABLE", "预检查秘密槽位暂时不可用", true, decryptErr)
		return
	}
	defer credential.Zero(secretKey)
	if err := finish(true); err != nil {
		writeAgentPrecheckStoreError(w, err)
		return
	}
	writeAgentPrecheckResponse(w, "PRECHECK_SECRET_SLOTS_RESOLVED", map[string]any{
		"agentRequestId": request.RequestID,
		"precheckId":     precheckID,
		"leaseId":        request.Payload.LeaseID,
		"leaseEpoch":     request.Payload.LeaseEpoch,
		"bindingDigest":  request.Payload.BindingDigest,
		"slot":           "STORAGE_CREDENTIAL",
		"storageCredential": map[string]any{
			"provider": encrypted.Provider, "accessKey": accessKey, "secretKey": secretKey,
		},
		"realExecutionEnabled": false,
	})
}

// completeAuthenticatedPrecheck 持久化检查结果的最终安全投影。
// 控制面根据每项 PASSED/FAILED/UNKNOWN 推导结果；此路径不接收整体成功布尔值或自由证据文本。
// 检查清单顺序与输出类型形态由仓储层按冻结草稿复核，这里只做结构失败关闭。
func (s *Server) completeAuthenticatedPrecheck(w http.ResponseWriter, r *http.Request, precheckID string) {
	machine, ok := s.authenticatedPrecheckAgent(w, r)
	if !ok {
		return
	}
	var request agentPrecheckCompletionRequest
	if !decodeAgentJSON(w, r, &request) {
		return
	}
	if !validPrecheckEnvelope(machine, request.agentPrecheckEnvelope, "EXPORT_PREFLIGHT_COMPLETE") || !validAgentPrecheckPathID(precheckID) ||
		!validAgentPrecheckOpaque(request.Payload.LeaseID) || request.Payload.LeaseEpoch < 1 || !validAgentPrecheckDigest(request.Payload.BindingDigest) ||
		(len(request.Payload.Results) != len(precheckcontract.FixedChecks()) && len(request.Payload.Results) != len(precheckcontract.StorageOutputChecks()) && len(request.Payload.Results) != 1 && len(request.Payload.Results) != 6) {
		writeError(w, http.StatusBadRequest, "AGENT_REQUEST_INVALID", "Agent 请求无效", false)
		return
	}
	results := make([]store.PrecheckCheckResult, 0, len(request.Payload.Results))
	for _, item := range request.Payload.Results {
		results = append(results, store.PrecheckCheckResult{Check: string(item.Check), Status: string(item.Status), EvidenceCode: item.EvidenceCode})
	}
	result, err := s.agentPrechecks.CompleteAgentPrecheck(r.Context(), store.AgentPrecheckCompletion{
		AgentID: machine.AgentID, PrecheckID: precheckID, LeaseID: request.Payload.LeaseID, LeaseEpoch: request.Payload.LeaseEpoch,
		BindingDigest: request.Payload.BindingDigest, RequestID: request.RequestID,
		RequestDigest: agentPrecheckRequestDigest("COMPLETE", request.agentPrecheckEnvelope, precheckID, request.Payload), Results: results, InputManifest: request.Payload.InputManifest, DirectLoadConfigFingerprint: request.Payload.DirectLoadConfigFingerprint, Now: time.Now().UTC(),
	})
	if err != nil {
		writeAgentPrecheckStoreError(w, err)
		return
	}
	writeAgentPrecheckResponse(w, "PRECHECK_COMPLETED", map[string]any{"status": result.Status, "realExecutionEnabled": false})
}

// claimNextAuthenticatedConnectionTest 在一个短事务内领取当前 Agent 的下一条基础连接测试。
// 请求不能指定测试、租约、地址或凭据；领取本身不解析秘密、不连接数据库且不启动 Java。
func (s *Server) claimNextAuthenticatedConnectionTest(w http.ResponseWriter, r *http.Request) {
	machine, ok := s.authenticatedConnectionTestAgent(w, r)
	if !ok {
		return
	}
	var request agentConnectionTestClaimNextRequest
	if !decodeAgentJSON(w, r, &request) {
		return
	}
	if !validConnectionTestEnvelope(machine, request.agentConnectionTestEnvelope, "DATA_SOURCE_CONNECTION_TEST_CLAIM_NEXT") || request.Payload.Capability != "DATA_SOURCE_CONNECTION_TEST" {
		writeError(w, http.StatusBadRequest, "AGENT_REQUEST_INVALID", "Agent 请求无效", false)
		return
	}
	leaseID, err := identifier.NewUUIDV4()
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "CONNECTION_TEST_PROTOCOL_UNAVAILABLE", "连接测试协议暂时不可用", true, err)
		return
	}
	now := time.Now().UTC()
	grant, found, err := s.agentConnectionTests.ClaimNextDataSourceConnectionTest(r.Context(), store.DataSourceConnectionTestClaimNext{
		AgentID: machine.AgentID, NodeID: machine.NodeID, LeaseID: leaseID, RequestID: request.RequestID,
		RequestDigest: agentConnectionTestRequestDigest("CLAIM_NEXT", request.agentConnectionTestEnvelope, "", request.Payload),
		LeaseTTL:      s.connectionTestTTL, Now: now,
	})
	if err != nil {
		writeAgentConnectionTestStoreError(w, err)
		return
	}
	if !found {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeAgentConnectionTestResponse(w, "DATA_SOURCE_CONNECTION_TEST_CLAIMED", map[string]any{
		"connectionTestId": grant.ConnectionTestID, "leaseId": grant.LeaseID, "leaseEpoch": grant.LeaseEpoch,
		"expiresAt": grant.ExpiresAt.UTC().Format(time.RFC3339Nano), "binding": map[string]any{
			"connectionTestId": grant.Binding.ConnectionTestID, "dataSourceId": grant.Binding.DataSourceID,
			"connectionConfigDigest": grant.Binding.ConnectionConfigDigest, "credentialRevision": grant.Binding.CredentialRevision,
			"nodeId": grant.Binding.NodeID, "nodeFactsRevision": grant.Binding.NodeFactsRevision,
			"sysCredentialId": grant.Binding.SysCredentialID, "sysCredentialRevision": grant.Binding.SysCredentialRevision,
			"operationKind": grant.Binding.OperationKind, "catalogDatabase": grant.Binding.CatalogDatabase,
			"catalogCompatibilityMode": grant.Binding.CatalogCompatibilityMode,
			"catalogObjectType":        grant.Binding.CatalogObjectType, "catalogKeyword": grant.Binding.CatalogKeyword,
		},
		"bindingDigest": grant.Binding.BindingDigest, "verificationSource": grant.Binding.VerificationSource,
		"realExecutionEnabled": false,
	})
}

// acknowledgeAuthenticatedConnectionTest 记录 Agent 对当前测试租约和冻结摘要的确认。
// 未确认的租约不能解析秘密或提交结果，避免响应丢失后继续使用未知绑定。
func (s *Server) acknowledgeAuthenticatedConnectionTest(w http.ResponseWriter, r *http.Request, connectionTestID string) {
	machine, ok := s.authenticatedConnectionTestAgent(w, r)
	if !ok {
		return
	}
	var request agentConnectionTestAcknowledgementRequest
	if !decodeAgentJSON(w, r, &request) {
		return
	}
	if !validConnectionTestEnvelope(machine, request.agentConnectionTestEnvelope, "DATA_SOURCE_CONNECTION_TEST_ACKNOWLEDGE_LEASE") ||
		!validDataSourceConnectionTestPathID(connectionTestID) || !validAgentPrecheckOpaque(request.Payload.LeaseID) ||
		request.Payload.LeaseEpoch < 1 || !validAgentPrecheckDigest(request.Payload.BindingDigest) {
		writeError(w, http.StatusBadRequest, "AGENT_REQUEST_INVALID", "Agent 请求无效", false)
		return
	}
	_, err := s.agentConnectionTests.AcknowledgeDataSourceConnectionTest(r.Context(), store.DataSourceConnectionTestAcknowledgement{
		AgentID: machine.AgentID, ConnectionTestID: connectionTestID, LeaseID: request.Payload.LeaseID,
		LeaseEpoch: request.Payload.LeaseEpoch, BindingDigest: request.Payload.BindingDigest, RequestID: request.RequestID,
		RequestDigest: agentConnectionTestRequestDigest("ACKNOWLEDGE", request.agentConnectionTestEnvelope, connectionTestID, request.Payload),
		Now:           time.Now().UTC(),
	})
	if err != nil {
		writeAgentConnectionTestStoreError(w, err)
		return
	}
	writeAgentConnectionTestResponse(w, "DATA_SOURCE_CONNECTION_TEST_LEASE_ACKNOWLEDGED", map[string]any{"realExecutionEnabled": false})
}

// resolveAuthenticatedConnectionTestSecret 只在已确认的基础连接测试租约内返回唯一数据库槽位。
// 明文仅短时存在于 HTTPS 响应编码期间，不进入日志、审计、SQLite 或浏览器响应。
func (s *Server) resolveAuthenticatedConnectionTestSecret(w http.ResponseWriter, r *http.Request, connectionTestID string) {
	machine, ok := s.authenticatedConnectionTestAgent(w, r)
	if !ok {
		return
	}
	if s.connectionTestSecrets == nil || s.decryptor == nil || s.authorizer == nil {
		writeError(w, http.StatusServiceUnavailable, "CONNECTION_TEST_SECRET_RESOLUTION_NOT_CONFIGURED", "当前环境尚未配置连接测试秘密槽位", false)
		return
	}
	var request agentConnectionTestSecretResolveRequest
	if !decodeAgentJSON(w, r, &request) {
		return
	}
	if !validConnectionTestEnvelope(machine, request.agentConnectionTestEnvelope, "DATA_SOURCE_CONNECTION_TEST_RESOLVE_SECRET_SLOTS") ||
		!validDataSourceConnectionTestPathID(connectionTestID) || !validAgentPrecheckOpaque(request.Payload.LeaseID) ||
		request.Payload.LeaseEpoch < 1 || !validAgentPrecheckDigest(request.Payload.BindingDigest) ||
		(request.Payload.Slot != "DATABASE_CONNECTION" && request.Payload.Slot != "SYS_CONNECTION") {
		writeError(w, http.StatusBadRequest, "AGENT_REQUEST_INVALID", "Agent 请求无效", false)
		return
	}
	now := time.Now().UTC()
	requestDigest := agentConnectionTestRequestDigest("RESOLVE_SECRET", request.agentConnectionTestEnvelope, connectionTestID, request.Payload)
	var encrypted store.EncryptedDataSourceConnectionTestDatabaseConnection
	var err error
	if request.Payload.Slot == "SYS_CONNECTION" {
		// 可选的 sys 凭据槽位：仅绑定冻结了 sys 引用时可由 Store 解析（参考 ODC 的 sys 账号验证）。
		encrypted, err = s.connectionTestSecrets.ResolveDataSourceConnectionTestSysCredential(r.Context(), store.DataSourceConnectionTestSecretResolutionRequest{
			AgentID: machine.AgentID, ConnectionTestID: connectionTestID, LeaseID: request.Payload.LeaseID,
			LeaseEpoch: request.Payload.LeaseEpoch, BindingDigest: request.Payload.BindingDigest, RequestID: request.RequestID,
			RequestDigest: requestDigest, Now: now,
		})
	} else {
		encrypted, err = s.connectionTestSecrets.ResolveDataSourceConnectionTestDatabaseConnection(r.Context(), store.DataSourceConnectionTestSecretResolutionRequest{
			AgentID: machine.AgentID, ConnectionTestID: connectionTestID, LeaseID: request.Payload.LeaseID,
			LeaseEpoch: request.Payload.LeaseEpoch, BindingDigest: request.Payload.BindingDigest, RequestID: request.RequestID,
			RequestDigest: requestDigest, Now: now,
		})
	}
	if err != nil {
		writeAgentConnectionTestStoreError(w, err)
		return
	}
	defer encrypted.Destroy()
	finish := func(succeeded bool) error {
		return s.connectionTestSecrets.FinishDataSourceConnectionTestSecretResolution(r.Context(), store.DataSourceConnectionTestSecretResolutionOutcome{
			AgentID: machine.AgentID, ConnectionTestID: connectionTestID, LeaseID: request.Payload.LeaseID,
			LeaseEpoch: request.Payload.LeaseEpoch, BindingDigest: request.Payload.BindingDigest, RequestID: request.RequestID,
			RequestDigest: requestDigest, Succeeded: succeeded, Now: time.Now().UTC(),
		})
	}
	owner := identity.Principal{Type: identity.BrowserPrincipal, ID: encrypted.OwnerSubjectID}
	sourceScope := identity.ScopeDataSourceWrite
	catalog := encrypted.OperationKind == "EXPORT_OBJECT_CATALOG"
	if catalog {
		// 目录租约沿用发起端的使用范围，基础连接测试继续要求管理权限。
		sourceScope = identity.ScopeDataSourceUse
	}
	if (catalog && request.Payload.Slot != "DATABASE_CONNECTION") || identity.Validate(owner, identity.BrowserPrincipal) != nil ||
		identity.Can(r.Context(), s.authorizer, owner, sourceScope, encrypted.DataSourceID) != nil ||
		identity.Can(r.Context(), s.authorizer, owner, identity.ScopeNodeUse, encrypted.NodeID) != nil {
		if finishErr := finish(false); finishErr != nil {
			writeAgentConnectionTestStoreError(w, finishErr)
			return
		}
		writeAgentConnectionTestStoreError(w, store.ErrDataSourceConnectionTestLeaseRejected)
		return
	}
	plaintext, decryptErr := s.decryptor.Decrypt(credential.Envelope{
		FormatVersion: credential.FormatVersion, KeyID: encrypted.KeyID,
		Reference: credential.Reference{CredentialID: encrypted.CredentialID, Revision: encrypted.Revision, SecretType: connectionTestSecretType(request.Payload.Slot), DataSourceID: encrypted.DataSourceID},
		Nonce:     encrypted.Nonce, Ciphertext: encrypted.Ciphertext,
	})
	if decryptErr != nil {
		if finishErr := finish(false); finishErr != nil {
			writeAgentConnectionTestStoreError(w, finishErr)
			return
		}
		writeDependencyError(w, http.StatusServiceUnavailable, "CONNECTION_TEST_SECRET_RESOLUTION_UNAVAILABLE", "连接测试秘密槽位暂时不可用", true, decryptErr)
		return
	}
	defer credential.Zero(plaintext)
	if err := finish(true); err != nil {
		writeAgentConnectionTestStoreError(w, err)
		return
	}
	writeAgentConnectionTestResponse(w, "DATA_SOURCE_CONNECTION_TEST_SECRET_SLOTS_RESOLVED", map[string]any{
		"agentRequestId": request.RequestID, "connectionTestId": connectionTestID, "leaseId": request.Payload.LeaseID,
		"leaseEpoch": request.Payload.LeaseEpoch, "bindingDigest": request.Payload.BindingDigest, "slot": request.Payload.Slot,
		"connection":           map[string]any{"host": encrypted.Host, "port": encrypted.Port, "username": encrypted.Username, "password": plaintext},
		"realExecutionEnabled": false,
	})
}

// connectionTestSecretType 按槽位类型返回对应的加密信封秘密类型（sys 凭据与数据库密码互不通用）。
func connectionTestSecretType(slot string) string {
	if slot == "SYS_CONNECTION" {
		return credential.SysPassword
	}
	return credential.DatabasePassword
}

// completeAuthenticatedConnectionTest 保存基础连接测试的三种固定结果。
// 状态与来源会由 Store 再次复验当前绑定；G2 合成结论不能写为数据源启用事实。
func (s *Server) completeAuthenticatedConnectionTest(w http.ResponseWriter, r *http.Request, connectionTestID string) {
	machine, ok := s.authenticatedConnectionTestAgent(w, r)
	if !ok {
		return
	}
	if s.connectionTests == nil {
		writeError(w, http.StatusServiceUnavailable, "AGENT_CONNECTION_TEST_NOT_CONFIGURED", "当前环境尚未配置受认证 Agent 连接测试", false)
		return
	}
	var request agentConnectionTestCompletionRequest
	if !decodeAgentJSONLimited(w, r, &request, catalogresult.MaxResponseBytes+(1<<20)) {
		return
	}
	if !validConnectionTestEnvelope(machine, request.agentConnectionTestEnvelope, "DATA_SOURCE_CONNECTION_TEST_COMPLETE") ||
		!validDataSourceConnectionTestPathID(connectionTestID) || !validAgentPrecheckOpaque(request.Payload.LeaseID) ||
		request.Payload.LeaseEpoch < 1 || !validAgentPrecheckDigest(request.Payload.BindingDigest) {
		writeError(w, http.StatusBadRequest, "AGENT_REQUEST_INVALID", "Agent 请求无效", false)
		return
	}
	run, err := s.connectionTests.GetDataSourceConnectionTestRun(r.Context(), connectionTestID)
	if err != nil {
		writeAgentConnectionTestStoreError(w, err)
		return
	}
	if !validConnectionTestResult(run.VerificationSource, request.Payload.Status, request.Payload.EvidenceCode) {
		writeError(w, http.StatusBadRequest, "AGENT_REQUEST_INVALID", "Agent 请求无效", false)
		return
	}
	// 可选的 sys 凭据验证结果受 store 枚举校验（与数据库结果相互独立）。
	result, err := s.agentConnectionTests.CompleteAgentDataSourceConnectionTest(r.Context(), store.AgentDataSourceConnectionTestCompletion{
		AgentID: machine.AgentID, ConnectionTestID: connectionTestID, LeaseID: request.Payload.LeaseID,
		LeaseEpoch: request.Payload.LeaseEpoch, BindingDigest: request.Payload.BindingDigest, RequestID: request.RequestID,
		RequestDigest: agentConnectionTestRequestDigest("COMPLETE", request.agentConnectionTestEnvelope, connectionTestID, request.Payload),
		Status:        request.Payload.Status, EvidenceCode: request.Payload.EvidenceCode, VerificationSource: run.VerificationSource,
		SysVerificationStatus: request.Payload.SysVerificationStatus, SysResultCode: request.Payload.SysEvidenceCode,
		CatalogObjects: request.Payload.CatalogObjects, CatalogGroups: request.Payload.CatalogGroups, CatalogTruncated: request.Payload.CatalogTruncated, Now: time.Now().UTC(),
	})
	if err != nil {
		writeAgentConnectionTestStoreError(w, err)
		return
	}
	writeAgentConnectionTestResponse(w, "DATA_SOURCE_CONNECTION_TEST_COMPLETED", map[string]any{
		"status": result.Status, "evidenceCode": result.EvidenceCode, "verificationSource": result.VerificationSource,
		"sysVerificationStatus": result.SysVerificationStatus, "sysEvidenceCode": result.SysResultCode,
		"realExecutionEnabled": false,
	})
}

func validConnectionTestResult(verificationSource, status, evidenceCode string) bool {
	if verificationSource == "G2_SYNTHETIC" {
		return status == "SUCCEEDED" && evidenceCode == "SYNTHETIC_OK"
	}
	return verificationSource == "AGENT_JDBC" &&
		((status == "SUCCEEDED" && evidenceCode == "DATABASE_CONNECTED") ||
			(status == "FAILED" && evidenceCode == "DATABASE_HOST_UNRESOLVABLE") ||
			(status == "FAILED" && evidenceCode == "DATABASE_TCP_REFUSED") ||
			(status == "FAILED" && evidenceCode == "DATABASE_TCP_TIMEOUT") ||
			(status == "FAILED" && evidenceCode == "DATABASE_TCP_UNREACHABLE") ||
			(status == "FAILED" && evidenceCode == "DATABASE_CONNECTION_FAILED") ||
			(status == "UNKNOWN" && evidenceCode == "DATABASE_CONNECTION_UNAVAILABLE"))
}

func parseAuthenticatedPrecheckAction(path string) (string, string, bool) {
	const prefix = "/agent/v1/prechecks/"
	if !strings.HasPrefix(path, prefix) {
		return "", "", false
	}
	value := strings.TrimPrefix(path, prefix)
	for suffix, action := range map[string]string{":acknowledge-lease": "acknowledge-lease", "/secret-slots:resolve": "resolve-secret-slots", ":complete": "complete"} {
		if strings.HasSuffix(value, suffix) {
			precheckID := strings.TrimSuffix(value, suffix)
			return precheckID, action, validAgentPrecheckPathID(precheckID)
		}
	}
	return "", "", false
}

// parseAuthenticatedConnectionTestAction 只识别基础连接测试的三种固定后续动作。
// 任何其他后缀都不能被解释为远程命令、文件操作或通用 Agent 控制接口。
func parseAuthenticatedConnectionTestAction(path string) (string, string, bool) {
	const prefix = "/agent/v1/data-source-connection-tests/"
	if !strings.HasPrefix(path, prefix) {
		return "", "", false
	}
	value := strings.TrimPrefix(path, prefix)
	for suffix, action := range map[string]string{":acknowledge-lease": "acknowledge-lease", "/secret-slots:resolve": "resolve-secret-slots", ":complete": "complete"} {
		if strings.HasSuffix(value, suffix) {
			connectionTestID := strings.TrimSuffix(value, suffix)
			return connectionTestID, action, validDataSourceConnectionTestPathID(connectionTestID)
		}
	}
	return "", "", false
}

// parseAuthenticatedExecutionNodeEnvironmentCheckCompletion 只匹配固定环境检查回执路径。
// 检查标识是控制面生成的不透明值，不能携带路径语义或扩展为通用 Agent 操作。
func parseAuthenticatedExecutionNodeEnvironmentCheckCompletion(path string) (string, bool) {
	const prefix = "/agent/v1/execution-node-environment-checks/"
	const suffix = ":complete"
	if !strings.HasPrefix(path, prefix) || !strings.HasSuffix(path, suffix) {
		return "", false
	}
	checkID := strings.TrimSuffix(strings.TrimPrefix(path, prefix), suffix)
	return checkID, validAgentPrecheckPathID(checkID)
}

// agentEntry 让首次关联在没有既有机器凭据时到达受控交换端点。
// 其余机器操作通过持久协议验证身份，执行路由还需要启用真实执行。
func (s *Server) agentEntry(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && r.URL.Path == "/agent/v1/runtime-configuration:sync" {
		s.syncAgentConfiguration(w, r)
		return
	}
	if r.Method == http.MethodPost && r.URL.Path == "/agent/v1/enrollments:exchange" {
		s.exchangeAgentEnrollment(w, r)
		return
	}
	if s.agentProtocol != nil {
		if r.Method == http.MethodPost && r.URL.Path == "/agent/v1/heartbeats" {
			s.recordAgentHeartbeat(w, r)
			return
		}
		if r.Method == http.MethodPost {
			if checkID, ok := parseAuthenticatedExecutionNodeEnvironmentCheckCompletion(r.URL.Path); ok {
				s.completeAuthenticatedExecutionNodeEnvironmentCheck(w, r, checkID)
				return
			}
		}
		if r.Method == http.MethodPost && r.URL.Path == "/agent/v1/prechecks:claim-next" {
			s.claimNextAuthenticatedPrecheck(w, r)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/agent/v1/data-source-connection-tests:claim-next" {
			s.claimNextAuthenticatedConnectionTest(w, r)
			return
		}
		if s.realExecutionEnabled && r.Method == http.MethodPost && r.URL.Path == "/agent/v1/executions:claim-next" {
			s.claimNextAuthenticatedExecution(w, r)
			return
		}
		if r.Method == http.MethodPost {
			if precheckID, action, ok := parseAuthenticatedPrecheckAction(r.URL.Path); ok {
				switch action {
				case "acknowledge-lease":
					s.acknowledgeAuthenticatedPrecheck(w, r, precheckID)
					return
				case "resolve-secret-slots":
					s.resolveAuthenticatedPrecheckSecret(w, r, precheckID)
					return
				case "complete":
					s.completeAuthenticatedPrecheck(w, r, precheckID)
					return
				}
			}
			if connectionTestID, action, ok := parseAuthenticatedConnectionTestAction(r.URL.Path); ok {
				switch action {
				case "acknowledge-lease":
					s.acknowledgeAuthenticatedConnectionTest(w, r, connectionTestID)
					return
				case "resolve-secret-slots":
					s.resolveAuthenticatedConnectionTestSecret(w, r, connectionTestID)
					return
				case "complete":
					s.completeAuthenticatedConnectionTest(w, r, connectionTestID)
					return
				}
			}
			if s.realExecutionEnabled {
				if executionID, action, ok := parseAuthenticatedExecutionAction(r.URL.Path); ok {
					switch action {
					case "acknowledge-lease":
						s.acknowledgeAuthenticatedExecution(w, r, executionID)
						return
					case "renew-lease":
						s.renewAuthenticatedExecution(w, r, executionID)
						return
					case "poll-control":
						s.pollAuthenticatedExecutionControl(w, r, executionID)
						return
					case "resolve-secret-slots":
						s.resolveAuthenticatedExecutionSecret(w, r, executionID)
						return
					case "append-events":
						s.appendAuthenticatedExecutionEvent(w, r, executionID)
						return
					case "append-logs":
						s.appendAuthenticatedExecutionLog(w, r, executionID)
						return
					case "append-log-gap":
						s.appendAuthenticatedExecutionLogGap(w, r, executionID)
						return
					}
				}
			}
		}
		writeError(w, http.StatusServiceUnavailable, "AGENT_PROTOCOL_G2_ONLY", "当前 Agent 协议仅开放关联、心跳、固定预检查与基础连接测试", false)
		return
	}
	principal, err := s.provider.AuthenticateAgent(r)
	if err != nil || identity.Validate(principal, identity.AgentPrincipal) != nil {
		writeError(w, http.StatusUnauthorized, "AGENT_AUTHENTICATION_FAILED", "Agent 机器认证失败", false)
		return
	}
	notFound(w, r)
}

// taskLogCursor 将页面游标绑定到单一已授权任务和当前主体。
// 它只保存内部批次位置，不能携带文件路径、SQLite 行号、Agent 序号、配置或秘密引用。
type taskLogCursor struct {
	SubjectDigest string `json:"subjectDigest"`
	TaskDigest    string `json:"taskDigest"`
	SnapshotAt    string `json:"snapshotAt"`
	SnapshotBatch string `json:"snapshotBatch"`
	PositionAt    string `json:"positionAt"`
	PositionBatch string `json:"positionBatch"`
	RecordOffset  int    `json:"recordOffset"`
}

// listTaskLogs 从持久日志段读取固定水位页或最后可靠游标之后的增量。
func (s *Server) listTaskLogs(w http.ResponseWriter, r *http.Request, principal identity.Principal, taskID string) {
	if s.tasks == nil || s.logs == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置日志查询依赖", false)
		return
	}
	_, err := s.readTaskSummary(r.Context(), principal, taskID)
	if errors.Is(err, store.ErrDataSourceNotFound) {
		notFound(w, r)
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "TASK_QUERY_UNAVAILABLE", "任务暂时不可用", true, err)
		return
	}
	cursorValue := strings.TrimSpace(r.URL.Query().Get("cursor"))
	afterValue := strings.TrimSpace(r.URL.Query().Get("after"))
	if cursorValue != "" && afterValue != "" {
		writeError(w, http.StatusBadRequest, "CURSOR_INVALID", "日志游标无效", false)
		return
	}
	var records []logstream.Record
	var next, last *logstream.PageCursor
	if afterValue != "" {
		after, ok := decodeTaskLogCursor(afterValue, principal.ID, taskID)
		if !ok {
			writeError(w, http.StatusBadRequest, "CURSOR_INVALID", "日志游标无效", false)
			return
		}
		records, next, last, err = s.logs.ReadSincePage(r.Context(), taskID, after)
	} else {
		var cursor *logstream.PageCursor
		if cursorValue != "" {
			var ok bool
			cursor, ok = decodeTaskLogCursor(cursorValue, principal.ID, taskID)
			if !ok {
				writeError(w, http.StatusBadRequest, "CURSOR_INVALID", "日志游标无效", false)
				return
			}
		}
		records, next, last, err = s.logs.ReadPage(r.Context(), taskID, cursor)
	}
	if errors.Is(err, logstream.ErrRetentionExpired) {
		writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "items": []any{}, "integrity": "EXPIRED"})
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "LOG_QUERY_UNAVAILABLE", "日志暂时不可读取", true, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"requestId":          requestID(w),
		"items":              taskLogResponses(records),
		"nextCursor":         optionalTaskLogCursor(next, principal.ID, taskID),
		"lastReliableCursor": optionalTaskLogCursor(last, principal.ID, taskID),
		"integrity":          "PERSISTED_DOUBLE_REDACTED",
	})
}

// streamTaskLogs 为一个已授权且活动中的任务提供持久日志的单向增量传输。
// SSE 事件只在文件 fsync 与 SQLite 批次登记均成功后发送；连接恢复本身不表示 Agent 端没有缺口。
func (s *Server) streamTaskLogs(w http.ResponseWriter, r *http.Request, principal identity.Principal, taskID string) {
	if s.tasks == nil || s.logs == nil {
		writeError(w, http.StatusServiceUnavailable, "LOG_STREAM_UNAVAILABLE", "当前环境尚未配置持久日志流", true)
		return
	}
	summary, ok := s.loadAuthorizedTaskSummary(w, r, principal, taskID)
	if !ok {
		return
	}
	if summary.State != "STARTING" && summary.State != "RUNNING" {
		writeError(w, http.StatusConflict, "LOG_STREAM_INACTIVE", "当前任务没有活动日志流", false)
		return
	}
	afterValue := strings.TrimSpace(r.URL.Query().Get("after"))
	if afterValue == "" {
		afterValue = strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	}
	var after *logstream.PageCursor
	if afterValue != "" {
		var cursorOK bool
		after, cursorOK = decodeTaskLogCursor(afterValue, principal.ID, taskID)
		if !cursorOK {
			writeError(w, http.StatusBadRequest, "CURSOR_INVALID", "日志游标无效", false)
			return
		}
	}
	flusher, flushOK := responseFlusher(w)
	if !flushOK {
		writeError(w, http.StatusServiceUnavailable, "LOG_STREAM_UNAVAILABLE", "当前环境不支持日志流", true)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	if _, err := io.WriteString(w, "retry: 2000\n\n"); err != nil {
		return
	}
	flusher.Flush()

	updates, unsubscribe := s.logs.SubscribeTask(taskID)
	defer unsubscribe()
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	last := after
	for pending := true; ; {
		if pending {
			next, more, err := s.writeTaskLogStreamPage(w, r, flusher, principal, taskID, last)
			if err != nil {
				recordTaskLogStreamEnd(r, taskID, err)
				return
			}
			last, pending = next, more
			if pending {
				// 同一次通知可对应多页已登记日志，继续补齐并逐页复验授权。
				continue
			}
		}
		select {
		case <-r.Context().Done():
			return
		case <-updates:
			pending = true
		case <-heartbeat.C:
			if err := s.verifyTaskLogStream(r, principal, taskID); err != nil {
				recordTaskLogStreamEnd(r, taskID, err)
				return
			}
			if _, err := io.WriteString(w, ": heartbeat\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *Server) verifyTaskLogStream(r *http.Request, principal identity.Principal, taskID string) error {
	if err := r.Context().Err(); err != nil {
		return err
	}
	// 会话注销、到期或任务授权撤销后关闭长连接，禁止继续发送新记录。
	current, err := s.provider.AuthenticateBrowser(r)
	if err != nil || current != principal {
		return identity.ErrUnauthenticated
	}
	_, err = s.readTaskSummary(r.Context(), current, taskID)
	return err
}

func (s *Server) writeTaskLogStreamPage(w http.ResponseWriter, r *http.Request, flusher http.Flusher, principal identity.Principal, taskID string, after *logstream.PageCursor) (*logstream.PageCursor, bool, error) {
	if err := s.verifyTaskLogStream(r, principal, taskID); err != nil {
		return after, false, err
	}
	page, more, err := s.logs.ReadStreamPage(r.Context(), taskID, after)
	if err != nil || len(page) == 0 {
		return after, false, err
	}
	for _, entry := range page {
		if err := r.Context().Err(); err != nil {
			return after, false, err
		}
		payload, err := json.Marshal(taskLogResponseOf(entry.Record))
		if err != nil {
			return after, false, err
		}
		cursor := encodeTaskLogCursor(&entry.Cursor, principal.ID, taskID)
		if cursor == "" {
			return after, false, logstream.ErrStorageCorrupt
		}
		if _, err := fmt.Fprintf(w, "id: %s\nevent: log\ndata: %s\n\n", cursor, payload); err != nil {
			return after, false, err
		}
		flusher.Flush()
	}
	last := page[len(page)-1].Cursor
	return &last, more, nil
}

// responseFlusher 解开仅附加响应元数据的包装层，保留 SSE 对底层刷新能力的准确判断。
// 包装链异常或超过有限层数时失败关闭，不能把无刷新能力的响应误当作可用日志流。
func responseFlusher(w http.ResponseWriter) (http.Flusher, bool) {
	for depth := 0; depth < 8 && w != nil; depth++ {
		if flusher, ok := w.(http.Flusher); ok {
			return flusher, true
		}
		unwrapper, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return nil, false
		}
		w = unwrapper.Unwrap()
	}
	return nil, false
}

func optionalTaskLogCursor(cursor *logstream.PageCursor, subjectID, taskID string) any {
	if cursor == nil {
		return nil
	}
	encoded := encodeTaskLogCursor(cursor, subjectID, taskID)
	if encoded == "" {
		return nil
	}
	return encoded
}

func decodeTaskLogCursor(value, subjectID, taskID string) (*logstream.PageCursor, bool) {
	if len(value) > 2048 {
		return nil, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || len(raw) > 1024 {
		return nil, false
	}
	var cursor taskLogCursor
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cursor); err != nil {
		return nil, false
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, false
	}
	snapshotAt, snapshotOK := parseTaskLogCursorTime(cursor.SnapshotAt)
	positionAt, positionOK := parseTaskLogCursorTime(cursor.PositionAt)
	if !snapshotOK || !positionOK || cursor.RecordOffset < 0 || !validInternalLogID(cursor.SnapshotBatch) || !validInternalLogID(cursor.PositionBatch) ||
		subtle.ConstantTimeCompare([]byte(cursor.SubjectDigest), []byte(taskLogSubjectDigest(subjectID))) != 1 ||
		subtle.ConstantTimeCompare([]byte(cursor.TaskDigest), []byte(taskLogTaskDigest(taskID))) != 1 {
		return nil, false
	}
	return &logstream.PageCursor{
		Snapshot:     logstream.BatchPosition{ReceivedAt: snapshotAt, BatchID: cursor.SnapshotBatch},
		Position:     logstream.BatchPosition{ReceivedAt: positionAt, BatchID: cursor.PositionBatch},
		RecordOffset: cursor.RecordOffset,
	}, true
}

func encodeTaskLogCursor(cursor *logstream.PageCursor, subjectID, taskID string) string {
	if cursor == nil || cursor.RecordOffset < 0 || cursor.Snapshot.ReceivedAt.IsZero() || cursor.Position.ReceivedAt.IsZero() || !validInternalLogID(cursor.Snapshot.BatchID) || !validInternalLogID(cursor.Position.BatchID) {
		return ""
	}
	raw, err := json.Marshal(taskLogCursor{
		SubjectDigest: taskLogSubjectDigest(subjectID), TaskDigest: taskLogTaskDigest(taskID),
		SnapshotAt: cursor.Snapshot.ReceivedAt.UTC().Format(time.RFC3339Nano), SnapshotBatch: cursor.Snapshot.BatchID,
		PositionAt: cursor.Position.ReceivedAt.UTC().Format(time.RFC3339Nano), PositionBatch: cursor.Position.BatchID,
		RecordOffset: cursor.RecordOffset,
	})
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func taskLogSubjectDigest(subjectID string) string {
	digest := sha256.Sum256([]byte("task-log-cursor-v1|subject|" + subjectID))
	return hex.EncodeToString(digest[:])
}

func taskLogTaskDigest(taskID string) string {
	digest := sha256.Sum256([]byte("task-log-cursor-v1|task|" + taskID))
	return hex.EncodeToString(digest[:])
}

func parseTaskLogCursorTime(value string) (time.Time, bool) {
	parsed, err := time.Parse(time.RFC3339Nano, value)
	return parsed.UTC(), err == nil
}

func validInternalLogID(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, value := range value {
		if (value < '0' || value > '9') && (value < 'a' || value > 'f') {
			return false
		}
	}
	return true
}

// taskLogResponse 是浏览器日志接口的最小脱敏投影。
// 不能直接序列化领域记录，否则 Go 的导出字段会绕开既定的 lowerCamelCase API 契约。
type taskLogResponse struct {
	SourceSeq     int64  `json:"sourceSeq"`
	Kind          string `json:"kind"`
	Message       string `json:"message"`
	IntegrityCode string `json:"integrityCode"`
	ReceivedAt    string `json:"receivedAt"`
}

func taskLogResponses(records []logstream.Record) []taskLogResponse {
	items := make([]taskLogResponse, 0, len(records))
	for _, record := range records {
		items = append(items, taskLogResponseOf(record))
	}
	return items
}

func taskLogResponseOf(record logstream.Record) taskLogResponse {
	return taskLogResponse{
		SourceSeq:     record.SourceSeq,
		Kind:          string(record.Kind),
		Message:       record.Message,
		IntegrityCode: record.IntegrityCode,
		ReceivedAt:    record.ReceivedAt.UTC().Format(time.RFC3339Nano),
	}
}

// decodeAgentJSON 拒绝超出大小限制、包含未知字段或尾随数据的 Agent 请求。
func decodeAgentJSON(w http.ResponseWriter, r *http.Request, target any) bool {
	return decodeAgentJSONLimited(w, r, target, 1<<20)
}

// decodeAgentJSONLimited 只为目录回执扩大字节预算；其余机器接口保留原限制。
func decodeAgentJSONLimited(w http.ResponseWriter, r *http.Request, target any, maximum int64) bool {
	if err := decodeRequestJSON(w, r, target, maximum); err != nil {
		writeDependencyError(w, http.StatusBadRequest, "AGENT_REQUEST_INVALID", "Agent 请求无效", false, err)
		return false
	}
	return true
}

// listDataSources 先按对象读取范围过滤，避免通过条目或总数发现无权数据源。
// 已授权列表只额外返回拆分保存的普通业务用户名，不返回 sys、组合身份或任何凭据材料。
func (s *Server) listDataSources(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if s.dataSource == nil || s.authorizer == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置数据源 API 依赖", false)
		return
	}
	summaries, err := s.dataSource.ListDataSourceSummaries(r.Context())
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "DATA_SOURCE_QUERY_UNAVAILABLE", "数据源暂时不可用", true, err)
		return
	}
	items := make([]dataSourceListResponse, 0, len(summaries))
	for _, summary := range summaries {
		if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeDataSourceRead, summary.DataSourceID) != nil {
			continue
		}
		includeLifecycleEligibility := identity.Can(r.Context(), s.authorizer, principal, identity.ScopeDataSourceWrite, summary.DataSourceID) == nil
		items = append(items, newDataSourceListResponse(summary, includeLifecycleEligibility))
	}
	if len(r.URL.Query()) > 0 {
		page, next, total, err := dataSourcePage(items, r.URL.Query(), principal.ID)
		if err != nil {
			writeError(w, http.StatusBadRequest, "DATA_SOURCE_QUERY_INVALID", "数据源筛选或游标无效", false)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "items": page, "nextCursor": next, "total": total})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "items": items})
}

// listExecutionNodes 返回节点管理员范围内的配置与明确的失败关闭状态。
// 当前组件不投影 Agent 环境事实，因此不会把节点声明配置渲染为可接收新任务。
func (s *Server) listExecutionNodes(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	forTaskSelection := r.URL.Query().Get("candidateOrder") == "platform"
	if r.URL.Query().Has("candidateOrder") && (!forTaskSelection || len(r.URL.Query()["candidateOrder"]) != 1 || len(r.URL.Query()) != 1) {
		writeError(w, 400, "EXECUTION_NODE_FILTER_INVALID", "执行节点筛选条件无效", false)
		return
	}
	if forTaskSelection {
		s.listTaskNodeSelection(w, r, principal)
		return
	}
	if s.nodeManagement == nil || s.authorizer == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置执行节点管理", false)
		return
	}
	nodes, err := s.nodeManagement.ListExecutionNodes(r.Context())
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "EXECUTION_NODE_QUERY_UNAVAILABLE", "执行节点暂时不可用", true, err)
		return
	}
	items := make([]executionNodeListResponse, 0, len(nodes))
	var usages map[string]store.NodeBudgetUsage
	if budgetStore, ok := s.nodeManagement.(nodeBudgetReader); ok {
		usages, err = budgetStore.ListNodeBudgetUsages(r.Context())
		if err != nil {
			writeDependencyError(w, http.StatusServiceUnavailable, "EXECUTION_NODE_QUERY_UNAVAILABLE", "执行额度暂时不可用", true, err)
			return
		}
	}
	var summaries map[string]store.NodeTaskSummary
	globalTaskRead := s.hasGlobalTaskRead(r.Context(), principal)
	if taskStore, available := s.tasks.(interface {
		ListNodeTaskSummaries(context.Context, string, bool) (map[string]store.NodeTaskSummary, error)
	}); available {
		summaries, err = taskStore.ListNodeTaskSummaries(r.Context(), principal.ID, globalTaskRead)
		if err != nil {
			writeDependencyError(w, http.StatusServiceUnavailable, "EXECUTION_NODE_QUERY_UNAVAILABLE", "执行节点任务统计暂时不可用", true, err)
			return
		}
	}
	heartbeatTTL, policyAvailable := s.heartbeatTimeoutForRequest(w, r)
	if !policyAvailable {
		return
	}
	for _, node := range nodes {
		if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeNodeManage, node.NodeID) != nil {
			continue
		}
		item := s.newExecutionNodeListResponse(node, heartbeatTTL)
		if item.AgentFacts != nil {
			item.DiskUsage = executionNodeDiskUsage(node)
		}
		if usages != nil {
			attachNodeBudget(&item, node, usages[node.NodeID])
		}
		if summaries != nil {
			summary := summaries[node.NodeID]
			summary.Scope = "MINE"
			if globalTaskRead {
				summary.Scope = "ALL"
			}
			item.TaskSummary = &summary
		}
		items = append(items, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "items": items})
}

// createExecutionNode 只创建禁用节点记录并生成审计与幂等事实。
// Agent 关联、环境核对和节点启用必须由后续受认证协议写回，不能从浏览器请求推导。
func (s *Server) createExecutionNode(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if s.nodeManagement == nil || s.csrf == nil || s.roles == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置执行节点创建依赖", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	if identity.HasRole(r.Context(), s.roles, principal, identity.RoleNodeAdmin) != nil {
		writeError(w, http.StatusForbidden, "ROLE_REQUIRED", "当前身份不具备执行节点管理能力", false)
		return
	}
	idempotencyKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(idempotencyKey) < 16 || len(idempotencyKey) > 200 {
		writeError(w, http.StatusBadRequest, "IDEMPOTENCY_KEY_INVALID", "幂等键格式无效", false)
		return
	}
	request, ok := decodeExecutionNodeWriteRequest(w, r)
	if !ok {
		return
	}
	if fieldErrors := validateExecutionNodeWrite(request); len(fieldErrors) > 0 {
		writeErrorWithFields(w, http.StatusUnprocessableEntity, "EXECUTION_NODE_FIELDS_INVALID", "执行节点字段不符合要求", false, fieldErrors)
		return
	}
	nodeID := newOpaqueID()
	if nodeID == "" {
		writeError(w, http.StatusServiceUnavailable, "IDENTIFIER_UNAVAILABLE", "服务暂时不可用", true)
		return
	}
	now := time.Now().UTC()
	result, err := s.nodeManagement.CreateExecutionNode(r.Context(), store.ExecutionNodeCreate{
		NodeID: nodeID, CreatorSubjectID: principal.ID, DisplayName: request.DisplayName,
		NormalizedName: normalizeName(request.DisplayName), Platform: request.Platform, AllowedRoots: request.AllowedRoots,
		ToolHome: request.ToolHome, JavaPath: request.JavaPath, BudgetPolicy: request.BudgetPolicy,
		RequestID: requestID(w), IdempotencyKey: idempotencyKey, RequestDigest: executionNodeCreateDigest(request), CreatedAt: now,
	})
	if errors.Is(err, store.ErrExecutionNodeNameUnavailable) {
		writeExecutionNodeNameUnavailable(w)
		return
	}
	if errors.Is(err, store.ErrIdempotencyConflict) {
		writeError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "幂等键已用于不同请求", false)
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "EXECUTION_NODE_CREATE_UNAVAILABLE", "执行节点暂时无法创建", true, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"requestId": requestID(w), "id": result.NodeID, "revision": 1, "managementState": "DISABLED", "replayed": result.Replayed})
}

// issueAgentEnrollment 只向已授权节点管理员显示一次新的关联材料。
// 原始材料不进入 SQLite、审计、页面详情或重放响应；若展示响应丢失，管理员必须显式签发新材料。
func (s *Server) issueAgentEnrollment(w http.ResponseWriter, r *http.Request, principal identity.Principal, nodeID string) {
	if s.agentProtocol == nil || s.authorizer == nil || s.csrf == nil || s.enrollmentTTL <= 0 {
		writeError(w, http.StatusServiceUnavailable, "AGENT_ENROLLMENT_NOT_CONFIGURED", "当前环境尚未配置 Agent 关联", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeNodeManage, nodeID) != nil {
		notFound(w, r)
		return
	}
	if r.ContentLength > 0 {
		writeError(w, http.StatusBadRequest, "REQUEST_INVALID", "请求字段无效", false)
		return
	}
	material := newOpaqueSecret()
	if len(material) == 0 {
		writeError(w, http.StatusServiceUnavailable, "IDENTIFIER_UNAVAILABLE", "服务暂时不可用", true)
		return
	}
	defer credential.Zero(material)
	enrollmentID := newOpaqueID()
	if enrollmentID == "" {
		writeError(w, http.StatusServiceUnavailable, "IDENTIFIER_UNAVAILABLE", "服务暂时不可用", true)
		return
	}
	now := time.Now().UTC()
	digest := sha256.Sum256(material)
	err := s.agentProtocol.IssueAgentEnrollment(r.Context(), store.AgentEnrollmentIssue{
		EnvironmentInspectionAuthorized: true,
		EnrollmentID:                    enrollmentID, NodeID: nodeID, ActorID: principal.ID, RequestID: requestID(w),
		TokenDigest: digest[:], ExpiresAt: now.Add(s.enrollmentTTL), CreatedAt: now,
	})
	if errors.Is(err, store.ErrExecutionNodeNotFound) {
		notFound(w, r)
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "AGENT_ENROLLMENT_UNAVAILABLE", "Agent 关联材料暂时无法签发", true, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"requestId": requestID(w), "enrollmentId": enrollmentID, "nodeId": nodeID,
		"enrollmentMaterial": string(material), "expiresAt": now.Add(s.enrollmentTTL).Format(time.RFC3339Nano),
		"displayedOnce": true,
	})
}

// getExecutionNode 先验证对象范围，再读取节点配置，避免无权请求通过详情接口枚举节点。
func (s *Server) getExecutionNode(w http.ResponseWriter, r *http.Request, principal identity.Principal, nodeID string) {
	if s.nodeManagement == nil || s.authorizer == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置执行节点管理", false)
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeNodeManage, nodeID) != nil {
		notFound(w, r)
		return
	}
	node, err := s.nodeManagement.GetExecutionNode(r.Context(), nodeID)
	if errors.Is(err, store.ErrExecutionNodeNotFound) {
		notFound(w, r)
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "EXECUTION_NODE_QUERY_UNAVAILABLE", "执行节点暂时不可用", true, err)
		return
	}
	heartbeatTTL, policyAvailable := s.heartbeatTimeoutForRequest(w, r)
	if !policyAvailable {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "item": s.newAuthorizedExecutionNodeDetailResponse(r.Context(), principal, node, heartbeatTTL)})
}

// updateExecutionNode 只修改浏览器可管理的声明配置，并要求强版本前置条件。
// 更新后不会生成环境检查成功或允许任务选择的事实。
func (s *Server) updateExecutionNode(w http.ResponseWriter, r *http.Request, principal identity.Principal, nodeID string) {
	if s.nodeManagement == nil || s.authorizer == nil || s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置执行节点更新依赖", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	expectedRevision, ok := parseIfMatchRevision(r.Header.Get("If-Match"))
	if !ok {
		writeError(w, http.StatusBadRequest, "REVISION_REQUIRED", "需要有效的节点版本号", false)
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeNodeManage, nodeID) != nil {
		notFound(w, r)
		return
	}
	request, ok := decodeExecutionNodeWriteRequest(w, r)
	if !ok {
		return
	}
	if fieldErrors := validateExecutionNodeWrite(request); len(fieldErrors) > 0 {
		writeErrorWithFields(w, http.StatusUnprocessableEntity, "EXECUTION_NODE_FIELDS_INVALID", "执行节点字段不符合要求", false, fieldErrors)
		return
	}
	revision, err := s.nodeManagement.UpdateExecutionNode(r.Context(), store.ExecutionNodeUpdate{
		NodeID: nodeID, ActorSubjectID: principal.ID, ExpectedRevision: expectedRevision,
		DisplayName: request.DisplayName, NormalizedName: normalizeName(request.DisplayName), Platform: request.Platform,
		AllowedRoots: request.AllowedRoots, ToolHome: request.ToolHome, JavaPath: request.JavaPath, BudgetPolicy: request.BudgetPolicy,
		RequestID: requestID(w), UpdatedAt: time.Now().UTC(),
	})
	if errors.Is(err, store.ErrExecutionNodeNotFound) {
		notFound(w, r)
		return
	}
	if errors.Is(err, store.ErrRevisionConflict) {
		writeError(w, http.StatusPreconditionFailed, "REVISION_CONFLICT", "执行节点已发生变化，请刷新后重试", false)
		return
	}
	if errors.Is(err, store.ErrExecutionNodeNameUnavailable) {
		writeExecutionNodeNameUnavailable(w)
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "EXECUTION_NODE_UPDATE_UNAVAILABLE", "执行节点暂时无法更新", true, err)
		return
	}
	node, err := s.nodeManagement.GetExecutionNode(r.Context(), nodeID)
	if errors.Is(err, store.ErrExecutionNodeNotFound) {
		notFound(w, r)
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "EXECUTION_NODE_QUERY_UNAVAILABLE", "执行节点暂时不可用", true, err)
		return
	}
	if node.Revision != revision {
		writeError(w, http.StatusServiceUnavailable, "EXECUTION_NODE_UPDATE_UNAVAILABLE", "执行节点更新结果无法核对", true)
		return
	}
	heartbeatTTL, policyAvailable := s.heartbeatTimeoutForRequest(w, r)
	if !policyAvailable {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "item": s.newAuthorizedExecutionNodeDetailResponse(r.Context(), principal, node, heartbeatTTL)})
}

// requestExecutionNodeEnvironmentCheck 仅由节点管理员请求当前 Agent 执行固定本机运行时核验。
// 控制面不主动连接节点，浏览器也不能指定检查内容、路径、命令或工具配置。
func (s *Server) requestExecutionNodeEnvironmentCheck(w http.ResponseWriter, r *http.Request, principal identity.Principal, nodeID string) {
	if s.nodeEnvironment == nil || s.nodeManagement == nil || s.authorizer == nil || s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置节点环境检查", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	if r.ContentLength > 0 {
		writeError(w, http.StatusBadRequest, "REQUEST_INVALID", "请求字段无效", false)
		return
	}
	expectedRevision, ok := parseIfMatchRevision(r.Header.Get("If-Match"))
	if !ok {
		writeError(w, http.StatusBadRequest, "REVISION_REQUIRED", "需要有效的节点版本号", false)
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeNodeManage, nodeID) != nil {
		notFound(w, r)
		return
	}
	checkID := newOpaqueID()
	if checkID == "" {
		writeError(w, http.StatusServiceUnavailable, "IDENTIFIER_UNAVAILABLE", "服务暂时不可用", true)
		return
	}
	now := time.Now().UTC()
	result, err := s.nodeEnvironment.RequestExecutionNodeEnvironmentCheck(r.Context(), store.ExecutionNodeEnvironmentCheckRequest{
		VersionProbeAllowed: true,
		NodeID:              nodeID, ActorSubjectID: principal.ID, ExpectedRevision: expectedRevision, CheckID: checkID, RequestID: requestID(w), RequestedAt: now,
	})
	if errors.Is(err, store.ErrExecutionNodeNotFound) {
		notFound(w, r)
		return
	}
	if errors.Is(err, store.ErrRevisionConflict) {
		writeError(w, http.StatusPreconditionFailed, "REVISION_CONFLICT", "执行节点已发生变化，请刷新后重试", false)
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "ENVIRONMENT_CHECK_REQUEST_UNAVAILABLE", "节点环境检查暂时无法请求", true, err)
		return
	}
	node, err := s.nodeManagement.GetExecutionNode(r.Context(), nodeID)
	if errors.Is(err, store.ErrExecutionNodeNotFound) {
		notFound(w, r)
		return
	}
	if err != nil || node.Revision != result.Revision {
		writeDependencyError(w, http.StatusServiceUnavailable, "ENVIRONMENT_CHECK_REQUEST_UNAVAILABLE", "节点环境检查结果暂时无法核对", true, err)
		return
	}
	heartbeatTTL, policyAvailable := s.heartbeatTimeoutForRequest(w, r)
	if !policyAvailable {
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"requestId": requestID(w), "checkId": result.CheckID, "item": s.newAuthorizedExecutionNodeDetailResponse(r.Context(), principal, node, heartbeatTTL)})
}

// deleteExecutionNode 先完成 CSRF、对象范围和版本校验，再原子删除配置并保留历史证据。
// 运行和待核对执行阻断删除；响应不披露引用的类型、数量或 Agent 身份。
func (s *Server) deleteExecutionNode(w http.ResponseWriter, r *http.Request, principal identity.Principal, nodeID string) {
	if s.nodeDeleter == nil || s.authorizer == nil || s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置执行节点删除依赖", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	expectedRevision, ok := parseIfMatchRevision(r.Header.Get("If-Match"))
	if !ok {
		writeError(w, http.StatusBadRequest, "REVISION_REQUIRED", "需要有效的节点版本号", false)
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeNodeManage, nodeID) != nil {
		notFound(w, r)
		return
	}
	// 独立删除动作只接收空请求体，未知长度也失败关闭；兼容 DELETE 保持既有行为。
	if r.Method == http.MethodPost && r.ContentLength != 0 {
		writeError(w, http.StatusBadRequest, "REQUEST_INVALID", "永久删除请求不能包含参数", false)
		return
	}
	result, err := s.nodeDeleter.DeleteExecutionNode(r.Context(), store.ExecutionNodeDeletion{
		NodeID: nodeID, ActorSubjectID: principal.ID, ExpectedRevision: expectedRevision,
		RequestID: requestID(w), DeletedAt: time.Now().UTC(),
	})
	if errors.Is(err, store.ErrExecutionNodeNotFound) {
		notFound(w, r)
		return
	}
	if errors.Is(err, store.ErrRevisionConflict) {
		writeError(w, http.StatusPreconditionFailed, "EXECUTION_NODE_REVISION_CONFLICT", "执行节点已发生变化，请刷新后重试", false)
		return
	}
	if errors.Is(err, store.ErrExecutionNodeHasRunningTask) {
		writeError(w, http.StatusConflict, "EXECUTION_NODE_RUNNING_TASK", "节点仍有运行或待核对执行，暂不能永久删除", false)
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "EXECUTION_NODE_DELETE_UNAVAILABLE", "执行节点删除暂时不可用", true, err)
		return
	}
	if result.Outcome != "DELETED" || result.Revision != 0 {
		writeError(w, http.StatusServiceUnavailable, "EXECUTION_NODE_DELETE_UNAVAILABLE", "执行节点永久删除结果无效", false)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"requestId": requestID(w), "id": nodeID, "outcome": result.Outcome, "revision": result.Revision,
		"agentAccessRevoked": result.AgentAccessRevoked,
	})
}

// enableExecutionNode 在当前 Agent 在线、平台匹配、容量可用且固定环境检查通过后启用节点。
// 它不连接数据库、不启动 OBDUMPER，也不能取代任务提交时的路径和数据源预检查。
func (s *Server) enableExecutionNode(w http.ResponseWriter, r *http.Request, principal identity.Principal, nodeID string) {
	if s.nodeEnvironment == nil || s.nodeManagement == nil || s.authorizer == nil || s.csrf == nil || s.heartbeatTTL <= 0 {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置节点启用", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	if r.ContentLength > 0 {
		writeError(w, http.StatusBadRequest, "REQUEST_INVALID", "请求字段无效", false)
		return
	}
	expectedRevision, ok := parseIfMatchRevision(r.Header.Get("If-Match"))
	if !ok {
		writeError(w, http.StatusBadRequest, "REVISION_REQUIRED", "需要有效的节点版本号", false)
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeNodeManage, nodeID) != nil {
		notFound(w, r)
		return
	}
	node, err := s.nodeManagement.GetExecutionNode(r.Context(), nodeID)
	if errors.Is(err, store.ErrExecutionNodeNotFound) {
		notFound(w, r)
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "EXECUTION_NODE_QUERY_UNAVAILABLE", "执行节点暂时不可用", true, err)
		return
	}
	heartbeatTTL, policyAvailable := s.heartbeatTimeoutForRequest(w, r)
	if !policyAvailable {
		return
	}
	response := s.newExecutionNodeListResponse(node, heartbeatTTL)
	if node.Revision != expectedRevision || response.ManagementState != "DISABLED" || response.AgentAssociationStatus != "ASSOCIATED" ||
		response.HeartbeatStatus != "ONLINE" || response.EnvironmentStatus != "NORMAL" || response.CapacityStatus != "AVAILABLE" {
		writeError(w, http.StatusUnprocessableEntity, "NODE_ENABLE_PRECONDITION_FAILED", "节点尚未满足启用条件，请先完成环境检查并保持 Agent 在线", false)
		return
	}
	now := time.Now().UTC()
	revision, err := s.nodeEnvironment.EnableExecutionNode(r.Context(), store.ExecutionNodeEnable{
		NodeID: nodeID, ActorSubjectID: principal.ID, ExpectedRevision: expectedRevision, RequestID: requestID(w),
		EnabledAt: now, OnlineAfter: now.Add(-heartbeatTTL),
	})
	if errors.Is(err, store.ErrExecutionNodeNotFound) {
		notFound(w, r)
		return
	}
	if errors.Is(err, store.ErrRevisionConflict) {
		writeError(w, http.StatusPreconditionFailed, "REVISION_CONFLICT", "执行节点已发生变化，请刷新后重试", false)
		return
	}
	if errors.Is(err, store.ErrExecutionNodeEnableRejected) {
		writeError(w, http.StatusUnprocessableEntity, "NODE_ENABLE_PRECONDITION_FAILED", "节点尚未满足启用条件，请先完成环境检查并保持 Agent 在线", false)
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "EXECUTION_NODE_ENABLE_UNAVAILABLE", "执行节点暂时无法启用", true, err)
		return
	}
	node, err = s.nodeManagement.GetExecutionNode(r.Context(), nodeID)
	if errors.Is(err, store.ErrExecutionNodeNotFound) {
		notFound(w, r)
		return
	}
	if err != nil || node.Revision != revision {
		writeDependencyError(w, http.StatusServiceUnavailable, "EXECUTION_NODE_ENABLE_UNAVAILABLE", "执行节点启用结果暂时无法核对", true, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "item": s.newAuthorizedExecutionNodeDetailResponse(r.Context(), principal, node, heartbeatTTL)})
}

// decodeExecutionNodeWriteRequest 对节点管理写入施加浏览器 JSON 大小和未知字段限制。
func decodeExecutionNodeWriteRequest(w http.ResponseWriter, r *http.Request) (executionNodeWriteRequest, bool) {
	var request executionNodeWriteRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || decoder.Decode(&struct{}{}) != io.EOF {
		writeError(w, http.StatusBadRequest, "REQUEST_INVALID", "请求字段无效", false)
		return executionNodeWriteRequest{}, false
	}
	request.DisplayName = strings.TrimSpace(request.DisplayName)
	request.ToolHome = strings.TrimSpace(request.ToolHome)
	request.JavaPath = strings.TrimSpace(request.JavaPath)
	for index, root := range request.AllowedRoots {
		request.AllowedRoots[index] = strings.TrimSpace(root)
	}
	return request, true
}

// validateExecutionNodeWrite 将可修正的表单错误绑定到对应字段，同时复用仓储的绝对路径与平台规则。
func validateExecutionNodeWrite(request executionNodeWriteRequest) []fieldErrorResponse {
	fieldErrors := make([]fieldErrorResponse, 0, 4)
	if request.BudgetPolicy != nil && (request.BudgetPolicy.SystemReservedBytes > 1<<53-1 || request.BudgetPolicy.TaskOverheadBytes > 1<<53-1) {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "budgetPolicy", Code: "EXECUTION_NODE_BUDGET_INVALID", Message: "内存预算必须使用有效字节数"})
	}
	if request.DisplayName == "" || len(request.DisplayName) > 200 {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "displayName", Code: "EXECUTION_NODE_NAME_INVALID", Message: "请输入不超过 200 个字符的节点名称"})
	}
	validPlatform := request.Platform == "WINDOWS_AMD64" || request.Platform == "LINUX_AMD64" || request.Platform == "LINUX_ARM64"
	if !validPlatform {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "platform", Code: "EXECUTION_NODE_PLATFORM_INVALID", Message: "请选择受支持的目标平台"})
	}
	if validPlatform && !store.ValidateExecutionNodeConfiguration(request.Platform, request.AllowedRoots) {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "allowedRoots", Code: "EXECUTION_NODE_ROOTS_INVALID", Message: "请为目标平台填写至少一个不重复的绝对允许根目录"})
	}
	if !validPlatform && len(request.AllowedRoots) == 0 {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "allowedRoots", Code: "EXECUTION_NODE_ROOTS_REQUIRED", Message: "请填写至少一个允许根目录"})
	}
	if validPlatform && !store.ValidateExecutionNodeRuntimeConfiguration(request.Platform, request.AllowedRoots, request.ToolHome, request.JavaPath) {
		if request.ToolHome == "" {
			fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "toolHome", Code: "EXECUTION_NODE_TOOL_HOME_REQUIRED", Message: "请填写 OB Loader/Dumper 安装目录"})
		} else {
			fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "toolHome", Code: "EXECUTION_NODE_TOOL_HOME_INVALID", Message: "工具目录必须是与目标平台匹配的绝对路径"})
		}
		if request.JavaPath == "" {
			fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "javaPath", Code: "EXECUTION_NODE_JAVA_PATH_REQUIRED", Message: "请填写工具专用 Java 8 可执行文件路径"})
		} else {
			fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "javaPath", Code: "EXECUTION_NODE_JAVA_PATH_INVALID", Message: "Java 路径必须是与目标平台匹配的绝对路径"})
		}
	}
	return fieldErrors
}

func executionNodeCreateDigest(request executionNodeWriteRequest) string {
	payload, _ := json.Marshal(struct {
		BudgetPolicy *executionbudget.Policy `json:"budgetPolicy,omitempty"`
		DisplayName  string                  `json:"displayName"`
		Platform     string                  `json:"platform"`
		AllowedRoots []string                `json:"allowedRoots"`
		ToolHome     string                  `json:"toolHome"`
		JavaPath     string                  `json:"javaPath"`
	}{DisplayName: request.DisplayName, Platform: request.Platform, AllowedRoots: request.AllowedRoots, ToolHome: request.ToolHome, JavaPath: request.JavaPath, BudgetPolicy: request.BudgetPolicy})
	digest := sha256.Sum256(payload)
	return hex.EncodeToString(digest[:])
}

// listExecutionNodeCandidates 只返回调用者可使用的已启用节点。
// 它可服务草稿节点选择和基础连接测试节点选择，但候选不等于在线、空闲或可执行；创建测试时仍由 Store 重新核验 Agent 与事实绑定。
func (s *Server) listExecutionNodeCandidates(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if s.authorizer == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置执行节点候选", false)
		return
	}
	eligibleFor := r.URL.Query().Get("eligibleFor")
	if eligibleFor != "" && eligibleFor != "OBDUMPER_EXPORT" && eligibleFor != "DATA_SOURCE_CONNECTION_TEST" {
		writeError(w, http.StatusBadRequest, "EXECUTION_NODE_FILTER_INVALID", "执行节点筛选条件无效", false)
		return
	}
	if eligibleFor == "DATA_SOURCE_CONNECTION_TEST" {
		s.listDataSourceConnectionTestNodeCandidates(w, r, principal)
		return
	}
	if s.nodeCandidates == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置执行节点候选", false)
		return
	}
	summaries, err := s.nodeCandidates.ListExecutionNodeSummaries(r.Context())
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "EXECUTION_NODE_QUERY_UNAVAILABLE", "执行节点暂时不可用", true, err)
		return
	}
	items := make([]executionNodeCandidateResponse, 0, len(summaries))
	for _, summary := range summaries {
		if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeNodeUse, summary.NodeID) != nil {
			continue
		}
		items = append(items, executionNodeCandidateResponse{ID: summary.NodeID, DisplayName: summary.DisplayName, Platform: summary.Platform})
	}
	ids := make([]string, len(items))
	for index, item := range items {
		ids[index] = item.ID
	}
	indices, err := s.candidatePermutation(r.Context(), principal, ids, identity.ScopeNodeUse)
	if err != nil {
		candidatePolicyHTTPError(w, r, err)
		return
	}
	ordered := make([]executionNodeCandidateResponse, 0, len(items))
	for _, index := range indices {
		if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeNodeUse, items[index].ID) == nil {
			ordered = append(ordered, items[index])
		}
	}
	items = ordered
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "items": items})
}

// listDataSourceConnectionTestNodeCandidates 只公开当前可安全尝试领取基础连接测试的节点。
// 它不会把节点候选解释为数据库可达或任务可执行；Store 在创建、领取、槽位解析和完成时仍会重新核验事实与资源占用。
func (s *Server) listDataSourceConnectionTestNodeCandidates(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if s.nodeManagement == nil || s.heartbeatTTL <= 0 {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置连接测试节点候选", false)
		return
	}
	heartbeatTTL, policyAvailable := s.heartbeatTimeoutForRequest(w, r)
	if !policyAvailable {
		return
	}
	nodes, err := s.nodeManagement.ListExecutionNodes(r.Context())
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "EXECUTION_NODE_QUERY_UNAVAILABLE", "执行节点暂时不可用", true, err)
		return
	}
	items := make([]executionNodeCandidateResponse, 0, len(nodes))
	now := time.Now().UTC()
	for _, node := range nodes {
		if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeNodeUse, node.NodeID) != nil || !dataSourceConnectionTestNodeCandidateEligible(node, now, heartbeatTTL) {
			continue
		}
		items = append(items, executionNodeCandidateResponse{ID: node.NodeID, DisplayName: node.DisplayName, Platform: node.Platform})
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "items": items})
}

// dataSourceConnectionTestNodeCandidateEligible 仅使用已认证 Agent 的当前安全投影筛选候选。
// 它不读取工具、目录、数据库或任务内容，也不能替代后续租约事务中的并发占用复验。
func dataSourceConnectionTestNodeCandidateEligible(node store.ExecutionNode, now time.Time, heartbeatTTL time.Duration) bool {
	if node.ManagementState != "ENABLED" && node.ManagementState != "DISABLED" {
		return false
	}
	if node.Agent == nil || node.Agent.FactsRevision < 1 || node.Agent.LastHeartbeatAt == nil ||
		!now.Before(node.Agent.LastHeartbeatAt.Add(heartbeatTTL)) || node.Agent.CapacityTotal < 1 ||
		node.Agent.CapacityUsed >= node.Agent.CapacityTotal {
		return false
	}
	return executionNodePlatformMatchesAgentFacts(node.Platform, node.Agent.EnvironmentFacts)
}

// dataSourceResponse 承载数据源列表与详情共用的最小脱敏字段。
// 它不包含任何用户名身份字段、sys 账号、组合用户名或凭据材料。
type dataSourceResponse struct {
	ID                 string `json:"id"`
	DisplayName        string `json:"displayName"`
	Environment        string `json:"environment"`
	ConnectionKind     string `json:"connectionKind"`
	CompatibilityMode  string `json:"compatibilityMode"`
	Host               string `json:"host"`
	Port               int    `json:"port"`
	ClusterName        string `json:"clusterName"`
	TenantName         string `json:"tenantName"`
	DefaultDatabase    string `json:"defaultDatabase,omitempty"`
	State              string `json:"state"`
	Revision           int64  `json:"revision"`
	CredentialRevision int64  `json:"credentialRevision"`
	// SysCredentialState 只表达 sys 凭据是否可用（AVAILABLE/UNAVAILABLE），不下发账号或任何秘密。
	SysCredentialState string `json:"sysCredentialState"`
	LastTestStatus     string `json:"lastTestStatus,omitempty"`
	LastTestedAt       string `json:"lastTestedAt,omitempty"`
	// LifecycleEligibility 只在同一对象管理范围通过后返回，避免读取范围泄露历史引用事实。
	LifecycleEligibility *dataSourceLifecycleEligibilityResponse `json:"lifecycleEligibility,omitempty"`
}

// dataSourceLifecycleActionEligibilityResponse 是浏览器可消费的固定动作资格。
// ReferenceCount 只在大于零时出现，且从不返回任何历史对象标识。
type dataSourceLifecycleActionEligibilityResponse struct {
	Allowed        bool   `json:"allowed"`
	ReasonCode     string `json:"reasonCode,omitempty"`
	Reason         string `json:"reason,omitempty"`
	ReferenceCount int    `json:"referenceCount,omitempty"`
}

// dataSourceLifecycleEligibilityResponse 将四种不互换的生命周期动作投影给管理界面。
type dataSourceLifecycleEligibilityResponse struct {
	Enable  dataSourceLifecycleActionEligibilityResponse `json:"enable"`
	Disable dataSourceLifecycleActionEligibilityResponse `json:"disable"`
	Delete  dataSourceLifecycleActionEligibilityResponse `json:"delete"`
	Archive dataSourceLifecycleActionEligibilityResponse `json:"archive"`
}

// dataSourceListResponse 只用于已通过读取范围校验的数据源列表。
// Username 是拆分保存的普通业务用户名，不是 username@tenant#cluster 组合身份。
type dataSourceListResponse struct {
	dataSourceResponse
	Username string `json:"username"`
}

// dataSourceDetailResponse 只用于单个数据源详情。
// Username 是否出现由详情处理器的同一对象管理范围校验决定，不能由读取范围推定。
type dataSourceDetailResponse struct {
	dataSourceResponse
	Username string `json:"username,omitempty"`
}

// dataSourceConnectionTestResponse 是浏览器轮询连接测试的节点特定安全投影。
// 它不返回 JDBC 元信息、异常文本、连接身份、秘密或安全摘要原文。
// Sys 字段只表达可选的 sys 凭据验证事实（参考 ODC 的 sys 账号验证），与数据库结果相互独立。
type dataSourceConnectionTestResponse struct {
	ID                      string `json:"id"`
	DataSourceID            string `json:"dataSourceId"`
	NodeID                  string `json:"nodeId"`
	NodeFactsRevision       int64  `json:"nodeFactsRevision"`
	Status                  string `json:"status"`
	Code                    string `json:"code,omitempty"`
	VerificationSource      string `json:"verificationSource"`
	RealConnectionVerified  bool   `json:"realConnectionVerified"`
	SysCredentialConfigured bool   `json:"sysCredentialConfigured"`
	SysVerificationStatus   string `json:"sysVerificationStatus,omitempty"`
	SysResultCode           string `json:"sysResultCode,omitempty"`
	CreatedAt               string `json:"createdAt"`
	CompletedAt             string `json:"completedAt,omitempty"`
}

// executionNodeCandidateResponse 只向草稿页面返回节点定位和路径校验所需字段。
type executionNodeCandidateResponse struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName"`
	Platform    string `json:"platform"`
}

// executionNodeListResponse 保持列表紧凑，只返回管理定位和失败关闭状态。
// 完整允许根目录仅在单节点详情中返回，避免列表泄露不必要的机器路径。
type executionNodeListResponse struct {
	DiskUsage              *executionNodeDiskUsageResponse  `json:"diskUsage,omitempty"`
	ExecutionQuota         *nodeExecutionQuotaResponse      `json:"executionQuota,omitempty"`
	BudgetPolicy           executionbudget.Policy           `json:"budgetPolicy"`
	DefaultJvmMemory       string                           `json:"defaultJvmMemory"`
	TaskSummary            *store.NodeTaskSummary           `json:"taskSummary,omitempty"`
	ID                     string                           `json:"id"`
	DisplayName            string                           `json:"displayName"`
	Platform               string                           `json:"platform"`
	ManagementState        string                           `json:"managementState"`
	AgentAssociationStatus string                           `json:"agentAssociationStatus"`
	HeartbeatStatus        string                           `json:"heartbeatStatus"`
	LastHeartbeatAt        *string                          `json:"lastHeartbeatAt"`
	EnvironmentStatus      string                           `json:"environmentStatus"`
	CapacityStatus         string                           `json:"capacityStatus"`
	AcceptsNewTasks        bool                             `json:"acceptsNewTasks"`
	UnavailableReasons     []string                         `json:"unavailableReasons"`
	AgentFacts             *executionNodeAgentFactsResponse `json:"agentFacts,omitempty"`
	Revision               int64                            `json:"revision"`
	UpdatedAt              string                           `json:"updatedAt"`
}

// executionNodeDiskUsageResponse 只返回同一磁盘采样的容量对，不包含路径或目录摘要。
type executionNodeDiskUsageResponse struct {
	TotalBytes     uint64 `json:"totalBytes"`
	AvailableBytes uint64 `json:"availableBytes"`
}

// executionNodeAgentFactsResponse 只投影节点管理员可读取的当前机器摘要。
// 它不包含凭据、关联材料、主机地址、磁盘路径、工具命令或 Agent 原始报文。
type executionNodeAgentFactsResponse struct {
	OS                 string `json:"os"`
	Arch               string `json:"arch"`
	AgentVersion       string `json:"agentVersion"`
	BootID             string `json:"bootId"`
	ObservedAt         string `json:"observedAt"`
	CapacityTotal      int    `json:"capacityTotal"`
	CapacityUsed       int    `json:"capacityUsed"`
	CPUUsagePercent    *int   `json:"cpuUsagePercent,omitempty"`
	MemoryUsagePercent *int   `json:"memoryUsagePercent,omitempty"`
	// 内存容量成对投影；指针保留可用量为零的真实采样，旧 Agent 缺总量时整对省略。
	MemoryTotalBytes     *uint64 `json:"memoryTotalBytes,omitempty"`
	MemoryAvailableBytes *uint64 `json:"memoryAvailableBytes,omitempty"`
}

// executionNodeDataRootUsageResponse 只在 Agent 上报配置摘要与当前节点声明一致时显示目录空间。
// 目录名称来自浏览器登记配置，而非 Agent 心跳，避免 Agent 将任意本机路径带回控制面。
type executionNodeDataRootUsageResponse struct {
	Root           string `json:"root"`
	TotalBytes     uint64 `json:"totalBytes"`
	AvailableBytes uint64 `json:"availableBytes"`
}

// executionNodeDetailResponse 在节点管理员对象范围内补充注册时声明的工具与数据目录。
// 诊断只包含安全机器摘要与已有检查记录，不包含凭据、日志正文或伪造检查结论。
type executionNodeDetailResponse struct {
	executionNodeListResponse
	RecentTasks      *nodeRecentTasksResponse             `json:"recentTasks,omitempty"`
	Activity         *store.NodeActivitySummary           `json:"activity,omitempty"`
	EnvironmentCheck nodeEnvironmentCheckResponse         `json:"environmentCheck"`
	AgentDiagnostics *nodeAgentDiagnosticsResponse        `json:"agentDiagnostics,omitempty"`
	ActiveExecutions *nodeActiveExecutionsResponse        `json:"activeExecutions,omitempty"`
	AllowedRoots     []string                             `json:"allowedRoots"`
	ToolHome         string                               `json:"toolHome"`
	JavaPath         string                               `json:"javaPath"`
	DataRootUsages   []executionNodeDataRootUsageResponse `json:"dataRootUsages,omitempty"`
	CreatedAt        string                               `json:"createdAt"`
}

func (s *Server) newExecutionNodeListResponse(node store.ExecutionNode, heartbeatTTL time.Duration) executionNodeListResponse {
	return s.newExecutionNodeListResponseAt(node, time.Now().UTC(), heartbeatTTL)
}

// newExecutionNodeListResponseAt 复用唯一节点资格规则，首页以快照时间判断心跳新鲜度。
func (s *Server) newExecutionNodeListResponseAt(node store.ExecutionNode, now time.Time, heartbeatTTL time.Duration) executionNodeListResponse {
	response := executionNodeListResponse{
		BudgetPolicy: node.BudgetPolicy, DefaultJvmMemory: executionbudget.DefaultHeap,
		ID: node.NodeID, DisplayName: node.DisplayName, Platform: node.Platform, ManagementState: node.ManagementState,
		AgentAssociationStatus: "PENDING", HeartbeatStatus: "NEVER_CONNECTED", LastHeartbeatAt: nil,
		EnvironmentStatus: "NOT_CHECKED", CapacityStatus: "UNKNOWN", AcceptsNewTasks: false,
		Revision: node.Revision, UpdatedAt: node.UpdatedAt.UTC().Format(time.RFC3339Nano),
	}
	reasons := make([]string, 0, 4)
	switch node.ManagementState {
	case "DISABLED":
		reasons = append(reasons, "NODE_DISABLED")
	case "MAINTENANCE":
		reasons = append(reasons, "NODE_MAINTENANCE")
	}
	if node.Agent == nil {
		response.UnavailableReasons = append(reasons, "AGENT_ASSOCIATION_REQUIRED", "ENVIRONMENT_CHECK_REQUIRED")
		return response
	}
	response.AgentAssociationStatus = "ASSOCIATED"
	agent := node.Agent
	if agent.LastHeartbeatAt == nil {
		response.UnavailableReasons = append(reasons, "HEARTBEAT_REQUIRED", "ENVIRONMENT_CHECK_REQUIRED", "CAPACITY_UNKNOWN")
		return response
	}
	lastHeartbeatAt := agent.LastHeartbeatAt.UTC().Format(time.RFC3339Nano)
	response.LastHeartbeatAt = &lastHeartbeatAt
	if heartbeatTTL > 0 && !now.After(agent.LastHeartbeatAt.Add(heartbeatTTL)) {
		response.HeartbeatStatus = "ONLINE"
	} else {
		response.HeartbeatStatus = "OFFLINE"
		reasons = append(reasons, "HEARTBEAT_OFFLINE")
	}
	if agent.CapacityTotal > 0 {
		if agent.CapacityUsed >= agent.CapacityTotal {
			response.CapacityStatus = "BUSY"
			reasons = append(reasons, "CAPACITY_BUSY")
		} else {
			response.CapacityStatus = "AVAILABLE"
		}
	} else {
		reasons = append(reasons, "CAPACITY_UNKNOWN")
	}
	if !agent.EnvironmentFacts.ObservedAt.IsZero() {
		response.AgentFacts = &executionNodeAgentFactsResponse{
			OS: agent.EnvironmentFacts.OperatingSystem, Arch: agent.EnvironmentFacts.Architecture, AgentVersion: agent.EnvironmentFacts.AgentVersion,
			BootID: agent.BootID, ObservedAt: agent.EnvironmentFacts.ObservedAt.UTC().Format(time.RFC3339Nano),
			CapacityTotal: agent.CapacityTotal, CapacityUsed: agent.CapacityUsed,
			CPUUsagePercent: agent.EnvironmentFacts.CPUUsagePercent, MemoryUsagePercent: agent.EnvironmentFacts.MemoryUsagePercent,
		}
		total, available := agent.EnvironmentFacts.MemoryTotalBytes, agent.EnvironmentFacts.MemoryAvailableBytes
		// 只返回浏览器可无损表示的完整容量事实，不用利用率或执行预算补造物理内存。
		if total > 0 && total <= 9007199254740991 && available <= total {
			response.AgentFacts.MemoryTotalBytes = &total
			response.AgentFacts.MemoryAvailableBytes = &available
		}
	}
	if !executionNodePlatformMatchesAgentFacts(node.Platform, agent.EnvironmentFacts) {
		response.EnvironmentStatus = "ABNORMAL"
		reasons = append(reasons, "ENVIRONMENT_CHECK_ABNORMAL")
	} else if node.ToolHome != "" && node.JavaPath != "" && agent.EnvironmentFacts.RuntimeConfigurationDigest != store.ExecutionNodeRuntimeConfigurationDigest(node) {
		response.EnvironmentStatus = "ABNORMAL"
		reasons = append(reasons, "RUNTIME_CONFIGURATION_MISMATCH")
	} else if !agent.EnvironmentInspectionAuthorized {
		response.EnvironmentStatus = "UNCONFIRMED"
		reasons = append(reasons, "ENVIRONMENT_CHECK_AUTHORIZATION_REQUIRED")
	} else {
		switch node.EnvironmentCheck.Status {
		case "PASSED":
			if node.EnvironmentCheck.Code == "TOOL_RUNTIME_READY" && node.EnvironmentCheck.FactsRevision == agent.FactsRevision && node.EnvironmentCheck.FactsRevision > 0 && node.EnvironmentCheck.CompletedAt != nil {
				response.EnvironmentStatus = "NORMAL"
			} else {
				response.EnvironmentStatus = "EXPIRED"
				reasons = append(reasons, "ENVIRONMENT_CHECK_EXPIRED")
			}
		case "FAILED":
			response.EnvironmentStatus = "ABNORMAL"
			// 采集未知仍阻断新任务，但不能被投影为已证实的安装或环境异常。
			if node.EnvironmentCheck.Code == "TOOL_RUNTIME_UNAVAILABLE" {
				response.EnvironmentStatus = "UNCONFIRMED"
			}
			if node.EnvironmentCheck.Code != "" {
				reasons = append(reasons, node.EnvironmentCheck.Code)
			} else {
				reasons = append(reasons, "ENVIRONMENT_CHECK_ABNORMAL")
			}
		case "PENDING":
			reasons = append(reasons, "ENVIRONMENT_CHECK_IN_PROGRESS")
		default:
			reasons = append(reasons, "ENVIRONMENT_CHECK_REQUIRED")
		}
	}
	if response.ManagementState == "ENABLED" && response.AgentAssociationStatus == "ASSOCIATED" && response.HeartbeatStatus == "ONLINE" &&
		response.EnvironmentStatus == "NORMAL" && response.CapacityStatus == "AVAILABLE" && len(reasons) == 0 {
		response.AcceptsNewTasks = true
	}
	response.UnavailableReasons = reasons
	return response
}

func executionNodePlatformMatchesAgentFacts(platform string, facts store.AgentEnvironmentFacts) bool {
	switch platform {
	case "WINDOWS_AMD64":
		return facts.OperatingSystem == "WINDOWS" && facts.Architecture == "AMD64"
	case "LINUX_AMD64":
		return facts.OperatingSystem == "LINUX" && facts.Architecture == "AMD64"
	case "LINUX_ARM64":
		return facts.OperatingSystem == "LINUX" && facts.Architecture == "ARM64"
	default:
		return false
	}
}

func (s *Server) newExecutionNodeDetailResponse(node store.ExecutionNode, heartbeatTTL time.Duration) executionNodeDetailResponse {
	status := node.EnvironmentCheck.Status
	if status == "" {
		status = "NOT_CHECKED"
	}
	return executionNodeDetailResponse{
		executionNodeListResponse: s.newExecutionNodeListResponse(node, heartbeatTTL),
		EnvironmentCheck:          nodeEnvironmentCheckResponse{CheckID: node.EnvironmentCheck.CheckID, Status: status, Code: node.EnvironmentCheck.Code, FactsRevision: node.EnvironmentCheck.FactsRevision, RequestedAt: node.EnvironmentCheck.RequestedAt, CompletedAt: node.EnvironmentCheck.CompletedAt},
		AgentDiagnostics:          nodeAgentDiagnostics(node),
		AllowedRoots:              append([]string(nil), node.AllowedRoots...),
		ToolHome:                  node.ToolHome,
		JavaPath:                  node.JavaPath,
		DataRootUsages:            executionNodeDataRootUsages(node),
		CreatedAt:                 node.CreatedAt.UTC().Format(time.RFC3339Nano),
	}
}

func executionNodeDataRootUsages(node store.ExecutionNode) []executionNodeDataRootUsageResponse {
	if node.Agent == nil || node.ToolHome == "" || node.JavaPath == "" || node.Agent.EnvironmentFacts.RuntimeConfigurationDigest != store.ExecutionNodeRuntimeConfigurationDigest(node) {
		return nil
	}
	usages := make(map[string]store.AgentDataRootUsage, len(node.Agent.EnvironmentFacts.DataRootUsages))
	for _, usage := range node.Agent.EnvironmentFacts.DataRootUsages {
		usages[usage.RootDigest] = usage
	}
	result := make([]executionNodeDataRootUsageResponse, 0, len(node.AllowedRoots))
	for _, root := range node.AllowedRoots {
		digest := sha256.Sum256([]byte(root))
		usage, found := usages[hex.EncodeToString(digest[:])]
		if !found {
			return nil
		}
		result = append(result, executionNodeDataRootUsageResponse{Root: root, TotalBytes: usage.TotalBytes, AvailableBytes: usage.AvailableBytes})
	}
	return result
}

// executionNodeDiskUsage 复用目录与当前配置的匹配校验，从同一份事实取最高使用率的容量对。
func executionNodeDiskUsage(node store.ExecutionNode) *executionNodeDiskUsageResponse {
	var highest *executionNodeDiskUsageResponse
	var highestUsed float64
	for _, usage := range executionNodeDataRootUsages(node) {
		if usage.TotalBytes == 0 || usage.TotalBytes > 1<<53-1 || usage.AvailableBytes > usage.TotalBytes {
			return nil
		}
		used := float64(usage.TotalBytes-usage.AvailableBytes) / float64(usage.TotalBytes)
		if highest == nil || used > highestUsed {
			highest = &executionNodeDiskUsageResponse{TotalBytes: usage.TotalBytes, AvailableBytes: usage.AvailableBytes}
			highestUsed = used
		}
	}
	return highest
}

func newDataSourceResponse(summary store.DataSourceSummary, includeLifecycleEligibility bool) dataSourceResponse {
	response := dataSourceResponse{
		ID: summary.DataSourceID, DisplayName: summary.DisplayName, Environment: summary.Environment,
		ConnectionKind: summary.ConnectionKind, CompatibilityMode: summary.CompatibilityMode,
		Host: summary.Host, Port: summary.Port, ClusterName: summary.ClusterName, TenantName: summary.TenantName,
		DefaultDatabase: summary.DefaultDatabase, State: summary.State, Revision: summary.Revision,
		CredentialRevision: summary.CredentialRevision, LastTestStatus: summary.LastTestStatus,
	}
	// sys 凭据状态派生（参考 ODC 数据源高级设置）：已配置修订视为可用，否则不可用；账号本身不下发。
	if summary.SysCredentialRevision > 0 {
		response.SysCredentialState = "AVAILABLE"
	} else {
		response.SysCredentialState = "UNAVAILABLE"
	}
	if summary.LastTestedAt != nil {
		response.LastTestedAt = summary.LastTestedAt.UTC().Format(time.RFC3339Nano)
	}
	if includeLifecycleEligibility {
		eligibility := newDataSourceLifecycleEligibilityResponse(summary.LifecycleEligibility)
		response.LifecycleEligibility = &eligibility
	}
	return response
}

func newDataSourceLifecycleEligibilityResponse(eligibility store.DataSourceLifecycleEligibility) dataSourceLifecycleEligibilityResponse {
	return dataSourceLifecycleEligibilityResponse{
		Enable:  newDataSourceLifecycleActionEligibilityResponse(eligibility.Enable),
		Disable: newDataSourceLifecycleActionEligibilityResponse(eligibility.Disable),
		Delete:  newDataSourceLifecycleActionEligibilityResponse(eligibility.Delete),
		Archive: newDataSourceLifecycleActionEligibilityResponse(eligibility.Archive),
	}
}

func newDataSourceLifecycleActionEligibilityResponse(eligibility store.DataSourceLifecycleActionEligibility) dataSourceLifecycleActionEligibilityResponse {
	return dataSourceLifecycleActionEligibilityResponse{
		Allowed: eligibility.Allowed, ReasonCode: eligibility.ReasonCode,
		Reason: eligibility.Reason, ReferenceCount: eligibility.ReferenceCount,
	}
}

// newDataSourceListResponse 构造已授权列表的普通业务用户名投影。
// 它绝不拼接租户或集群后缀，也不复制 sys 账号或任何凭据材料。
func newDataSourceListResponse(summary store.DataSourceSummary, includeLifecycleEligibility bool) dataSourceListResponse {
	return dataSourceListResponse{
		dataSourceResponse: newDataSourceResponse(summary, includeLifecycleEligibility),
		Username:           summary.Username,
	}
}

// newDataSourceDetailResponse 在已完成对象范围校验后构造详情投影。
// 该函数只复制拆分保存的业务用户名，绝不组装或返回 sys/租户/集群组合身份。
func newDataSourceDetailResponse(summary store.DataSourceSummary, includeManagementProjection bool) dataSourceDetailResponse {
	response := dataSourceDetailResponse{dataSourceResponse: newDataSourceResponse(summary, includeManagementProjection)}
	if includeManagementProjection {
		response.Username = summary.Username
	}
	return response
}

// newDataSourceConnectionTestResponse 固定限制 G2 合成结果的含义。
// 只有已受控配置的 Agent JDBC 终态才会标为真实连接事实，且仍只代表返回的单个节点。
func newDataSourceConnectionTestResponse(run store.DataSourceConnectionTestRun) dataSourceConnectionTestResponse {
	response := dataSourceConnectionTestResponse{
		ID: run.ConnectionTestID, DataSourceID: run.DataSourceID, NodeID: run.NodeID,
		NodeFactsRevision: run.NodeFactsRevision, Status: run.Status, Code: run.ResultCode,
		VerificationSource: run.VerificationSource, CreatedAt: run.CreatedAt.UTC().Format(time.RFC3339Nano),
		RealConnectionVerified:  run.VerificationSource == "AGENT_JDBC" && run.Status == "SUCCEEDED",
		SysCredentialConfigured: run.SysCredentialRevision > 0,
		SysVerificationStatus:   run.SysVerificationStatus, SysResultCode: run.SysResultCode,
	}
	if !run.CompletedAt.IsZero() {
		response.CompletedAt = run.CompletedAt.UTC().Format(time.RFC3339Nano)
	}
	return response
}

func (s *Server) browserUnavailable(w http.ResponseWriter, _ *http.Request) {
	writeError(w, http.StatusServiceUnavailable, "AUTHENTICATION_NOT_CONFIGURED", "当前环境尚未配置浏览器身份认证", false)
}

func (s *Server) agentUnavailable(w http.ResponseWriter, _ *http.Request) {
	writeError(w, http.StatusServiceUnavailable, "AGENT_AUTHENTICATION_NOT_CONFIGURED", "当前环境尚未配置 Agent 机器认证", false)
}

func notFound(w http.ResponseWriter, _ *http.Request) {
	writeError(w, http.StatusNotFound, "NOT_FOUND", "请求的资源不存在", false)
}

func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":               "ok",
		"stage":                "G1",
		"realExecutionEnabled": false,
	})
}

func (s *Server) ready(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":               "ready",
		"scope":                "process-only",
		"stage":                "G1",
		"realExecutionEnabled": false,
	})
}

func (s *Server) version(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.build)
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	})
}

// withRequestID 在认证、解析或写入前生成唯一请求标识。
// 系统熵源不可用时必须停止请求，不能以固定值、时间戳或计数器继续写入审计事实。
func withRequestID(generate func() (string, error), logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		ctx := servicelog.Context(r.Context(), logger)
		value, err := generate()
		if err != nil {
			writeRequestIDUnavailable(w)
			cause := servicelog.Diagnose(err, servicelog.Cause{}).ForOperation("REQUEST_ID_UNAVAILABLE", "请求标识生成失败")
			servicelog.Event(ctx, slog.LevelError, "http", "http.request_failed", cause.Message,
				append(cause.Fields(err), slog.Int("status_code", http.StatusServiceUnavailable))...)
			return
		}
		ctx = servicelog.With(ctx, slog.String("request_id", value))
		request := r.WithContext(ctx)
		response := &requestIDResponseWriter{ResponseWriter: w, value: value}
		defer recordHTTPPanic(request, response, started)
		next.ServeHTTP(response, request)
		recordHTTPResult(request, response, time.Since(started))
	})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		if response, ok := w.(*requestIDResponseWriter); ok && response.writeErr == nil {
			response.writeErr = servicelog.WithCause(err, "HTTP_RESPONSE_ENCODE_FAILED", "服务端未能编码 JSON 响应")
		}
	}
}

type fieldErrorResponse struct {
	Field   string `json:"field"`
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
}

// safeErrorMessage 仅接收服务端定义的固定诊断，禁止传入请求值、响应正文和 err.Error()。
type safeErrorMessage string

func setHTTPFailure(w http.ResponseWriter, code string, message safeErrorMessage, retryable bool, cause error) {
	if response, ok := w.(*requestIDResponseWriter); ok {
		response.code, response.message, response.retryable, response.cause = code, message, retryable, cause
	}
}

// writeErrorWithFields 统一保持错误信封结构，并只返回可安全关联到表单字段的校验信息。
func writeErrorWithFields(w http.ResponseWriter, status int, code string, message safeErrorMessage, retryable bool, fieldErrors []fieldErrorResponse) {
	setHTTPFailure(w, code, message, retryable, nil)
	if fieldErrors == nil {
		fieldErrors = []fieldErrorResponse{}
	}
	writeJSON(w, status, map[string]any{
		"requestId":   requestID(w),
		"code":        code,
		"message":     message,
		"retryable":   retryable,
		"fieldErrors": fieldErrors,
		"safeDetails": map[string]any{},
	})
}

func writeError(w http.ResponseWriter, status int, code string, message safeErrorMessage, retryable bool) {
	writeErrorWithFields(w, status, code, message, retryable, nil)
}

// writeDependencyError 仅在本机日志中补充依赖错误的分类，API 错误信封维持既有投影。
func writeDependencyError(w http.ResponseWriter, status int, code string, message safeErrorMessage, retryable bool, cause error) {
	writeError(w, status, code, message, retryable)
	if response, ok := w.(*requestIDResponseWriter); ok {
		response.cause = cause
	}
}

// writeRequestIDUnavailable 是请求尚未进入业务边界时的失败关闭响应。
// 此时没有可安全复用的 UUID，因此明确省略 requestId，调用方只能重试整个请求。
func writeRequestIDUnavailable(w http.ResponseWriter) {
	writeJSON(w, http.StatusServiceUnavailable, map[string]any{
		"code":        "REQUEST_ID_UNAVAILABLE",
		"message":     "服务暂时不可用",
		"retryable":   true,
		"fieldErrors": []fieldErrorResponse{},
		"safeDetails": map[string]any{},
	})
}

// writeDataSourceNameUnavailable 只指出可修正的输入字段，不透露冲突记录是否存在、已归档或不可见。
func writeDataSourceNameUnavailable(w http.ResponseWriter) {
	writeErrorWithFields(w, http.StatusUnprocessableEntity, "DATA_SOURCE_NAME_UNAVAILABLE", "数据源名称不可用，请更换后重试", false, []fieldErrorResponse{{
		Field: "displayName", Code: "DATA_SOURCE_NAME_UNAVAILABLE", Message: "数据源名称不可用，请更换后重试",
	}})
}

// writeExecutionNodeNameUnavailable 只定位可修正的名称字段，不泄露冲突节点是否存在、归档或不可见。
func writeExecutionNodeNameUnavailable(w http.ResponseWriter) {
	writeErrorWithFields(w, http.StatusUnprocessableEntity, "EXECUTION_NODE_NAME_UNAVAILABLE", "执行节点名称不可用，请更换后重试", false, []fieldErrorResponse{{
		Field: "displayName", Code: "EXECUTION_NODE_NAME_UNAVAILABLE", Message: "执行节点名称不可用，请更换后重试",
	}})
}

func requestID(w http.ResponseWriter) string {
	if carrier, ok := w.(interface{ RequestID() string }); ok {
		return carrier.RequestID()
	}
	return ""
}

// templateWriteRequest 是模板改名/保存请求体；配置内容不可变，只允许名称输入。
type templateWriteRequest struct {
	DisplayName string `json:"displayName"`
}

// templateCreateDraftRequest 是由模板创建草稿的请求体：数据源与执行节点在此时重新选择。
type templateCreateDraftRequest struct {
	DataSourceID string `json:"dataSourceId"`
	NodeID       string `json:"nodeId"`
}

// templateResponse 是模板安全投影：绝不包含配置 JSON 原文（配置只在创建草稿时服务端读取）。
type templateResponse struct {
	// AvailableActions 只描述当前模板的操作资格，不授予底层引用权限；每次写入仍须复验。
	AvailableActions  []string `json:"availableActions"`
	TaskType          string   `json:"taskType"`
	ID                string   `json:"id"`
	DisplayName       string   `json:"displayName"`
	CapabilityVersion string   `json:"capabilityVersion"`
	ConfigFingerprint string   `json:"configFingerprint"`
	SourceTaskID      string   `json:"sourceTaskId,omitempty"`
	Revision          int64    `json:"revision"`
	CreatedAt         string   `json:"createdAt"`
	UpdatedAt         string   `json:"updatedAt"`
}

func newTemplateResponse(template store.ExportConfigTemplate) templateResponse {
	if template.TaskType == "" {
		template.TaskType = "OBDUMPER_EXPORT"
	}
	return templateResponse{
		TaskType: template.TaskType,
		ID:       template.TemplateID, DisplayName: template.DisplayName, CapabilityVersion: template.CapabilityVersion,
		ConfigFingerprint: template.ConfigFingerprint, SourceTaskID: template.SourceTaskID, Revision: template.Revision,
		CreatedAt: template.CreatedAt.UTC().Format(time.RFC3339Nano), UpdatedAt: template.UpdatedAt.UTC().Format(time.RFC3339Nano),
	}
}

// listExportConfigTemplates 返回当前主体拥有的模板安全投影（不含配置）。
func (s *Server) listExportConfigTemplates(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if s.templates == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置模板管理", false)
		return
	}
	read := s.templates.ListExportConfigTemplates
	if r.URL.Path == "/api/v1/config-templates" {
		reader, ok := s.templates.(interface {
			ListConfigTemplates(context.Context, string) ([]store.ExportConfigTemplate, error)
		})
		if !ok {
			writeError(w, 503, "TEMPLATE_QUERY_FAILED", "模板查询暂时不可用", false)
			return
		}
		read = reader.ListConfigTemplates
	}
	templates, err := read(r.Context(), principal.ID)
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "TEMPLATE_QUERY_FAILED", "模板查询失败", true, err)
		return
	}
	items := make([]templateResponse, 0, len(templates))
	for _, template := range templates {
		actions := s.templateActions(r.Context(), principal, template)
		// 目录读取后再次失去全部职责时，不继续返回旧摘要或数量。
		if len(actions) == 0 {
			continue
		}
		item := newTemplateResponse(template)
		item.AvailableActions = actions
		items = append(items, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "items": items})
}

// saveTaskTemplate 从成功任务保存模板（EX-I8 模板复用）：
// 只复制非敏感 v6 配置并剥离对象存储凭据引用；不复制凭据、节点、预检查、风险确认、日志或结果。
func (s *Server) saveTaskTemplate(w http.ResponseWriter, r *http.Request, principal identity.Principal, taskID string) {
	if s.templates == nil || s.tasks == nil || s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置模板管理依赖", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	if s.permissions != nil && identity.Can(r.Context(), s.authorizer, principal, identity.ScopeTemplateCreate, "platform") != nil {
		notFound(w, r)
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(key) < 16 || len(key) > 200 {
		writeError(w, http.StatusBadRequest, "IDEMPOTENCY_KEY_INVALID", "幂等键格式无效", false)
		return
	}
	var request templateWriteRequest
	if !decodeBrowserJSON(w, r, &request) {
		return
	}
	displayName := strings.TrimSpace(request.DisplayName)
	if displayName == "" || len(displayName) > 256 {
		writeError(w, http.StatusBadRequest, "REQUEST_INVALID", "模板名称无效", false)
		return
	}
	source, err := s.tasks.GetAuthorizedTaskDerivationSource(r.Context(), taskID, principal.ID)
	if err != nil {
		if errors.Is(err, store.ErrDataSourceNotFound) {
			notFound(w, r)
			return
		}
		writeDependencyError(w, http.StatusServiceUnavailable, "TASK_QUERY_UNAVAILABLE", "任务暂时不可用", true, err)
		return
	}
	if source.State != "SUCCEEDED" || source.ReconciliationRequired {
		writeError(w, http.StatusUnprocessableEntity, "TASK_NOT_SUCCEEDED", "只有成功任务可以保存为模板", false)
		return
	}
	if source.TaskType == "OBLOADER_NORMAL_IMPORT" {
		s.saveNormalImportTemplate(w, r, principal, source, displayName, key)
		return
	}
	if source.TaskType != "" && source.TaskType != "OBDUMPER_EXPORT" {
		writeError(w, http.StatusUnprocessableEntity, "TEMPLATE_SOURCE_UNSUPPORTED", "该任务类型不支持保存为模板", false)
		return
	}
	if source.SnapshotVersion != "v2" {
		writeError(w, http.StatusUnprocessableEntity, "TEMPLATE_SOURCE_UNSUPPORTED", "该任务快照版本不支持保存为模板", false)
		return
	}
	configJSON, err := templateConfigFromSource(source.SnapshotJSON)
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "TASK_SNAPSHOT_UNAVAILABLE", "任务快照暂时不可用", true, err)
		return
	}
	templateID := newOpaqueID()
	if templateID == "" {
		writeError(w, http.StatusServiceUnavailable, "IDENTIFIER_UNAVAILABLE", "服务暂时不可用", true)
		return
	}
	now := time.Now().UTC()
	created, err := s.templates.CreateExportConfigTemplate(r.Context(), store.ExportConfigTemplateCreate{
		ExportConfigTemplate: store.ExportConfigTemplate{
			TemplateID: templateID, OwnerSubjectID: principal.ID, DisplayName: displayName,
			CapabilityVersion: source.CapabilityVersion, ConfigJSON: configJSON, ConfigFingerprint: source.ConfigFingerprint,
			SourceTaskID: source.TaskID, CreatedAt: now, UpdatedAt: now,
		},
		RequestID: requestID(w), IdempotencyKey: key, RequestDigest: templateWriteDigest("SAVE_TEMPLATE", taskID, displayName),
	})
	if err != nil {
		if errors.Is(err, store.ErrIdempotencyConflict) {
			writeError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "幂等键已用于不同请求", false)
			return
		}
		writeDependencyError(w, http.StatusServiceUnavailable, "TEMPLATE_CREATE_FAILED", "模板创建失败", true, err)
		return
	}
	status := http.StatusCreated
	if created.Replayed {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]any{"requestId": requestID(w), "id": created.TemplateID, "sourceTaskId": taskID, "replayed": created.Replayed})
}

// templateConfigFromSource 从任务冻结快照解析嵌套 v6 配置并剥离对象存储凭据引用。
// 模板不复制凭据；由模板创建草稿时用户在向导中重新绑定存储凭据。
func templateConfigFromSource(snapshotJSON string) (string, error) {
	var stored struct {
		Config *store.ExportConfig `json:"config"`
	}
	if err := json.Unmarshal([]byte(snapshotJSON), &stored); err != nil || stored.Config == nil {
		return "", errors.New("template source config is unavailable")
	}
	stored.Config.OutputConfig.StorageCredential = nil
	raw, err := json.Marshal(stored.Config)
	if err != nil {
		return "", errors.New("template config encode failed")
	}
	return string(raw), nil
}

// updateExportConfigTemplate 只允许版本保护下的模板改名；配置内容不可变。
func (s *Server) updateExportConfigTemplate(w http.ResponseWriter, r *http.Request, principal identity.Principal, templateID string) {
	if s.templates == nil || s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置模板管理", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	expectedRevision, ok := parseIfMatchRevision(r.Header.Get("If-Match"))
	if !ok {
		writeError(w, http.StatusPreconditionFailed, "REVISION_REQUIRED", "需要有效的模板版本号", false)
		return
	}
	var request templateWriteRequest
	if !decodeBrowserJSON(w, r, &request) {
		return
	}
	displayName := strings.TrimSpace(request.DisplayName)
	if displayName == "" || len(displayName) > 256 {
		writeError(w, http.StatusBadRequest, "REQUEST_INVALID", "模板名称无效", false)
		return
	}
	if !s.templateTypeAllowed(w, r, principal, templateID) {
		return
	}
	revision, err := s.templates.UpdateExportConfigTemplate(r.Context(), store.ExportConfigTemplateUpdate{
		TemplateID: templateID, ActorSubjectID: principal.ID, ExpectedRevision: expectedRevision,
		DisplayName: displayName, RequestID: requestID(w), UpdatedAt: time.Now().UTC(),
	})
	if err != nil {
		if errors.Is(err, store.ErrDataSourceNotFound) {
			notFound(w, r)
			return
		}
		if errors.Is(err, store.ErrRevisionConflict) {
			writeError(w, http.StatusPreconditionFailed, "REVISION_CONFLICT", "模板已发生变化，请刷新后重试", false)
			return
		}
		writeDependencyError(w, http.StatusServiceUnavailable, "TEMPLATE_UPDATE_FAILED", "模板更新失败", true, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "revision": revision})
}

// deleteExportConfigTemplate 删除主体拥有的模板（版本保护；无权与不存在同 404）。
func (s *Server) deleteExportConfigTemplate(w http.ResponseWriter, r *http.Request, principal identity.Principal, templateID string) {
	if s.templates == nil || s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置模板管理", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	expectedRevision, ok := parseIfMatchRevision(r.Header.Get("If-Match"))
	if !ok {
		writeError(w, http.StatusPreconditionFailed, "REVISION_REQUIRED", "需要有效的模板版本号", false)
		return
	}
	if !s.templateTypeAllowed(w, r, principal, templateID) {
		return
	}
	if err := s.templates.DeleteExportConfigTemplate(r.Context(), templateID, principal.ID, expectedRevision, requestID(w), time.Now().UTC()); err != nil {
		if errors.Is(err, store.ErrDataSourceNotFound) {
			notFound(w, r)
			return
		}
		if errors.Is(err, store.ErrRevisionConflict) {
			writeError(w, http.StatusPreconditionFailed, "REVISION_CONFLICT", "模板已发生变化，请刷新后重试", false)
			return
		}
		writeDependencyError(w, http.StatusServiceUnavailable, "TEMPLATE_DELETE_FAILED", "模板删除失败", true, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "deleted": true})
}

// createDraftFromTemplate 由模板创建可编辑 v6 草稿（EX-I8 模板复用）：
// 数据源与执行节点由用户此时重新选择；模板不复制凭据（存储凭据引用已剥离）、预检查或风险确认。
func (s *Server) createDraftFromTemplate(w http.ResponseWriter, r *http.Request, principal identity.Principal, templateID string) {
	if s.templates == nil || s.drafts == nil || s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置模板依赖", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	if s.permissions != nil && identity.Can(r.Context(), s.authorizer, principal, identity.ScopeTemplateUse, templateID) != nil {
		notFound(w, r)
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(key) < 16 || len(key) > 200 {
		writeError(w, http.StatusBadRequest, "IDEMPOTENCY_KEY_INVALID", "幂等键格式无效", false)
		return
	}
	var request templateCreateDraftRequest
	if !decodeBrowserJSON(w, r, &request) {
		return
	}
	if request.DataSourceID == "" || request.NodeID == "" {
		writeError(w, http.StatusBadRequest, "REQUEST_INVALID", "数据源与执行节点不能为空", false)
		return
	}
	template, err := s.templates.GetAuthorizedExportConfigTemplate(r.Context(), templateID, principal.ID)
	if err != nil {
		if errors.Is(err, store.ErrDataSourceNotFound) {
			notFound(w, r)
			return
		}
		writeDependencyError(w, http.StatusServiceUnavailable, "TEMPLATE_QUERY_FAILED", "模板查询失败", true, err)
		return
	}
	if !templateTypeMatchesRoute(r, template.TaskType) {
		notFound(w, r)
		return
	}
	if template.TaskType == "OBLOADER_NORMAL_IMPORT" {
		s.createNormalImportDraftFromTemplate(w, r, principal, template, request, key)
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeDataSourceUse, request.DataSourceID) != nil || identity.Can(r.Context(), s.authorizer, principal, identity.ScopeNodeUse, request.NodeID) != nil {
		notFound(w, r)
		return
	}
	var config store.ExportConfig
	if err := json.Unmarshal([]byte(template.ConfigJSON), &config); err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "TEMPLATE_CONFIG_UNAVAILABLE", "模板配置暂时不可用", true, err)
		return
	}
	writeRequest := exportDraftWriteRequest{ConfigVersion: "v6", DataSourceID: request.DataSourceID, NodeID: request.NodeID, Config: &config}
	normalized, err := normalizeExportDraftRequest(writeRequest)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "EXPORT_DRAFT_REJECTED", "模板配置不符合当前可派生边界", false)
		return
	}
	preview, _, _, err := s.generateNewExportDraft(r.Context(), normalized)
	if errors.Is(err, errGeneralizedGeneratorUnavailable) {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置泛化导出能力", false)
		return
	}
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "EXPORT_DRAFT_REJECTED", "模板配置不符合当前可派生边界", false)
		return
	}
	configVersion, configJSON, structured, err := buildDraftPersistence(writeRequest, normalized)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "EXPORT_DRAFT_REJECTED", "模板配置不符合当前可派生边界", false)
		return
	}
	draftID := newOpaqueID()
	if draftID == "" {
		writeError(w, http.StatusServiceUnavailable, "IDENTIFIER_UNAVAILABLE", "服务暂时不可用", true)
		return
	}
	now := time.Now().UTC()
	created, err := s.drafts.CreateExportDraft(r.Context(), store.ExportDraftCreate{
		ExportDraft: store.ExportDraft{
			DraftID: draftID, OwnerSubjectID: principal.ID, DataSourceID: request.DataSourceID, NodeID: request.NodeID,
			ToolVersion: preview.ToolVersion, MetadataVersion: preview.MetadataVersion, CapabilityVersion: preview.CapabilityVersion,
			ConfigVersion: configVersion, ConfigJSON: configJSON, ConfigFingerprint: preview.ConfigFingerprint, InvalidationJSON: `{}`,
			ObjectScopeJSON: structured.ObjectScopeJSON, ContentSelectionJSON: structured.ContentSelectionJSON, DataFormatJSON: structured.DataFormatJSON,
			OutputConfigJSON: structured.OutputConfigJSON, PerformanceConfigJSON: structured.PerformanceConfigJSON,
			FilterConfigJSON: structured.FilterConfigJSON, DDLBehaviorJSON: structured.DDLBehaviorJSON,
			CreatedAt: now, UpdatedAt: now,
		},
		RequestID: requestID(w), IdempotencyKey: key, RequestDigest: templateWriteDigest("CREATE_DRAFT", templateID, request.DataSourceID, request.NodeID),
	})
	if err != nil {
		if errors.Is(err, store.ErrIdempotencyConflict) {
			writeError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "幂等键已用于不同请求", false)
			return
		}
		if errors.Is(err, store.ErrDataSourceNotFound) {
			writeError(w, http.StatusUnprocessableEntity, "TEMPLATE_DRAFT_SOURCE_UNAVAILABLE", "数据源或执行节点当前不可用，请先恢复其可用性", false)
			return
		}
		writeDependencyError(w, http.StatusServiceUnavailable, "TEMPLATE_DRAFT_CREATE_FAILED", "由模板创建草稿失败", true, err)
		return
	}
	status := http.StatusCreated
	if created.Replayed {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]any{"requestId": requestID(w), "draftId": created.DraftID, "templateId": templateID, "taskType": "OBDUMPER_EXPORT", "replayed": created.Replayed})
}
