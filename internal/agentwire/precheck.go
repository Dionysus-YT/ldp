package agentwire

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"ob-data-orch/internal/agentpreflight"
	"ob-data-orch/internal/agentstate"
	"ob-data-orch/internal/commandgen"
	"ob-data-orch/internal/credential"
	"ob-data-orch/internal/directload"
	"ob-data-orch/internal/executionbudget"
	"ob-data-orch/internal/exportobject"
	"ob-data-orch/internal/importdomain"
	"ob-data-orch/internal/importfiles"
	"ob-data-orch/internal/outputpath"
	"ob-data-orch/internal/precheckcontract"
)

// PrecheckClaimNext 是 Agent 请求服务端原子领取下一条固定 EXPORT_PREFLIGHT 的最小输入。
// Agent 不能提供预检查或租约标识，避免命令行、本地环境或浏览器把任意工作注入 Worker。
type PrecheckClaimNext struct {
	BootID string
	SentAt time.Time
}

// PrecheckGrant 是控制面签发的不可变预检查租约。
// BindingDigest 与 CheckSet 必须在确认租约及提交结果时原样关联，避免检查范围或绑定被替换。
type PrecheckGrant struct {
	PrecheckID    string
	LeaseID       string
	LeaseEpoch    int64
	ExpiresAt     time.Time
	Binding       agentstate.PrecheckBinding
	BindingDigest string
	CheckSet      []agentpreflight.CheckID
	Context       PrecheckExecutionContext
}

// PrecheckExecutionContext 是控制面从冻结草稿和节点声明派生的固定本地检查输入。
// Agent 必须按原样使用它，不能通过命令行、本地环境或浏览器请求覆盖数据库对象、路径或根目录。
// Objects 为冻结对象清单；ALL 范围为空清单，对象检查按数据库级投影执行。
// EX-I6：对象存储输出通过 OutputKind + StorageTarget 表达受控 URI 与 --tmp-path；本地输出缺省。
type PrecheckExecutionContext struct {
	// DirectLoad 使用独立旁路配置，拒绝与其他业务上下文混合。
	DirectLoad        *directload.Config
	NormalImport      *importdomain.Config
	CheckKind         string
	CompatibilityMode string
	Database          string
	Objects           []string
	ObjectTypes       []string
	ContentKind       string
	OutputPath        string
	LogPath           string
	SkipCheckDir      bool
	// 固定参数检查随冻结草稿下发，缺失字段保持历史零值。
	WeakRead        bool
	EnableHiddenPk  bool
	AddExtraMessage bool
	// 选择条件只允许冻结标识符；资源额度由控制面计算，不接受本机覆盖。
	IncludeColumnNames  []string
	ExcludeColumnNames  []string
	Partitions          []string
	ResourceRequirement *executionbudget.PreflightRequirement
	TargetPlatform      commandgen.Platform
	AllowedRoots        []string
	OutputKind          agentpreflight.OutputKind
	StorageTarget       *PrecheckStorageTarget
}

// PrecheckStorageTarget 是预检查协议中的对象存储目标段；
// URI 为受控存储 URI（无密钥参数），Endpoint 由控制面解析（可空），TmpPath 为 --tmp-path（可空）。
type PrecheckStorageTarget struct {
	Provider string
	URI      string
	Endpoint string
	TmpPath  string
}

// PrecheckLeaseAcknowledgement 是 Agent 对一个已领取预检查租约的固定确认输入。
// 它只确认控制面签发的摘要和 epoch，不允许调用方重新提交或修改绑定内容。
type PrecheckLeaseAcknowledgement struct {
	BootID        string
	PrecheckID    string
	LeaseID       string
	LeaseEpoch    int64
	BindingDigest string
	SentAt        time.Time
}

// PrecheckCompletion 是 Agent 上报固定检查清单结果的最小输入。
// Report 必须完整匹配控制面的固定检查集；Succeeded 只由报告本身派生，不能作为独立网络字段传输。
type PrecheckCompletion struct {
	BootID        string
	PrecheckID    string
	LeaseID       string
	LeaseEpoch    int64
	BindingDigest string
	SentAt        time.Time
	Report        agentpreflight.Report
}

// PrecheckSecretSlotRequest 是 Agent 在已确认预检查租约中解析固定秘密槽位的最小输入。
// 槽位值不出现在该请求中；控制面只依据绑定的 Agent、租约、epoch 和摘要重新读取当前材料。
type PrecheckSecretSlotRequest struct {
	BootID        string
	PrecheckID    string
	LeaseID       string
	LeaseEpoch    int64
	BindingDigest string
	SentAt        time.Time
}

// DatabaseConnectionSlot 是 Agent 只在内存中使用的短时数据库连接槽位。
// Username 和 Password 必须由调用方在 JDBC 探针返回后立即清零，不能放入状态文件、日志或环境变量。
// StorageCredential 是 EX-I6 对象存储任务的短时凭据槽位（本地输出任务为空）。
type DatabaseConnectionSlot struct {
	Host     string
	Port     int
	Username []byte
	Password []byte
	// SysUsername/SysPassword 仅依赖 sys 权限的固定预检查或执行使用，不能持久化。
	SysUsername       []byte
	SysPassword       []byte
	StorageCredential *StorageCredentialSlot
}

// StorageCredentialSlot 是 Agent 只在内存中使用的短时对象存储凭据槽位。
// AccessKey 与 SecretKey 绝不能进入状态文件、日志、argv 或环境变量；
// Agent 只在 execution 私有目录生成 core-site.xml 并通过 HADOOP_CONF_DIR 短时注入。
type StorageCredentialSlot struct {
	Provider  string
	AccessKey []byte
	SecretKey []byte
}

// Destroy 尽力清除短时存储凭据字节。
func (s *StorageCredentialSlot) Destroy() {
	if s == nil {
		return
	}
	credential.Zero(s.AccessKey)
	credential.Zero(s.SecretKey)
	s.AccessKey = nil
	s.SecretKey = nil
}

// Destroy 尽力清除短时数据库连接凭据，减少它们在普通 Agent 逻辑中继续存活的机会。
func (s *DatabaseConnectionSlot) Destroy() {
	if s == nil {
		return
	}
	credential.Zero(s.Username)
	credential.Zero(s.Password)
	credential.Zero(s.SysUsername)
	credential.Zero(s.SysPassword)
	s.SysUsername, s.SysPassword = nil, nil
	s.Username = nil
	s.Password = nil
	if s.StorageCredential != nil {
		s.StorageCredential.Destroy()
		s.StorageCredential = nil
	}
}

// PrecheckState 表示控制面确认的预检查终态。
// 当前协议只接受完整成功或失败，超时、未知或中间状态不能由 Agent complete 响应伪造。
type PrecheckState string

const (
	// PrecheckSucceeded 表示所有固定检查均通过。
	PrecheckSucceeded PrecheckState = "SUCCEEDED"
	// PrecheckFailed 表示至少一个固定检查未通过或事实不可用。
	PrecheckFailed PrecheckState = "FAILED"
)

type precheckClaimNextRequest struct {
	ProtocolVersion string                   `json:"protocolVersion"`
	AgentID         string                   `json:"agentId"`
	NodeID          string                   `json:"nodeId"`
	BootID          string                   `json:"bootId"`
	RequestID       string                   `json:"requestId"`
	SentAt          string                   `json:"sentAt"`
	PayloadType     string                   `json:"payloadType"`
	Payload         precheckClaimNextPayload `json:"payload"`
}

type precheckClaimNextPayload struct {
	Capability string `json:"capability"`
}

type precheckLeaseAcknowledgementRequest struct {
	ProtocolVersion string                              `json:"protocolVersion"`
	AgentID         string                              `json:"agentId"`
	NodeID          string                              `json:"nodeId"`
	BootID          string                              `json:"bootId"`
	RequestID       string                              `json:"requestId"`
	SentAt          string                              `json:"sentAt"`
	PayloadType     string                              `json:"payloadType"`
	Payload         precheckLeaseAcknowledgementPayload `json:"payload"`
}

type precheckLeaseAcknowledgementPayload struct {
	LeaseID       string `json:"leaseId"`
	LeaseEpoch    int64  `json:"leaseEpoch"`
	BindingDigest string `json:"bindingDigest"`
}

type precheckSecretSlotRequest struct {
	ProtocolVersion string                           `json:"protocolVersion"`
	AgentID         string                           `json:"agentId"`
	NodeID          string                           `json:"nodeId"`
	BootID          string                           `json:"bootId"`
	RequestID       string                           `json:"requestId"`
	SentAt          string                           `json:"sentAt"`
	PayloadType     string                           `json:"payloadType"`
	Payload         precheckSecretSlotRequestPayload `json:"payload"`
}

type precheckSecretSlotRequestPayload struct {
	LeaseID       string `json:"leaseId"`
	LeaseEpoch    int64  `json:"leaseEpoch"`
	BindingDigest string `json:"bindingDigest"`
	Slot          string `json:"slot"`
}

type precheckCompletionRequest struct {
	ProtocolVersion string                    `json:"protocolVersion"`
	AgentID         string                    `json:"agentId"`
	NodeID          string                    `json:"nodeId"`
	BootID          string                    `json:"bootId"`
	RequestID       string                    `json:"requestId"`
	SentAt          string                    `json:"sentAt"`
	PayloadType     string                    `json:"payloadType"`
	Payload         precheckCompletionPayload `json:"payload"`
}

type precheckCompletionPayload struct {
	DirectLoadConfigFingerprint string                  `json:"directLoadConfigFingerprint,omitempty"`
	InputManifest               *importfiles.Manifest   `json:"inputManifest,omitempty"`
	LeaseID                     string                  `json:"leaseId"`
	LeaseEpoch                  int64                   `json:"leaseEpoch"`
	BindingDigest               string                  `json:"bindingDigest"`
	Results                     []precheckResultPayload `json:"results"`
}

type precheckResultPayload struct {
	Check        agentpreflight.CheckID `json:"check"`
	Status       agentpreflight.Status  `json:"status"`
	EvidenceCode string                 `json:"evidenceCode"`
}

type precheckBindingPayload struct {
	PrecheckID         string `json:"precheckId"`
	NodeID             string `json:"nodeId"`
	DraftRevision      int64  `json:"draftRevision"`
	ConfigFingerprint  string `json:"configFingerprint"`
	CredentialRevision int64  `json:"credentialRevision"`
	NodeFactsVersion   int64  `json:"nodeFactsVersion"`
}

type precheckExecutionContextPayload struct {
	DirectLoad          *directload.Config                    `json:"directLoad,omitempty"`
	NormalImport        *importdomain.Config                  `json:"normalImport,omitempty"`
	CheckKind           string                                `json:"checkKind,omitempty"`
	CompatibilityMode   string                                `json:"compatibilityMode"`
	Database            string                                `json:"database"`
	Objects             []string                              `json:"objects"`
	ObjectTypes         []string                              `json:"objectTypes"`
	ContentKind         string                                `json:"contentKind"`
	OutputPath          string                                `json:"outputPath"`
	LogPath             string                                `json:"logPath"`
	SkipCheckDir        bool                                  `json:"skipCheckDir"`
	WeakRead            bool                                  `json:"weakRead,omitempty"`
	EnableHiddenPk      bool                                  `json:"enableHiddenPk,omitempty"`
	AddExtraMessage     bool                                  `json:"addExtraMessage,omitempty"`
	IncludeColumnNames  []string                              `json:"includeColumnNames,omitempty"`
	ExcludeColumnNames  []string                              `json:"excludeColumnNames,omitempty"`
	Partitions          []string                              `json:"partitions,omitempty"`
	ResourceRequirement *executionbudget.PreflightRequirement `json:"resourceRequirement,omitempty"`
	TargetPlatform      string                                `json:"targetPlatform"`
	AllowedRoots        []string                              `json:"allowedRoots"`
	// EX-I6：对象存储输出附带的受控存储目标段；本地输出缺省。
	OutputKind    string                        `json:"outputKind"`
	StorageTarget *precheckStorageTargetPayload `json:"storageTarget"`
}

type precheckStorageTargetPayload struct {
	Provider string `json:"provider"`
	URI      string `json:"uri"`
	Endpoint string `json:"endpoint"`
	TmpPath  string `json:"tmpPath"`
}

type precheckClaimResponsePayload struct {
	PrecheckID           string                          `json:"precheckId"`
	LeaseID              string                          `json:"leaseId"`
	LeaseEpoch           int64                           `json:"leaseEpoch"`
	ExpiresAt            string                          `json:"expiresAt"`
	Binding              precheckBindingPayload          `json:"binding"`
	BindingDigest        string                          `json:"bindingDigest"`
	CheckSet             []agentpreflight.CheckID        `json:"checkSet"`
	ExecutionContext     precheckExecutionContextPayload `json:"executionContext"`
	RealExecutionEnabled *bool                           `json:"realExecutionEnabled"`
}

type precheckLeaseAcknowledgementResponsePayload struct {
	RealExecutionEnabled *bool `json:"realExecutionEnabled"`
}

type precheckDatabaseConnectionPayload struct {
	Host        string `json:"host"`
	Port        int    `json:"port"`
	Username    []byte `json:"username"`
	Password    []byte `json:"password"`
	SysUsername []byte `json:"sysUsername,omitempty"`
	SysPassword []byte `json:"sysPassword,omitempty"`
}

type precheckStorageCredentialPayload struct {
	Provider  string `json:"provider"`
	AccessKey []byte `json:"accessKey"`
	SecretKey []byte `json:"secretKey"`
}

type precheckSecretSlotResponsePayload struct {
	AgentRequestID       string                             `json:"agentRequestId"`
	PrecheckID           string                             `json:"precheckId"`
	LeaseID              string                             `json:"leaseId"`
	LeaseEpoch           int64                              `json:"leaseEpoch"`
	BindingDigest        string                             `json:"bindingDigest"`
	Slot                 string                             `json:"slot"`
	Connection           *precheckDatabaseConnectionPayload `json:"connection,omitempty"`
	StorageCredential    *precheckStorageCredentialPayload  `json:"storageCredential,omitempty"`
	RealExecutionEnabled *bool                              `json:"realExecutionEnabled"`
}

type precheckCompletionResponsePayload struct {
	Status               PrecheckState `json:"status"`
	RealExecutionEnabled *bool         `json:"realExecutionEnabled"`
}

// ClaimNextPrecheck 以已关联机器身份请求服务端原子领取下一条固定预检查。
// 待关联身份、非 HTTPS 状态或任一不可信响应均失败关闭；无工作返回 found=false，且不会在本地保存候选或租约。
func (s *StateStore) ClaimNextPrecheck(ctx context.Context, input PrecheckClaimNext) (PrecheckGrant, bool, error) {
	state, found, err := s.loadState()
	if err != nil {
		return PrecheckGrant{}, false, err
	}
	if !found {
		return PrecheckGrant{}, false, ErrIdentityUnavailable
	}
	defer state.destroy()
	if state.pendingEnrollment() {
		return PrecheckGrant{}, false, ErrEnrollmentPending
	}
	if !validPrecheckClaimNext(input) {
		return PrecheckGrant{}, false, ErrProtocolRejected
	}
	client, err := s.protocolClient(&state)
	if err != nil {
		return PrecheckGrant{}, false, err
	}
	requestID, err := newOpaqueID()
	if err != nil {
		return PrecheckGrant{}, false, ErrIdentityUnavailable
	}
	return client.claimNextPrecheck(ctx, &state, requestID, input)
}

// AcknowledgePrecheckLease 确认控制面签发的固定检查集、绑定摘要和短租约。
// Agent 不在此路径请求秘密或执行任何检查，确认失败时不得继续完成预检查。
func (s *StateStore) AcknowledgePrecheckLease(ctx context.Context, input PrecheckLeaseAcknowledgement) error {
	state, found, err := s.loadState()
	if err != nil {
		return err
	}
	if !found {
		return ErrIdentityUnavailable
	}
	defer state.destroy()
	if state.pendingEnrollment() {
		return ErrEnrollmentPending
	}
	if !validPrecheckLeaseAcknowledgement(input) {
		return ErrProtocolRejected
	}
	client, err := s.protocolClient(&state)
	if err != nil {
		return err
	}
	requestID, err := newOpaqueID()
	if err != nil {
		return ErrIdentityUnavailable
	}
	return client.acknowledgePrecheckLease(ctx, &state, requestID, input)
}

// ResolvePrecheckDatabaseConnection 在有效、已确认租约内取得唯一数据库连接槽位。
// 同一次网络重试复用 requestId，但 StateStore 不缓存也不持久化响应中的用户名或密码。
func (s *StateStore) ResolvePrecheckDatabaseConnection(ctx context.Context, input PrecheckSecretSlotRequest) (DatabaseConnectionSlot, error) {
	state, found, err := s.loadState()
	if err != nil {
		return DatabaseConnectionSlot{}, err
	}
	if !found {
		return DatabaseConnectionSlot{}, ErrIdentityUnavailable
	}
	defer state.destroy()
	if state.pendingEnrollment() {
		return DatabaseConnectionSlot{}, ErrEnrollmentPending
	}
	if !validPrecheckSecretSlotRequest(input) {
		return DatabaseConnectionSlot{}, ErrProtocolRejected
	}
	client, err := s.protocolClient(&state)
	if err != nil {
		return DatabaseConnectionSlot{}, err
	}
	requestID, err := newOpaqueID()
	if err != nil {
		return DatabaseConnectionSlot{}, ErrIdentityUnavailable
	}
	return client.resolvePrecheckDatabaseConnection(ctx, &state, requestID, input)
}

// ResolvePrecheckStorageCredential 在已确认租约的受控认证或写权限阶段取得短时槽位。
// StateStore 不缓存或持久化响应中的 access-key/secret-key；调用方必须在探测后立即清零。
func (s *StateStore) ResolvePrecheckStorageCredential(ctx context.Context, input PrecheckSecretSlotRequest) (StorageCredentialSlot, error) {
	state, found, err := s.loadState()
	if err != nil {
		return StorageCredentialSlot{}, err
	}
	if !found {
		return StorageCredentialSlot{}, ErrIdentityUnavailable
	}
	defer state.destroy()
	if state.pendingEnrollment() {
		return StorageCredentialSlot{}, ErrEnrollmentPending
	}
	if !validPrecheckSecretSlotRequest(input) {
		return StorageCredentialSlot{}, ErrProtocolRejected
	}
	client, err := s.protocolClient(&state)
	if err != nil {
		return StorageCredentialSlot{}, err
	}
	requestID, err := newOpaqueID()
	if err != nil {
		return StorageCredentialSlot{}, ErrIdentityUnavailable
	}
	return client.resolvePrecheckStorageCredential(ctx, &state, requestID, input)
}

// CompletePrecheck 上报一个已确认租约的完整固定检查报告。
// 它不会传输成功布尔值、命令、SQL、路径或秘密，控制面只可从结构化结果推导最终状态。
func (s *StateStore) CompletePrecheck(ctx context.Context, input PrecheckCompletion) (PrecheckState, error) {
	state, found, err := s.loadState()
	if err != nil {
		return "", err
	}
	if !found {
		return "", ErrIdentityUnavailable
	}
	defer state.destroy()
	if state.pendingEnrollment() {
		return "", ErrEnrollmentPending
	}
	if !validPrecheckCompletion(input) {
		return "", ErrProtocolRejected
	}
	client, err := s.protocolClient(&state)
	if err != nil {
		return "", err
	}
	requestID, err := newOpaqueID()
	if err != nil {
		return "", ErrIdentityUnavailable
	}
	return client.completePrecheck(ctx, &state, requestID, input)
}

func (c *httpsClient) claimNextPrecheck(ctx context.Context, state *identityState, requestID string, input PrecheckClaimNext) (PrecheckGrant, bool, error) {
	request := precheckClaimNextRequest{
		ProtocolVersion: state.ProtocolVersion,
		AgentID:         state.AgentID,
		NodeID:          state.NodeID,
		BootID:          input.BootID,
		RequestID:       requestID,
		SentAt:          input.SentAt.UTC().Format(time.RFC3339Nano),
		PayloadType:     "EXPORT_PREFLIGHT_CLAIM_NEXT",
		Payload:         precheckClaimNextPayload{Capability: string(agentpreflight.CapabilityExportPreflight)},
	}
	requestBody, err := json.Marshal(request)
	if err != nil {
		return PrecheckGrant{}, false, ErrProtocolRejected
	}
	defer credential.Zero(requestBody)
	responseBody, status, err := c.postWithRetry(ctx, "/agent/v1/prechecks:claim-next", requestBody, state.MachineCredential)
	if err != nil {
		return PrecheckGrant{}, false, err
	}
	defer credential.Zero(responseBody)
	if status == http.StatusNoContent {
		if len(responseBody) != 0 {
			return PrecheckGrant{}, false, ErrProtocolRejected
		}
		return PrecheckGrant{}, false, nil
	}
	if status != http.StatusOK {
		return PrecheckGrant{}, false, rejectedHTTPResponse(status, responseBody)
	}
	envelope, err := decodeResponseEnvelope(responseBody, "PRECHECK_CLAIMED")
	if err != nil {
		return PrecheckGrant{}, false, err
	}
	var payload precheckClaimResponsePayload
	// 真实执行开关必须显式返回以防协议降级，但不会改变固定预检查的安全边界；预检查仍不启动 OBDUMPER。
	if err := decodeStrictJSON(envelope.Payload, &payload); err != nil || payload.RealExecutionEnabled == nil {
		return PrecheckGrant{}, false, ErrProtocolRejected
	}
	expiresAt, err := time.Parse(time.RFC3339Nano, payload.ExpiresAt)
	if err != nil {
		return PrecheckGrant{}, false, ErrProtocolRejected
	}
	grant := PrecheckGrant{
		PrecheckID:    payload.PrecheckID,
		LeaseID:       payload.LeaseID,
		LeaseEpoch:    payload.LeaseEpoch,
		ExpiresAt:     expiresAt,
		Binding:       payload.Binding.toBinding(),
		BindingDigest: payload.BindingDigest,
		CheckSet:      append([]agentpreflight.CheckID(nil), payload.CheckSet...),
		Context:       payload.ExecutionContext.toContext(),
	}
	if !validPrecheckGrant(grant, state.NodeID) {
		return PrecheckGrant{}, false, ErrProtocolRejected
	}
	return grant, true, nil
}

func (c *httpsClient) resolvePrecheckDatabaseConnection(ctx context.Context, state *identityState, requestID string, input PrecheckSecretSlotRequest) (DatabaseConnectionSlot, error) {
	request := precheckSecretSlotRequest{
		ProtocolVersion: state.ProtocolVersion,
		AgentID:         state.AgentID,
		NodeID:          state.NodeID,
		BootID:          input.BootID,
		RequestID:       requestID,
		SentAt:          input.SentAt.UTC().Format(time.RFC3339Nano),
		PayloadType:     "EXPORT_PREFLIGHT_RESOLVE_SECRET_SLOTS",
		Payload: precheckSecretSlotRequestPayload{
			LeaseID:       input.LeaseID,
			LeaseEpoch:    input.LeaseEpoch,
			BindingDigest: input.BindingDigest,
			Slot:          "DATABASE_CONNECTION",
		},
	}
	requestBody, err := json.Marshal(request)
	if err != nil {
		return DatabaseConnectionSlot{}, ErrProtocolRejected
	}
	defer credential.Zero(requestBody)
	endpoint := "/agent/v1/prechecks/" + input.PrecheckID + "/secret-slots:resolve"
	responseBody, status, err := c.postWithRetry(ctx, endpoint, requestBody, state.MachineCredential)
	if err != nil {
		return DatabaseConnectionSlot{}, err
	}
	defer credential.Zero(responseBody)
	if status != http.StatusOK {
		return DatabaseConnectionSlot{}, rejectedHTTPResponse(status, responseBody)
	}
	envelope, err := decodeResponseEnvelope(responseBody, "PRECHECK_SECRET_SLOTS_RESOLVED")
	if err != nil {
		return DatabaseConnectionSlot{}, err
	}
	var payload precheckSecretSlotResponsePayload
	if err := decodeStrictJSON(envelope.Payload, &payload); err != nil || payload.AgentRequestID != requestID || payload.PrecheckID != input.PrecheckID ||
		payload.LeaseID != input.LeaseID || payload.LeaseEpoch != input.LeaseEpoch || payload.BindingDigest != input.BindingDigest ||
		payload.Slot != "DATABASE_CONNECTION" || payload.Connection == nil || payload.StorageCredential != nil || payload.RealExecutionEnabled == nil {
		payload.destroy()
		return DatabaseConnectionSlot{}, ErrProtocolRejected
	}
	connection := DatabaseConnectionSlot{
		Host:        payload.Connection.Host,
		Port:        payload.Connection.Port,
		Username:    payload.Connection.Username,
		Password:    payload.Connection.Password,
		SysUsername: payload.Connection.SysUsername,
		SysPassword: payload.Connection.SysPassword,
	}
	payload.Connection.Username = nil
	payload.Connection.Password = nil
	payload.Connection.SysUsername, payload.Connection.SysPassword = nil, nil
	if !validDatabaseConnectionSlot(connection) {
		connection.Destroy()
		return DatabaseConnectionSlot{}, ErrProtocolRejected
	}
	return connection, nil
}

func (c *httpsClient) resolvePrecheckStorageCredential(ctx context.Context, state *identityState, requestID string, input PrecheckSecretSlotRequest) (StorageCredentialSlot, error) {
	request := precheckSecretSlotRequest{
		ProtocolVersion: state.ProtocolVersion,
		AgentID:         state.AgentID,
		NodeID:          state.NodeID,
		BootID:          input.BootID,
		RequestID:       requestID,
		SentAt:          input.SentAt.UTC().Format(time.RFC3339Nano),
		PayloadType:     "EXPORT_PREFLIGHT_RESOLVE_SECRET_SLOTS",
		Payload: precheckSecretSlotRequestPayload{
			LeaseID:       input.LeaseID,
			LeaseEpoch:    input.LeaseEpoch,
			BindingDigest: input.BindingDigest,
			Slot:          "STORAGE_CREDENTIAL",
		},
	}
	requestBody, err := json.Marshal(request)
	if err != nil {
		return StorageCredentialSlot{}, ErrProtocolRejected
	}
	defer credential.Zero(requestBody)
	endpoint := "/agent/v1/prechecks/" + input.PrecheckID + "/secret-slots:resolve"
	responseBody, status, err := c.postWithRetry(ctx, endpoint, requestBody, state.MachineCredential)
	if err != nil {
		return StorageCredentialSlot{}, err
	}
	defer credential.Zero(responseBody)
	if status != http.StatusOK {
		return StorageCredentialSlot{}, rejectedHTTPResponse(status, responseBody)
	}
	envelope, err := decodeResponseEnvelope(responseBody, "PRECHECK_SECRET_SLOTS_RESOLVED")
	if err != nil {
		return StorageCredentialSlot{}, err
	}
	var payload precheckSecretSlotResponsePayload
	if err := decodeStrictJSON(envelope.Payload, &payload); err != nil || payload.AgentRequestID != requestID || payload.PrecheckID != input.PrecheckID ||
		payload.LeaseID != input.LeaseID || payload.LeaseEpoch != input.LeaseEpoch || payload.BindingDigest != input.BindingDigest ||
		payload.Slot != "STORAGE_CREDENTIAL" || payload.Connection != nil || payload.StorageCredential == nil || payload.RealExecutionEnabled == nil {
		payload.destroy()
		return StorageCredentialSlot{}, ErrProtocolRejected
	}
	storageCredential := StorageCredentialSlot{
		Provider:  payload.StorageCredential.Provider,
		AccessKey: payload.StorageCredential.AccessKey,
		SecretKey: payload.StorageCredential.SecretKey,
	}
	payload.StorageCredential.AccessKey = nil
	payload.StorageCredential.SecretKey = nil
	if !validStorageCredentialSlot(storageCredential) {
		storageCredential.Destroy()
		return StorageCredentialSlot{}, ErrProtocolRejected
	}
	return storageCredential, nil
}

func (c *httpsClient) acknowledgePrecheckLease(ctx context.Context, state *identityState, requestID string, input PrecheckLeaseAcknowledgement) error {
	request := precheckLeaseAcknowledgementRequest{
		ProtocolVersion: state.ProtocolVersion,
		AgentID:         state.AgentID,
		NodeID:          state.NodeID,
		BootID:          input.BootID,
		RequestID:       requestID,
		SentAt:          input.SentAt.UTC().Format(time.RFC3339Nano),
		PayloadType:     "EXPORT_PREFLIGHT_ACKNOWLEDGE_LEASE",
		Payload: precheckLeaseAcknowledgementPayload{
			LeaseID:       input.LeaseID,
			LeaseEpoch:    input.LeaseEpoch,
			BindingDigest: input.BindingDigest,
		},
	}
	requestBody, err := json.Marshal(request)
	if err != nil {
		return ErrProtocolRejected
	}
	defer credential.Zero(requestBody)
	endpoint := "/agent/v1/prechecks/" + input.PrecheckID + ":acknowledge-lease"
	responseBody, status, err := c.postWithRetry(ctx, endpoint, requestBody, state.MachineCredential)
	if err != nil {
		return err
	}
	defer credential.Zero(responseBody)
	if status != http.StatusOK {
		return rejectedHTTPResponse(status, responseBody)
	}
	envelope, err := decodeResponseEnvelope(responseBody, "PRECHECK_LEASE_ACKNOWLEDGED")
	if err != nil {
		return err
	}
	var payload precheckLeaseAcknowledgementResponsePayload
	if err := decodeStrictJSON(envelope.Payload, &payload); err != nil || payload.RealExecutionEnabled == nil {
		return ErrProtocolRejected
	}
	return nil
}

func (c *httpsClient) completePrecheck(ctx context.Context, state *identityState, requestID string, input PrecheckCompletion) (PrecheckState, error) {
	request := precheckCompletionRequest{
		ProtocolVersion: state.ProtocolVersion,
		AgentID:         state.AgentID,
		NodeID:          state.NodeID,
		BootID:          input.BootID,
		RequestID:       requestID,
		SentAt:          input.SentAt.UTC().Format(time.RFC3339Nano),
		PayloadType:     "EXPORT_PREFLIGHT_COMPLETE",
		Payload: precheckCompletionPayload{
			DirectLoadConfigFingerprint: input.Report.DirectLoadConfigFingerprint,
			InputManifest:               input.Report.InputManifest,
			LeaseID:                     input.LeaseID,
			LeaseEpoch:                  input.LeaseEpoch,
			BindingDigest:               input.BindingDigest,
			Results:                     precheckResultPayloads(input.Report.Results),
		},
	}
	requestBody, err := json.Marshal(request)
	if err != nil {
		return "", ErrProtocolRejected
	}
	defer credential.Zero(requestBody)
	endpoint := "/agent/v1/prechecks/" + input.PrecheckID + ":complete"
	responseBody, status, err := c.postWithRetry(ctx, endpoint, requestBody, state.MachineCredential)
	if err != nil {
		return "", err
	}
	defer credential.Zero(responseBody)
	if status != http.StatusOK {
		return "", rejectedHTTPResponse(status, responseBody)
	}
	envelope, err := decodeResponseEnvelope(responseBody, "PRECHECK_COMPLETED")
	if err != nil {
		return "", err
	}
	var payload precheckCompletionResponsePayload
	if err := decodeStrictJSON(envelope.Payload, &payload); err != nil || payload.RealExecutionEnabled == nil || !validPrecheckState(payload.Status) {
		return "", ErrProtocolRejected
	}
	if (payload.Status == PrecheckSucceeded) != input.Report.Succeeded {
		return "", ErrProtocolRejected
	}
	return payload.Status, nil
}

func (p precheckBindingPayload) toBinding() agentstate.PrecheckBinding {
	return agentstate.PrecheckBinding{
		PrecheckID:         p.PrecheckID,
		NodeID:             p.NodeID,
		DraftRevision:      p.DraftRevision,
		ConfigFingerprint:  p.ConfigFingerprint,
		CredentialRevision: p.CredentialRevision,
		NodeFactsVersion:   p.NodeFactsVersion,
	}
}

func (p precheckExecutionContextPayload) toContext() PrecheckExecutionContext {
	context := PrecheckExecutionContext{
		DirectLoad: p.DirectLoad, NormalImport: p.NormalImport, CheckKind: p.CheckKind,
		CompatibilityMode: p.CompatibilityMode,
		Database:          p.Database,
		Objects:           append([]string(nil), p.Objects...),
		ObjectTypes:       append([]string(nil), p.ObjectTypes...),
		ContentKind:       p.ContentKind,
		OutputPath:        p.OutputPath,
		LogPath:           p.LogPath,
		SkipCheckDir:      p.SkipCheckDir,
		WeakRead:          p.WeakRead, EnableHiddenPk: p.EnableHiddenPk, AddExtraMessage: p.AddExtraMessage,
		IncludeColumnNames: append([]string(nil), p.IncludeColumnNames...), ExcludeColumnNames: append([]string(nil), p.ExcludeColumnNames...), Partitions: append([]string(nil), p.Partitions...), ResourceRequirement: p.ResourceRequirement,
		TargetPlatform: commandgen.Platform(p.TargetPlatform),
		AllowedRoots:   append([]string(nil), p.AllowedRoots...),
		OutputKind:     agentpreflight.OutputKind(p.OutputKind),
	}
	if p.StorageTarget != nil {
		context.StorageTarget = &PrecheckStorageTarget{Provider: p.StorageTarget.Provider, URI: p.StorageTarget.URI, Endpoint: p.StorageTarget.Endpoint, TmpPath: p.StorageTarget.TmpPath}
	}
	return context
}

func (p *precheckSecretSlotResponsePayload) destroy() {
	if p == nil {
		return
	}
	if p.Connection != nil {
		credential.Zero(p.Connection.Username)
		credential.Zero(p.Connection.Password)
		credential.Zero(p.Connection.SysUsername)
		credential.Zero(p.Connection.SysPassword)
		p.Connection.SysUsername, p.Connection.SysPassword = nil, nil
		p.Connection.Username = nil
		p.Connection.Password = nil
		p.Connection = nil
	}
	if p.StorageCredential != nil {
		credential.Zero(p.StorageCredential.AccessKey)
		credential.Zero(p.StorageCredential.SecretKey)
		p.StorageCredential.AccessKey = nil
		p.StorageCredential.SecretKey = nil
		p.StorageCredential = nil
	}
}

func precheckResultPayloads(results []agentpreflight.Result) []precheckResultPayload {
	payloads := make([]precheckResultPayload, 0, len(results))
	for _, result := range results {
		payloads = append(payloads, precheckResultPayload{Check: result.Check, Status: result.Status, EvidenceCode: result.EvidenceCode})
	}
	return payloads
}

func validPrecheckClaimNext(input PrecheckClaimNext) bool {
	return validOpaqueValue(input.BootID, 256) && !input.SentAt.IsZero()
}

func validPrecheckLeaseAcknowledgement(input PrecheckLeaseAcknowledgement) bool {
	return validOpaqueValue(input.BootID, 256) && validPrecheckPathID(input.PrecheckID) && validOpaqueValue(input.LeaseID, 256) && input.LeaseEpoch > 0 && validOpaqueValue(input.BindingDigest, 256) && !input.SentAt.IsZero()
}

func validPrecheckSecretSlotRequest(input PrecheckSecretSlotRequest) bool {
	return validOpaqueValue(input.BootID, 256) && validPrecheckPathID(input.PrecheckID) && validOpaqueValue(input.LeaseID, 256) &&
		input.LeaseEpoch > 0 && validOpaqueValue(input.BindingDigest, 256) && !input.SentAt.IsZero()
}

func validPrecheckCompletion(input PrecheckCompletion) bool {
	if !validOpaqueValue(input.BootID, 256) || !validPrecheckPathID(input.PrecheckID) || !validOpaqueValue(input.LeaseID, 256) || input.LeaseEpoch < 1 || !validOpaqueValue(input.BindingDigest, 256) || input.SentAt.IsZero() || input.Report.PrecheckID != input.PrecheckID {
		return false
	}
	// Agent 客户端无法得知控制面按输出类型选择的检查形态，
	// 这里只复核七项/九项结构与受控结果；清单权威由冻结草稿决定。
	// 顺序与形态的权威校验由控制面在完成端点上按冻结绑定执行。
	return validLenientReport(input.Report)
}

// validLenientReport 复核报告的结构安全，不假设具体检查清单顺序。
func validLenientReport(report agentpreflight.Report) bool {
	if len(precheckcontract.DirectLoadChecks(report.CheckKind)) > 0 {
		return agentpreflight.ValidateDirectLoadReport(report) == nil
	}
	if report.DirectLoadConfigFingerprint != "" {
		return false
	}
	if report.CheckKind != "" {
		return agentpreflight.ValidateNormalImportReport(report) == nil
	}
	if len(report.Results) != len(precheckcontract.FixedChecks()) && len(report.Results) != len(precheckcontract.StorageOutputChecks()) {
		return false
	}
	seen := make(map[agentpreflight.CheckID]bool, len(report.Results))
	succeeded := true
	for _, result := range report.Results {
		if !validPrecheckCheckID(result.Check) || seen[result.Check] || !validPrecheckResultStatus(result.Status) || !precheckcontract.ValidResult(string(result.Check), string(result.Status), result.EvidenceCode) {
			return false
		}
		seen[result.Check] = true
		if result.Status != agentpreflight.StatusPassed {
			succeeded = false
		}
	}
	return report.Succeeded == succeeded
}

// validPrecheckCheckID 只接受当前固定清单内的受控检查名。
func validPrecheckCheckID(check agentpreflight.CheckID) bool {
	switch check {
	case agentpreflight.CheckDatabaseConnectivity, agentpreflight.CheckObjectAccess, agentpreflight.CheckToolEnvironment,
		agentpreflight.CheckOutputPath, agentpreflight.CheckOutputEmpty, agentpreflight.CheckAvailableSpace,
		agentpreflight.CheckStorageConnectivity, agentpreflight.CheckStorageAuth, agentpreflight.CheckStorageWrite, agentpreflight.CheckNodeResource:
		return true
	default:
		return false
	}
}

// validPrecheckResultStatus 只接受三种受控结论。
func validPrecheckResultStatus(status agentpreflight.Status) bool {
	return status == agentpreflight.StatusPassed || status == agentpreflight.StatusFailed || status == agentpreflight.StatusUnknown
}

func validPrecheckGrant(grant PrecheckGrant, nodeID string) bool {
	if grant.Context.DirectLoad != nil {
		return validDirectLoadGrant(grant, nodeID)
	}
	if grant.Context.NormalImport != nil {
		expected := precheckcontract.NormalImportChecks(grant.Context.CheckKind)
		if len(expected) != len(grant.CheckSet) {
			return false
		}
		for i, name := range expected {
			if string(grant.CheckSet[i]) != name {
				return false
			}
		}
		return validOpaqueValue(grant.PrecheckID, 256) && validOpaqueValue(grant.LeaseID, 256) && grant.LeaseEpoch > 0 && !grant.ExpiresAt.IsZero() && validOpaqueValue(grant.BindingDigest, 256) && validPrecheckBinding(grant.Binding) && grant.Binding.PrecheckID == grant.PrecheckID && grant.Binding.NodeID == nodeID && validPrecheckExecutionContext(grant.Context)
	}
	if !validOpaqueValue(grant.PrecheckID, 256) || !validOpaqueValue(grant.LeaseID, 256) || grant.LeaseEpoch < 1 || grant.ExpiresAt.IsZero() || !validOpaqueValue(grant.BindingDigest, 256) || !validPrecheckBinding(grant.Binding) || !validPrecheckCheckSet(grant.Context.OutputKind, grant.CheckSet) {
		return false
	}
	return grant.Binding.PrecheckID == grant.PrecheckID && grant.Binding.NodeID == nodeID && validPrecheckExecutionContext(grant.Context)
}

func validPrecheckExecutionContext(context PrecheckExecutionContext) bool {
	if context.DirectLoad != nil {
		return validDirectLoadContext(context)
	}
	if context.NormalImport != nil {
		return context.OutputPath == "" && context.OutputKind == "" && context.StorageTarget == nil && !context.WeakRead && !context.EnableHiddenPk && !context.AddExtraMessage && agentpreflight.ValidNormalImportContext(context.NormalImport, context.CheckKind, context.CompatibilityMode, context.TargetPlatform, context.AllowedRoots)
	}
	if !precheckcontract.ValidSelectionIdentifiers(context.IncludeColumnNames) || !precheckcontract.ValidSelectionIdentifiers(context.ExcludeColumnNames) || !precheckcontract.ValidSelectionIdentifiers(context.Partitions) {
		return false
	}
	if (context.CompatibilityMode != "MYSQL" && context.CompatibilityMode != "ORACLE") || !validOpaqueValue(context.Database, 256) || !validPrecheckContentKind(context.ContentKind) || len(context.AllowedRoots) == 0 || len(context.AllowedRoots) > 32 {
		return false
	}
	if (context.WeakRead || context.EnableHiddenPk) && context.ContentKind == "DDL_ONLY" || context.AddExtraMessage && context.ContentKind == "DATA_ONLY" {
		return false
	}
	// EX-I6：缺省输出类型保持本地语义；对象存储输出必须携带受控存储目标段，
	// 路径字段承载受控 URI 且不携带本地日志路径。
	if context.OutputKind == "" {
		context.OutputKind = agentpreflight.OutputKindLocal
	}
	if context.OutputKind.IsStorageOutput() {
		if context.StorageTarget == nil || context.StorageTarget.Provider != string(context.OutputKind) ||
			!validStorageURI(context.StorageTarget.URI) || !validStorageURI(context.OutputPath) || (context.LogPath != "" && !validExportOutputPath(context.TargetPlatform, context.LogPath)) {
			return false
		}
		if context.StorageTarget.Endpoint != "" && !validStorageURI(context.StorageTarget.Endpoint) {
			return false
		}
		if context.StorageTarget.TmpPath != "" && !validExportOutputPath(context.TargetPlatform, context.StorageTarget.TmpPath) {
			return false
		}
	} else {
		if context.StorageTarget != nil || !validExportOutputPath(context.TargetPlatform, context.OutputPath) || (context.LogPath != "" && !validExportOutputPath(context.TargetPlatform, context.LogPath)) {
			return false
		}
	}
	for _, object := range context.Objects {
		if !validOpaqueValue(object, 256) {
			return false
		}
	}
	if len(context.ObjectTypes) != 0 && len(context.ObjectTypes) != len(context.Objects) {
		return false
	}
	for _, objectType := range context.ObjectTypes {
		if !exportobject.ValidForMode(objectType, context.CompatibilityMode) || context.ContentKind == "DATA_ONLY" && objectType != "TABLE" {
			return false
		}
		if context.EnableHiddenPk && objectType != "TABLE" {
			return false
		}
	}
	for _, root := range context.AllowedRoots {
		if !outputpath.IsAllowedRootPath(string(context.TargetPlatform), root) {
			return false
		}
	}
	return true
}

// validStorageURI 只做结构失败关闭：非空、长度上限且不含控制字符。
// 受控 URI 的 scheme/参数白名单由控制面在草稿创建时校验，Agent 不重新解释 URI 语义。
func validStorageURI(value string) bool {
	return value != "" && len(value) <= 4096 && !strings.ContainsAny(value, "\x00\r\n")
}

// validPrecheckContentKind 只接受控制面已确认的三种导出内容类型。
func validPrecheckContentKind(contentKind string) bool {
	return contentKind == "DATA_ONLY" || contentKind == "DDL_ONLY" || contentKind == "DDL_AND_DATA"
}

// validExportOutputPath 只接受控制面已声明目标平台可由 OBDUMPER 消费的导出目录。
// Windows 命令路径必须保持 /E:/ 形式，不能在 Agent 协议中退化为反斜杠格式。
func validExportOutputPath(platform commandgen.Platform, value string) bool {
	return outputpath.IsExportOutputPath(string(platform), value)
}

func validDatabaseConnectionSlot(connection DatabaseConnectionSlot) bool {
	if (len(connection.SysUsername) == 0) != (len(connection.SysPassword) == 0) || len(connection.SysUsername) > 256 || len(connection.SysPassword) > 4096 || containsForbiddenSecretByte(connection.SysUsername) || containsForbiddenSecretByte(connection.SysPassword) {
		return false
	}
	if connection.Port < 1 || connection.Port > 65535 || len(connection.Host) == 0 || len(connection.Host) > 253 ||
		len(connection.Username) == 0 || len(connection.Username) > 256 || len(connection.Password) == 0 || len(connection.Password) > 4096 {
		return false
	}
	for _, value := range []byte(connection.Host) {
		if !(value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z' || value >= '0' && value <= '9' || value == '.' || value == '-') {
			return false
		}
	}
	if containsForbiddenSecretByte(connection.Username) || containsForbiddenSecretByte(connection.Password) {
		return false
	}
	// EX-I6：对象存储任务附带的短时凭据段必须在协议层校验，失败关闭不能留到 worker 生成配置时才发现。
	return connection.StorageCredential == nil || validStorageCredentialSlot(*connection.StorageCredential)
}

// validStorageCredentialSlot 只接受四种受控 provider 的完整密钥对。
// 密钥禁止回车、换行与 NUL（core-site.xml 值区不可承载），长度与数据库密码同口径上限。
func validStorageCredentialSlot(slot StorageCredentialSlot) bool {
	switch slot.Provider {
	case "OSS", "S3", "COS", "OBS":
	default:
		return false
	}
	if len(slot.AccessKey) == 0 || len(slot.AccessKey) > 4096 || len(slot.SecretKey) == 0 || len(slot.SecretKey) > 4096 {
		return false
	}
	return !containsForbiddenSecretByte(slot.AccessKey) && !containsForbiddenSecretByte(slot.SecretKey)
}

func containsForbiddenSecretByte(value []byte) bool {
	for _, item := range value {
		if item == '\r' || item == '\n' || item == 0 {
			return true
		}
	}
	return false
}

func validPrecheckBinding(binding agentstate.PrecheckBinding) bool {
	return validOpaqueValue(binding.PrecheckID, 256) && validOpaqueValue(binding.NodeID, 256) && binding.DraftRevision > 0 && validOpaqueValue(binding.ConfigFingerprint, 256) && binding.CredentialRevision > 0 && binding.NodeFactsVersion > 0
}

func validPrecheckCheckSet(kind agentpreflight.OutputKind, checkSet []agentpreflight.CheckID) bool {
	if kind == "" {
		kind = agentpreflight.OutputKindLocal
	}
	expected := agentpreflight.ChecksForOutputKind(kind)
	if len(checkSet) != len(expected) {
		return false
	}
	for index, check := range expected {
		if checkSet[index] != check {
			return false
		}
	}
	return true
}

func validPrecheckState(state PrecheckState) bool {
	return state == PrecheckSucceeded || state == PrecheckFailed
}

func validPrecheckPathID(value string) bool {
	return validOpaqueValue(value, 256) && !strings.ContainsAny(value, "/\\?#")
}
