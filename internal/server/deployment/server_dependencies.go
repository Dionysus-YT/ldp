package deployment

import (
	"context"
	"errors"
	"fmt"
	"time"

	"ldp/internal/commandgen"
	"ldp/internal/credential"
	"ldp/internal/logstream"
	"ldp/internal/server/auditquery"
	"ldp/internal/server/httpapi"
	"ldp/internal/server/logquery"
	"ldp/internal/server/schedulingpolicy"
	"ldp/internal/server/store"
)

// CredentialKeyID 是现有凭据密文引用的服务端根密钥标识。
const CredentialKeyID = "ldp-root-v1"

// ServerDependencies 装配正式服务端的浏览器会话、仓储授权、机器协议和持久日志。
func ServerDependencies(database *store.Store, keyring *credential.Keyring, browser *Browser, settings Settings, logDirectory string) (httpapi.Dependencies, error) {
	if database == nil || keyring == nil || browser == nil {
		return httpapi.Dependencies{}, errors.New("服务端存储、根密钥与浏览器会话必须就绪")
	}
	generator, err := commandgen.NewDefault()
	if err != nil {
		return httpapi.Dependencies{}, fmt.Errorf("加载导出命令生成器: %w", err)
	}
	// 泛化能力生成器加载失败同样阻止启动，避免 EX-I2 能力在缺少确定性命令规则时继续处理。
	generalizedGenerator, err := commandgen.NewGeneralized()
	if err != nil {
		return httpapi.Dependencies{}, fmt.Errorf("加载泛化导出命令生成器: %w", err)
	}
	normalImportGenerator, err := commandgen.NewNormalImport()
	if err != nil {
		return httpapi.Dependencies{}, fmt.Errorf("加载普通导入命令生成器: %w", err)
	}
	directLoadGenerator, err := commandgen.NewDirectLoad()
	if err != nil {
		return httpapi.Dependencies{}, fmt.Errorf("加载旁路导入命令生成器: %w", err)
	}
	persistentLogs, err := logstream.NewPersistentStore(logDirectory, database)
	if err != nil {
		return httpapi.Dependencies{}, fmt.Errorf("初始化日志段存储: %w", err)
	}
	if err := persistentLogs.Recover(context.Background()); err != nil {
		return httpapi.Dependencies{}, fmt.Errorf("恢复已登记日志段: %w", err)
	}
	logQuery, err := logquery.New(database, persistentLogs)
	if err != nil {
		return httpapi.Dependencies{}, fmt.Errorf("初始化日志中心任务查询: %w", err)
	}
	auditQuery, err := auditquery.New(database)
	if err != nil {
		return httpapi.Dependencies{}, fmt.Errorf("初始化日志中心审计查询: %w", err)
	}

	return httpapi.Dependencies{
		Identity: browser, Authorizer: database, Roles: database, AccessControl: database, CSRF: browser,
		DataSources: database, Creator: database, StateChanger: database, Deleter: database,
		ConnectionTests: database, Updater: database, CredentialRefs: database, StorageCredentials: database,
		Drafts: database, Prechecks: database, Tasks: database, Overview: database, Executions: database, Templates: database,
		PersistentLogs: persistentLogs, LogQuery: logQuery, AuditQuery: auditQuery,
		Nodes: executionNodeReader{database: database}, NodeManagement: database, NodeEnvironment: database,
		NodeDeleter: database, NodeCandidates: database,
		AgentProtocol: database, AgentEnvironmentChecks: database, AgentPrechecks: database, PrecheckSecrets: database,
		AgentConnectionTests: database, ConnectionTestSecrets: database,
		SchedulingPolicy: database, SchedulingTiming: database, SchedulingCandidates: database,
		Generator: generator, GeneralizedGenerator: generalizedGenerator,
		DirectLoadDrafts: database, DirectLoadGenerator: directLoadGenerator,
		NormalImportDrafts: database, NormalImportGenerator: normalImportGenerator,
		PrecheckTTL:  2 * time.Minute,
		HeartbeatTTL: schedulingpolicy.DefaultHeartbeatTimeout, ConnectionTestTTL: 2 * time.Minute,
		Encryptor: keyring, Decryptor: keyring, CredentialKeyID: CredentialKeyID,
	}, nil
}

// executionNodeReader 仅将已持久化的受认证 Agent 事实转换为命令生成所需投影。
// 节点声明、禁用状态或无 Agent 心跳都不能伪造成可生成导出草稿的节点事实。
type executionNodeReader struct {
	database *store.Store
}

func (reader executionNodeReader) GetExecutionNodeFact(ctx context.Context, nodeID string) (httpapi.ExecutionNodeFact, error) {
	node, err := reader.database.GetExecutionNode(ctx, nodeID)
	if err != nil {
		return httpapi.ExecutionNodeFact{}, err
	}
	if node.ManagementState != "ENABLED" || node.Agent == nil || node.Agent.FactsRevision < 1 {
		return httpapi.ExecutionNodeFact{}, errors.New("execution node has no eligible agent facts")
	}
	platform, err := exportPlatform(node.Platform)
	if err != nil {
		return httpapi.ExecutionNodeFact{}, err
	}
	return httpapi.ExecutionNodeFact{
		NodeID:        node.NodeID,
		Platform:      platform,
		FactsVersion:  fmt.Sprintf("node-facts-rev-%d", node.Agent.FactsRevision),
		FactsRevision: node.Agent.FactsRevision,
	}, nil
}

// exportPlatform 将已校验的节点平台映射到命令生成器支持的固定目标集合。
func exportPlatform(value string) (commandgen.Platform, error) {
	switch value {
	case "WINDOWS_AMD64":
		return commandgen.PlatformWindowsAMD64, nil
	case "LINUX_AMD64":
		return commandgen.PlatformLinuxAMD64, nil
	case "LINUX_ARM64":
		return commandgen.PlatformLinuxARM64, nil
	default:
		return "", fmt.Errorf("unsupported execution node platform")
	}
}
