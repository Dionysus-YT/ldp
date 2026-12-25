package store

import (
	"context"
	"encoding/json"
)

// 复用领取的当前修订约束，绝不向列表返回其他任务或凭据的标识。
const currentTaskCredentials = `EXISTS (
 SELECT 1 FROM data_sources ds JOIN credential_revisions cr ON cr.credential_id=t.credential_id AND cr.revision=t.credential_revision
 WHERE ds.data_source_id=t.data_source_id AND ` + executionCredentialEligibility + `)`

// 只对已授权的一页等待任务批量投影，避免为每行重复扫描所有写入目标。
func projectWaitingReasons(ctx context.Context, q sqlQueryReader, items []TaskListItem) error {
	return projectTaskWait(ctx, q, items, nil)
}

// 列表只取首项，单任务详情继续核对其他阻塞条件。
func projectTaskWait(ctx context.Context, q sqlQueryReader, items []TaskListItem, detail *TaskSummary) error {
	var ids []string
	index := map[string]int{}
	for i, item := range items {
		if item.State == "WAITING_SCHEDULE" {
			ids = append(ids, item.TaskID)
			index[item.TaskID] = i
		}
	}
	if len(ids) == 0 {
		return nil
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	held, err := heldWriteTargets(ctx, q)
	if err != nil {
		return err
	}
	extraColumns, extraJoins := "", ""
	if detail != nil {
		extraColumns = ", COALESCE(p.valid_until,''), a.agent_id IS NULL OR a.last_heartbeat_at IS NULL, COALESCE(a.last_heartbeat_at,'')"
		extraJoins = " LEFT JOIN precheck_runs p ON p.precheck_id=t.precheck_id LEFT JOIN agents a ON a.agent_id=p.binding_agent_id AND a.node_id=t.node_id AND a.status='ACTIVE'"
	}
	rows, err := q.QueryContext(ctx, `SELECT t.task_id, `+currentTaskCredentials+`,
 EXISTS(SELECT 1 FROM task_executions e LEFT JOIN execution_recoveries r ON r.execution_id=e.execution_id
 WHERE e.node_id=t.node_id AND e.state='TIMED_OUT' AND r.stopped_at IS NULL AND `+budgetStillHeld+`),
 `+writeTargetColumns+extraColumns+`
 FROM planned_tasks t JOIN execution_nodes n ON n.node_id=t.node_id`+extraJoins+`
 WHERE t.task_id IN (SELECT value FROM json_each(?))`, string(encoded))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, kind, source, node, platform, snapshot, argv string
		var current, pending bool
		dest := []any{&id, &current, &pending, &kind, &source, &node, &platform, &snapshot, &argv}
		var until, heartbeat string
		if detail != nil {
			dest = append(dest, &until, &detail.WaitingNodeOffline, &heartbeat)
		}
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		item := &items[index[id]]
		add := func(reason string) {
			if item.WaitingReasonCode == "" {
				item.WaitingReasonCode = reason
			}
			if detail != nil {
				detail.WaitingReasonCodes = append(detail.WaitingReasonCodes, reason)
			}
		}
		if !current {
			add("CREDENTIAL_ROTATED")
		}
		if pending {
			add("AGENT_RECOVERY_PENDING")
		}
		if len(held) > 0 && (item.WaitingReasonCode == "" || detail != nil) {
			conflict, err := conflictsWithHeld(held, kind, source, node, platform, snapshot, argv)
			if err != nil {
				return err
			}
			if conflict {
				add("WRITE_CONFLICT")
			}
		}
		if detail != nil {
			if detail.WaitingProofUntil, err = parseTaskListTime(until, false); err != nil {
				return err
			}
			if detail.WaitingLastHeartbeat, err = parseTaskListTime(heartbeat, false); err != nil {
				return err
			}
		}
	}
	return rows.Err()
}
