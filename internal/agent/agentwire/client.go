package agentwire

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
	"time"

	"ldp/internal/agentprotocol"
	"ldp/internal/credential"
	"ldp/internal/nodefacts"
	"ldp/internal/servicelog"
)

const (
	maximumProtocolResponseBytes = 1 << 20
	protocolRequestTimeout       = 20 * time.Second
)

type httpClient struct {
	baseURL    *url.URL
	httpClient *http.Client
}

type enrollmentExchangeRequest struct {
	RequestID         string `json:"requestId"`
	Hostname          string `json:"hostname"`
	Platform          string `json:"platform"`
	AgentID           string `json:"agentId"`
	MachineCredential string `json:"machineCredential"`
	ProtocolVersion   string `json:"protocolVersion"`
}

type heartbeatRequest struct {
	ProtocolVersion string           `json:"protocolVersion"`
	AgentID         string           `json:"agentId"`
	NodeID          string           `json:"nodeId"`
	BootID          string           `json:"bootId"`
	RequestID       string           `json:"requestId"`
	SentAt          string           `json:"sentAt"`
	PayloadType     string           `json:"payloadType"`
	Payload         heartbeatPayload `json:"payload"`
}

type heartbeatPayload struct {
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
	DataRootUsages             []dataRootUsagePayload          `json:"dataRootUsages,omitempty"`
}

type dataRootUsagePayload struct {
	RootDigest     string `json:"rootDigest"`
	TotalBytes     uint64 `json:"totalBytes"`
	AvailableBytes uint64 `json:"availableBytes"`
}

type responseEnvelope struct {
	RequestID  string          `json:"requestId"`
	ServerTime string          `json:"serverTime"`
	Status     string          `json:"status"`
	Payload    json.RawMessage `json:"payload"`
}

type enrollmentPayload struct {
	AgentID         string `json:"agentId"`
	NodeID          string `json:"nodeId"`
	ProtocolVersion string `json:"protocolVersion"`
	Replayed        *bool  `json:"replayed"`

	RuntimeConfiguration RuntimeConfiguration `json:"runtimeConfiguration"`
}

// RuntimeConfiguration 是由受认证注册或配置同步返回、保存在 Agent 本机状态的固定工具配置。
// 它没有秘密，但任何空值或非法值都不能让 Agent 退化为读取环境变量或系统 PATH。
type RuntimeConfiguration = agentprotocol.RuntimeConfiguration

type heartbeatResponsePayload struct {
	EnvironmentVersionProbeAllowed bool   `json:"environmentVersionProbeAllowed,omitempty"`
	FactsRevision                  int64  `json:"factsRevision"`
	EnvironmentStatus              string `json:"environmentStatus"`
	EnvironmentCheckID             string `json:"environmentCheckId,omitempty"`
}

// executionNodeEnvironmentCheckCompletionRequest 是 Agent 对唯一固定运行时检查的回执。
// 载荷只包含固定清单、受控路径事实和纯版本标识，不含命令、原始输出或连接参数。
type executionNodeEnvironmentCheckCompletionRequest struct {
	ProtocolVersion string                                  `json:"protocolVersion"`
	AgentID         string                                  `json:"agentId"`
	NodeID          string                                  `json:"nodeId"`
	BootID          string                                  `json:"bootId"`
	RequestID       string                                  `json:"requestId"`
	SentAt          string                                  `json:"sentAt"`
	PayloadType     string                                  `json:"payloadType"`
	Payload         executionNodeEnvironmentCheckCompletion `json:"payload"`
}

type executionNodeEnvironmentCheckCompletion struct {
	Inspection    *nodefacts.RuntimeInspection `json:"inspection,omitempty"`
	FactsRevision int64                        `json:"factsRevision"`
	Status        string                       `json:"status"`
	Code          string                       `json:"code"`
}

// protocolClient 仅缓存连接池。机器凭据仍由调用方短时持有。
func (s *StateStore) protocolClient(state *identityState) (*httpClient, error) {
	s.clientMu.Lock()
	defer s.clientMu.Unlock()
	baseURL, err := parseHTTPURL(state.ServerURL)
	if err == nil && s.client != nil && s.client.baseURL.String() == baseURL.String() {
		return s.client, nil
	}
	if s.client != nil {
		s.client.httpClient.CloseIdleConnections()
		s.client = nil
	}
	if err != nil {
		return nil, OperationFailure(ErrIdentityUnavailable, "AGENT_HTTP_CONFIGURATION_INVALID", "无法建立服务端 HTTP 客户端", err)
	}
	s.client = newHTTPClient(baseURL)
	return s.client, nil
}

// newHTTPClient 禁止代理及重定向，避免向其他端点泄露机器凭据。
func newHTTPClient(baseURL *url.URL) *httpClient {
	transport := &http.Transport{
		Proxy:                 nil,
		ResponseHeaderTimeout: 10 * time.Second,
		IdleConnTimeout:       30 * time.Second,
	}
	return &httpClient{
		baseURL: baseURL,
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   protocolRequestTimeout,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

func (c *httpClient) exchangeEnrollment(ctx context.Context, state *identityState) (RuntimeConfiguration, error) {
	host, err := os.Hostname()
	if err != nil {
		return RuntimeConfiguration{}, ErrIdentityUnavailable
	}
	request := enrollmentExchangeRequest{RequestID: state.ExchangeRequestID, AgentID: state.AgentID, Hostname: host, Platform: strings.ToUpper(runtime.GOOS + "_" + runtime.GOARCH),
		MachineCredential: string(state.MachineCredential),
		ProtocolVersion:   state.ProtocolVersion,
	}
	requestBody, err := json.Marshal(request)

	request.MachineCredential = ""
	if err != nil {
		return RuntimeConfiguration{}, ErrIdentityUnavailable
	}
	defer credential.Zero(requestBody)
	responseBody, status, err := c.postWithRetry(ctx, "/agent/v2/admissions:apply", requestBody, nil)
	if err != nil {
		return RuntimeConfiguration{}, err
	}
	defer credential.Zero(responseBody)
	if status == http.StatusAccepted {
		var waiting struct {
			Status string `json:"status"`
		}
		if decodeStrictJSON(responseBody, &waiting) != nil {
			return RuntimeConfiguration{}, ErrProtocolRejected
		}
		switch waiting.Status {
		case "PENDING":
			return RuntimeConfiguration{}, ErrEnrollmentPending
		case "CONFIGURATION_REQUIRED":
			return RuntimeConfiguration{}, ErrAwaitingConfiguration
		}
		return RuntimeConfiguration{}, ErrProtocolRejected
	}
	if status != http.StatusOK {
		if status >= http.StatusInternalServerError {
			return RuntimeConfiguration{}, ErrControlPlaneUnavailable
		}
		return RuntimeConfiguration{}, httpResponseFailure(ErrEnrollmentRejected, status, responseBody)
	}
	envelope, err := decodeResponseEnvelope(responseBody, "ENROLLED")
	if err != nil {
		return RuntimeConfiguration{}, err
	}
	var payload enrollmentPayload
	if err := decodeStrictJSON(envelope.Payload, &payload); err != nil || payload.AgentID != state.AgentID || !validOpaqueValue(payload.NodeID, 256) || payload.ProtocolVersion != Version || payload.Replayed == nil {
		return RuntimeConfiguration{}, ErrProtocolRejected
	}
	if cfg := payload.RuntimeConfiguration; cfg.Platform != request.Platform || !validRuntimeConfiguration(cfg) || cfg.ContentDigest() != cfg.Digest {
		return RuntimeConfiguration{}, ErrProtocolRejected
	}
	state.NodeID = payload.NodeID
	return payload.RuntimeConfiguration, nil
}

func (c *httpClient) sendHeartbeat(ctx context.Context, state *identityState, requestID string, input Heartbeat) (HeartbeatResult, error) {
	request := heartbeatRequest{
		ProtocolVersion: state.ProtocolVersion,
		AgentID:         state.AgentID,
		NodeID:          state.NodeID,
		BootID:          input.BootID,
		RequestID:       requestID,
		SentAt:          input.SentAt.UTC().Format(time.RFC3339Nano),
		PayloadType:     "HEARTBEAT",
		Payload: heartbeatPayload{
			Host:      input.Facts.Host,
			StartedAt: input.Facts.StartedAt, RuntimeVersions: input.Facts.RuntimeVersions,
			ExecutionObservation: input.Facts.ExecutionObservation, LogQueue: input.Facts.LogQueue,
			MemoryTotalBytes: input.Facts.MemoryTotalBytes, MemoryAvailableBytes: input.Facts.MemoryAvailableBytes,
			OperatingSystem:    input.Facts.OperatingSystem,
			Architecture:       input.Facts.Architecture,
			AgentVersion:       input.Facts.AgentVersion,
			ObservedAt:         input.Facts.ObservedAt.UTC().Format(time.RFC3339Nano),
			CapacityTotal:      input.Facts.CapacityTotal,
			CapacityUsed:       input.Facts.CapacityUsed,
			CPUUsagePercent:    input.Facts.CPUUsagePercent,
			MemoryUsagePercent: input.Facts.MemoryUsagePercent, RuntimeConfigurationDigest: input.Facts.RuntimeConfigurationDigest,
			DataRootUsages: dataRootUsagesPayload(input.Facts.DataRootUsages),
		},
	}
	requestBody, err := json.Marshal(request)
	if err != nil {
		return HeartbeatResult{}, ErrProtocolRejected
	}
	defer credential.Zero(requestBody)
	responseBody, status, err := c.postObserved(ctx, "/agent/v2/heartbeats", "/agent/v2/heartbeats", requestID, state, requestBody)
	if err != nil {
		return HeartbeatResult{}, err
	}
	defer credential.Zero(responseBody)
	if status != http.StatusOK {
		if status >= http.StatusInternalServerError {
			return HeartbeatResult{}, ErrControlPlaneUnavailable
		}
		// 旧服务端可因不认识新心跳字段而返回 400，不能据此认定机器身份失效。
		return HeartbeatResult{}, rejectedHTTPResponse(status, responseBody)
	}
	envelope, err := decodeResponseEnvelope(responseBody, "ACCEPTED")
	if err != nil {
		return HeartbeatResult{}, err
	}
	var payload heartbeatResponsePayload
	if err := decodeStrictJSON(envelope.Payload, &payload); err != nil || payload.FactsRevision < 1 || payload.EnvironmentStatus != "NOT_CHECKED" || !validOptionalEnvironmentCheckID(payload.EnvironmentCheckID) {
		return HeartbeatResult{}, ErrProtocolRejected
	}
	if payload.EnvironmentVersionProbeAllowed && payload.EnvironmentCheckID == "" {
		return HeartbeatResult{}, ErrProtocolRejected
	}
	return HeartbeatResult{FactsRevision: payload.FactsRevision, EnvironmentCheckID: payload.EnvironmentCheckID, EnvironmentVersionProbeAllowed: payload.EnvironmentVersionProbeAllowed}, nil
}

func dataRootUsagesPayload(usages []DataRootUsage) []dataRootUsagePayload {
	if len(usages) == 0 {
		return nil
	}
	result := make([]dataRootUsagePayload, 0, len(usages))
	for _, usage := range usages {
		result = append(result, dataRootUsagePayload{RootDigest: usage.RootDigest, TotalBytes: usage.TotalBytes, AvailableBytes: usage.AvailableBytes})
	}
	return result
}

func (c *httpClient) completeExecutionNodeEnvironmentCheck(ctx context.Context, state *identityState, requestID, bootID, checkID string, factsRevision int64, status, code string, sentAt time.Time, inspections ...*nodefacts.RuntimeInspection) error {
	if state == nil || !validOpaqueValue(bootID, 256) || !validEnvironmentCheckID(checkID) || factsRevision < 1 || !validEnvironmentCheckResult(status, code) || sentAt.IsZero() {
		return ErrProtocolRejected
	}
	request := executionNodeEnvironmentCheckCompletionRequest{
		ProtocolVersion: state.ProtocolVersion, AgentID: state.AgentID, NodeID: state.NodeID, BootID: bootID,
		RequestID: requestID, SentAt: sentAt.UTC().Format(time.RFC3339Nano), PayloadType: "EXECUTION_NODE_ENVIRONMENT_CHECK_COMPLETE",
		Payload: executionNodeEnvironmentCheckCompletion{FactsRevision: factsRevision, Status: status, Code: code},
	}
	if len(inspections) > 1 {
		return ErrProtocolRejected
	}
	if len(inspections) == 1 {
		if nodefacts.ValidateInspection(inspections[0]) != nil {
			return ErrProtocolRejected
		}
		request.Payload.Inspection = inspections[0]
	}
	content, err := json.Marshal(request)
	if err != nil {
		return ErrProtocolRejected
	}
	defer credential.Zero(content)
	responseBody, httpStatus, err := c.postWithRetry(ctx, "/agent/v2/execution-node-environment-checks/"+checkID+":complete", content, state.MachineCredential)
	if err != nil {
		return err
	}
	defer credential.Zero(responseBody)
	if httpStatus != http.StatusOK {
		if httpStatus >= http.StatusInternalServerError {
			return ErrControlPlaneUnavailable
		}
		return rejectedHTTPResponse(httpStatus, responseBody)
	}
	if _, err := decodeResponseEnvelope(responseBody, "ENVIRONMENT_CHECK_COMPLETED"); err != nil {
		return err
	}
	return nil
}

func validEnvironmentCheckID(value string) bool {
	return validOpaqueValue(value, 256) && !strings.ContainsAny(value, "/\\?#:")
}

func validOptionalEnvironmentCheckID(value string) bool {
	return value == "" || validEnvironmentCheckID(value)
}

func validEnvironmentCheckResult(status, code string) bool {
	return (status == "PASSED" && code == "TOOL_RUNTIME_READY") ||
		(status == "FAILED" && (code == "TOOL_RUNTIME_INVALID" || code == "TOOL_RUNTIME_UNAVAILABLE"))
}

func (c *httpClient) postObserved(ctx context.Context, endpoint, route, requestID string, state *identityState, body []byte) ([]byte, int, error) {
	started := time.Now()
	response, status, err := c.postWithRetry(ctx, endpoint, body, state.MachineCredential)
	fields := []slog.Attr{slog.String("agent_request_id", requestID), slog.String("agent_id", state.AgentID), slog.String("node_id", state.NodeID),
		slog.String("method", http.MethodPost), slog.String("route", route), slog.Int64("duration_ms", time.Since(started).Milliseconds())}
	if err != nil {
		reason := DescribeFailure(err)
		servicelog.Event(ctx, slog.LevelDebug, "protocol", "agent.exchange_unconfirmed", "机器协议 HTTP 交换未完成，"+reason.Message,
			append(fields, reason.Fields()...)...)
	} else if status >= http.StatusBadRequest {
		reason := DescribeFailure(rejectedHTTPResponse(status, response))
		servicelog.Event(ctx, slog.LevelDebug, "protocol", "agent.exchange_rejected", reason.Message, append(fields, reason.Fields()...)...)
	} else {
		servicelog.Event(ctx, slog.LevelDebug, "protocol", "agent.exchange_completed", "已收到服务端 HTTP 响应",
			append(fields, slog.Int("status_code", status))...)
	}
	return response, status, err
}

func (c *httpClient) postWithRetry(ctx context.Context, endpoint string, body, credentialValue []byte) ([]byte, int, error) {
	if c == nil || c.baseURL == nil || c.httpClient == nil || !strings.HasPrefix(endpoint, "/agent/v2/") {
		return nil, 0, ErrIdentityUnavailable
	}
	for attempt := 0; attempt < 2; attempt++ {
		responseBody, status, retry, err := c.postOnce(ctx, endpoint, body, credentialValue)
		if err == nil {
			return responseBody, status, nil
		}
		if responseBody != nil {
			credential.Zero(responseBody)
		}
		if !retry || attempt == 1 || ctx.Err() != nil {
			return nil, 0, err
		}
	}
	return nil, 0, ErrControlPlaneUnavailable
}

func (c *httpClient) postOnce(ctx context.Context, endpoint string, body, credentialValue []byte) ([]byte, int, bool, error) {
	requestURL := c.requestURL(endpoint)
	if ctx == nil || requestURL == nil {
		return nil, 0, false, ErrIdentityUnavailable
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, requestURL.String(), bytes.NewReader(body))
	if err != nil {
		return nil, 0, false, ErrIdentityUnavailable
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Cache-Control", "no-store")
	request.Header.Set("Content-Type", "application/json")
	if len(credentialValue) > 0 {
		request.Header.Set("Authorization", "Bearer "+string(credentialValue))
	}
	response, err := c.httpClient.Do(request)
	if err != nil {
		return nil, 0, true, classifyControlPlaneIO(err)
	}
	defer response.Body.Close()
	responseBody, err := io.ReadAll(io.LimitReader(response.Body, maximumProtocolResponseBytes+1))
	if err != nil {
		credential.Zero(responseBody)
		diagnostic := OperationDiagnostic("CONTROL_PLANE_RESPONSE_READ_FAILED", "未能完整读取服务端的响应", err)
		diagnostic.StatusCode = response.StatusCode
		return nil, 0, response.StatusCode >= http.StatusInternalServerError, diagnosticError{original: ErrControlPlaneUnavailable, diagnostic: diagnostic}
	}
	if len(responseBody) > maximumProtocolResponseBytes {
		credential.Zero(responseBody)
		failure := diagnosticError{original: ErrControlPlaneUnavailable, diagnostic: Diagnostic{
			Cause:      servicelog.Cause{Code: "CONTROL_PLANE_RESPONSE_TOO_LARGE", Message: "服务端响应超过 1 MiB 协议上限，已拒绝处理"},
			StatusCode: response.StatusCode,
		}}
		return nil, 0, response.StatusCode >= http.StatusInternalServerError, failure
	}
	if response.StatusCode >= http.StatusInternalServerError {
		return responseBody, response.StatusCode, true, controlPlaneResponseFailure(response.StatusCode, responseBody)
	}
	return responseBody, response.StatusCode, false, nil
}

func classifyControlPlaneIO(err error) error {
	cause := servicelog.NetworkCause(err)
	switch cause.Code {
	case "OPERATION_TIMEOUT":
		return ErrControlPlaneTimeout
	case "":
		return OperationFailure(ErrControlPlaneUnavailable, "CONTROL_PLANE_HTTP_EXCHANGE_FAILED", "服务端 HTTP 交换未取得响应", err)
	default:
		return diagnosticError{original: ErrControlPlaneUnavailable, diagnostic: Diagnostic{Cause: cause.WithSystemError(err)}}
	}
}

func (c *httpClient) requestURL(endpoint string) *url.URL {
	if c == nil || c.baseURL == nil || !strings.HasPrefix(endpoint, "/agent/v2/") {
		return nil
	}
	result := *c.baseURL
	result.RawQuery = ""
	result.Fragment = ""
	result.RawPath = ""
	result.Path = strings.TrimSuffix(c.baseURL.Path, "/") + endpoint
	if !strings.HasPrefix(result.Path, "/") {
		result.Path = "/" + result.Path
	}
	return &result
}

func parseHTTPURL(endpoint string) (*url.URL, error) {
	parsed, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || parsed.Scheme != "http" || parsed.Host == "" || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || strings.ContainsRune(parsed.Host, 0) || strings.ContainsRune(parsed.Path, 0) {
		return nil, errors.New("invalid HTTP endpoint")
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	parsed.RawPath = ""
	return parsed, nil
}

func decodeResponseEnvelope(content []byte, expectedStatus string) (responseEnvelope, error) {
	var envelope responseEnvelope
	if err := decodeStrictJSON(content, &envelope); err != nil {
		return responseEnvelope{}, OperationFailure(ErrProtocolRejected, "AGENT_RESPONSE_JSON_INVALID", "服务端响应不是符合机器协议的单个 JSON 对象", nil)
	}
	if !validOpaqueValue(envelope.RequestID, 256) || !bytes.HasPrefix(bytes.TrimSpace(envelope.Payload), []byte("{")) {
		return responseEnvelope{}, OperationFailure(ErrProtocolRejected, "AGENT_RESPONSE_ENVELOPE_INVALID", "服务端响应缺少有效请求标识或载荷", nil)
	}
	if envelope.Status != expectedStatus {
		return responseEnvelope{}, OperationFailure(ErrProtocolRejected, "AGENT_RESPONSE_STATUS_MISMATCH", "服务端回执的协议状态与本次操作不匹配", nil)
	}
	if _, err := time.Parse(time.RFC3339Nano, envelope.ServerTime); err != nil {
		return responseEnvelope{}, OperationFailure(ErrProtocolRejected, "AGENT_RESPONSE_TIME_INVALID", "服务端回执中的服务端时间无效", nil)
	}
	return envelope, nil
}

func decodeStrictJSON(content []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(content))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("unexpected JSON content")
	}
	return nil
}
