// Package agentconnectiontest 提供节点侧基础连接测试的受控编排。
// 它与导出预检查隔离，不检查对象、工具、路径或空间，也不提供任意命令、SQL 或文件访问能力。
package agentconnectiontest

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"ob-data-orch/internal/agentwire"
	"ob-data-orch/internal/catalogresult"
	"ob-data-orch/internal/exportobject"
	"ob-data-orch/internal/servicelog"
)

var (
	// ErrInvalidConfiguration 表示 Worker 的本机依赖或受保护身份信息不完整。
	ErrInvalidConfiguration = errors.New("基础连接测试 Worker 配置无效")
	// ErrWorkerBusy 表示同一 Agent 已在处理一条基础连接测试，G2 不允许并行领取。
	ErrWorkerBusy = errors.New("基础连接测试 Worker 正在运行")
	// ErrGrantRejected 表示领取、租约或结果校验未通过；具体阶段只附加固定分类，不带协议原文。
	ErrGrantRejected = errors.New("基础连接测试租约无效")
	// ErrLeaseExpired 表示本机在继续操作前观测到租约已截止。
	ErrLeaseExpired = errors.New("基础连接测试租约已过期")
	// ErrLeaseAcknowledgement 表示确认租约失败，Worker 不会继续回写结果。
	ErrLeaseAcknowledgement = errors.New("基础连接测试租约确认失败")
	// ErrCompletionRejected 表示控制面未确认固定终态，Worker 不会重跑同一租约。
	ErrCompletionRejected = errors.New("基础连接测试结果上报失败")
)

// Protocol 收窄基础连接测试 Worker 可调用的机器协议。
// JDBC 专用槽位解析只由显式注入的 JDBCRunner 在已确认租约后使用，不能混入领取或心跳路径。
type Protocol interface {
	AgentIdentity() (agentwire.AgentIdentity, error)
	ClaimNextDataSourceConnectionTest(context.Context, agentwire.DataSourceConnectionTestClaimNext) (agentwire.DataSourceConnectionTestGrant, bool, error)
	AcknowledgeDataSourceConnectionTestLease(context.Context, agentwire.DataSourceConnectionTestLeaseAcknowledgement) error
	CompleteDataSourceConnectionTest(context.Context, agentwire.DataSourceConnectionTestCompletion) (agentwire.DataSourceConnectionTestStatus, error)
}

// JDBCRunner 只处理已经确认的 AGENT_JDBC 租约。
// 实现必须使用固定 JDBC 探针和短时数据库槽位，且只能返回三种受控终态。
type JDBCRunner interface {
	RunConnectionTest(context.Context, agentwire.DataSourceConnectionTestGrant) Outcome
}

// CatalogRunner 仅处理导出向导签发的固定元数据查询租约。
type CatalogRunner interface {
	RunCatalog(context.Context, agentwire.DataSourceConnectionTestGrant) Outcome
}

// Outcome 是控制面已确认的基础连接测试终态安全投影。
// 只有 AGENT_JDBC 的 DATABASE_CONNECTED 才表示固定节点已建立 JDBC 连接；它仍不代表导出可执行。
// Sys 字段只表达可选的 sys 凭据验证事实（参考 ODC 的 sys 账号验证），与数据库结果相互独立。
type Outcome struct {
	ConnectionTestID      string
	Status                agentwire.DataSourceConnectionTestStatus
	EvidenceCode          string
	VerificationSource    agentwire.DataSourceConnectionTestVerificationSource
	SysVerificationStatus agentwire.DataSourceConnectionTestSysVerificationStatus
	SysEvidenceCode       string
	CatalogObjects        []string
	CatalogGroups         []catalogresult.Group
	CatalogTruncated      bool
}

// Worker 串行处理一条由当前已认证 Agent 领取的基础连接测试租约。
// 默认只有 G2 合成租约可运行；显式配置 JDBCRunner 后才允许在确认租约后解析一次短时槽位并调用固定探针。
type Worker struct {
	Protocol   Protocol
	JDBCRunner JDBCRunner
	Clock      func() time.Time
	BootID     string

	mu      sync.Mutex
	running bool
}

// RunNext 按 claim-next、acknowledge、固定结果、complete 的唯一顺序处理一条基础连接测试。
// 无工作时 found 为 false；租约、身份、确认或终态不可信时停止后续操作，不自动重试或重新领取。
func (w *Worker) RunNext(ctx context.Context) (Outcome, bool, error) {
	if w == nil {
		return Outcome{}, false, agentwire.OperationFailure(ErrInvalidConfiguration, "CONNECTION_TEST_WORKER_MISSING", "基础连接测试 Worker 未配置", nil)
	}
	if !w.enter() {
		return Outcome{}, false, agentwire.OperationFailure(ErrWorkerBusy, "CONNECTION_TEST_WORKER_BUSY", "连接测试 Worker 已占用，跳过领取", nil)
	}
	defer w.leave()
	if !w.validConfiguration() {
		return Outcome{}, false, agentwire.OperationFailure(ErrInvalidConfiguration, "CONNECTION_TEST_WORKER_CONFIG_INVALID", "连接测试 Worker 缺少协议依赖、时钟或启动标识", nil)
	}
	identity, err := w.Protocol.AgentIdentity()
	if err != nil || !validOpaque(identity.AgentID, 256) || !validOpaque(identity.NodeID, 256) {
		return Outcome{}, false, agentwire.OperationFailure(ErrInvalidConfiguration, "CONNECTION_TEST_IDENTITY_INVALID", "本机机器身份未通过校验，未领取连接测试", err)
	}

	grant, found, err := w.Protocol.ClaimNextDataSourceConnectionTest(ctx, agentwire.DataSourceConnectionTestClaimNext{
		BootID: w.BootID,
		SentAt: w.now(),
	})
	if err != nil {
		return Outcome{}, false, agentwire.OperationFailure(ErrGrantRejected, "CONNECTION_TEST_CLAIM_UNCONFIRMED", "连接测试领取未获确认", err)
	}
	if !found {
		return Outcome{}, false, nil
	}
	if !w.validGrant(identity, grant) {
		return Outcome{}, true, agentwire.OperationFailure(ErrGrantRejected, "CONNECTION_TEST_GRANT_VALIDATION_FAILED", "连接测试租约绑定或固定运行能力未通过校验，未启动探针", nil)
	}
	if w.expired(grant) {
		return Outcome{}, true, agentwire.OperationFailure(ErrLeaseExpired, "CONNECTION_TEST_LEASE_EXPIRED", "连接测试租约已到期，未启动探针", nil)
	}
	if err := w.Protocol.AcknowledgeDataSourceConnectionTestLease(ctx, acknowledgement(w.BootID, grant, w.now())); err != nil {
		return Outcome{}, true, agentwire.OperationFailure(ErrLeaseAcknowledgement, "CONNECTION_TEST_LEASE_ACK_UNCONFIRMED", "控制面未确认连接测试租约，未启动探针", err)
	}
	if w.expired(grant) {
		return Outcome{}, true, agentwire.OperationFailure(ErrLeaseExpired, "CONNECTION_TEST_LEASE_EXPIRED", "连接测试租约在确认后到期，未启动探针", nil)
	}

	outcome, ok := w.testOutcome(ctx, grant)
	if !ok {
		return Outcome{}, true, agentwire.OperationFailure(ErrGrantRejected, "CONNECTION_TEST_RESULT_VALIDATION_FAILED", "连接测试结果未通过固定状态和证据校验，未上报", nil)
	}
	state, err := w.Protocol.CompleteDataSourceConnectionTest(ctx, completion(w.BootID, grant, outcome, w.now()))
	if err != nil {
		return Outcome{}, true, agentwire.OperationFailure(ErrCompletionRejected, "CONNECTION_TEST_RESULT_UNCONFIRMED", "连接测试已执行，控制面未确认结果", err)
	}
	if state != outcome.Status {
		return Outcome{}, true, agentwire.OperationFailure(ErrCompletionRejected, "CONNECTION_TEST_RECEIPT_STATE_MISMATCH", "控制面回执状态与本机连接测试结果不一致", nil)
	}
	recordConnectionOutcome(ctx, outcome)
	return outcome, true, nil
}

func recordConnectionOutcome(ctx context.Context, outcome Outcome) {
	if outcome.Status == agentwire.DataSourceConnectionTestFailed || outcome.Status == agentwire.DataSourceConnectionTestUnknown {
		messages := map[string]string{
			"DATABASE_HOST_UNRESOLVABLE":      "数据库主机名无法解析",
			"DATABASE_TCP_REFUSED":            "数据库端点拒绝了 TCP 连接",
			"DATABASE_TCP_TIMEOUT":            "数据库 TCP 连接尝试超时",
			"DATABASE_TCP_UNREACHABLE":        "未能建立数据库 TCP 连接",
			"DATABASE_CONNECTION_FAILED":      "JDBC 探针未能建立数据库会话",
			"DATABASE_CONNECTION_UNAVAILABLE": "固定 JDBC 探针未能提供有效连接结果",
		}
		message := messages[outcome.EvidenceCode]
		if message == "" {
			message = "固定连接或元数据探针未取得可用结果"
		}
		servicelog.Event(ctx, slog.LevelWarn, "connection_test", "connection_test.result_rejected", message+"，回执已确认",
			slog.String("connection_test_id", outcome.ConnectionTestID), slog.String("state", string(outcome.Status)), slog.String("error_code", outcome.EvidenceCode))
	}
}

func (w *Worker) enter() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.running {
		return false
	}
	w.running = true
	return true
}

func (w *Worker) leave() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.running = false
}

func (w *Worker) validConfiguration() bool {
	return w != nil && w.Protocol != nil && w.Clock != nil && validOpaque(w.BootID, 256)
}

// validGrant 先校验所有来源共享的冻结绑定，再按来源收窄允许的本机能力。
// AGENT_JDBC 没有显式运行器时必须拒绝，避免控制面开关与 Agent 本机配置不一致时解析秘密。
func (w *Worker) validGrant(identity agentwire.AgentIdentity, grant agentwire.DataSourceConnectionTestGrant) bool {
	binding := grant.Binding
	validBinding := validPathID(grant.ConnectionTestID) && validOpaque(grant.LeaseID, 256) && grant.LeaseEpoch > 0 && !grant.ExpiresAt.IsZero() &&
		validSHA256Digest(grant.BindingDigest) && validPathID(binding.ConnectionTestID) && binding.ConnectionTestID == grant.ConnectionTestID &&
		validOpaque(binding.DataSourceID, 256) && validSHA256Digest(binding.ConnectionConfigDigest) && binding.CredentialRevision > 0 &&
		validOpaque(binding.NodeID, 256) && binding.NodeID == identity.NodeID && binding.NodeFactsRevision > 0 &&
		((binding.SysCredentialID == "" && binding.SysCredentialRevision == 0) ||
			(validOpaque(binding.SysCredentialID, 256) && binding.SysCredentialRevision > 0))
	if !validBinding {
		return false
	}
	if binding.OperationKind == "EXPORT_OBJECT_CATALOG" {
		if grant.VerificationSource != agentwire.DataSourceConnectionTestAgentJDBC || !validCatalogGrantScope(binding.CatalogDatabase, binding.CatalogObjectType) ||
			(exportobject.Supported(binding.CatalogObjectType) && !exportobject.ValidForMode(binding.CatalogObjectType, binding.CatalogCompatibilityMode)) ||
			(binding.CatalogCompatibilityMode != "MYSQL" && binding.CatalogCompatibilityMode != "ORACLE") ||
			len(binding.CatalogKeyword) > 100 ||
			binding.SysCredentialRevision != 0 || binding.SysCredentialID != "" {
			return false
		}
		_, ok := w.JDBCRunner.(CatalogRunner)
		return ok
	}
	if binding.OperationKind != "" && binding.OperationKind != "CONNECTION_TEST" {
		return false
	}
	switch grant.VerificationSource {
	case agentwire.DataSourceConnectionTestG2Synthetic:
		return true
	case agentwire.DataSourceConnectionTestAgentJDBC:
		return w.JDBCRunner != nil
	default:
		return false
	}
}

// validCatalogGrantScope 让数据库目录只使用空命名空间，对象目录仍固定到明确数据库。
func validCatalogGrantScope(database, objectType string) bool {
	if objectType == "DATABASE" {
		return database == ""
	}
	return (objectType == "ALL" || exportobject.Supported(objectType)) && database != ""
}

// testOutcome 将来源固定到唯一可接受的结果集合，避免运行器将异常文本或任意结果写入控制面。
func (w *Worker) testOutcome(ctx context.Context, grant agentwire.DataSourceConnectionTestGrant) (Outcome, bool) {
	switch grant.VerificationSource {
	case agentwire.DataSourceConnectionTestG2Synthetic:
		return Outcome{
			ConnectionTestID: grant.ConnectionTestID, Status: agentwire.DataSourceConnectionTestSucceeded,
			EvidenceCode: "SYNTHETIC_OK", VerificationSource: agentwire.DataSourceConnectionTestG2Synthetic,
			SysVerificationStatus: agentwire.DataSourceConnectionTestSysNotConfigured,
		}, true
	case agentwire.DataSourceConnectionTestAgentJDBC:
		var outcome Outcome
		if grant.Binding.OperationKind == "EXPORT_OBJECT_CATALOG" {
			outcome = w.JDBCRunner.(CatalogRunner).RunCatalog(ctx, grant)
		} else {
			outcome = w.JDBCRunner.RunConnectionTest(ctx, grant)
		}
		return outcome, validJDBCOutcome(grant, outcome)
	default:
		return Outcome{}, false
	}
}

func (w *Worker) now() time.Time {
	return w.Clock().UTC()
}

func (w *Worker) expired(grant agentwire.DataSourceConnectionTestGrant) bool {
	return !w.now().Before(grant.ExpiresAt)
}

func acknowledgement(bootID string, grant agentwire.DataSourceConnectionTestGrant, sentAt time.Time) agentwire.DataSourceConnectionTestLeaseAcknowledgement {
	return agentwire.DataSourceConnectionTestLeaseAcknowledgement{
		BootID: bootID, ConnectionTestID: grant.ConnectionTestID, LeaseID: grant.LeaseID,
		LeaseEpoch: grant.LeaseEpoch, BindingDigest: grant.BindingDigest, SentAt: sentAt,
	}
}

func completion(bootID string, grant agentwire.DataSourceConnectionTestGrant, outcome Outcome, sentAt time.Time) agentwire.DataSourceConnectionTestCompletion {
	return agentwire.DataSourceConnectionTestCompletion{
		BootID: bootID, ConnectionTestID: grant.ConnectionTestID, LeaseID: grant.LeaseID,
		LeaseEpoch: grant.LeaseEpoch, BindingDigest: grant.BindingDigest, Status: outcome.Status,
		EvidenceCode: outcome.EvidenceCode, VerificationSource: outcome.VerificationSource,
		SysVerificationStatus: outcome.SysVerificationStatus, SysEvidenceCode: outcome.SysEvidenceCode,
		CatalogObjects: outcome.CatalogObjects, CatalogGroups: outcome.CatalogGroups, CatalogTruncated: outcome.CatalogTruncated, SentAt: sentAt,
	}
}

func validJDBCOutcome(grant agentwire.DataSourceConnectionTestGrant, outcome Outcome) bool {
	if outcome.ConnectionTestID != grant.ConnectionTestID || outcome.VerificationSource != agentwire.DataSourceConnectionTestAgentJDBC {
		return false
	}
	// 可选的 sys 凭据验证结果必须匹配绑定冻结状态：配置了 sys 引用时必须给出受控终态，否则必须为 NOT_CONFIGURED。
	hasSys := grant.Binding.SysCredentialRevision > 0
	sysOutcomeValid := hasSys == (outcome.SysVerificationStatus != agentwire.DataSourceConnectionTestSysNotConfigured) &&
		outcome.SysVerificationStatus != "" && agentwire.ValidDataSourceConnectionTestSysOutcome(outcome.SysVerificationStatus, outcome.SysEvidenceCode)
	if !sysOutcomeValid {
		return false
	}
	if grant.Binding.OperationKind == "EXPORT_OBJECT_CATALOG" {
		if outcome.SysVerificationStatus != agentwire.DataSourceConnectionTestSysNotConfigured || (grant.Binding.CatalogObjectType == "DATABASE" && len(outcome.CatalogObjects) > 100) ||
			(grant.Binding.CatalogObjectType != "DATABASE" && outcome.CatalogTruncated) ||
			(outcome.Status != agentwire.DataSourceConnectionTestSucceeded && (len(outcome.CatalogObjects) != 0 || len(outcome.CatalogGroups) != 0 || outcome.CatalogTruncated)) ||
			(grant.Binding.CatalogObjectType == "ALL" && outcome.Status == agentwire.DataSourceConnectionTestSucceeded && (len(outcome.CatalogObjects) != 0 || outcome.CatalogTruncated || !catalogresult.ValidGroupsForMode(outcome.CatalogGroups, grant.Binding.CatalogCompatibilityMode))) ||
			(grant.Binding.CatalogObjectType != "ALL" && len(outcome.CatalogGroups) != 0) {
			return false
		}
		for _, name := range outcome.CatalogObjects {
			if !validOpaque(name, 256) || strings.ContainsAny(name, "*,") {
				return false
			}
		}
	} else if len(outcome.CatalogObjects) != 0 || len(outcome.CatalogGroups) != 0 || outcome.CatalogTruncated {
		return false
	}
	return (outcome.Status == agentwire.DataSourceConnectionTestSucceeded && outcome.EvidenceCode == "DATABASE_CONNECTED") ||
		(outcome.Status == agentwire.DataSourceConnectionTestFailed && outcome.EvidenceCode == "DATABASE_HOST_UNRESOLVABLE") ||
		(outcome.Status == agentwire.DataSourceConnectionTestFailed && outcome.EvidenceCode == "DATABASE_TCP_REFUSED") ||
		(outcome.Status == agentwire.DataSourceConnectionTestFailed && outcome.EvidenceCode == "DATABASE_TCP_TIMEOUT") ||
		(outcome.Status == agentwire.DataSourceConnectionTestFailed && outcome.EvidenceCode == "DATABASE_TCP_UNREACHABLE") ||
		(outcome.Status == agentwire.DataSourceConnectionTestFailed && outcome.EvidenceCode == "DATABASE_CONNECTION_FAILED") ||
		(outcome.Status == agentwire.DataSourceConnectionTestUnknown && outcome.EvidenceCode == "DATABASE_CONNECTION_UNAVAILABLE")
}

func validOpaque(value string, maximum int) bool {
	return value != "" && len(value) <= maximum && value == strings.TrimSpace(value) && !strings.ContainsRune(value, 0) && !strings.ContainsAny(value, "\r\n")
}

func validPathID(value string) bool {
	return validOpaque(value, 256) && !strings.ContainsAny(value, "/\\?#:")
}

func validSHA256Digest(value string) bool {
	if len(value) != 64 || value != strings.ToLower(value) {
		return false
	}
	for _, item := range value {
		if !(item >= 'a' && item <= 'f' || item >= '0' && item <= '9') {
			return false
		}
	}
	return true
}
