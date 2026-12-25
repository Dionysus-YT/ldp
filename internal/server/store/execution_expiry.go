package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"ldp/internal/server/execution"
)

// expireExecutionLeasesTx 用服务端时钟收口失效的正式执行租约。
// 租约一旦过期，Agent 仅可通过核对路径补录原执行事实；执行保留最后可信状态并标记待核对，不据此结束任务或释放资源预算。
func expireExecutionLeasesTx(ctx context.Context, tx *sql.Tx, now time.Time) error {
	rows, err := tx.QueryContext(ctx, `
        UPDATE execution_leases
        SET status = 'EXPIRED', released_at = COALESCE(released_at, ?)
        WHERE status IN ('ISSUED', 'ACKNOWLEDGED', 'ACTIVE')
          AND expires_at <= ?
        RETURNING execution_id, (SELECT state FROM task_executions e WHERE e.execution_id=execution_leases.execution_id)
    `, utcText(now), utcText(now))
	if err != nil {
		return fmt.Errorf("expire execution leases: %w", err)
	}
	defer rows.Close()
	type expiredLease struct{ id, state string }
	var expired []expiredLease
	for rows.Next() {
		var lease expiredLease
		if err := rows.Scan(&lease.id, &lease.state); err != nil {
			return fmt.Errorf("read expired execution lease: %w", err)
		}
		expired = append(expired, lease)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate expired execution leases: %w", err)
	}
	for _, lease := range expired {
		decision, changed := execution.DecideExpiry(lease.state)
		if !changed {
			continue
		}
		executionID := lease.id
		updated, err := tx.ExecContext(ctx, `
            UPDATE task_executions
            SET state = ?, reconciliation_required = ?, revision = revision + 1,
                updated_at = ?
            WHERE execution_id = ? AND state = ?
        `, decision.State, decision.RequiresReview, utcText(now), executionID, lease.state)
		if err != nil {
			return fmt.Errorf("mark expired execution for reconciliation: %w", err)
		}
		count, err := updated.RowsAffected()
		if err != nil {
			return fmt.Errorf("read expired execution update: %w", err)
		}
		if count == 1 {
			if err := freezeRecoveryDeadline(ctx, tx, executionID, now); err != nil {
				return err
			}
			if err := insertAudit(ctx, tx, "SYSTEM", serverAuditActor, "TASK_EXECUTION_LEASE_EXPIRED", "TASK_EXECUTION", executionID, "SUCCEEDED", "execution-lease-expiry-"+executionID, now); err != nil {
				return err
			}
		}
	}
	return nil
}

// markAgentRestartReconciliationRequiredTx 将仍由旧 Agent 进程持有的活跃执行标为待核对。
// 启动标识变化只能证明旧监管进程不再连续，不能证明工具已经结束，因此不得在这里伪造终态、释放租约或重新派发任务。
func markAgentRestartReconciliationRequiredTx(ctx context.Context, tx *sql.Tx, agentID string, occurredAt time.Time, requestID string) error {
	// 启动慢时可能已标记核对，但直到监管进程重启才有失联事实。已计时的执行不重复登记。
	rows, err := tx.QueryContext(ctx, `
        UPDATE task_executions AS e
        SET reconciliation_required = 1, revision = revision + 1, updated_at = ?
        WHERE e.agent_id = ?
          AND e.state IN ('STARTING', 'RUNNING', 'CANCELLING')
          AND (e.reconciliation_required = 0 OR NOT EXISTS (
              SELECT 1 FROM execution_recoveries r WHERE r.execution_id=e.execution_id
                AND (r.deadline IS NOT NULL OR r.stopped_at IS NOT NULL)
          ))
          AND `+budgetStillHeld+`
          AND EXISTS (
              SELECT 1
              FROM execution_leases AS lease
              WHERE lease.execution_id = e.execution_id
                AND lease.agent_id = ?
                AND lease.status IN ('ISSUED', 'ACKNOWLEDGED', 'ACTIVE')
          )
        RETURNING execution_id
    `, utcText(occurredAt), agentID, agentID)
	if err != nil {
		return fmt.Errorf("mark restarted agent executions for reconciliation: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var executionID string
		if err := rows.Scan(&executionID); err != nil {
			return fmt.Errorf("read restarted agent reconciliation execution: %w", err)
		}
		if err := freezeRecoveryDeadline(ctx, tx, executionID, occurredAt); err != nil {
			return err
		}
		if err := insertAudit(ctx, tx, "AGENT", agentID, "TASK_EXECUTION_RECONCILIATION_REQUIRED", "TASK_EXECUTION", executionID, "SUCCEEDED", requestID+"-"+executionID, occurredAt); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate restarted agent reconciliation executions: %w", err)
	}
	return nil
}
