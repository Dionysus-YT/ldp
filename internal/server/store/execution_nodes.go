package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"ldp/internal/nodefacts"
	"ldp/internal/outputpath"
)

// ListExecutionNodeSummaries 仅返回当前启用节点的最小安全投影。
// 节点对象授权由服务端逐项执行，仓储层不拥有浏览器身份或权限范围。
func (s *Store) ListExecutionNodeSummaries(ctx context.Context) ([]ExecutionNodeSummary, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("SQLite store is nil")
	}
	rows, err := s.db.QueryContext(ctx, `
        SELECT node_id, display_name, platform
        FROM execution_nodes
        WHERE management_state = 'ENABLED'
        ORDER BY normalized_name ASC
    `)
	if err != nil {
		return nil, fmt.Errorf("list execution node summaries: %w", err)
	}
	defer rows.Close()
	var summaries []ExecutionNodeSummary
	for rows.Next() {
		var summary ExecutionNodeSummary
		if err := rows.Scan(&summary.NodeID, &summary.DisplayName, &summary.Platform); err != nil {
			return nil, fmt.Errorf("scan execution node summary: %w", err)
		}
		summaries = append(summaries, summary)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate execution node summaries: %w", err)
	}
	return summaries, nil
}

// ListExecutionNodes 返回未归档节点的受控配置、当前 Agent 与已上报环境事实。
// 调用方仍须完成对象授权，接收任务资格由节点模块统一投影，不能仅从静态配置推定。
func (s *Store) ListExecutionNodes(ctx context.Context) ([]ExecutionNode, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("SQLite store is nil")
	}
	return listExecutionNodes(ctx, s.db)
}

// listExecutionNodes 让首页与节点管理复用相同事实读取，并可绑定首页只读事务。
func listExecutionNodes(ctx context.Context, reader sqlQueryReader) ([]ExecutionNode, error) {
	return queryExecutionNodes(ctx, reader, nil)
}

// queryExecutionNodes 的可选范围只来自服务端授权结果，不能由浏览器自行指定。
func queryExecutionNodes(ctx context.Context, reader sqlQueryReader, nodeIDs *[]string) ([]ExecutionNode, error) {
	filter := ""
	args := []any{}
	if nodeIDs != nil {
		encoded, err := json.Marshal(*nodeIDs)
		if err != nil {
			return nil, err
		}
		filter = " AND n.node_id IN (SELECT value FROM json_each(?))"
		args = append(args, string(encoded))
	}
	rows, err := reader.QueryContext(ctx, `
		SELECT n.node_id, n.display_name, n.platform, n.management_state, n.allowed_roots_json, n.tool_home, n.java_path,
		       COALESCE(n.environment_check_id, ''), n.environment_check_status, COALESCE(n.environment_check_code, ''),
		       COALESCE(n.environment_check_facts_revision, 0), n.environment_check_requested_at, n.environment_check_completed_at,
		       n.revision, n.created_at, n.updated_at,
		       a.agent_id, a.protocol_version, a.boot_id, a.last_heartbeat_at,
		       a.facts_revision, a.execution_worker_limit, MAX(a.execution_workers_active,a.capacity_used), a.facts_json, n.execution_budget_policy_json, a.environment_inspection_authorized
		FROM execution_nodes AS n
		LEFT JOIN agents AS a ON a.node_id = n.node_id AND a.status = 'ACTIVE'
		WHERE n.management_state != 'ARCHIVED'`+filter+`
		ORDER BY n.normalized_name ASC
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("list execution nodes: %w", err)
	}
	defer rows.Close()
	nodes := make([]ExecutionNode, 0)
	for rows.Next() {
		node, err := scanExecutionNode(rows)
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, node)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate execution nodes: %w", err)
	}
	return nodes, nil
}

// GetExecutionNode 返回单个未归档节点的受控配置投影。
// 调用方仍必须在读取前完成对象范围校验，仓储层不拥有浏览器身份。
func (s *Store) GetExecutionNode(ctx context.Context, nodeID string) (ExecutionNode, error) {
	if s == nil || s.db == nil {
		return ExecutionNode{}, errors.New("SQLite store is nil")
	}
	node, err := scanExecutionNode(s.db.QueryRowContext(ctx, `
		SELECT n.node_id, n.display_name, n.platform, n.management_state, n.allowed_roots_json, n.tool_home, n.java_path,
		       COALESCE(n.environment_check_id, ''), n.environment_check_status, COALESCE(n.environment_check_code, ''),
		       COALESCE(n.environment_check_facts_revision, 0), n.environment_check_requested_at, n.environment_check_completed_at,
		       n.revision, n.created_at, n.updated_at,
		       a.agent_id, a.protocol_version, a.boot_id, a.last_heartbeat_at,
		       a.facts_revision, a.execution_worker_limit, MAX(a.execution_workers_active,a.capacity_used), a.facts_json, n.execution_budget_policy_json, a.environment_inspection_authorized
		FROM execution_nodes AS n
		LEFT JOIN agents AS a ON a.node_id = n.node_id AND a.status = 'ACTIVE'
		WHERE n.node_id = ? AND n.management_state != 'ARCHIVED'
	`, nodeID))
	if errors.Is(err, sql.ErrNoRows) {
		return ExecutionNode{}, ErrExecutionNodeNotFound
	}
	if err != nil {
		return ExecutionNode{}, fmt.Errorf("get execution node: %w", err)
	}
	return node, nil
}

// CreateExecutionNode 原子写入默认禁用的节点、审计和幂等结果。
// 新节点没有 Agent 关联或环境事实时绝不能写成已启用，防止浏览器配置绕过节点准入。
func (s *Store) CreateExecutionNode(ctx context.Context, input ExecutionNodeCreate) (ExecutionNodeCreateResult, error) {
	if err := validateExecutionNodeCreate(input); err != nil {
		return ExecutionNodeCreateResult{}, err
	}
	allowedRootsJSON, err := json.Marshal(input.AllowedRoots)
	if err != nil {
		return ExecutionNodeCreateResult{}, fmt.Errorf("encode execution node roots: %w", err)
	}
	result := ExecutionNodeCreateResult{NodeID: input.NodeID}
	budgetPolicy, err := encodeBudgetPolicy(input.BudgetPolicy)
	if err != nil {
		return ExecutionNodeCreateResult{}, err
	}
	err = s.withWrite(ctx, func(tx *sql.Tx) error {
		var existingDigest, existingID string
		err := tx.QueryRowContext(ctx, `
            SELECT request_digest, COALESCE(resource_id, '')
            FROM request_idempotency
            WHERE subject_id = ? AND operation = 'CREATE_EXECUTION_NODE' AND idempotency_key = ?
        `, input.CreatorSubjectID, input.IdempotencyKey).Scan(&existingDigest, &existingID)
		if err == nil {
			if existingDigest != input.RequestDigest {
				return ErrIdempotencyConflict
			}
			result.NodeID, result.Replayed = existingID, true
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read execution node idempotency: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
            INSERT INTO execution_nodes(
                node_id, display_name, normalized_name, platform, management_state,
				allowed_roots_json, tool_home, java_path, tool_config_ref, revision, created_by, created_at, updated_at, execution_budget_policy_json
            ) VALUES (?, ?, ?, ?, 'DISABLED', ?, ?, ?, NULL, 1, ?, ?, ?, ?)
		`, input.NodeID, input.DisplayName, input.NormalizedName, input.Platform, string(allowedRootsJSON), input.ToolHome, input.JavaPath,
			input.CreatorSubjectID, utcText(input.CreatedAt), utcText(input.CreatedAt), budgetPolicy); err != nil {
			if isExecutionNodeNameConstraint(err) {
				return ErrExecutionNodeNameUnavailable
			}
			return fmt.Errorf("insert execution node: %w", err)
		}
		if input.AdmissionID != "" {
			if err := approveAdmission(ctx, tx, input); err != nil {
				return err
			}
		}
		if err := grantCreatedObjectScopes(ctx, tx, input.CreatorSubjectID, "NODE", input.NodeID, input.CreatedAt); err != nil {
			return err
		}
		if err := insertAudit(ctx, tx, "SUBJECT", input.CreatorSubjectID, "EXECUTION_NODE_CREATED", "EXECUTION_NODE", input.NodeID, "SUCCEEDED", input.RequestID, input.CreatedAt); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
            INSERT INTO request_idempotency(
                subject_id, operation, idempotency_key, request_digest, result_status,
                resource_kind, resource_id, response_json, created_at, expires_at
            ) VALUES (?, 'CREATE_EXECUTION_NODE', ?, ?, 201, 'EXECUTION_NODE', ?, '{}', ?, ?)
        `, input.CreatorSubjectID, input.IdempotencyKey, input.RequestDigest, input.NodeID,
			utcText(input.CreatedAt), utcText(input.CreatedAt.Add(24*time.Hour))); err != nil {
			return fmt.Errorf("write execution node idempotency: %w", err)
		}
		return nil
	})
	return result, err
}

// UpdateExecutionNode 只更新管理员声明的节点配置与审计事实。
// 保存配置会使先前固定环境结论失效；保留管理意图，待 Agent 同步并重新取证后恢复接收资格。
func (s *Store) UpdateExecutionNode(ctx context.Context, input ExecutionNodeUpdate) (int64, error) {
	if err := validateExecutionNodeUpdate(input); err != nil {
		return 0, err
	}
	allowedRootsJSON, err := json.Marshal(input.AllowedRoots)
	if err != nil {
		return 0, fmt.Errorf("encode execution node roots: %w", err)
	}
	var revision int64
	var budgetPolicy any
	if input.BudgetPolicy != nil {
		encoded, err := encodeBudgetPolicy(input.BudgetPolicy)
		if err != nil {
			return 0, err
		}
		budgetPolicy = encoded
	}
	err = s.withWrite(ctx, func(tx *sql.Tx) error {
		update, err := tx.ExecContext(ctx, `
            UPDATE execution_nodes
			SET display_name = ?, normalized_name = ?, platform = ?, allowed_roots_json = ?, tool_home = ?, java_path = ?, execution_budget_policy_json = COALESCE(?, execution_budget_policy_json),
                environment_check_id = NULL, environment_check_status = 'NOT_CHECKED',
                environment_check_code = NULL, environment_check_facts_revision = NULL,
                environment_check_requested_at = NULL, environment_check_completed_at = NULL,
                revision = revision + 1, updated_at = ?
            WHERE node_id = ? AND management_state != 'ARCHIVED' AND revision = ? AND NOT EXISTS(SELECT 1 FROM agent_admissions a WHERE a.node_id=execution_nodes.node_id AND a.status='APPROVED' AND a.platform<>?)
		`, input.DisplayName, input.NormalizedName, input.Platform, string(allowedRootsJSON), input.ToolHome, input.JavaPath, budgetPolicy,
			utcText(input.UpdatedAt), input.NodeID, input.ExpectedRevision, input.Platform)
		if err != nil {
			if isExecutionNodeNameConstraint(err) {
				return ErrExecutionNodeNameUnavailable
			}
			return fmt.Errorf("update execution node: %w", err)
		}
		affected, err := update.RowsAffected()
		if err != nil {
			return fmt.Errorf("read execution node update result: %w", err)
		}
		if affected != 1 {
			var exists int
			if err := tx.QueryRowContext(ctx, `SELECT 1 FROM execution_nodes WHERE node_id = ? AND management_state != 'ARCHIVED'`, input.NodeID).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
				return ErrExecutionNodeNotFound
			} else if err != nil {
				return fmt.Errorf("read execution node update target: %w", err)
			}
			return ErrRevisionConflict
		}
		if err := insertAudit(ctx, tx, "SUBJECT", input.ActorSubjectID, "EXECUTION_NODE_UPDATED", "EXECUTION_NODE", input.NodeID, "SUCCEEDED", input.RequestID, input.UpdatedAt); err != nil {
			return err
		}
		revision = input.ExpectedRevision + 1
		return nil
	})
	return revision, err
}

// RequestExecutionNodeEnvironmentCheck 创建一条由当前 Agent 主动领取的固定本机运行时检查。
// 它不会把路径、命令、工具配置或 Agent 身份从浏览器传入节点侧。
// 人工请求原子绑定当前机器事实，避免同版本领取心跳将其替换为无版本查询授权的自动检查。
func (s *Store) RequestExecutionNodeEnvironmentCheck(ctx context.Context, input ExecutionNodeEnvironmentCheckRequest) (ExecutionNodeEnvironmentCheckRequestResult, error) {
	if err := validateExecutionNodeEnvironmentCheckRequest(input); err != nil {
		return ExecutionNodeEnvironmentCheckRequestResult{}, err
	}
	result := ExecutionNodeEnvironmentCheckRequestResult{CheckID: input.CheckID}
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		update, err := tx.ExecContext(ctx, `
			UPDATE execution_nodes
			SET environment_check_id = ?, environment_check_status = 'PENDING',
				environment_check_code = NULL,
				environment_check_facts_revision = (SELECT a.facts_revision FROM agents a WHERE a.node_id = execution_nodes.node_id AND a.status = 'ACTIVE'),
				environment_check_requested_at = ?, environment_check_completed_at = NULL,
				revision = revision + 1, updated_at = ?
			WHERE node_id = ? AND management_state != 'ARCHIVED' AND revision = ?
		`, input.CheckID, utcText(input.RequestedAt), utcText(input.RequestedAt), input.NodeID, input.ExpectedRevision)
		if err != nil {
			return fmt.Errorf("request execution node environment check: %w", err)
		}
		affected, err := update.RowsAffected()
		if err != nil {
			return fmt.Errorf("read execution node environment check result: %w", err)
		}
		if affected != 1 {
			var exists int
			if err := tx.QueryRowContext(ctx, `SELECT 1 FROM execution_nodes WHERE node_id = ? AND management_state != 'ARCHIVED'`, input.NodeID).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
				return ErrExecutionNodeNotFound
			} else if err != nil {
				return fmt.Errorf("read execution node environment check target: %w", err)
			}
			return ErrRevisionConflict
		}
		// 授权随当前 ACTIVE 机器身份保存；主体失效、身份不存在或事务失败均不能留下半份授权。
		if input.VersionProbeAllowed {
			granted, err := tx.ExecContext(ctx, `UPDATE agents SET environment_inspection_authorized=1
				WHERE node_id=? AND status='ACTIVE' AND EXISTS(SELECT 1 FROM auth_subjects WHERE subject_id=? AND account_status='ACTIVE')`, input.NodeID, input.ActorSubjectID)
			if err != nil {
				return err
			}
			if count, err := granted.RowsAffected(); err != nil || count != 1 {
				return ErrExecutionNodeEnvironmentCheckRequired
			}
		}
		var probeAllowed bool
		var agentID string
		if err := tx.QueryRowContext(ctx, `SELECT agent_id, environment_inspection_authorized FROM agents WHERE node_id=? AND status='ACTIVE'`, input.NodeID).Scan(&agentID, &probeAllowed); err != nil {
			return ErrExecutionNodeEnvironmentCheckRequired
		}
		if err := insertNodeCheckRequestAudit(ctx, tx, input, agentID, probeAllowed); err != nil {
			return err
		}
		result.Revision = input.ExpectedRevision + 1
		return nil
	})
	return result, err
}

// EnsureCurrentExecutionNodeEnvironmentCheck 在 Agent 启动标识或固定运行时事实变化后自动续接检查。
// 此路径仅重置环境结论，故意不更改管理启用状态；首次启用仍需管理员在检查通过后显式确认。
func (s *Store) EnsureCurrentExecutionNodeEnvironmentCheck(ctx context.Context, input ExecutionNodeEnvironmentCheckRefresh) (bool, error) {
	if err := validateExecutionNodeEnvironmentCheckRefresh(input); err != nil {
		return false, err
	}
	queued := false
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		update, err := tx.ExecContext(ctx, `
			UPDATE execution_nodes
			SET environment_check_id = ?, environment_check_status = 'PENDING', environment_check_code = NULL,
				environment_check_facts_revision = ?, environment_check_requested_at = ?, environment_check_completed_at = NULL,
				revision = revision + 1, updated_at = ?
			WHERE node_id = ? AND management_state != 'ARCHIVED'
			  AND COALESCE(environment_check_facts_revision, 0) != ?
			  AND EXISTS (
				SELECT 1 FROM agents
				WHERE agents.agent_id = ? AND agents.node_id = execution_nodes.node_id
				  AND agents.status = 'ACTIVE' AND agents.facts_revision = ?
			  )
		`, input.CheckID, input.FactsRevision, utcText(input.RequestedAt), utcText(input.RequestedAt),
			input.NodeID, input.FactsRevision, input.AgentID, input.FactsRevision)
		if err != nil {
			return fmt.Errorf("refresh execution node environment check: %w", err)
		}
		affected, err := update.RowsAffected()
		if err != nil {
			return fmt.Errorf("read execution node environment refresh result: %w", err)
		}
		if affected == 0 {
			return nil
		}
		var probeAllowed bool
		if err := tx.QueryRowContext(ctx, `SELECT environment_inspection_authorized FROM agents WHERE agent_id=? AND node_id=? AND status='ACTIVE'`, input.AgentID, input.NodeID).Scan(&probeAllowed); err != nil {
			return err
		}
		if err := insertNodeCheckRefreshAudit(ctx, tx, input, probeAllowed); err != nil {
			return err
		}
		queued = true
		return nil
	})
	return queued, err
}

// GetPendingExecutionNodeEnvironmentCheck 只向当前已关联的受认证 Agent 返回本节点待处理检查标识。
// 返回值不能表达路径、命令、秘密或可变检查项，Agent 必须使用本机固定实现完成核验。
func (s *Store) GetPendingExecutionNodeEnvironmentCheck(ctx context.Context, agentID, nodeID string) (PendingExecutionNodeEnvironmentCheck, bool, error) {
	if !validAgentOpaqueValue(agentID, 256) || !validAgentOpaqueValue(nodeID, 256) {
		return PendingExecutionNodeEnvironmentCheck{}, false, errors.New("execution node environment check identity is invalid")
	}
	var checkID string
	var versionProbeAllowed bool
	err := s.db.QueryRowContext(ctx, `
		SELECT n.environment_check_id, a.environment_inspection_authorized=1 AND EXISTS (
			SELECT 1 FROM audit_events request
			WHERE request.object_type='EXECUTION_NODE' AND request.object_id=n.node_id AND request.result='SUCCEEDED'
			AND request.action IN ('EXECUTION_NODE_ENVIRONMENT_CHECK_REQUESTED','EXECUTION_NODE_ENVIRONMENT_CHECK_REQUEUED')
			AND json_extract(request.safe_diff_json,'$.checkId')=n.environment_check_id
			AND json_extract(request.safe_diff_json,'$.agentId')=a.agent_id
			AND json_extract(request.safe_diff_json,'$.versionProbeAllowed')=1)
		FROM execution_nodes AS n
		JOIN agents AS a ON a.node_id = n.node_id AND a.agent_id = ? AND a.status = 'ACTIVE'
		WHERE n.node_id = ? AND n.management_state != 'ARCHIVED'
		  AND n.environment_check_status = 'PENDING' AND n.environment_check_id IS NOT NULL
	`, agentID, nodeID).Scan(&checkID, &versionProbeAllowed)
	if errors.Is(err, sql.ErrNoRows) {
		return PendingExecutionNodeEnvironmentCheck{}, false, nil
	}
	if err != nil {
		return PendingExecutionNodeEnvironmentCheck{}, false, fmt.Errorf("get pending execution node environment check: %w", err)
	}
	return PendingExecutionNodeEnvironmentCheck{CheckID: checkID, VersionProbeAllowed: versionProbeAllowed}, true, nil
}

// CompleteExecutionNodeEnvironmentCheck 只接受当前 Agent 对唯一固定运行时检查的稳定安全结论。
// Agent 机器事实版本变化或节点检查被重新发起时，旧回执不会覆盖当前节点状态。
func (s *Store) CompleteExecutionNodeEnvironmentCheck(ctx context.Context, input AgentExecutionNodeEnvironmentCheckCompletion) error {
	if nodefacts.ValidateInspection(input.Inspection) != nil {
		return errors.New("node inspection payload is invalid")
	}
	if err := validateAgentExecutionNodeEnvironmentCheckCompletion(input); err != nil {
		return err
	}
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		var currentStatus, currentCode string
		var currentRevision int64
		readErr := tx.QueryRowContext(ctx, `
			SELECT n.environment_check_status, COALESCE(n.environment_check_code, ''), COALESCE(n.environment_check_facts_revision, 0)
			FROM execution_nodes AS n
			JOIN agents AS a ON a.node_id = n.node_id AND a.agent_id = ? AND a.status = 'ACTIVE'
			WHERE n.node_id = ? AND n.environment_check_id = ? AND n.management_state != 'ARCHIVED'
		`, input.AgentID, input.NodeID, input.CheckID).Scan(&currentStatus, &currentCode, &currentRevision)
		if errors.Is(readErr, sql.ErrNoRows) {
			return ErrExecutionNodeEnvironmentCheckRequired
		}
		if readErr != nil {
			return fmt.Errorf("read execution node environment check completion: %w", readErr)
		}
		// 已绑定检查不能在机器事实漂移后换用新版本回执；新检查独立核对当前机器授权和审计快照。
		if currentRevision > 0 && currentRevision != input.FactsRevision {
			return ErrExecutionNodeEnvironmentCheckRequired
		}
		var rawFacts sql.NullString
		var probeAllowed bool
		if err := tx.QueryRowContext(ctx, `SELECT facts_json, environment_inspection_authorized=1 AND EXISTS(SELECT 1 FROM audit_events request
			WHERE request.object_type='EXECUTION_NODE' AND request.object_id=? AND request.result='SUCCEEDED'
			AND request.action IN ('EXECUTION_NODE_ENVIRONMENT_CHECK_REQUESTED','EXECUTION_NODE_ENVIRONMENT_CHECK_REQUEUED')
			AND json_extract(request.safe_diff_json,'$.checkId')=? AND json_extract(request.safe_diff_json,'$.agentId')=?
			AND json_extract(request.safe_diff_json,'$.versionProbeAllowed')=1)
			FROM agents WHERE agent_id=? AND node_id=? AND status='ACTIVE' AND facts_revision=?`, input.NodeID, input.CheckID, input.AgentID, input.AgentID, input.NodeID, input.FactsRevision).Scan(&rawFacts, &probeAllowed); err != nil {
			return ErrExecutionNodeEnvironmentCheckRequired
		}
		var currentFacts AgentEnvironmentFacts
		if rawFacts.Valid {
			var err error
			currentFacts, err = decodeAgentEnvironmentFacts(rawFacts.String)
			if err != nil {
				return err
			}
		}
		if input.Inspection != nil {
			status, code := nodefacts.InspectionResult(input.Inspection)
			if input.Inspection.CheckID != input.CheckID || input.Inspection.RuntimeConfigurationDigest != currentFacts.RuntimeConfigurationDigest || input.Inspection.VersionProbeAllowed != probeAllowed || status != input.Status || code != input.Code {
				return ErrExecutionNodeEnvironmentCheckRequired
			}
		} else if input.Status == "PASSED" {
			// 旧版仅布局回执不能在未取得完整版本证据时形成通过结论。
			return ErrExecutionNodeEnvironmentCheckRequired
		}
		if currentStatus == input.Status && currentCode == input.Code && currentRevision == input.FactsRevision {
			if input.Inspection != nil {
				left, _ := json.Marshal(currentFacts.RuntimeInspection)
				right, _ := json.Marshal(input.Inspection)
				if !bytes.Equal(left, right) {
					return ErrExecutionNodeEnvironmentCheckRequired
				}
			}
			return nil
		}
		if currentStatus != "PENDING" {
			return ErrExecutionNodeEnvironmentCheckRequired
		}
		update, err := tx.ExecContext(ctx, `
			UPDATE execution_nodes
			SET environment_check_status = ?, environment_check_code = ?, environment_check_facts_revision = ?,
				environment_check_completed_at = ?, revision = revision + 1, updated_at = ?
			WHERE node_id = ? AND environment_check_id = ? AND environment_check_status = 'PENDING'
			  AND EXISTS (
				SELECT 1 FROM agents WHERE agents.agent_id = ? AND agents.node_id = execution_nodes.node_id
				AND agents.status = 'ACTIVE' AND agents.facts_revision = ?
			  )
		`, input.Status, input.Code, input.FactsRevision, utcText(input.CompletedAt), utcText(input.CompletedAt), input.NodeID, input.CheckID, input.AgentID, input.FactsRevision)
		if err != nil {
			return fmt.Errorf("complete execution node environment check: %w", err)
		}
		affected, err := update.RowsAffected()
		if err != nil {
			return fmt.Errorf("read execution node environment check completion result: %w", err)
		}
		if affected != 1 {
			return ErrExecutionNodeEnvironmentCheckRequired
		}
		if input.Inspection != nil {
			currentFacts.RuntimeInspection = input.Inspection
			encoded, err := encodeAgentEnvironmentFacts(currentFacts)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE agents SET facts_json=? WHERE agent_id=? AND node_id=? AND facts_revision=?`, encoded, input.AgentID, input.NodeID, input.FactsRevision); err != nil {
				return err
			}
		}
		auditResult := "FAILED"
		if input.Status == "PASSED" {
			auditResult = "SUCCEEDED"
		}
		// 环境检查协议使用 PASSED/FAILED，审计表使用统一的 SUCCEEDED/FAILED/DENIED 枚举，不能直接混写。
		return insertAudit(ctx, tx, "AGENT", input.AgentID, "EXECUTION_NODE_ENVIRONMENT_CHECK_COMPLETED", "EXECUTION_NODE", input.NodeID, auditResult, input.RequestID, input.CompletedAt)
	})
}

// EnableExecutionNode 在当前 Agent、固定检查事实和在线窗口均成立后启用节点。
// 该方法不启动任务或工具；任务级路径和数据源预检查仍是后续独立门禁。
func (s *Store) EnableExecutionNode(ctx context.Context, input ExecutionNodeEnable) (int64, error) {
	if err := validateExecutionNodeEnable(input); err != nil {
		return 0, err
	}
	var revision int64
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		update, err := tx.ExecContext(ctx, `
			UPDATE execution_nodes
			SET management_state = 'ENABLED', revision = revision + 1, updated_at = ?
			WHERE node_id = ? AND management_state = 'DISABLED' AND revision = ?
			  AND environment_check_status = 'PASSED' AND environment_check_code = 'TOOL_RUNTIME_READY'
			  AND EXISTS (
				SELECT 1 FROM agents
				WHERE agents.node_id = execution_nodes.node_id AND agents.status = 'ACTIVE' AND agents.environment_inspection_authorized=1
				  AND agents.last_heartbeat_at IS NOT NULL AND agents.last_heartbeat_at >= ?
				  AND agents.facts_revision = execution_nodes.environment_check_facts_revision
			  )
		`, utcText(input.EnabledAt), input.NodeID, input.ExpectedRevision, utcText(input.OnlineAfter))
		if err != nil {
			return fmt.Errorf("enable execution node: %w", err)
		}
		affected, err := update.RowsAffected()
		if err != nil {
			return fmt.Errorf("read execution node enable result: %w", err)
		}
		if affected != 1 {
			var exists int
			if err := tx.QueryRowContext(ctx, `SELECT 1 FROM execution_nodes WHERE node_id = ? AND management_state != 'ARCHIVED'`, input.NodeID).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
				return ErrExecutionNodeNotFound
			} else if err != nil {
				return fmt.Errorf("read execution node enable target: %w", err)
			}
			var currentRevision int64
			if err := tx.QueryRowContext(ctx, `SELECT revision FROM execution_nodes WHERE node_id = ?`, input.NodeID).Scan(&currentRevision); err != nil {
				return fmt.Errorf("read execution node enable revision: %w", err)
			}
			if currentRevision != input.ExpectedRevision {
				return ErrRevisionConflict
			}
			return ErrExecutionNodeEnableRejected
		}
		if err := insertAudit(ctx, tx, "SUBJECT", input.ActorSubjectID, "EXECUTION_NODE_ENABLED", "EXECUTION_NODE", input.NodeID, "SUCCEEDED", input.RequestID, input.EnabledAt); err != nil {
			return err
		}
		revision = input.ExpectedRevision + 1
		return nil
	})
	return revision, err
}

// DeleteOrArchiveExecutionNode 保留遗留底层处置语义与归档回归，浏览器永久删除不调用此方法。
// Agent 关联、草稿、预检查、任务、执行记录或连接测试任一存在时只能归档，以保留历史快照与外键；
// 有运行中任务时拒绝任何处置，避免归档导致 Agent 失去继续上报所需的机器身份。
// 无引用时才允许物理删除节点。审计事实与创建幂等记录始终保留，避免延迟重试重建已删除节点。
func (s *Store) DeleteOrArchiveExecutionNode(ctx context.Context, input ExecutionNodeDeletion) (ExecutionNodeDeletionResult, error) {
	if err := validateExecutionNodeDeletion(input); err != nil {
		return ExecutionNodeDeletionResult{}, err
	}
	result := ExecutionNodeDeletionResult{}
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var currentRevision int64
		err := tx.QueryRowContext(ctx, `
			SELECT revision
			FROM execution_nodes
			WHERE node_id = ? AND management_state != 'ARCHIVED'
		`, input.NodeID).Scan(&currentRevision)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrExecutionNodeNotFound
		}
		if err != nil {
			return fmt.Errorf("read execution node deletion state: %w", err)
		}
		if currentRevision != input.ExpectedRevision {
			return ErrRevisionConflict
		}
		var runningTaskCount int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM task_executions
			WHERE node_id = ? AND state IN ('STARTING', 'RUNNING', 'CANCELLING')
		`, input.NodeID).Scan(&runningTaskCount); err != nil {
			return fmt.Errorf("count running execution node tasks: %w", err)
		}
		if runningTaskCount > 0 {
			return ErrExecutionNodeHasRunningTask
		}

		var referenceCount int
		if err := tx.QueryRowContext(ctx, `
			SELECT
				(SELECT COUNT(*) FROM agent_admissions WHERE node_id = ?) +
				(SELECT COUNT(*) FROM agents WHERE node_id = ?) +
				(SELECT COUNT(*) FROM task_drafts WHERE node_id = ?) +
				(SELECT COUNT(*) FROM precheck_runs WHERE node_id = ?) +
				(SELECT COUNT(*) FROM tasks WHERE node_id = ?) +
				(SELECT COUNT(*) FROM task_executions WHERE node_id = ?) +
				(SELECT COUNT(*) FROM data_source_connection_test_runs WHERE node_id = ? AND operation_kind = 'CONNECTION_TEST')
		`, input.NodeID, input.NodeID, input.NodeID, input.NodeID, input.NodeID, input.NodeID, input.NodeID).Scan(&referenceCount); err != nil {
			return fmt.Errorf("count execution node references: %w", err)
		}

		if referenceCount > 0 {
			update, err := tx.ExecContext(ctx, `
				UPDATE execution_nodes
				SET management_state = 'ARCHIVED', revision = revision + 1, updated_at = ?
				WHERE node_id = ? AND management_state != 'ARCHIVED' AND revision = ?
			`, utcText(input.DeletedAt), input.NodeID, currentRevision)
			if err != nil {
				return fmt.Errorf("archive referenced execution node: %w", err)
			}
			affected, err := update.RowsAffected()
			if err != nil {
				return fmt.Errorf("read execution node archive result: %w", err)
			}
			if affected != 1 {
				return ErrRevisionConflict
			}
			if err := insertAudit(ctx, tx, "SUBJECT", input.ActorSubjectID, "EXECUTION_NODE_ARCHIVED", "EXECUTION_NODE", input.NodeID, "SUCCEEDED", input.RequestID, input.DeletedAt); err != nil {
				return err
			}
			revoked, err := revokeExecutionNodeAgentAccess(ctx, tx, input)
			if err != nil {
				return err
			}
			result.Outcome, result.Revision, result.AgentAccessRevoked = "ARCHIVED", currentRevision+1, revoked
			return nil
		}

		deleted, err := tx.ExecContext(ctx, `DELETE FROM execution_nodes WHERE node_id = ? AND revision = ?`, input.NodeID, currentRevision)
		if err != nil {
			return fmt.Errorf("delete execution node: %w", err)
		}
		affected, err := deleted.RowsAffected()
		if err != nil {
			return fmt.Errorf("read execution node deletion result: %w", err)
		}
		if affected != 1 {
			return ErrRevisionConflict
		}
		if err := insertAudit(ctx, tx, "SUBJECT", input.ActorSubjectID, "EXECUTION_NODE_DELETED", "EXECUTION_NODE", input.NodeID, "SUCCEEDED", input.RequestID, input.DeletedAt); err != nil {
			return err
		}
		result.Outcome = "DELETED"
		return nil
	})
	return result, err
}

// revokeExecutionNodeAgentAccess 在节点安全退役事务中撤销机器身份与一次性材料。
// 调用者先阻断仍需报送的执行；历史 Agent 行保留，后续认证因状态撤销而失败关闭。
func revokeExecutionNodeAgentAccess(ctx context.Context, tx *sql.Tx, input ExecutionNodeDeletion) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT agent_id FROM agents WHERE node_id = ? AND status = 'ACTIVE'`, input.NodeID)
	if err != nil {
		return false, fmt.Errorf("list retired node active agents: %w", err)
	}
	defer rows.Close()
	var agentIDs []string
	for rows.Next() {
		var agentID string
		if err := rows.Scan(&agentID); err != nil {
			return false, fmt.Errorf("scan retired node active agent: %w", err)
		}
		agentIDs = append(agentIDs, agentID)
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("iterate retired node active agents: %w", err)
	}
	if len(agentIDs) > 0 {
		if _, err := tx.ExecContext(ctx, `
			UPDATE agents
			SET status = 'REVOKED', revoked_at = ?
			WHERE node_id = ? AND status = 'ACTIVE'
		`, utcText(input.DeletedAt), input.NodeID); err != nil {
			return false, fmt.Errorf("revoke retired node agents: %w", err)
		}
		for _, agentID := range agentIDs {
			if err := insertAudit(ctx, tx, "SUBJECT", input.ActorSubjectID, "AGENT_REVOKED", "AGENT", agentID, "SUCCEEDED", input.RequestID, input.DeletedAt); err != nil {
				return false, err
			}
		}
	}
	activeEnrollments, err := tx.ExecContext(ctx, `
		UPDATE agent_admissions
		SET status = 'REVOKED'
		WHERE node_id = ? AND status = 'APPROVED'
	`, input.NodeID)
	if err != nil {
		return false, fmt.Errorf("revoke retired node enrollments: %w", err)
	}
	revokedEnrollments, err := activeEnrollments.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("read retired node enrollment revocation result: %w", err)
	}
	// 节点退役审计在同一事务中记录接入授权撤销；同一节点和请求不能重复写审计主键。
	return len(agentIDs) > 0 || revokedEnrollments > 0, nil
}

// validateExecutionNodeCreate 约束节点配置只能表达受控路由信息。
// 平台与根目录在 Agent 上报前只是管理员声明，仍需严格限制为受支持的平台和绝对路径。
func validateExecutionNodeCreate(input ExecutionNodeCreate) error {
	if input.NodeID == "" || input.CreatorSubjectID == "" || input.DisplayName == "" || input.NormalizedName == "" || input.RequestID == "" || input.IdempotencyKey == "" || input.CreatedAt.IsZero() {
		return errors.New("execution node create identity is invalid")
	}
	if input.AdmissionID != "" && isSHA256(input.RequestDigest) && len(input.AllowedRoots) == 0 && input.ToolHome == "" && input.JavaPath == "" {
		return nil
	}
	if !isSHA256(input.RequestDigest) || !ValidateExecutionNodeRuntimeConfiguration(input.Platform, input.AllowedRoots, input.ToolHome, input.JavaPath) {
		return errors.New("execution node create configuration is invalid")
	}
	return nil
}

// validateExecutionNodeUpdate 复用创建时的平台与根目录约束，并补充乐观锁和审计主体。
func validateExecutionNodeUpdate(input ExecutionNodeUpdate) error {
	if input.NodeID == "" || input.ActorSubjectID == "" || input.ExpectedRevision < 1 || input.DisplayName == "" || input.NormalizedName == "" || input.RequestID == "" || input.UpdatedAt.IsZero() {
		return errors.New("execution node update identity is invalid")
	}
	if !ValidateExecutionNodeRuntimeConfiguration(input.Platform, input.AllowedRoots, input.ToolHome, input.JavaPath) {
		return errors.New("execution node update configuration is invalid")
	}
	return nil
}

// validateExecutionNodeEnvironmentCheckRequest 将浏览器动作限制为一次不可扩展的固定检查请求。
func validateExecutionNodeEnvironmentCheckRequest(input ExecutionNodeEnvironmentCheckRequest) error {
	if !validAgentOpaqueValue(input.NodeID, 256) || !validAgentOpaqueValue(input.ActorSubjectID, 256) ||
		!validAgentOpaqueValue(input.CheckID, 256) || !validAgentOpaqueValue(input.RequestID, 256) ||
		input.ExpectedRevision < 1 || input.RequestedAt.IsZero() {
		return errors.New("execution node environment check request is invalid")
	}
	return nil
}

// validateExecutionNodeEnvironmentCheckRefresh 限制自动续接请求只能绑定刚完成认证的当前 Agent 事实。
func validateExecutionNodeEnvironmentCheckRefresh(input ExecutionNodeEnvironmentCheckRefresh) error {
	if !validAgentOpaqueValue(input.NodeID, 256) || !validAgentOpaqueValue(input.AgentID, 256) ||
		!validAgentOpaqueValue(input.CheckID, 256) || !validAgentOpaqueValue(input.RequestID, 256) ||
		input.FactsRevision < 1 || input.RequestedAt.IsZero() {
		return errors.New("execution node environment check refresh is invalid")
	}
	return nil
}

// validateAgentExecutionNodeEnvironmentCheckCompletion 只允许三种固定稳定证据码。
func validateAgentExecutionNodeEnvironmentCheckCompletion(input AgentExecutionNodeEnvironmentCheckCompletion) error {
	if !validAgentOpaqueValue(input.NodeID, 256) || !validAgentOpaqueValue(input.AgentID, 256) ||
		!validAgentOpaqueValue(input.CheckID, 256) || !validAgentOpaqueValue(input.RequestID, 256) ||
		input.FactsRevision < 1 || input.CompletedAt.IsZero() {
		return errors.New("execution node environment check completion identity is invalid")
	}
	if input.Status == "PASSED" && input.Code == "TOOL_RUNTIME_READY" {
		return nil
	}
	if input.Status == "FAILED" && oneOf(input.Code, "TOOL_RUNTIME_INVALID", "TOOL_RUNTIME_UNAVAILABLE") {
		return nil
	}
	return errors.New("execution node environment check completion result is invalid")
}

// validateExecutionNodeEnable 约束启用动作必须带版本、审计主体和服务端在线窗口。
func validateExecutionNodeEnable(input ExecutionNodeEnable) error {
	if !validAgentOpaqueValue(input.NodeID, 256) || !validAgentOpaqueValue(input.ActorSubjectID, 256) ||
		!validAgentOpaqueValue(input.RequestID, 256) || input.ExpectedRevision < 1 || input.EnabledAt.IsZero() ||
		input.OnlineAfter.IsZero() || input.OnlineAfter.After(input.EnabledAt) {
		return errors.New("execution node enable is invalid")
	}
	return nil
}

// validateExecutionNodeDeletion 保证删除或归档经过对象版本、审计主体和明确时钟。
func validateExecutionNodeDeletion(input ExecutionNodeDeletion) error {
	if !validAgentOpaqueValue(input.NodeID, 256) || !validAgentOpaqueValue(input.ActorSubjectID, 256) ||
		!validAgentOpaqueValue(input.RequestID, 256) || input.ExpectedRevision < 1 || input.DeletedAt.IsZero() {
		return errors.New("execution node deletion identity is invalid")
	}
	return nil
}

// ValidateExecutionNodeConfiguration 只接受首条切片支持的平台及其对应的本机导出目录白名单。
// Windows 白名单兼容既有反斜杠根目录和 /E:/ 正斜杠盘符格式；服务端保存原文，不转换为 URI 或跨平台路径。
func ValidateExecutionNodeConfiguration(platform string, allowedRoots []string) bool {
	if !oneOf(platform, "WINDOWS_AMD64", "LINUX_AMD64", "LINUX_ARM64") || len(allowedRoots) == 0 || len(allowedRoots) > 32 {
		return false
	}
	seen := make(map[string]struct{}, len(allowedRoots))
	for _, root := range allowedRoots {
		if len(root) == 0 || len(root) > 4096 || root != strings.TrimSpace(root) || strings.ContainsRune(root, '\x00') || strings.ContainsAny(root, "\r\n") {
			return false
		}
		if platform == "WINDOWS_AMD64" {
			if !outputpath.IsAllowedRootPath(platform, root) {
				return false
			}
		} else if !strings.HasPrefix(root, "/") {
			return false
		}
		key := root
		if platform == "WINDOWS_AMD64" {
			key = strings.ToLower(root)
		}
		if _, exists := seen[key]; exists {
			return false
		}
		seen[key] = struct{}{}
	}
	return true
}

// ValidateExecutionNodeRuntimeConfiguration 校验浏览器登记的工具、Java 和导出数据目录声明。
// 这里只能验证路径格式；存在性、可执行性、可写性和空间必须由首次关联后的目标 Agent 复核。
func ValidateExecutionNodeRuntimeConfiguration(platform string, allowedRoots []string, toolHome, javaPath string) bool {
	if !ValidateExecutionNodeConfiguration(platform, allowedRoots) {
		return false
	}
	return validExecutionNodeLocalPath(platform, toolHome) && validExecutionNodeLocalPath(platform, javaPath)
}

func validExecutionNodeLocalPath(platform, value string) bool {
	if len(value) == 0 || len(value) > 4096 || value != strings.TrimSpace(value) || strings.ContainsRune(value, '\x00') || strings.ContainsAny(value, "\r\n") {
		return false
	}
	if platform == "WINDOWS_AMD64" {
		return windowsNativeAbsolutePathPattern.MatchString(value)
	}
	return strings.HasPrefix(value, "/")
}
