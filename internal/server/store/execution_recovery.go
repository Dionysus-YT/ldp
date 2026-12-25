package store

import (
	"context"
	"database/sql"

	"ldp/internal/server/execution"
)

// 续租由持有进程的 Worker 发起。仅在已有启动事实、无停止事实且没有参数差异时解除计时。
func confirmExecutionSupervision(ctx context.Context, tx *sql.Tx, r LeaseRenewal) error {
	res, err := tx.ExecContext(ctx, `UPDATE task_executions AS e SET reconciliation_required=0,revision=revision+1,updated_at=?
 WHERE e.execution_id=? AND e.agent_id=? AND e.state IN ('RUNNING','CANCELLING') AND reconciliation_required=1
 AND COALESCE(json_extract(e.process_evidence_json,'$.plannedActualMatch'),'')<>'MISMATCHED'
 AND EXISTS (SELECT 1 FROM execution_recoveries r WHERE r.execution_id=e.execution_id AND r.deadline IS NOT NULL)
 AND EXISTS (SELECT 1 FROM execution_events ev WHERE ev.execution_id=e.execution_id AND ev.event_type='PROCESS_STARTED' AND ev.accepted=1)
 AND `+budgetStillHeld, utcText(r.Now), r.ExecutionID, r.AgentID)
	if err != nil {
		return err
	}
	changed, err := res.RowsAffected()
	if err != nil || changed == 0 {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE execution_recoveries SET deadline=NULL WHERE execution_id=?`, r.ExecutionID); err != nil {
		return err
	}
	return insertAudit(ctx, tx, "AGENT", r.AgentID, "EXECUTION_SUPERVISION_RESTORED", "TASK_EXECUTION", r.ExecutionID, "SUCCEEDED", r.LeaseID, r.Now)
}

// 过期租约只能补交原进程的有序事实。重复事件由上层按原事件标识幂等处理。
func validRecoveryOrder(ctx context.Context, tx *sql.Tx, in ExecutionEvent) bool {
	var previous string
	if tx.QueryRowContext(ctx, `SELECT event_type FROM execution_events WHERE execution_id=? AND lease_id=? AND lease_epoch=? AND event_seq=? AND accepted=1`, in.ExecutionID, in.LeaseID, in.LeaseEpoch, in.EventSeq-1).Scan(&previous) != nil {
		return false
	}
	switch in.EventType {
	case "PROCESS_STARTED", "START_REJECTED":
		return previous == "LEASE_ACKNOWLEDGED"
	case "PROCESS_CANCELLED":
		return previous == "PROCESS_STARTED" || previous == "LEASE_ACKNOWLEDGED"
	case "PROCESS_EXITED":
		return previous == "PROCESS_STARTED" || previous == "PROCESS_CANCELLED" && executionHasEvent(ctx, tx, in.ExecutionID, "PROCESS_STARTED") && executionHasConfirmedCancellation(ctx, tx, in.ExecutionID)
	case "TOOL_TERMINAL_OBSERVED":
		return previous == "PROCESS_EXITED"
	case "RESULT_FACTS_OBSERVED":
		return previous == "TOOL_TERMINAL_OBSERVED"
	}
	return false
}

// 补录不改变平台原有超时终态。旧启动事件不能证明当前仍受监管，单独退出不能证明业务成功。
func recordRecoveredEvent(ctx context.Context, tx *sql.Tx, in ExecutionEvent, d execution.Decision) error {
	var result string
	switch {
	case in.EventType == "PROCESS_EXITED":
		result = "STOPPED"
	case d.Terminal() && !d.CancellationUnverified:
		result = d.State
	default:
		return nil
	}
	now := utcText(in.ReceivedAt)
	_, err := tx.ExecContext(ctx, `INSERT INTO execution_recoveries(execution_id,stopped_at,recovered_at,actual_result)
 VALUES(?,?,?,?) ON CONFLICT(execution_id) DO UPDATE SET stopped_at=coalesce(stopped_at,excluded.stopped_at),
 recovered_at=excluded.recovered_at,actual_result=excluded.actual_result,
 deadline=CASE WHEN EXISTS (SELECT 1 FROM task_executions e WHERE e.execution_id=excluded.execution_id AND state='TIMED_OUT') THEN deadline ELSE NULL END`, in.ExecutionID, now, now, result)
	if err != nil {
		return err
	}
	return insertAudit(ctx, tx, "SYSTEM", serverAuditActor, "EXECUTION_RECOVERY_OBSERVED", "TASK_EXECUTION", in.ExecutionID, "SUCCEEDED", in.EventID, in.ReceivedAt)
}
