package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"ldp/internal/directload"
	"ldp/internal/importdomain"
	"ldp/internal/server/execution"
	"ldp/internal/servicelog"
)

// RenewExecutionLease 仅续期尚未过期、摘要匹配且仍由同一 Agent 持有的当前租约。
// 不再比较提交前检查的有效期；执行已领取后只按当前执行租约与不可变输入续期。
func (s *Store) RenewExecutionLease(ctx context.Context, input LeaseRenewal) error {
	if input.ExecutionID == "" || input.LeaseID == "" || input.AgentID == "" || input.LeaseEpoch < 1 || input.Now.IsZero() || !input.ExpiresAt.After(input.Now) || !isSHA256(input.EnvelopeDigest) {
		return errors.New("execution lease renewal is invalid")
	}
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		digest, err := executionTaskEnvelopeDigest(ctx, tx, input.ExecutionID, nil)
		if err != nil || digest != input.EnvelopeDigest {
			return ErrEventRejected
		}
		updated, err := tx.ExecContext(ctx, `
            UPDATE execution_leases
            SET expires_at = ?
            WHERE execution_id = ? AND lease_id = ? AND lease_epoch = ? AND agent_id = ?
              AND status IN ('ISSUED', 'ACKNOWLEDGED', 'ACTIVE')
              AND julianday(expires_at) > julianday(?)
        `, utcText(input.ExpiresAt), input.ExecutionID, input.LeaseID, input.LeaseEpoch, input.AgentID, utcText(input.Now))
		if err != nil {
			return fmt.Errorf("renew execution lease: %w", err)
		}
		affected, err := updated.RowsAffected()
		if err != nil {
			return fmt.Errorf("read execution lease renewal result: %w", err)
		}
		if affected != 1 {
			return ErrEventRejected
		}
		return confirmExecutionSupervision(ctx, tx, input)
	})
}

// AppendAuthenticatedExecutionEvent 以当前机器租约、连续序号和固定事实类型持久化正式执行事件。
// Agent 只能上报进程和结果事实；SQLite 根据证据组合投影任务状态，不能接受任意状态写入。
func (s *Store) AppendAuthenticatedExecutionEvent(ctx context.Context, agentID string, input ExecutionEvent) (string, error) {
	if strings.TrimSpace(agentID) == "" || validateExecutionEvent(input) != nil || !validProjectedExecutionEvent(input) {
		return "", ErrEventRejected
	}
	var state, previousState, taskID string
	var replayed, reconcile bool
	var reconcileCause servicelog.Cause
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		if input.EnvelopeDigest != "" {
			digest, err := executionTaskEnvelopeDigest(ctx, tx, input.ExecutionID, nil)
			if err != nil || digest != input.EnvelopeDigest {
				return ErrEventRejected
			}
		}
		var existing ExecutionEvent
		err := tx.QueryRowContext(ctx, `
            SELECT event_id, execution_id, lease_id, lease_epoch, event_seq, event_type, payload_json, received_at
            FROM execution_events WHERE event_id = ?
        `, input.EventID).Scan(&existing.EventID, &existing.ExecutionID, &existing.LeaseID, &existing.LeaseEpoch, &existing.EventSeq, &existing.EventType, &existing.PayloadJSON, new(string))
		if err == nil {
			if existing.ExecutionID == input.ExecutionID && existing.LeaseID == input.LeaseID && existing.LeaseEpoch == input.LeaseEpoch && existing.EventSeq == input.EventSeq && existing.EventType == input.EventType && existing.PayloadJSON == input.PayloadJSON {
				replayed = true
				if err := tx.QueryRowContext(ctx, `SELECT state FROM task_executions WHERE execution_id = ? AND agent_id=?`, input.ExecutionID, agentID).Scan(&state); err != nil {
					return ErrEventRejected
				}
				return nil
			}
			return ErrEventRejected
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read execution event replay: %w", err)
		}
		var currentState string
		var expired bool
		var nextSequence int64
		err = tx.QueryRowContext(ctx, `
            SELECT e.state, (l.status='EXPIRED' OR l.expires_at<=?), COALESCE((SELECT MAX(event_seq) + 1 FROM execution_events WHERE execution_id = e.execution_id), 1)
            FROM task_executions AS e
            JOIN execution_leases AS l ON l.execution_id = e.execution_id AND l.lease_id = ? AND l.lease_epoch = ?
            WHERE e.execution_id = ? AND e.agent_id = ? AND l.agent_id = ?
              AND (
                  l.status IN ('ISSUED', 'ACKNOWLEDGED', 'ACTIVE') AND l.expires_at > ?
                  OR (l.status='EXPIRED' OR (l.status IN ('ISSUED','ACKNOWLEDGED','ACTIVE') AND l.expires_at <= ?))
                     AND e.state IN ('STARTING','RUNNING','CANCELLING','TIMED_OUT')
                  OR l.status = 'RELEASED' AND e.state = 'FAILED' AND ? = 'RESULT_FACTS_OBSERVED'
                     AND NOT EXISTS (
                         SELECT 1 FROM execution_events AS result_event
                         WHERE result_event.execution_id = e.execution_id
                           AND result_event.event_type = 'RESULT_FACTS_OBSERVED'
                           AND result_event.accepted = 1
                     )
              )
        `, utcText(input.ReceivedAt), input.LeaseID, input.LeaseEpoch, input.ExecutionID, agentID, agentID, utcText(input.ReceivedAt), utcText(input.ReceivedAt), input.EventType).Scan(&currentState, &expired, &nextSequence)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrEventRejected
		}
		if err != nil {
			return fmt.Errorf("read current execution lease: %w", err)
		}
		if expired && currentState != "FAILED" {
			if input.EnvelopeDigest == "" || !validRecoveryOrder(ctx, tx, input) {
				return ErrEventRejected
			}
		}
		if input.EventSeq != nextSequence {
			return ErrEventRejected
		}
		var taskKind string
		if tx.QueryRowContext(ctx, `SELECT t.task_type,t.task_id FROM tasks t JOIN task_executions e ON e.task_id=t.task_id WHERE e.execution_id=?`, input.ExecutionID).Scan(&taskKind, &taskID) != nil || taskKind == directload.TaskType && input.EventType == "PROCESS_CANCELLED" {
			return ErrEventRejected
		}
		if input.EventType == "RESULT_FACTS_OBSERVED" {
			var facts struct {
				NormalImport bool `json:"normalImport"`
				DirectLoad   bool `json:"directLoad"`
			}
			if json.Unmarshal([]byte(input.PayloadJSON), &facts) != nil || (taskKind == importdomain.TaskType) != facts.NormalImport || (taskKind == directload.TaskType) != facts.DirectLoad {
				return ErrEventRejected
			}
		}
		if _, err := tx.ExecContext(ctx, `
            INSERT INTO execution_events(
                event_id, execution_id, lease_id, lease_epoch, event_seq, event_type,
                payload_json, received_at, accepted, rejection_code
            ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, NULL)
        `, input.EventID, input.ExecutionID, input.LeaseID, input.LeaseEpoch, input.EventSeq, input.EventType, input.PayloadJSON, utcText(input.ReceivedAt)); err != nil {
			return fmt.Errorf("append authenticated execution event: %w", err)
		}
		state, previousState = currentState, currentState
		plannedActualMismatch := false
		needsReconciliation := false
		if input.EventType != "LEASE_ACKNOWLEDGED" {
			var err error
			plannedActualMismatch, err = mergeExecutionProcessEvidenceTx(ctx, tx, input.ExecutionID, input)
			if err != nil {
				return err
			}
		}
		facts := execution.EventFacts{Kind: input.EventType}
		facts.DirectLoad = taskKind == directload.TaskType
		if facts.Kind == "PROCESS_CANCELLED" || (facts.DirectLoad && (facts.Kind == "TOOL_TERMINAL_OBSERVED" || facts.Kind == "RESULT_FACTS_OBSERVED" || facts.Kind == "START_REJECTED")) {
			facts.Started = executionHasEvent(ctx, tx, input.ExecutionID, "PROCESS_STARTED")
		}
		switch facts.Kind {
		case "PROCESS_CANCELLED":
			var cancelled struct {
				NoProcess    bool `json:"noProcess"`
				TreeObserved bool `json:"treeObserved"`
			}
			if err := json.Unmarshal([]byte(input.PayloadJSON), &cancelled); err != nil {
				return fmt.Errorf("decode process cancellation projection: %w", err)
			}
			facts.NoProcess, facts.TreeObserved = cancelled.NoProcess, cancelled.TreeObserved
		case "TOOL_TERMINAL_OBSERVED", "RESULT_FACTS_OBSERVED":
			facts.Cancelled = executionHasConfirmedCancellation(ctx, tx, input.ExecutionID)
			facts.Exited = executionHasEvent(ctx, tx, input.ExecutionID, "PROCESS_EXITED")
			if facts.Kind == "TOOL_TERMINAL_OBSERVED" {
				facts.ToolFailed = executionEventTerminal(input.PayloadJSON) == "FAILED"
			} else {
				facts.Result = executionEventResult(input.PayloadJSON)
				if facts.Exited && facts.Result == "VERIFIED" {
					facts.ToolSucceeded = executionHasTerminal(ctx, tx, input.ExecutionID, "SUCCEEDED")
					facts.ArgumentMismatch = facts.ToolSucceeded && executionPlannedActualMatch(ctx, tx, input.ExecutionID) == "MISMATCHED"
				}
			}
		}
		projection := currentState
		if currentState == "TIMED_OUT" {
			projection = "RUNNING"
			if input.EventType == "PROCESS_STARTED" || input.EventType == "START_REJECTED" {
				projection = "STARTING"
			}
		}
		decision, accepted := execution.DecideEvent(projection, facts)
		if !accepted {
			return ErrEventRejected
		}
		if expired && currentState != "FAILED" {
			if err := recordRecoveredEvent(ctx, tx, input, decision); err != nil {
				return err
			}
			if currentState == "TIMED_OUT" {
				return nil
			}
		}
		state = decision.State
		plannedActualMismatch = plannedActualMismatch || decision.ArgumentMismatch
		needsReconciliation = decision.RequiresReview || decision.CancellationUnverified
		switch facts.Kind {
		case "LEASE_ACKNOWLEDGED":
			if _, err := tx.ExecContext(ctx, `UPDATE execution_leases SET status = 'ACKNOWLEDGED', acknowledged_at = ? WHERE execution_id = ? AND lease_id = ? AND lease_epoch = ?`, utcText(input.ReceivedAt), input.ExecutionID, input.LeaseID, input.LeaseEpoch); err != nil {
				return fmt.Errorf("acknowledge execution lease: %w", err)
			}
		case "PROCESS_STARTED":
			if expired {
				break
			}
			if _, err := tx.ExecContext(ctx, `UPDATE execution_leases SET status = 'ACTIVE' WHERE execution_id = ? AND lease_id = ? AND lease_epoch = ?`, input.ExecutionID, input.LeaseID, input.LeaseEpoch); err != nil {
				return fmt.Errorf("activate execution lease: %w", err)
			}
		case "RESULT_FACTS_OBSERVED":
			// EX-I8：结果事实（含 dump.ckpt 存在性）合并为任务级结果摘要，
			// 供详情投影与检查点继续资格判定。
			if err := mergeExecutionResultSummaryTx(ctx, tx, input.ExecutionID, input.ReceivedAt); err != nil {
				return err
			}
		}
		if state != currentState || plannedActualMismatch || needsReconciliation {
			reconcile = plannedActualMismatch || needsReconciliation
			switch {
			case decision.CancellationUnverified || (plannedActualMismatch && input.EventType == "PROCESS_CANCELLED"):
				reconcileCause = servicelog.Cause{Code: "EXECUTION_CANCEL_UNVERIFIED", Message: "进程树终止未确认，执行待核对"}
			case plannedActualMismatch:
				reconcileCause = servicelog.Cause{Code: "EXECUTION_ARGUMENT_DIGEST_MISMATCH", Message: "启动参数摘要与计划不符，执行待核对"}
			case needsReconciliation:
				reconcileCause = servicelog.Cause{Code: "DIRECT_LOAD_RESULT_REQUIRES_REVIEW", Message: "旁路执行失败，提交状态待核对"}
			}
			finishedAt := any(nil)
			if decision.Terminal() {
				finishedAt = utcText(input.ReceivedAt)
			}
			if _, err := tx.ExecContext(ctx, `
                UPDATE task_executions
                SET state = ?, reconciliation_required = CASE WHEN ? THEN 1 WHEN ? THEN 0 ELSE reconciliation_required END,
                    revision = revision + 1, finished_at = COALESCE(?, finished_at),
                    started_at = CASE WHEN ? = 'RUNNING' THEN COALESCE(started_at, ?) ELSE started_at END,
                    updated_at = ?
                WHERE execution_id = ?
            `, state, plannedActualMismatch || needsReconciliation, expired && decision.Terminal() && executionPlannedActualMatch(ctx, tx, input.ExecutionID) != "MISMATCHED", finishedAt, state, utcText(input.ReceivedAt), utcText(input.ReceivedAt), input.ExecutionID); err != nil {
				return fmt.Errorf("project execution state: %w", err)
			}
			if decision.Terminal() {
				if _, err := tx.ExecContext(ctx, `UPDATE execution_leases SET status = 'RELEASED', released_at = ? WHERE execution_id = ? AND lease_id = ? AND lease_epoch = ?`, utcText(input.ReceivedAt), input.ExecutionID, input.LeaseID, input.LeaseEpoch); err != nil {
					return fmt.Errorf("release terminal execution lease: %w", err)
				}
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	fields := []slog.Attr{
		slog.String("task_id", taskID), slog.String("execution_id", input.ExecutionID), slog.String("agent_id", agentID),
		slog.Int64("lease_epoch", input.LeaseEpoch), slog.Int64("event_seq", input.EventSeq), slog.String("event_type", input.EventType),
		slog.String("state", state),
	}
	switch {
	case replayed:
		servicelog.Event(ctx, slog.LevelDebug, "execution", "execution.event_replayed", "已确认重复执行事件", fields...)
	case state != previousState:
		message := "执行状态已更新"
		if state == "FAILED" {
			cause := committedExecutionFailure(input, reconcileCause)
			message = "执行状态更新为失败，" + cause.Message
			fields = append(fields, slog.String("error_code", cause.Code))
		}
		servicelog.Event(ctx, slog.LevelInfo, "execution", "execution.state_changed", message,
			append(fields, slog.String("previous_state", previousState))...)
	default:
		servicelog.Event(ctx, slog.LevelDebug, "execution", "execution.event_committed", "执行事件已持久化", fields...)
	}
	if reconcile {
		servicelog.Event(ctx, slog.LevelWarn, "execution", "execution.reconciliation_required", reconcileCause.Message,
			append(fields, slog.String("error_code", reconcileCause.Code), slog.Bool("reconciliation_required", true))...)
	}
	return state, nil
}

func committedExecutionFailure(input ExecutionEvent, reconciliation servicelog.Cause) servicelog.Cause {
	if input.EventType == "START_REJECTED" {
		return servicelog.Cause{Code: ExecutionErrorStartRejected, Message: "工具启动被拒绝"}
	}
	var payload struct {
		ErrorCode string `json:"errorCode"`
	}
	_ = json.Unmarshal([]byte(input.PayloadJSON), &payload)
	switch payload.ErrorCode {
	case ExecutionErrorProcessExitNonZero:
		return servicelog.Cause{Code: payload.ErrorCode, Message: "工具进程退出码非零"}
	case ExecutionErrorProcessWaitFailed:
		return servicelog.Cause{Code: payload.ErrorCode, Message: "工具退出或脱敏输出未确认"}
	case ExecutionErrorEvidenceUnavailable, normalImportResultEvidenceUnavailable:
		return servicelog.Cause{Code: ExecutionErrorEvidenceUnavailable, Message: "执行证据不完整"}
	case ExecutionErrorResultVerification:
		return servicelog.Cause{Code: payload.ErrorCode, Message: "执行结果核验失败"}
	}
	if reconciliation.Code != "" {
		return reconciliation
	}
	return servicelog.Cause{Code: ExecutionErrorToolFailed, Message: "工具终态未满足成功条件"}
}

func validProjectedExecutionEvent(input ExecutionEvent) bool {
	var payload map[string]any
	if json.Unmarshal([]byte(input.PayloadJSON), &payload) != nil {
		return false
	}
	switch input.EventType {
	case "LEASE_ACKNOWLEDGED", "PROCESS_EXITED":
		return len(payload) == 0 || (input.EventType == "PROCESS_EXITED" && len(payload) == 1 && validExecutionExitCode(payload["exitCode"]))
	case "START_REJECTED":
		if payload["noProcess"] != true {
			return false
		}
		if len(payload) == 1 {
			return true
		}
		return len(payload) == 2 && payload["errorCode"] == ExecutionErrorStartRejected
	case "PROCESS_STARTED":
		if !validExecutionPID(payload["pid"]) || !validExecutionTime(payload["startedAt"]) || !validExecutionDigest(payload["executableDigest"]) || !validExecutionOpaque(payload["bootId"]) {
			return false
		}
		if len(payload) == 4 {
			return true
		}
		return len(payload) == 5 && validExecutionDigest(payload["argvDigest"])
	case "PROCESS_CANCELLED":
		noProcess, noProcessOK := payload["noProcess"].(bool)
		terminationCode, terminationOK := payload["terminationCode"].(string)
		treeObserved, treeOK := payload["treeObserved"].(bool)
		if !noProcessOK || !terminationOK || !treeOK || len(payload) != 3 {
			return false
		}
		if noProcess {
			return terminationCode == "NOT_STARTED" && treeObserved
		}
		return terminationCode == "PROCESS_TREE_TERMINATED" || terminationCode == "CANCEL_FAILED"
	case "TOOL_TERMINAL_OBSERVED":
		terminal, ok := payload["terminal"].(string)
		if !ok || (terminal != "SUCCEEDED" && terminal != "FAILED") {
			return false
		}
		if len(payload) == 1 {
			return true
		}
		return terminal == "FAILED" && len(payload) == 2 && validExecutionErrorCode(payload["errorCode"])
	case "RESULT_FACTS_OBSERVED":
		if payload["directLoad"] == true {
			result := payload["result"]
			_, commitObserved := payload["serverCommitObserved"].(bool)
			return payload["checkpointPresent"] == false && commitObserved && ((result == "VERIFIED" && payload["serverCommitObserved"] == true && len(payload) == 4) || (result == "FAILED" && len(payload) == 5 && validExecutionErrorCode(payload["errorCode"])))
		}
		if payload["normalImport"] == true {
			result := payload["result"]
			// 普通导入结果保留已公布的专用枚举，其他执行类型仍按通用枚举校验。
			return payload["checkpointPresent"] == false && ((result == "VERIFIED" && len(payload) == 3) ||
				(result == "FAILED" && len(payload) == 4 && (validExecutionErrorCode(payload["errorCode"]) || payload["errorCode"] == normalImportResultEvidenceUnavailable)))
		}
		_, checkpointPresent := payload["checkpointPresent"].(bool)
		result, resultOK := payload["result"].(string)
		if !resultOK || (result != "VERIFIED" && result != "FAILED") || !validExecutionCount(payload["fileCount"]) || !validExecutionBytes(payload["totalBytes"]) || !validExecutionOutputFiles(payload["files"]) || !checkpointPresent {
			return false
		}
		if len(payload) == 5 {
			return true
		}
		return result == "FAILED" && len(payload) == 6 && validExecutionErrorCode(payload["errorCode"])
	default:
		return false
	}
}

// validExecutionOutputFiles 只接受受限相对路径清单：数量上限、非负大小、长度与字符集边界。
// 相对路径禁止绝对前缀与回退段，避免把结果事实变成路径探测通道。
func validExecutionOutputFiles(value any) bool {
	items, ok := value.([]any)
	if !ok || len(items) > 100 {
		return false
	}
	for _, raw := range items {
		file, ok := raw.(map[string]any)
		if !ok || len(file) != 2 {
			return false
		}
		path, ok := file["path"].(string)
		if !ok || path == "" || len(path) > 512 || strings.ContainsAny(path, "\x00\r\n") || strings.HasPrefix(path, "/") || strings.Contains(path, "../") || strings.HasSuffix(path, "/..") || strings.Contains(path, "..\\") {
			return false
		}
		if !validExecutionBytes(file["size"]) {
			return false
		}
	}
	return true
}

func validExecutionPID(value any) bool {
	number, ok := value.(float64)
	return ok && number >= 1 && number == float64(int64(number))
}
func validExecutionExitCode(value any) bool {
	number, ok := value.(float64)
	return ok && number >= -1 && number <= 255 && number == float64(int64(number))
}
func validExecutionCount(value any) bool {
	number, ok := value.(float64)
	return ok && number >= 0 && number <= 1_000_000 && number == float64(int64(number))
}
func validExecutionBytes(value any) bool {
	number, ok := value.(float64)
	return ok && number >= 0 && number <= float64(^uint64(0)) && number == float64(uint64(number))
}
func validExecutionTime(value any) bool {
	text, ok := value.(string)
	if !ok {
		return false
	}
	_, err := time.Parse(time.RFC3339Nano, text)
	return err == nil
}
func validExecutionDigest(value any) bool { text, ok := value.(string); return ok && isSHA256(text) }

const normalImportResultEvidenceUnavailable = "EVIDENCE_UNAVAILABLE"

func validExecutionErrorCode(value any) bool {
	text, ok := value.(string)
	if !ok {
		return false
	}
	switch text {
	case ExecutionErrorStartRejected, ExecutionErrorProcessExitNonZero, ExecutionErrorProcessWaitFailed, ExecutionErrorToolFailed, ExecutionErrorResultVerification, ExecutionErrorEvidenceUnavailable, ExecutionErrorCancelledByRequest, ExecutionErrorCancelTimeout, ExecutionErrorCancelFailed:
		return true
	default:
		return false
	}
}
func validExecutionOpaque(value any) bool {
	text, ok := value.(string)
	return ok && validAgentOpaqueValue(text, 256)
}

func executionHasEvent(ctx context.Context, tx *sql.Tx, executionID, eventType string) bool {
	var found int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM execution_events WHERE execution_id = ? AND event_type = ? AND accepted=1`, executionID, eventType).Scan(&found)
	return err == nil && found == 1
}

func executionHasConfirmedCancellation(ctx context.Context, tx *sql.Tx, executionID string) bool {
	var payload string
	if err := tx.QueryRowContext(ctx, `SELECT payload_json FROM execution_events WHERE execution_id = ? AND event_type = 'PROCESS_CANCELLED' AND accepted = 1 ORDER BY event_seq DESC LIMIT 1`, executionID).Scan(&payload); err != nil {
		return false
	}
	var value struct {
		TreeObserved bool `json:"treeObserved"`
	}
	return json.Unmarshal([]byte(payload), &value) == nil && value.TreeObserved
}

func executionHasTerminal(ctx context.Context, tx *sql.Tx, executionID, terminal string) bool {
	var payload string
	err := tx.QueryRowContext(ctx, `SELECT payload_json FROM execution_events WHERE execution_id = ? AND event_type = 'TOOL_TERMINAL_OBSERVED' ORDER BY event_seq DESC LIMIT 1`, executionID).Scan(&payload)
	return err == nil && executionEventTerminal(payload) == terminal
}

// executionPlannedActualMatch 从已持久化的最小进程证据读取命令关系，不解析执行事件原文。
func executionPlannedActualMatch(ctx context.Context, tx *sql.Tx, executionID string) string {
	var raw sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT process_evidence_json FROM task_executions WHERE execution_id = ?`, executionID).Scan(&raw); err != nil || !raw.Valid {
		return "UNAVAILABLE"
	}
	evidence := parseExecutionProcessEvidence(raw.String)
	if evidence == nil || evidence.PlannedActualMatch == "" {
		return "UNAVAILABLE"
	}
	return evidence.PlannedActualMatch
}

func executionEventTerminal(payload string) string {
	var value struct {
		Terminal string `json:"terminal"`
	}
	_ = json.Unmarshal([]byte(payload), &value)
	return value.Terminal
}

func executionEventResult(payload string) string {
	var value struct {
		Result string `json:"result"`
	}
	_ = json.Unmarshal([]byte(payload), &value)
	return value.Result
}

// mergeExecutionProcessEvidenceTx 把进程事件合并为最小安全证据。
// PROCESS_STARTED 只比较 argv 摘要，不保存实际命令；历史事件缺少摘要时保持 UNAVAILABLE。
func mergeExecutionProcessEvidenceTx(ctx context.Context, tx *sql.Tx, executionID string, input ExecutionEvent) (bool, error) {
	var existing sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT process_evidence_json FROM task_executions WHERE execution_id = ?`, executionID).Scan(&existing); err != nil {
		return false, fmt.Errorf("read execution process evidence: %w", err)
	}
	evidence := ExecutionProcessEvidence{}
	if existing.Valid && existing.String != "" {
		if parsed := parseExecutionProcessEvidence(existing.String); parsed != nil {
			evidence = *parsed
		}
	}
	mismatch := false
	switch input.EventType {
	case "START_REJECTED":
		evidence.ErrorCode = ExecutionErrorStartRejected
	case "PROCESS_STARTED":
		var payload struct {
			ArgvDigest string `json:"argvDigest"`
		}
		if err := json.Unmarshal([]byte(input.PayloadJSON), &payload); err != nil {
			return false, fmt.Errorf("decode process start evidence: %w", err)
		}
		if payload.ArgvDigest == "" {
			evidence.PlannedActualMatch = "UNAVAILABLE"
			break
		}
		var argvJSON string
		if err := tx.QueryRowContext(ctx, `SELECT planned_argv_json FROM planned_tasks WHERE task_id = (SELECT task_id FROM task_executions WHERE execution_id = ?)`, executionID).Scan(&argvJSON); err != nil {
			return false, fmt.Errorf("read planned argv for evidence: %w", err)
		}
		var argv []string
		if err := json.Unmarshal([]byte(argvJSON), &argv); err != nil || !validExecutionArgv(argv) {
			return false, ErrEventRejected
		}
		plannedDigest, err := executionArgvDigest(argv)
		if err != nil {
			return false, fmt.Errorf("digest planned argv: %w", err)
		}
		evidence.PlannedArgvDigest = plannedDigest
		evidence.ActualArgvDigest = payload.ArgvDigest
		evidence.PlannedActualMatch = "MATCHED"
		if plannedDigest != payload.ArgvDigest {
			evidence.PlannedActualMatch = "MISMATCHED"
			mismatch = true
		}
	case "PROCESS_CANCELLED":
		var payload struct {
			TreeObserved bool `json:"treeObserved"`
		}
		if err := json.Unmarshal([]byte(input.PayloadJSON), &payload); err != nil {
			return false, fmt.Errorf("decode process cancellation evidence: %w", err)
		}
		if payload.TreeObserved {
			evidence.ErrorCode = ExecutionErrorCancelledByRequest
		} else {
			evidence.ErrorCode = ExecutionErrorCancelFailed
		}
	case "PROCESS_EXITED":
		var payload struct {
			ExitCode int `json:"exitCode"`
		}
		if err := json.Unmarshal([]byte(input.PayloadJSON), &payload); err != nil {
			return false, fmt.Errorf("decode process exit evidence: %w", err)
		}
		evidence.ExitCode = &payload.ExitCode
	case "TOOL_TERMINAL_OBSERVED":
		var payload struct {
			Terminal  string `json:"terminal"`
			ErrorCode string `json:"errorCode"`
		}
		if err := json.Unmarshal([]byte(input.PayloadJSON), &payload); err != nil {
			return false, fmt.Errorf("decode tool terminal evidence: %w", err)
		}
		if payload.Terminal == "FAILED" {
			evidence.ErrorCode = payload.ErrorCode
			if evidence.ErrorCode == "" {
				evidence.ErrorCode = ExecutionErrorToolFailed
			}
		}
	case "RESULT_FACTS_OBSERVED":
		var payload struct {
			Result       string `json:"result"`
			ErrorCode    string `json:"errorCode"`
			NormalImport bool   `json:"normalImport"`
		}
		if err := json.Unmarshal([]byte(input.PayloadJSON), &payload); err != nil {
			return false, fmt.Errorf("decode result evidence: %w", err)
		}
		if payload.Result == "FAILED" {
			evidence.ErrorCode = payload.ErrorCode
			if payload.NormalImport && evidence.ErrorCode == normalImportResultEvidenceUnavailable {
				evidence.ErrorCode = ExecutionErrorEvidenceUnavailable
			}
			if evidence.ErrorCode == "" {
				evidence.ErrorCode = ExecutionErrorResultVerification
			}
		}
	}
	raw, err := json.Marshal(evidence)
	if err != nil {
		return false, fmt.Errorf("encode execution process evidence: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE task_executions SET process_evidence_json = ?, updated_at = ? WHERE execution_id = ?`, string(raw), utcText(input.ReceivedAt), executionID); err != nil {
		return false, fmt.Errorf("write execution process evidence: %w", err)
	}
	return mismatch, nil
}

// parseExecutionProcessEvidence 只接受固定字段和安全范围，损坏或未知值一律不投影。
func parseExecutionProcessEvidence(raw string) *ExecutionProcessEvidence {
	var payload struct {
		ExitCode           *int   `json:"exitCode"`
		PlannedArgvDigest  string `json:"plannedArgvDigest"`
		ActualArgvDigest   string `json:"actualArgvDigest"`
		PlannedActualMatch string `json:"plannedActualMatch"`
		ErrorCode          string `json:"errorCode"`
	}
	if json.Unmarshal([]byte(raw), &payload) != nil {
		return nil
	}
	if payload.ExitCode != nil && (*payload.ExitCode < -1 || *payload.ExitCode > 255) {
		return nil
	}
	if payload.PlannedArgvDigest != "" && !isSHA256(payload.PlannedArgvDigest) {
		return nil
	}
	if payload.ActualArgvDigest != "" && !isSHA256(payload.ActualArgvDigest) {
		return nil
	}
	if payload.PlannedActualMatch != "" && payload.PlannedActualMatch != "MATCHED" && payload.PlannedActualMatch != "MISMATCHED" && payload.PlannedActualMatch != "UNAVAILABLE" {
		return nil
	}
	if payload.ErrorCode != "" && !validExecutionErrorCode(payload.ErrorCode) {
		return nil
	}
	if payload.ExitCode == nil && payload.PlannedArgvDigest == "" && payload.ActualArgvDigest == "" && payload.PlannedActualMatch == "" && payload.ErrorCode == "" {
		return nil
	}
	return &ExecutionProcessEvidence{ExitCode: payload.ExitCode, PlannedArgvDigest: payload.PlannedArgvDigest, ActualArgvDigest: payload.ActualArgvDigest, PlannedActualMatch: payload.PlannedActualMatch, ErrorCode: payload.ErrorCode}
}

// projectTaskOutputLocation 按主体范围裁剪输出位置；授权读者只能看到类型，避免路径成为越权探测通道。
func projectTaskOutputLocation(kind, path string, owner bool) *TaskOutputLocation {
	switch kind {
	case "LOCAL", "OSS", "S3", "COS", "OBS":
	default:
		return &TaskOutputLocation{Kind: "UNAVAILABLE", Redaction: "UNAVAILABLE"}
	}
	if owner && path != "" && len(path) <= 4096 && !strings.ContainsAny(path, "\x00\r\n") {
		return &TaskOutputLocation{Kind: kind, Value: path, Redaction: "FULL"}
	}
	return &TaskOutputLocation{Kind: kind, Redaction: "KIND_ONLY"}
}

// mergeExecutionResultSummaryTx 在同一事务内把已接受的结果事实（含 dump.ckpt 存在性）合并为任务级结果摘要。
// 摘要只含无秘密受控字段；读取失败或字段越界时保持已有摘要不变（失败关闭），不伪造结果。
func mergeExecutionResultSummaryTx(ctx context.Context, tx *sql.Tx, executionID string, observedAt time.Time) error {
	summary := map[string]any{}
	var factsPayload string
	err := tx.QueryRowContext(ctx, `
        SELECT payload_json FROM execution_events
        WHERE execution_id = ? AND event_type = 'RESULT_FACTS_OBSERVED' AND accepted = 1
        ORDER BY event_seq DESC LIMIT 1`, executionID).Scan(&factsPayload)
	if err == nil {
		var facts struct {
			NormalImport         bool   `json:"normalImport"`
			DirectLoad           bool   `json:"directLoad"`
			ServerCommitObserved bool   `json:"serverCommitObserved"`
			ErrorCode            string `json:"errorCode"`
			Result               string `json:"result"`
			FileCount            uint64 `json:"fileCount"`
			TotalBytes           uint64 `json:"totalBytes"`
			CheckpointPresent    bool   `json:"checkpointPresent"`
			Files                []struct {
				Path string `json:"path"`
				Size uint64 `json:"size"`
			} `json:"files"`
		}
		if json.Unmarshal([]byte(factsPayload), &facts) == nil && (facts.Result == "VERIFIED" || facts.Result == "FAILED") {
			summary["result"] = facts.Result
			if facts.DirectLoad {
				summary["directLoad"], summary["checkpointPresent"] = true, false
				// 同表提交观察必须随终态摘要保留，失败不能把已观察提交静默丢弃。
				summary["serverCommitObserved"] = facts.ServerCommitObserved
				if facts.ErrorCode != "" {
					summary["errorCode"] = facts.ErrorCode
				}
			} else if facts.NormalImport {
				summary["normalImport"], summary["checkpointPresent"] = true, false
			} else {
				summary["fileCount"] = facts.FileCount
				summary["totalBytes"] = facts.TotalBytes
				summary["checkpointPresent"] = facts.CheckpointPresent
				files := make([]map[string]any, 0, len(facts.Files))
				for _, file := range facts.Files {
					files = append(files, map[string]any{"path": file.Path, "size": file.Size})
				}
				summary["files"] = files
			}
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read execution result facts: %w", err)
	}
	if len(summary) == 0 {
		return nil
	}
	summary["observedAt"] = utcText(observedAt)
	raw, err := json.Marshal(summary)
	if err != nil {
		return fmt.Errorf("encode execution result summary: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE task_executions SET result_summary_json = ?, updated_at = ? WHERE execution_id = ?`, string(raw), utcText(observedAt), executionID); err != nil {
		return fmt.Errorf("write execution result summary: %w", err)
	}
	return nil
}
