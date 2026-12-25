package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"ldp/internal/agentprotocol"
	"ldp/internal/nodefacts"
)

func loadAgentEnrollmentRuntimeConfiguration(ctx context.Context, tx *sql.Tx, nodeID string) (AgentEnrollmentRuntimeConfiguration, error) {
	var configuration AgentEnrollmentRuntimeConfiguration
	var allowedRootsJSON, managementState string
	err := tx.QueryRowContext(ctx, `
		SELECT platform, allowed_roots_json, tool_home, java_path, revision, management_state
		FROM execution_nodes
		WHERE node_id = ?
	`, nodeID).Scan(&configuration.Platform, &allowedRootsJSON, &configuration.ToolHome, &configuration.JavaPath, &configuration.Revision, &managementState)
	if errors.Is(err, sql.ErrNoRows) || managementState == "ARCHIVED" {
		return AgentEnrollmentRuntimeConfiguration{}, ErrEnrollmentRejected
	}
	if err != nil {
		return AgentEnrollmentRuntimeConfiguration{}, fmt.Errorf("read enrollment target node: %w", err)
	}
	if err := json.Unmarshal([]byte(allowedRootsJSON), &configuration.AllowedRoots); err != nil ||
		!ValidateExecutionNodeRuntimeConfiguration(configuration.Platform, configuration.AllowedRoots, configuration.ToolHome, configuration.JavaPath) {
		return AgentEnrollmentRuntimeConfiguration{}, ErrEnrollmentRejected
	}
	configuration.Digest = executionNodeRuntimeConfigurationDigest(configuration.Platform, configuration.ToolHome, configuration.JavaPath, configuration.AllowedRoots)
	if configuration.Digest == "" {
		return AgentEnrollmentRuntimeConfiguration{}, ErrEnrollmentRejected
	}
	return configuration, nil
}

// AuthenticateAgent 只校验机器凭据摘要与当前有效绑定，不接受浏览器身份或请求体声明替代。
func (s *Store) AuthenticateAgent(ctx context.Context, credentialDigest []byte) (AgentIdentity, error) {
	if s == nil || s.db == nil || len(credentialDigest) != sha256.Size {
		return AgentIdentity{}, ErrAgentAuthenticationFailed
	}
	return authenticateAgentDigest(ctx, s.db, credentialDigest)
}

func authenticateAgentDigest(ctx context.Context, queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, credentialDigest []byte) (AgentIdentity, error) {
	var identity AgentIdentity
	var storedDigest []byte
	err := queryer.QueryRowContext(ctx, `
        SELECT a.agent_id, a.node_id, a.protocol_version, a.credential_digest
        FROM agents AS a
        JOIN execution_nodes AS n ON n.node_id = a.node_id
        WHERE a.status = 'ACTIVE' AND n.management_state != 'ARCHIVED'
          AND a.credential_digest = ?
    `, credentialDigest).Scan(&identity.AgentID, &identity.NodeID, &identity.ProtocolVersion, &storedDigest)
	if errors.Is(err, sql.ErrNoRows) {
		return AgentIdentity{}, ErrAgentAuthenticationFailed
	}
	if err != nil {
		return AgentIdentity{}, fmt.Errorf("read agent identity: %w", err)
	}
	if subtle.ConstantTimeCompare(storedDigest, credentialDigest) != 1 {
		return AgentIdentity{}, ErrAgentAuthenticationFailed
	}
	return identity, nil
}

// RecordAgentHeartbeat 只更新当前 Agent 在线与环境事实，不产生环境检查成功或任务可执行结论。
// 服务端接收时间是在线状态的唯一权威时间，Agent 观测时间仅用于展示事实采样时刻。
func (s *Store) RecordAgentHeartbeat(ctx context.Context, input AgentHeartbeat) (int64, error) {
	if err := validateAgentHeartbeat(input); err != nil {
		return 0, err
	}
	factsJSON, err := encodeAgentEnvironmentFacts(input.Facts)
	if err != nil {
		return 0, err
	}
	requestDigest, err := agentHeartbeatRequestDigest(input, factsJSON)
	if err != nil {
		return 0, err
	}
	var factsRevision int64
	err = s.withWrite(ctx, func(tx *sql.Tx) error {
		var previousRequestID, previousRequestDigest, previousBootID, previousFactsJSON sql.NullString
		var previousCapacityTotal, previousCapacityUsed int
		readErr := tx.QueryRowContext(ctx, `
            SELECT facts_revision, last_heartbeat_request_id, last_heartbeat_request_digest,
                   boot_id, capacity_total, capacity_used, facts_json
            FROM agents
            WHERE agent_id = ? AND node_id = ? AND status = 'ACTIVE' AND protocol_version = ?
              AND EXISTS (
                  SELECT 1 FROM execution_nodes
                  WHERE execution_nodes.node_id = agents.node_id
                    AND execution_nodes.management_state != 'ARCHIVED'
              )
		`, input.AgentID, input.NodeID, input.ProtocolVersion).Scan(
			&factsRevision, &previousRequestID, &previousRequestDigest, &previousBootID,
			&previousCapacityTotal, &previousCapacityUsed, &previousFactsJSON,
		)
		if errors.Is(readErr, sql.ErrNoRows) {
			return ErrAgentHeartbeatRejected
		}
		if readErr != nil {
			return fmt.Errorf("read prior agent heartbeat: %w", readErr)
		}
		if previousRequestID.Valid && previousRequestID.String == input.RequestID {
			if previousRequestDigest.Valid && subtle.ConstantTimeCompare([]byte(previousRequestDigest.String), []byte(requestDigest)) == 1 {
				return nil
			}
			return ErrAgentHeartbeatConflict
		}
		bootChanged := previousBootID.Valid && previousBootID.String != input.BootID
		factsChanged := true
		var retainedInspection *nodefacts.RuntimeInspection
		if previousFactsJSON.Valid {
			previousFacts, decodeErr := decodeAgentEnvironmentFacts(previousFactsJSON.String)
			if decodeErr != nil {
				return fmt.Errorf("decode prior agent environment facts: %w", decodeErr)
			}
			factsChanged = !sameAgentEnvironmentFacts(previousFacts, input.Facts)
			if !bootChanged && !factsChanged {
				retainedInspection = previousFacts.RuntimeInspection
			}
		}
		factsRevisionIncrement := 0
		if !previousBootID.Valid || previousBootID.String != input.BootID ||
			factsChanged {
			factsRevisionIncrement = 1
		}
		// 检查回执与心跳属于独立事务；仅保存同一稳定事实的上次回执，请求摘要仍来自原始心跳。
		persistedFacts := input.Facts
		persistedFacts.RuntimeInspection = retainedInspection
		factsJSON, err := encodeAgentEnvironmentFacts(persistedFacts)
		if err != nil {
			return err
		}
		update, updateErr := tx.ExecContext(ctx, `
            UPDATE agents
            SET boot_id = ?, last_heartbeat_at = ?, capacity_total = 1, capacity_used = ?, execution_worker_limit = ?, execution_workers_active = ?,
                facts_json = ?, facts_revision = facts_revision + ?,
                last_heartbeat_request_id = ?, last_heartbeat_request_digest = ?
            WHERE agent_id = ? AND node_id = ? AND status = 'ACTIVE' AND protocol_version = ?
              AND EXISTS (
                  SELECT 1 FROM execution_nodes
                  WHERE execution_nodes.node_id = agents.node_id
                    AND execution_nodes.management_state != 'ARCHIVED'
              )
		`, input.BootID, utcText(input.ReceivedAt), min(1, input.CapacityUsed), input.CapacityTotal, input.CapacityUsed,
			factsJSON, factsRevisionIncrement, input.RequestID, requestDigest, input.AgentID, input.NodeID, input.ProtocolVersion)
		if updateErr != nil {
			return fmt.Errorf("record agent heartbeat: %w", updateErr)
		}
		count, updateErr := update.RowsAffected()
		if updateErr != nil {
			return fmt.Errorf("read agent heartbeat result: %w", updateErr)
		}
		if count != 1 {
			return ErrAgentHeartbeatRejected
		}
		if bootChanged {
			// 同一机器身份出现新启动标识时，旧进程与旧 Worker 是否仍受监管均不可证明。
			// 保留任务持久状态和租约，先附加核对标识，禁止页面把陈旧“运行中”误作可信执行。
			if err := markAgentRestartReconciliationRequiredTx(ctx, tx, input.AgentID, input.ReceivedAt, input.RequestID); err != nil {
				return err
			}
		}
		if updateErr := tx.QueryRowContext(ctx, `
            SELECT facts_revision FROM agents WHERE agent_id = ?
        `, input.AgentID).Scan(&factsRevision); updateErr != nil {
			return fmt.Errorf("read agent facts revision: %w", updateErr)
		}
		return nil
	})
	return factsRevision, err
}

// sameAgentEnvironmentFacts 只比较会改变固定运行时与冻结绑定含义的机器事实。
// 资源、活动执行和队列用于展示，其动态变化不能使已完成的环境检查或预检查失效。
func sameAgentEnvironmentFacts(left, right AgentEnvironmentFacts) bool {
	return left.OperatingSystem == right.OperatingSystem &&
		left.Architecture == right.Architecture &&
		left.AgentVersion == right.AgentVersion &&
		sameAgentStartedAt(left.StartedAt, right.StartedAt) &&
		sameRuntimeVersions(left.RuntimeVersions, right.RuntimeVersions) &&
		left.RuntimeConfigurationDigest == right.RuntimeConfigurationDigest
}

func sameAgentStartedAt(left, right *time.Time) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return left.Equal(*right)
}

func sameRuntimeVersions(left, right *nodefacts.RuntimeVersions) bool {
	// 安装版本属于稳定运行时事实；上传、执行序号与采样时间不参与检查失效判断。
	leftJSON, _ := json.Marshal(left)
	rightJSON, _ := json.Marshal(right)
	return bytes.Equal(leftJSON, rightJSON)
}

// agentHeartbeatRequestDigest 只从 Agent 主动上报的稳定字段计算摘要。
// 服务端接收时间不参与摘要，确保网络响应丢失后的同一请求重发不会推进环境事实版本。
func agentHeartbeatRequestDigest(input AgentHeartbeat, factsJSON string) (string, error) {
	payload, err := json.Marshal(struct {
		AgentID         string `json:"agentId"`
		NodeID          string `json:"nodeId"`
		ProtocolVersion string `json:"protocolVersion"`
		BootID          string `json:"bootId"`
		RequestID       string `json:"requestId"`
		ObservedAt      string `json:"observedAt"`
		CapacityTotal   int    `json:"capacityTotal"`
		CapacityUsed    int    `json:"capacityUsed"`
		FactsJSON       string `json:"factsJson"`
	}{
		AgentID: input.AgentID, NodeID: input.NodeID, ProtocolVersion: input.ProtocolVersion, BootID: input.BootID,
		RequestID: input.RequestID, ObservedAt: input.ObservedAt.UTC().Format(time.RFC3339Nano),
		CapacityTotal: input.CapacityTotal, CapacityUsed: input.CapacityUsed, FactsJSON: factsJSON,
	})
	if err != nil {
		return "", fmt.Errorf("encode agent heartbeat request digest: %w", err)
	}
	digest := sha256.Sum256(payload)
	return hex.EncodeToString(digest[:]), nil
}

// scanExecutionNode 统一解析 SQLite 中的声明配置与受认证 Agent 当前事实。
// Agent 事实解析失败时拒绝返回不完整投影，避免把损坏数据误显示为机器已关联或环境可用。
func scanExecutionNode(row interface{ Scan(...any) error }) (ExecutionNode, error) {
	var node ExecutionNode
	var allowedRootsJSON, createdAt, updatedAt string
	var environmentCheckRequestedAt, environmentCheckCompletedAt sql.NullString
	var agentID, protocolVersion, bootID, lastHeartbeatAt, factsJSON sql.NullString
	var factsRevision, capacityTotal, capacityUsed sql.NullInt64
	var inspectionAuthorized sql.NullBool
	var budgetPolicyJSON string
	if err := row.Scan(&node.NodeID, &node.DisplayName, &node.Platform, &node.ManagementState, &allowedRootsJSON, &node.ToolHome, &node.JavaPath,
		&node.EnvironmentCheck.CheckID, &node.EnvironmentCheck.Status, &node.EnvironmentCheck.Code,
		&node.EnvironmentCheck.FactsRevision, &environmentCheckRequestedAt, &environmentCheckCompletedAt,
		&node.Revision, &createdAt, &updatedAt,
		&agentID, &protocolVersion, &bootID, &lastHeartbeatAt,
		&factsRevision, &capacityTotal, &capacityUsed, &factsJSON, &budgetPolicyJSON, &inspectionAuthorized); err != nil {
		return ExecutionNode{}, err
	}
	if err := json.Unmarshal([]byte(budgetPolicyJSON), &node.BudgetPolicy); err != nil {
		return ExecutionNode{}, err
	}
	if err := json.Unmarshal([]byte(allowedRootsJSON), &node.AllowedRoots); err != nil {
		return ExecutionNode{}, fmt.Errorf("decode execution node roots: %w", err)
	}
	var err error
	node.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt)
	if err != nil {
		return ExecutionNode{}, fmt.Errorf("parse execution node creation time: %w", err)
	}
	node.UpdatedAt, err = time.Parse(time.RFC3339Nano, updatedAt)
	if err != nil {
		return ExecutionNode{}, fmt.Errorf("parse execution node update time: %w", err)
	}
	if environmentCheckRequestedAt.Valid {
		parsed, parseErr := time.Parse(time.RFC3339Nano, environmentCheckRequestedAt.String)
		if parseErr != nil {
			return ExecutionNode{}, fmt.Errorf("parse execution node environment check request time: %w", parseErr)
		}
		node.EnvironmentCheck.RequestedAt = &parsed
	}
	if environmentCheckCompletedAt.Valid {
		parsed, parseErr := time.Parse(time.RFC3339Nano, environmentCheckCompletedAt.String)
		if parseErr != nil {
			return ExecutionNode{}, fmt.Errorf("parse execution node environment check completion time: %w", parseErr)
		}
		node.EnvironmentCheck.CompletedAt = &parsed
	}
	if agentID.Valid {
		agent := &ExecutionNodeAgent{AgentID: agentID.String, ProtocolVersion: protocolVersion.String, BootID: bootID.String, EnvironmentInspectionAuthorized: inspectionAuthorized.Valid && inspectionAuthorized.Bool}
		if factsRevision.Valid {
			agent.FactsRevision = factsRevision.Int64
		}
		if capacityTotal.Valid {
			agent.CapacityTotal = int(capacityTotal.Int64)
		}
		if capacityUsed.Valid {
			agent.CapacityUsed = int(capacityUsed.Int64)
		}
		if lastHeartbeatAt.Valid {
			parsedHeartbeatAt, parseErr := time.Parse(time.RFC3339Nano, lastHeartbeatAt.String)
			if parseErr != nil {
				return ExecutionNode{}, fmt.Errorf("parse agent heartbeat time: %w", parseErr)
			}
			agent.LastHeartbeatAt = &parsedHeartbeatAt
		}
		if factsJSON.Valid {
			facts, parseErr := decodeAgentEnvironmentFacts(factsJSON.String)
			if parseErr != nil {
				return ExecutionNode{}, parseErr
			}
			agent.EnvironmentFacts = facts
		}
		node.Agent = agent
	}
	return node, nil
}

type persistedAgentEnvironmentFacts struct {
	Host                       *nodefacts.HostInventory        `json:"host,omitempty"`
	RuntimeInspection          *nodefacts.RuntimeInspection    `json:"runtimeInspection,omitempty"`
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
	CPUUsagePercent            *int                            `json:"cpuUsagePercent,omitempty"`
	MemoryUsagePercent         *int                            `json:"memoryUsagePercent,omitempty"`
	RuntimeConfigurationDigest string                          `json:"runtimeConfigurationDigest,omitempty"`
	DataRootUsages             []AgentDataRootUsage            `json:"dataRootUsages,omitempty"`
}

func encodeAgentEnvironmentFacts(facts AgentEnvironmentFacts) (string, error) {
	payload, err := json.Marshal(persistedAgentEnvironmentFacts{
		Host: facts.Host, RuntimeInspection: facts.RuntimeInspection,
		StartedAt: facts.StartedAt, RuntimeVersions: facts.RuntimeVersions,
		ExecutionObservation: facts.ExecutionObservation, LogQueue: facts.LogQueue,
		MemoryTotalBytes: facts.MemoryTotalBytes, MemoryAvailableBytes: facts.MemoryAvailableBytes,
		OperatingSystem: facts.OperatingSystem, Architecture: facts.Architecture, AgentVersion: facts.AgentVersion,
		ObservedAt: facts.ObservedAt.UTC().Format(time.RFC3339Nano), CPUUsagePercent: facts.CPUUsagePercent,
		MemoryUsagePercent: facts.MemoryUsagePercent, RuntimeConfigurationDigest: facts.RuntimeConfigurationDigest,
		DataRootUsages: append([]AgentDataRootUsage(nil), facts.DataRootUsages...),
	})
	if err != nil {
		return "", fmt.Errorf("encode agent environment facts: %w", err)
	}
	return string(payload), nil
}

func decodeAgentEnvironmentFacts(raw string) (AgentEnvironmentFacts, error) {
	var payload persistedAgentEnvironmentFacts
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return AgentEnvironmentFacts{}, fmt.Errorf("decode agent environment facts: %w", err)
	}
	observedAt, err := time.Parse(time.RFC3339Nano, payload.ObservedAt)
	if err != nil {
		return AgentEnvironmentFacts{}, fmt.Errorf("parse agent fact observation time: %w", err)
	}
	facts := AgentEnvironmentFacts{
		Host: payload.Host, RuntimeInspection: payload.RuntimeInspection,
		StartedAt: payload.StartedAt, RuntimeVersions: payload.RuntimeVersions,
		ExecutionObservation: payload.ExecutionObservation, LogQueue: payload.LogQueue,
		MemoryTotalBytes: payload.MemoryTotalBytes, MemoryAvailableBytes: payload.MemoryAvailableBytes,
		OperatingSystem: payload.OperatingSystem, Architecture: payload.Architecture, AgentVersion: payload.AgentVersion,
		ObservedAt: observedAt.UTC(), CPUUsagePercent: payload.CPUUsagePercent, MemoryUsagePercent: payload.MemoryUsagePercent,
		RuntimeConfigurationDigest: payload.RuntimeConfigurationDigest, DataRootUsages: append([]AgentDataRootUsage(nil), payload.DataRootUsages...),
	}
	if err := validateAgentEnvironmentFacts(facts); err != nil {
		return AgentEnvironmentFacts{}, fmt.Errorf("invalid stored agent environment facts: %w", err)
	}
	return facts, nil
}

func validateAgentHeartbeat(input AgentHeartbeat) error {
	if !validAgentOpaqueValue(input.AgentID, 256) || !validAgentOpaqueValue(input.NodeID, 256) || !validAgentOpaqueValue(input.BootID, 256) || !validAgentOpaqueValue(input.RequestID, 256) || !validAgentProtocolVersion(input.ProtocolVersion) || input.ObservedAt.IsZero() || input.ReceivedAt.IsZero() || input.CapacityTotal < 0 || input.CapacityTotal > 1024 || input.CapacityUsed < 0 || input.CapacityUsed > input.CapacityTotal {
		return errors.New("agent heartbeat is invalid")
	}
	if !input.Facts.ObservedAt.Equal(input.ObservedAt) {
		return errors.New("agent heartbeat fact time does not match observation time")
	}
	return validateAgentEnvironmentFacts(input.Facts)
}

func validateAgentEnvironmentFacts(facts AgentEnvironmentFacts) error {
	if nodefacts.ValidateHost(facts.Host) != nil || nodefacts.ValidateInspection(facts.RuntimeInspection) != nil {
		return errors.New("agent node diagnostic facts are invalid")
	}
	if err := nodefacts.Validate(facts.StartedAt, facts.ObservedAt, facts.RuntimeVersions, facts.ExecutionObservation, facts.LogQueue); err != nil {
		return err
	}
	if facts.MemoryTotalBytes > 1<<53-1 || facts.MemoryAvailableBytes > facts.MemoryTotalBytes {
		return errors.New("agent physical memory facts are invalid")
	}
	if !oneOf(facts.OperatingSystem, "WINDOWS", "LINUX") || !oneOf(facts.Architecture, "AMD64", "ARM64") || !validAgentOpaqueValue(facts.AgentVersion, 128) || facts.ObservedAt.IsZero() {
		return errors.New("agent environment facts are invalid")
	}
	for _, percentage := range []*int{facts.CPUUsagePercent, facts.MemoryUsagePercent} {
		if percentage != nil && (*percentage < 0 || *percentage > 100) {
			return errors.New("agent resource percentage is invalid")
		}
	}
	if facts.RuntimeConfigurationDigest != "" && !isSHA256(facts.RuntimeConfigurationDigest) {
		return errors.New("agent runtime configuration digest is invalid")
	}
	if len(facts.DataRootUsages) > 32 {
		return errors.New("agent data root usages exceed limit")
	}
	seenRoots := make(map[string]struct{}, len(facts.DataRootUsages))
	for _, usage := range facts.DataRootUsages {
		if !isSHA256(usage.RootDigest) || usage.AvailableBytes > usage.TotalBytes {
			return errors.New("agent data root usage is invalid")
		}
		if _, exists := seenRoots[usage.RootDigest]; exists {
			return errors.New("agent data root usage is duplicated")
		}
		seenRoots[usage.RootDigest] = struct{}{}
	}
	return nil
}

// ExecutionNodeRuntimeConfigurationDigest 对注册页面声明的本机配置生成稳定摘要。
// 摘要只用于关联后配置漂移检测和空间采样映射，不替代 Agent 对真实路径的本机核验。
func ExecutionNodeRuntimeConfigurationDigest(node ExecutionNode) string {
	return executionNodeRuntimeConfigurationDigest(node.Platform, node.ToolHome, node.JavaPath, node.AllowedRoots)
}

func executionNodeRuntimeConfigurationDigest(platform, toolHome, javaPath string, allowedRoots []string) string {
	return (agentprotocol.RuntimeConfiguration{Platform: platform, ToolHome: toolHome, JavaPath: javaPath, AllowedRoots: allowedRoots}).ContentDigest()
}

func validAgentProtocolVersion(value string) bool {
	return validAgentOpaqueValue(value, 64)
}

func validAgentOpaqueValue(value string, maximum int) bool {
	return value != "" && len(value) <= maximum && value == strings.TrimSpace(value) && !strings.ContainsRune(value, '\x00') && !strings.ContainsAny(value, "\r\n")
}
