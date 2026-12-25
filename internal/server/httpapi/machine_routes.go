package httpapi

import (
	"net/http"
	"time"

	"ldp/internal/logstream"
	"ldp/internal/server/identity"
)

// machineAPI 只接受机器请求，浏览器处理器不持有解密器和秘密交付接口。
type machineAPI struct {
	provider               identity.Provider
	authorizer             identity.Authorizer
	connectionTests        DataSourceConnectionTestStore
	executions             AuthenticatedAgentExecutionStore
	logs                   *logstream.PersistentStore
	agentProtocol          AgentProtocolStore
	agentEnvironmentChecks AgentExecutionNodeEnvironmentCheckStore
	agentPrechecks         AgentPrecheckStore
	precheckSecrets        AgentPrecheckSecretStore
	agentConnectionTests   AgentDataSourceConnectionTestStore
	connectionTestSecrets  AgentDataSourceConnectionTestSecretStore
	precheckTTL            time.Duration
	connectionTestTTL      time.Duration
	heartbeatTTL           time.Duration
	decryptor              CredentialDecryptor
}

// agentEntry 让首次关联在没有既有机器凭据时到达受控交换端点。
// 其余机器操作通过持久协议验证身份，执行路由另行验证任务租约。
func (s *machineAPI) agentEntry(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && r.URL.Path == "/agent/v2/runtime-configuration:sync" {
		s.syncAgentConfiguration(w, r)
		return
	}
	if r.Method == http.MethodPost && r.URL.Path == "/agent/v2/admissions:apply" {
		s.applyAdmission(w, r)
		return
	}
	if s.agentProtocol != nil {
		if r.Method == http.MethodPost && r.URL.Path == "/agent/v2/heartbeats" {
			s.recordAgentHeartbeat(w, r)
			return
		}
		if r.Method == http.MethodPost {
			if checkID, ok := parseAuthenticatedExecutionNodeEnvironmentCheckCompletion(r.URL.Path); ok {
				s.completeAuthenticatedExecutionNodeEnvironmentCheck(w, r, checkID)
				return
			}
		}
		if r.Method == http.MethodPost && r.URL.Path == "/agent/v2/prechecks:claim-next" {
			s.claimNextAuthenticatedPrecheck(w, r)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/agent/v2/data-source-connection-tests:claim-next" {
			s.claimNextAuthenticatedConnectionTest(w, r)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/agent/v2/executions:claim-next" {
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
		writeError(w, http.StatusServiceUnavailable, "AGENT_PROTOCOL_G2_ONLY", "当前 Agent 协议不支持该操作", false)
		return
	}
	principal, err := s.provider.AuthenticateAgent(r)
	if err != nil || identity.Validate(principal, identity.AgentPrincipal) != nil {
		writeError(w, http.StatusUnauthorized, "AGENT_AUTHENTICATION_FAILED", "Agent 机器认证失败", false)
		return
	}
	notFound(w, r)
}

func (s *machineAPI) agentUnavailable(w http.ResponseWriter, _ *http.Request) {
	writeError(w, http.StatusServiceUnavailable, "AGENT_AUTHENTICATION_NOT_CONFIGURED", "当前环境尚未配置 Agent 机器认证", false)
}
