package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"ldp/internal/agentpreflight"
	"ldp/internal/agentprotocol"
	"ldp/internal/catalogresult"
	"ldp/internal/credential"
	"ldp/internal/identifier"
	"ldp/internal/importfiles"
	"ldp/internal/nodefacts"
	"ldp/internal/precheckcontract"
	"ldp/internal/server/identity"
	"ldp/internal/server/store"
)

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
// 请求体不含凭据引用、用户名、密码、路径、SQL 或命令，所有实际绑定均由服务端重读。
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
// 服务端只会领取已经冻结到当前 Agent 和节点的下一条基础连接测试。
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
func (s *machineAPI) authenticatedPrecheckAgent(w http.ResponseWriter, r *http.Request) (store.AgentIdentity, bool) {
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
	if envelope.ProtocolVersion != agentprotocol.Version || envelope.ProtocolVersion != machine.ProtocolVersion || envelope.PayloadType != payloadType ||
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
func (s *machineAPI) authenticatedExecutionNodeEnvironmentCheckAgent(w http.ResponseWriter, r *http.Request) (store.AgentIdentity, bool) {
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
func (s *machineAPI) completeAuthenticatedExecutionNodeEnvironmentCheck(w http.ResponseWriter, r *http.Request, checkID string) {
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
		"payload": map[string]any{},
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
func (s *machineAPI) authenticatedConnectionTestAgent(w http.ResponseWriter, r *http.Request) (store.AgentIdentity, bool) {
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
// sentAt 仅用于协议可审计性，租约和过期判定一律使用服务端时钟。
func validConnectionTestEnvelope(machine store.AgentIdentity, envelope agentConnectionTestEnvelope, payloadType string) bool {
	if envelope.ProtocolVersion != agentprotocol.Version || envelope.ProtocolVersion != machine.ProtocolVersion || envelope.PayloadType != payloadType ||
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
func (s *machineAPI) claimNextAuthenticatedPrecheck(w http.ResponseWriter, r *http.Request) {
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
		"checkSet": precheckChecksForContext(grant.ExecutionContext),

		"executionContext": precheckExecutionContextPayload(grant.ExecutionContext),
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
func (s *machineAPI) acknowledgeAuthenticatedPrecheck(w http.ResponseWriter, r *http.Request, precheckID string) {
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
	writeAgentPrecheckResponse(w, "PRECHECK_LEASE_ACKNOWLEDGED", map[string]any{})
}

// resolveAuthenticatedPrecheckSecret 在已确认短租约中返回受控数据库或存储秘密槽位。
// 槽位仅以短时字节在 HTTP 响应中存在；本函数不缓存明文，也不会把它写入审计、错误或 SQLite。
func (s *machineAPI) resolveAuthenticatedPrecheckSecret(w http.ResponseWriter, r *http.Request, precheckID string) {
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
		"agentRequestId": request.RequestID,
		"precheckId":     precheckID,
		"leaseId":        request.Payload.LeaseID,
		"leaseEpoch":     request.Payload.LeaseEpoch,
		"bindingDigest":  request.Payload.BindingDigest,
		"slot":           "DATABASE_CONNECTION",
		"connection":     exportConnectionPayload(encrypted.Host, encrypted.Port, encrypted.Username, plaintext, encrypted.SysCredential, sysPlaintext),
	})
}

// resolveAuthenticatedPrecheckStorageCredential 只在受控 STORAGE_AUTH 阶段返回对象存储密钥对。
// 它独立于数据库槽位创建请求回执；每个槽位只解密自己的信封，并在响应写出前重新验证所有者、数据源与节点范围。
func (s *machineAPI) resolveAuthenticatedPrecheckStorageCredential(w http.ResponseWriter, r *http.Request, precheckID string, machine store.AgentIdentity, request agentPrecheckSecretResolveRequest) {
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
	})
}

// completeAuthenticatedPrecheck 持久化检查结果的最终安全投影。
// 服务端根据每项 PASSED/FAILED/UNKNOWN 推导结果；此路径不接收整体成功布尔值或自由证据文本。
// 检查清单顺序与输出类型形态由仓储层按冻结草稿复核，这里只做结构失败关闭。
func (s *machineAPI) completeAuthenticatedPrecheck(w http.ResponseWriter, r *http.Request, precheckID string) {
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
	writeAgentPrecheckResponse(w, "PRECHECK_COMPLETED", map[string]any{"status": result.Status})
}

// claimNextAuthenticatedConnectionTest 在一个短事务内领取当前 Agent 的下一条基础连接测试。
// 请求不能指定测试、租约、地址或凭据；领取本身不解析秘密、不连接数据库且不启动 Java。
func (s *machineAPI) claimNextAuthenticatedConnectionTest(w http.ResponseWriter, r *http.Request) {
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
	})
}

// acknowledgeAuthenticatedConnectionTest 记录 Agent 对当前测试租约和冻结摘要的确认。
// 未确认的租约不能解析秘密或提交结果，避免响应丢失后继续使用未知绑定。
func (s *machineAPI) acknowledgeAuthenticatedConnectionTest(w http.ResponseWriter, r *http.Request, connectionTestID string) {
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
	writeAgentConnectionTestResponse(w, "DATA_SOURCE_CONNECTION_TEST_LEASE_ACKNOWLEDGED", map[string]any{})
}

// resolveAuthenticatedConnectionTestSecret 只在已确认的基础连接测试租约内返回唯一数据库槽位。
// 明文仅短时存在于 HTTP 响应编码期间，不进入日志、审计、SQLite 或浏览器响应。
func (s *machineAPI) resolveAuthenticatedConnectionTestSecret(w http.ResponseWriter, r *http.Request, connectionTestID string) {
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
		"connection": map[string]any{"host": encrypted.Host, "port": encrypted.Port, "username": encrypted.Username, "password": plaintext},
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
func (s *machineAPI) completeAuthenticatedConnectionTest(w http.ResponseWriter, r *http.Request, connectionTestID string) {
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
	const prefix = "/agent/v2/prechecks/"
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
	const prefix = "/agent/v2/data-source-connection-tests/"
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
// 检查标识是服务端生成的不透明值，不能携带路径语义或扩展为通用 Agent 操作。
func parseAuthenticatedExecutionNodeEnvironmentCheckCompletion(path string) (string, bool) {
	const prefix = "/agent/v2/execution-node-environment-checks/"
	const suffix = ":complete"
	if !strings.HasPrefix(path, prefix) || !strings.HasSuffix(path, suffix) {
		return "", false
	}
	checkID := strings.TrimSuffix(strings.TrimPrefix(path, prefix), suffix)
	return checkID, validAgentPrecheckPathID(checkID)
}
