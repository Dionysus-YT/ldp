package httpapi

import (
	"crypto/sha256"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"ldp/internal/agentprotocol"
	"ldp/internal/credential"
	"ldp/internal/nodefacts"
	"ldp/internal/server/store"
	"ldp/internal/servicelog"
)

type agentEnrollmentExchangeRequest struct {
	RequestID         string `json:"requestId"`
	Hostname          string `json:"hostname"`
	Platform          string `json:"platform"`
	AgentID           string `json:"agentId"`
	MachineCredential string `json:"machineCredential"`
	ProtocolVersion   string `json:"protocolVersion"`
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

func (s *machineAPI) applyAdmission(w http.ResponseWriter, r *http.Request) {
	if s.agentProtocol == nil {
		writeError(w, http.StatusServiceUnavailable, "AGENT_ENROLLMENT_NOT_CONFIGURED", "当前环境尚未配置 Agent 关联", false)
		return
	}
	var request agentEnrollmentExchangeRequest
	if !decodeAgentJSON(w, r, &request) {
		return
	}
	if request.ProtocolVersion != agentprotocol.Version {
		writeError(w, http.StatusBadRequest, "AGENT_PROTOCOL_VERSION_UNSUPPORTED", "Agent 协议版本不受支持", false)
		return
	}
	secret := []byte(request.MachineCredential)
	request.MachineCredential = ""
	defer credential.Zero(secret)
	if strings.TrimSpace(request.RequestID) == "" || len(request.RequestID) > 128 || len(secret) < 32 || len(secret) > 4096 {
		writeError(w, 400, "AGENT_ADMISSION_INVALID", "机器身份无效", false)
		return
	}
	digest := sha256.Sum256(secret)
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	result, err := s.agentProtocol.ApplyAdmission(r.Context(), store.AdmissionRequest{AgentID: request.AgentID, Hostname: request.Hostname, Platform: request.Platform, SourceIP: ip, ProtocolVersion: request.ProtocolVersion, Digest: digest[:], Now: time.Now().UTC()})
	if errors.Is(err, store.ErrAdmissionFull) {
		writeError(w, 503, "ADMISSION_QUEUE_FULL", "待接入队列已满", true)
		return
	}
	if err == nil && result.RuntimeConfiguration.Revision == 0 {
		status := "PENDING"
		if result.NodeID != "" {
			status = "CONFIGURATION_REQUIRED"
		}
		writeJSON(w, 202, map[string]any{"status": status})
		return
	}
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
		"payload": map[string]any{"agentId": result.AgentID, "nodeId": result.NodeID, "protocolVersion": agentprotocol.Version, "replayed": result.Replayed,
			"runtimeConfiguration": map[string]any{"platform": result.RuntimeConfiguration.Platform, "toolHome": result.RuntimeConfiguration.ToolHome, "javaPath": result.RuntimeConfiguration.JavaPath, "allowedRoots": result.RuntimeConfiguration.AllowedRoots, "revision": result.RuntimeConfiguration.Revision, "digest": result.RuntimeConfiguration.Digest}},
	})
}

// recordAgentHeartbeat 先验证 Bearer 机器凭据，再交叉校验信封中的 Agent 与节点绑定。
// 它只形成当前在线和只读机器事实，不会把环境状态写成正常、启用节点或开放任务领取。
func (s *machineAPI) recordAgentHeartbeat(w http.ResponseWriter, r *http.Request) {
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
	if request.ProtocolVersion != agentprotocol.Version || request.PayloadType != "HEARTBEAT" || request.AgentID != identity.AgentID || request.NodeID != identity.NodeID || request.ProtocolVersion != identity.ProtocolVersion {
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
	payload := map[string]any{"factsRevision": factsRevision, "environmentStatus": "NOT_CHECKED", "environmentCheckId": environmentCheckID}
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
