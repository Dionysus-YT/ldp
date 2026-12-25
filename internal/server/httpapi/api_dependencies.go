package httpapi

import (
	"context"
	"time"

	"ldp/internal/commandgen"
	"ldp/internal/credential"
	"ldp/internal/server/store"
)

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
// 它只排队、冻结和读取安全投影；服务端不能借此直接连接数据库、启动 Java 或读取密码。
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
// 它不向服务端提供远程连接、命令、文件或 Agent 身份写入能力。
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
	ApplyAdmission(context.Context, store.AdmissionRequest) (store.AgentEnrollmentResult, error)
	PendingAdmissions(context.Context, time.Time) ([]store.Admission, error)
	RejectAdmission(context.Context, string, string, string, time.Time) error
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
// 只有持久化实现具备该能力时，服务端才会在 Agent 事实版本变化后自动重新排队固定环境检查。
type AgentExecutionNodeEnvironmentCheckRefresher interface {
	EnsureCurrentExecutionNodeEnvironmentCheck(context.Context, store.ExecutionNodeEnvironmentCheckRefresh) (bool, error)
}

// AgentPrecheckStore 是受认证 Agent 固定预检查租约的持久化边界。
// 它只接受已冻结的预检查、固定检查结果和服务端时间，不能成为任意 Agent 操作通道。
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

// TaskStore 只暴露任务冻结、预检查读取和安全详情投影。
// HTTP 层不能自行绕过预检查条件拼装任务记录。
// EX-I8：派生操作（基于原配置新建/从头重新执行/从检查点继续）也经由该边界，
// 由仓储层在同一授权谓词与事务内复验冻结事实。
type TaskStore interface {
	GetPrecheckRun(context.Context, string) (store.PrecheckRun, error)
	SubmitTaskIdempotent(context.Context, store.TaskSubmission, string, string) (store.TaskSubmissionResult, error)
	MatchesSubmissionReceipt(context.Context, string, string, string, string) bool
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
