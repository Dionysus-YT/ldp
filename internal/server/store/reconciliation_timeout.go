package store

import (
	"context"
	"database/sql"
	"ldp/internal/server/schedulingpolicy"
	"time"
)

// 原节点仍可能有已超时的残留进程，恢复心跳不能代替停止证据。
func agentRecoveryPending(ctx context.Context, q sqlQueryReader, agentID string) (bool, error) {
	var pending bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (
 SELECT 1 FROM task_executions e LEFT JOIN execution_recoveries r ON r.execution_id=e.execution_id
 WHERE e.agent_id=? AND e.state='TIMED_OUT' AND r.stopped_at IS NULL AND `+budgetStillHeld+`)`, agentID).Scan(&pending)
	return pending, err
}

// 仅在首次失去监管时冻结本轮期限。启动确认慢但监管正常不启动计时。
func freezeRecoveryDeadline(ctx context.Context, tx *sql.Tx, id string, now time.Time) error {
	var seconds int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(reconciliation_seconds,?) FROM platform_scheduling_timing_policy WHERE policy_id='execution-timing'`, schedulingpolicy.DefaultReconciliationSeconds).Scan(&seconds); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO execution_recoveries(execution_id,deadline)
 SELECT e.execution_id,? FROM task_executions e WHERE e.execution_id=? AND e.state IN ('STARTING','RUNNING','CANCELLING') AND `+budgetStillHeld+`
 ON CONFLICT(execution_id) DO UPDATE SET deadline=excluded.deadline WHERE deadline IS NULL AND stopped_at IS NULL`, utcText(now.Add(time.Duration(seconds)*time.Second)), id)
	return err
}

// 核对超时仅释放平台额度。写入保护和凭据轮换仍须核对进程证据。
func finishRecoveryTimeouts(ctx context.Context, tx *sql.Tx, now time.Time) (int, error) {
	stamp := utcText(now)
	rows, err := tx.QueryContext(ctx, `UPDATE task_executions AS e SET state='TIMED_OUT',finished_at=?,updated_at=?,revision=revision+1,reconciliation_required=0
 WHERE e.execution_id IN (SELECT execution_id FROM execution_recoveries WHERE deadline<=? AND stopped_at IS NULL)
 AND e.state IN ('STARTING','RUNNING','CANCELLING') AND e.reconciliation_required=1 AND `+budgetStillHeld+`
 RETURNING execution_id`, stamp, stamp, stamp)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `UPDATE execution_leases SET status='EXPIRED',released_at=? WHERE execution_id=? AND status IN ('ISSUED','ACKNOWLEDGED','ACTIVE')`, stamp, id); err != nil {
			return 0, err
		}
		if err := insertAudit(ctx, tx, "SYSTEM", serverAuditActor, "TASK_EXECUTION_TIMED_OUT", "TASK_EXECUTION", id, "SUCCEEDED", "execution-timeout-"+id, now); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}
