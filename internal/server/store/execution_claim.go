package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"ldp/internal/directload"
	"ldp/internal/importdomain"
	"ldp/internal/servicelog"
)

// ClaimNextExecution 在单个 SQLite 短事务内选择当前 Agent 唯一可领取的已提交任务并创建租约。
// 任务、节点、数据源、凭据、预检查、环境事实和容量均由服务端重新核验；Agent 无法指定任务或参数。
func (s *Store) ClaimNextExecution(ctx context.Context, input ExecutionClaimNext) (ExecutionLeaseGrant, bool, error) {
	if err := validateExecutionClaimNext(input); err != nil {
		return ExecutionLeaseGrant{}, false, err
	}
	var grant ExecutionLeaseGrant
	kind := input.TaskType
	var found, replayed bool
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var receiptDigest, receiptGrant string
		receiptErr := tx.QueryRowContext(ctx, `SELECT r.request_digest, r.grant_json FROM execution_claim_receipts r
			JOIN agents a ON a.agent_id = r.agent_id AND a.node_id = ? AND a.status = 'ACTIVE' WHERE r.agent_id = ? AND r.request_id = ?`, input.NodeID, input.AgentID, input.RequestID).Scan(&receiptDigest, &receiptGrant)
		if receiptErr == nil {
			if receiptDigest != input.RequestDigest {
				return ErrIdempotencyConflict
			}
			if err := json.Unmarshal([]byte(receiptGrant), &grant); err != nil {
				return err
			}
			if grant.TaskType != kind || kind == directload.TaskType && (grant.DirectLoad == nil || grant.NormalImport != nil) {
				return ErrClaimIneligible
			}
			found, replayed = true, true
			return nil
		}
		if !errors.Is(receiptErr, sql.ErrNoRows) {
			return receiptErr
		}
		if err := expireExecutionLeasesTx(ctx, tx, input.Now); err != nil {
			return err
		}
		if pending, err := agentRecoveryPending(ctx, tx, input.AgentID); err != nil || pending {
			return err
		}
		timing, checked, err := schedulingTimingForClaim(ctx, tx, &input, kind)
		if err != nil {
			return err
		}
		if !checked {
			return nil
		}
		// 机器回执已在前方重放；这里只约束尚未准入的新执行，不撤销已有租约。
		available, err := schedulingAvailable(ctx, tx, false)
		if err != nil {
			return err
		}
		if !available {
			return nil
		}

		if err := ensureExecutionChecksIdle(ctx, tx, input.AgentID); err != nil {
			if errors.Is(err, ErrPrecheckLeaseRejected) {
				return nil
			}
			return err
		}
		var frozenHeap uint64
		var plannedArgvJSON, snapshotJSON, compatibilityMode string
		held, err := heldWriteTargets(ctx, tx)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `
            SELECT t.task_id, t.planned_argv_json, t.config_fingerprint, t.tool_version,
                   t.metadata_version, t.capability_version, t.task_type, t.snapshot_json, ds.compatibility_mode,t.heap_bytes,t.data_source_id,n.platform
            FROM task_waiting_index AS pending
            CROSS JOIN planned_tasks AS t ON t.task_id = pending.task_id
            JOIN precheck_runs AS p ON p.precheck_id = t.precheck_id
            JOIN data_sources AS ds ON ds.data_source_id = t.data_source_id
            JOIN credential_revisions AS cr
              ON cr.credential_id = t.credential_id AND cr.revision = t.credential_revision
            JOIN auth_subjects AS owner ON owner.subject_id = t.creator_subject_id
            JOIN execution_nodes AS n ON n.node_id = t.node_id
            JOIN agents AS a ON a.agent_id = ? AND a.node_id = t.node_id AND a.status = 'ACTIVE'
			WHERE pending.node_id = ? AND pending.task_type = ?
			  AND t.node_id = pending.node_id AND t.task_type = pending.task_type
			  AND NOT EXISTS (SELECT 1 FROM task_executions AS existing WHERE existing.task_id = t.task_id)
			  AND n.management_state = 'ENABLED'
			  AND n.environment_check_status = 'PASSED' AND n.environment_check_code = 'TOOL_RUNTIME_READY'
			  AND n.environment_check_facts_revision = a.facts_revision AND a.environment_inspection_authorized=1
			  AND a.last_heartbeat_at IS NOT NULL AND a.last_heartbeat_at >= ?
              AND a.execution_worker_limit > 0 AND MAX(a.execution_workers_active,a.capacity_used) < a.execution_worker_limit
              AND p.status = 'SUCCEEDED' AND p.integrity_status = 'COMPLETE'
              AND p.valid_until > ?
              AND p.binding_agent_id = a.agent_id AND p.node_facts_revision = a.facts_revision
              AND ds.state = 'ENABLED' AND ds.last_test_status = 'SUCCEEDED' AND ds.last_test_source = 'AGENT_JDBC'
              AND owner.account_status = 'ACTIVE'
              AND `+executionCredentialEligibility+`
			  AND `+taskPermissionEligibility("t")+`
            ORDER BY pending.submitted_at ASC, pending.task_id ASC
        `, input.AgentID, input.NodeID, kind, utcText(input.HeartbeatFreshAfter), utcText(input.Now))
		if err != nil {
			return fmt.Errorf("read next execution task: %w", err)
		}
		defer rows.Close()
		// 只有写入冲突允许越过队首。选定后再核验资源预算，额度不足不得另选后续任务。
		for rows.Next() {
			var source, platform string
			if err := rows.Scan(&grant.TaskID, &plannedArgvJSON, &grant.ConfigFingerprint, &grant.ToolVersion, &grant.MetadataVersion, &grant.CapabilityVersion, &grant.TaskType, &snapshotJSON, &compatibilityMode, &frozenHeap, &source, &platform); err != nil {
				return err
			}
			blocked, err := conflictsWithHeld(held, grant.TaskType, source, input.NodeID, platform, snapshotJSON, plannedArgvJSON)
			if err != nil {
				return err
			}
			if !blocked {
				break
			}
			grant.TaskID = ""
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if grant.TaskID == "" {
			return nil
		}
		if err := json.Unmarshal([]byte(plannedArgvJSON), &grant.PlannedArgv); err != nil || !validExecutionArgv(grant.PlannedArgv) {
			return ErrClaimIneligible
		}
		if kind == importdomain.TaskType {
			var valid bool
			grant.NormalImport, valid = normalImportExecutionInput(kind, snapshotJSON, grant.ToolVersion, grant.MetadataVersion, grant.CapabilityVersion, grant.PlannedArgv)
			if !valid {
				return ErrClaimIneligible
			}
		}
		if kind == directload.TaskType {
			var valid bool
			grant.DirectLoad, valid = directLoadExecutionInput(kind, snapshotJSON, grant.ToolVersion, grant.MetadataVersion, grant.CapabilityVersion, compatibilityMode, grant.PlannedArgv)
			if !valid || validateDirectLoadExecutionTx(ctx, tx, grant.TaskID) != nil {
				return ErrClaimIneligible
			}
		}
		heap, cost, eligible, err := reserveExecutionBudgetTx(ctx, tx, input.NodeID, input.AgentID, frozenHeap)
		if err != nil {
			return err
		}
		if !eligible {
			return nil
		}
		grant.ExecutionID = input.ExecutionID
		grant.LeaseID = input.LeaseID
		grant.LeaseEpoch = 1
		grant.ExpiresAt = input.Now.Add(input.LeaseTTL).UTC()
		if _, err := tx.ExecContext(ctx, `
            INSERT INTO task_executions(
                execution_id, task_id, node_id, agent_id, state, revision,
                reconciliation_required, process_evidence_json, result_summary_json,
                created_at, started_at, finished_at, updated_at, startup_deadline
            ) VALUES (?, ?, ?, ?, 'STARTING', 1, 0, NULL, NULL, ?, NULL, NULL, ?, ?)
        `, grant.ExecutionID, grant.TaskID, input.NodeID, input.AgentID, utcText(input.Now), utcText(input.Now), schedulingStartupDeadline(timing, input.Now)); err != nil {
			if isTaskExecutionUnique(err) {
				return nil
			}
			return fmt.Errorf("create next task execution: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO execution_resource_allocations(execution_id,heap_bytes,budget_bytes,allocated_at) VALUES (?,?,?,?)`, grant.ExecutionID, heap, cost, utcText(input.Now)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
            INSERT INTO execution_leases(
                lease_id, execution_id, lease_epoch, agent_id, status, issued_at,
                acknowledged_at, expires_at, released_at
            ) VALUES (?, ?, 1, ?, 'ISSUED', ?, NULL, ?, NULL)
        `, grant.LeaseID, grant.ExecutionID, input.AgentID, utcText(input.Now), utcText(grant.ExpiresAt)); err != nil {
			return fmt.Errorf("create next execution lease: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
            INSERT INTO execution_events(
                event_id, execution_id, lease_id, lease_epoch, event_seq, event_type,
                payload_json, received_at, accepted, rejection_code
            ) VALUES (?, ?, ?, 1, 1, 'SCHEDULED', '{}', ?, 1, NULL)
        `, input.ScheduledEventID, grant.ExecutionID, grant.LeaseID, utcText(input.Now)); err != nil {
			return fmt.Errorf("append initial execution event: %w", err)
		}
		if err := insertAudit(ctx, tx, "AGENT", input.AgentID, "TASK_CLAIMED", "TASK_EXECUTION", grant.ExecutionID, "SUCCEEDED", input.RequestID, input.Now); err != nil {
			return err
		}
		digest, err := executionTaskEnvelopeDigest(ctx, tx, grant.ExecutionID, grant.PlannedArgv)
		if err != nil {
			return err
		}
		grant.EnvelopeDigest = digest
		encodedGrant, err := json.Marshal(grant)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO execution_claim_receipts(agent_id,request_id,request_digest,grant_json) VALUES (?,?,?,?)`, input.AgentID, input.RequestID, input.RequestDigest, string(encodedGrant)); err != nil {
			return err
		}
		found = true
		return nil
	})
	if err != nil {
		return ExecutionLeaseGrant{}, false, err
	}
	if !found {
		return ExecutionLeaseGrant{}, false, nil
	}
	grant.PlannedArgv = append([]string(nil), grant.PlannedArgv...)
	fields := []slog.Attr{
		slog.String("task_id", grant.TaskID), slog.String("execution_id", grant.ExecutionID),
		slog.String("agent_id", input.AgentID), slog.String("node_id", input.NodeID),
		slog.String("agent_request_id", input.RequestID), slog.String("task_type", grant.TaskType),
		slog.Int64("lease_epoch", grant.LeaseEpoch),
	}
	if replayed {
		servicelog.Event(ctx, slog.LevelDebug, "scheduler", "execution.lease_replayed", "已返回原执行租约回执", fields...)
	} else {
		servicelog.Event(ctx, slog.LevelInfo, "scheduler", "execution.lease_granted", "已发放执行租约", fields...)
	}
	return grant, true, nil
}
