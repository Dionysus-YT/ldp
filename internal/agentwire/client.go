package agentwire

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"ob-data-orch/internal/credential"
	"ob-data-orch/internal/nodefacts"
	"ob-data-orch/internal/servertrust"
	"ob-data-orch/internal/servicelog"
)

const (
	maximumProtocolResponseBytes = 1 << 20
	protocolRequestTimeout       = 20 * time.Second
)

type httpsClient struct {
	baseURL    *url.URL
	rootCAs    *x509.CertPool
	httpClient *http.Client
}

type enrollmentExchangeRequest struct {
	RequestID          string `json:"requestId"`
	EnrollmentID       string `json:"enrollmentId"`
	EnrollmentMaterial string `json:"enrollmentMaterial"`
	AgentID            string `json:"agentId"`
	NodeID             string `json:"nodeId"`
	MachineCredential  string `json:"machineCredential"`
	ProtocolVersion    string `json:"protocolVersion"`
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
	AgentID              string               `json:"agentId"`
	NodeID               string               `json:"nodeId"`
	ProtocolVersion      string               `json:"protocolVersion"`
	Replayed             *bool                `json:"replayed"`
	RealExecutionEnabled *bool                `json:"realExecutionEnabled"`
	RuntimeConfiguration RuntimeConfiguration `json:"runtimeConfiguration"`
}

// RuntimeConfiguration 是由受认证注册或配置同步返回、保存在 Agent 本机状态的固定工具配置。
// 它没有秘密，但任何空值或非法值都不能让 Agent 退化为读取环境变量或系统 PATH。
type RuntimeConfiguration struct {
	Platform     string   `json:"platform"`
	ToolHome     string   `json:"toolHome"`
	JavaPath     string   `json:"javaPath"`
	AllowedRoots []string `json:"allowedRoots"`
	Revision     int64    `json:"revision"`
	Digest       string   `json:"digest"`
}

type heartbeatResponsePayload struct {
	EnvironmentVersionProbeAllowed bool   `json:"environmentVersionProbeAllowed,omitempty"`
	FactsRevision                  int64  `json:"factsRevision"`
	EnvironmentStatus              string `json:"environmentStatus"`
	EnvironmentCheckID             string `json:"environmentCheckId,omitempty"`
	RealExecutionEnabled           *bool  `json:"realExecutionEnabled"`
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

// protocolClient 仅缓存连接池。每次请求重读公开信任材料，机器凭据仍由调用方短时持有。
func (s *StateStore) protocolClient(state *identityState) (*httpsClient, error) {
	s.clientMu.Lock()
	defer s.clientMu.Unlock()
	baseURL, err := parseHTTPSURL(state.ControlPlaneURL)
	var rootCAs *x509.CertPool
	if err == nil {
		rootCAs, err = loadRootCAs(state.CAFile)
	}
	if err == nil && s.client != nil && s.client.baseURL.String() == baseURL.String() && s.client.rootCAs.Equal(rootCAs) {
		return s.client, nil
	}
	if s.client != nil {
		s.client.httpClient.CloseIdleConnections()
		s.client = nil
	}
	if err != nil {
		return nil, OperationFailure(ErrIdentityUnavailable, "AGENT_HTTPS_CONFIGURATION_INVALID", "无法建立控制面 HTTPS 客户端", err)
	}
	s.client = newHTTPSClient(baseURL, rootCAs)
	return s.client, nil
}

// newHTTPSClient 显式设置 ServerName、根证书池和禁止重定向，避免向其他端点泄露机器凭据。
func newHTTPSClient(baseURL *url.URL, rootCAs *x509.CertPool) *httpsClient {
	transport := &http.Transport{
		Proxy:                 nil,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		IdleConnTimeout:       30 * time.Second,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    rootCAs,
			ServerName: baseURL.Hostname(),
		},
	}
	return &httpsClient{
		baseURL: baseURL,
		rootCAs: rootCAs,
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   protocolRequestTimeout,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

func (c *httpsClient) exchangeEnrollment(ctx context.Context, state *identityState) (RuntimeConfiguration, error) {
	request := enrollmentExchangeRequest{
		RequestID:          state.ExchangeRequestID,
		EnrollmentID:       state.EnrollmentID,
		EnrollmentMaterial: string(state.EnrollmentMaterial),
		AgentID:            state.AgentID,
		NodeID:             state.NodeID,
		MachineCredential:  string(state.MachineCredential),
		ProtocolVersion:    state.ProtocolVersion,
	}
	requestBody, err := json.Marshal(request)
	request.EnrollmentMaterial = ""
	request.MachineCredential = ""
	if err != nil {
		return RuntimeConfiguration{}, ErrIdentityUnavailable
	}
	defer credential.Zero(requestBody)
	responseBody, status, err := c.postWithRetry(ctx, "/agent/v1/enrollments:exchange", requestBody, nil)
	if err != nil {
		return RuntimeConfiguration{}, err
	}
	defer credential.Zero(responseBody)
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
	if err := decodeStrictJSON(envelope.Payload, &payload); err != nil || payload.AgentID != state.AgentID || payload.NodeID != state.NodeID || payload.ProtocolVersion != Version || payload.Replayed == nil || payload.RealExecutionEnabled == nil || *payload.RealExecutionEnabled {
		return RuntimeConfiguration{}, ErrProtocolRejected
	}
	return payload.RuntimeConfiguration, nil
}

func (c *httpsClient) sendHeartbeat(ctx context.Context, state *identityState, requestID string, input Heartbeat) (HeartbeatResult, error) {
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
	responseBody, status, err := c.postObserved(ctx, "/agent/v1/heartbeats", "/agent/v1/heartbeats", requestID, state, requestBody)
	if err != nil {
		return HeartbeatResult{}, err
	}
	defer credential.Zero(responseBody)
	if status != http.StatusOK {
		if status >= http.StatusInternalServerError {
			return HeartbeatResult{}, ErrControlPlaneUnavailable
		}
		// 旧控制面可因不认识新心跳字段而返回 400，不能据此认定机器身份失效。
		return HeartbeatResult{}, rejectedHTTPResponse(status, responseBody)
	}
	envelope, err := decodeResponseEnvelope(responseBody, "ACCEPTED")
	if err != nil {
		return HeartbeatResult{}, err
	}
	var payload heartbeatResponsePayload
	if err := decodeStrictJSON(envelope.Payload, &payload); err != nil || payload.FactsRevision < 1 || payload.EnvironmentStatus != "NOT_CHECKED" || !validOptionalEnvironmentCheckID(payload.EnvironmentCheckID) || payload.RealExecutionEnabled == nil || *payload.RealExecutionEnabled {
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

func (c *httpsClient) completeExecutionNodeEnvironmentCheck(ctx context.Context, state *identityState, requestID, bootID, checkID string, factsRevision int64, status, code string, sentAt time.Time, inspections ...*nodefacts.RuntimeInspection) error {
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
	responseBody, httpStatus, err := c.postWithRetry(ctx, "/agent/v1/execution-node-environment-checks/"+checkID+":complete", content, state.MachineCredential)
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

func (c *httpsClient) postObserved(ctx context.Context, endpoint, route, requestID string, state *identityState, body []byte) ([]byte, int, error) {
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
		servicelog.Event(ctx, slog.LevelDebug, "protocol", "agent.exchange_completed", "已收到控制面 HTTP 响应",
			append(fields, slog.Int("status_code", status))...)
	}
	return response, status, err
}

func (c *httpsClient) postWithRetry(ctx context.Context, endpoint string, body, credentialValue []byte) ([]byte, int, error) {
	if c == nil || c.baseURL == nil || c.httpClient == nil || !strings.HasPrefix(endpoint, "/agent/v1/") {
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

func (c *httpsClient) postOnce(ctx context.Context, endpoint string, body, credentialValue []byte) ([]byte, int, bool, error) {
	requestURL := c.requestURL(endpoint)
	if ctx == nil || requestURL == nil {
		return nil, 0, false, ErrIdentityUnavailable
	}
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: closeExpiredConnection})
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
		diagnostic := OperationDiagnostic("CONTROL_PLANE_RESPONSE_READ_FAILED", "未能完整读取控制面的响应", err)
		diagnostic.StatusCode = response.StatusCode
		return nil, 0, response.StatusCode >= http.StatusInternalServerError, diagnosticError{original: ErrControlPlaneUnavailable, diagnostic: diagnostic}
	}
	if len(responseBody) > maximumProtocolResponseBytes {
		credential.Zero(responseBody)
		failure := diagnosticError{original: ErrControlPlaneUnavailable, diagnostic: Diagnostic{
			Cause:      servicelog.Cause{Code: "CONTROL_PLANE_RESPONSE_TOO_LARGE", Message: "控制面响应超过 1 MiB 协议上限，已拒绝处理"},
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
		return OperationFailure(ErrControlPlaneUnavailable, "CONTROL_PLANE_HTTPS_EXCHANGE_FAILED", "控制面 HTTPS 交换未取得响应", err)
	default:
		return diagnosticError{original: ErrControlPlaneUnavailable, diagnostic: Diagnostic{Cause: cause.WithSystemError(err)}}
	}
}

func closeExpiredConnection(info httptrace.GotConnInfo) {
	if !info.Reused {
		return
	}
	// TLS 只在握手时校验证书有效期。长连接上的证书链过期后关闭连接，由原有重试路径重新握手。
	if conn, ok := info.Conn.(*tls.Conn); ok {
		now := time.Now()
		for _, chain := range conn.ConnectionState().VerifiedChains {
			if !slices.ContainsFunc(chain, func(cert *x509.Certificate) bool {
				return now.Before(cert.NotBefore) || now.After(cert.NotAfter)
			}) {
				return
			}
		}
	}
	_ = info.Conn.Close()
}

func (c *httpsClient) requestURL(endpoint string) *url.URL {
	if c == nil || c.baseURL == nil || !strings.HasPrefix(endpoint, "/agent/v1/") {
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

func parseHTTPSURL(endpoint string) (*url.URL, error) {
	parsed, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || strings.ContainsRune(parsed.Host, 0) || strings.ContainsRune(parsed.Path, 0) {
		return nil, errors.New("invalid HTTPS endpoint")
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	parsed.RawPath = ""
	return parsed, nil
}

func loadRootCAs(caFile string) (*x509.CertPool, error) {
	if caFile == "" {
		return nil, nil
	}
	if !validOptionalAbsolutePath(caFile) {
		return nil, OperationFailure(ErrIdentityUnavailable, "AGENT_CA_PATH_INVALID", "控制面 CA 文件须使用有效的绝对路径", nil)
	}
	pool := x509.NewCertPool()
	if filepath.Base(caFile) == servertrust.FileName {
		legacyPath := filepath.Join(filepath.Dir(caFile), servertrust.LegacyFileName)
		if _, err := os.Lstat(legacyPath); err == nil {
			current, _, err := servertrust.Read(caFile)
			if err != nil {
				return nil, OperationFailure(ErrIdentityUnavailable, "AGENT_CA_INVALID", "当前控制面 CA 文件未通过读取或证书校验", err)
			}
			legacy, _, err := servertrust.Read(legacyPath)
			if err != nil {
				return nil, OperationFailure(ErrIdentityUnavailable, "AGENT_LEGACY_CA_INVALID", "旧控制面 CA 文件未通过读取或证书校验", err)
			}
			// 只将同目录、同公钥并已验证的证书对象加入信任池，允许先升级 Agent。
			if servertrust.SameAuthority(legacy, current) != nil {
				return nil, OperationFailure(ErrIdentityUnavailable, "AGENT_CA_AUTHORITY_MISMATCH", "新旧控制面 CA 的公钥或信任身份不匹配", nil)
			}
			pool.AddCert(current)
			pool.AddCert(legacy)
			return pool, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, OperationFailure(ErrIdentityUnavailable, "AGENT_LEGACY_CA_STAT_FAILED", "无法核验旧控制面 CA 文件", err)
		}
	}
	content, err := os.ReadFile(caFile)
	if err != nil {
		return nil, OperationFailure(ErrIdentityUnavailable, "AGENT_CA_READ_FAILED", "无法读取控制面 CA 文件", err)
	}
	defer credential.Zero(content)
	if !pool.AppendCertsFromPEM(content) {
		return nil, OperationFailure(ErrIdentityUnavailable, "AGENT_CA_FORMAT_INVALID", "控制面 CA 文件不含有效证书", nil)
	}
	return pool, nil
}

func decodeResponseEnvelope(content []byte, expectedStatus string) (responseEnvelope, error) {
	var envelope responseEnvelope
	if err := decodeStrictJSON(content, &envelope); err != nil {
		return responseEnvelope{}, OperationFailure(ErrProtocolRejected, "AGENT_RESPONSE_JSON_INVALID", "控制面响应不是符合机器协议的单个 JSON 对象", nil)
	}
	if !validOpaqueValue(envelope.RequestID, 256) || len(envelope.Payload) == 0 {
		return responseEnvelope{}, OperationFailure(ErrProtocolRejected, "AGENT_RESPONSE_ENVELOPE_INVALID", "控制面响应缺少有效请求标识或载荷", nil)
	}
	if envelope.Status != expectedStatus {
		return responseEnvelope{}, OperationFailure(ErrProtocolRejected, "AGENT_RESPONSE_STATUS_MISMATCH", "控制面回执的协议状态与本次操作不匹配", nil)
	}
	if _, err := time.Parse(time.RFC3339Nano, envelope.ServerTime); err != nil {
		return responseEnvelope{}, OperationFailure(ErrProtocolRejected, "AGENT_RESPONSE_TIME_INVALID", "控制面回执中的服务端时间无效", nil)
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
