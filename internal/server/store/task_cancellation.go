package store

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"ldp/internal/importdomain"
	"ldp/internal/server/execution"
	"ldp/internal/server/operation"
)

// RequestTaskCancellation 在同一事务内复验任务范围并记录一次有界取消意图。
// 排队任务直接投影为 CANCELLED；已领取任务先进入 CANCELLING，由 Agent 轮询后终止受控进程。
func (s *Store) RequestTaskCancellation(ctx context.Context, input TaskCancellationRequest) (TaskCancellationResult, error) {
	if s == nil || s.db == nil || !validTaskCancellationRequest(input) {
		return TaskCancellationResult{}, ErrEventRejected
	}
	result := TaskCancellationResult{TaskID: input.TaskID}
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var existingDigest, existingExecutionID string
		err := tx.QueryRowContext(ctx, `
            SELECT request_digest, COALESCE(resource_id, '')
            FROM request_idempotency
            WHERE subject_id = ? AND operation = 'CANCEL_TASK' AND idempotency_key = ?
        `, input.SubjectID, input.IdempotencyKey).Scan(&existingDigest, &existingExecutionID)
		if err == nil {
			if existingDigest != input.RequestDigest {
				return ErrIdempotencyConflict
			}
			result.Replayed = true
			result.ExecutionID = existingExecutionID
		} else if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read task cancellation idempotency: %w", err)
		}

		var state, taskDataSourceID, currentExecutionID, taskKind string
		var reconciliation int
		var currentRequestID, currentDeadline sql.NullString
		err = tx.QueryRowContext(ctx, `
            SELECT COALESCE(e.state, 'WAITING_SCHEDULE'), t.data_source_id,
                   COALESCE(e.execution_id, ''), COALESCE(e.reconciliation_required, 0),
                   COALESCE(e.cancellation_request_id, ''), COALESCE(e.cancellation_deadline, ''), t.task_type
            FROM tasks t
            LEFT JOIN task_executions e ON e.task_id = t.task_id
            WHERE t.task_id = ?
              AND EXISTS (SELECT 1 FROM auth_subjects subject WHERE subject.subject_id = ? AND subject.account_status = 'ACTIVE')
              AND ((t.creator_subject_id = ? AND `+managedTaskOwnerRead("t")+`) OR EXISTS (
                  SELECT 1 FROM subject_object_scopes task_scope
                  WHERE task_scope.subject_id = ? AND task_scope.scope_type = 'TASK_OPERATE_BY_DATA_SOURCE' AND `+managedTaskOperatorRead("task_scope")+`
                    AND task_scope.object_id = t.data_source_id
              ))
        `, input.TaskID, input.SubjectID, input.SubjectID, input.SubjectID).Scan(&state, &taskDataSourceID, &currentExecutionID, &reconciliation, &currentRequestID, &currentDeadline, &taskKind)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrDataSourceNotFound
		}
		if err != nil {
			return fmt.Errorf("read task cancellation target: %w", err)
		}
		_ = taskDataSourceID
		// 旁路按表整体提交，本切片没有可靠的用户取消和回滚保证。
		if taskKind != operation.Export && taskKind != importdomain.TaskType {
			return ErrEventRejected
		}
		if result.ExecutionID == "" {
			result.ExecutionID = currentExecutionID
		}
		if result.ExecutionID == "" {
			result.ExecutionID = input.ExecutionID
		}
		result.State = state
		result.CancellationRequestID = currentRequestID.String
		if currentDeadline.Valid {
			result.CancellationDeadline, _ = time.Parse(time.RFC3339Nano, currentDeadline.String)
		}
		result.CancelRequested = state == "CANCELLING"
		decision := execution.DecideCancellation(state, reconciliation != 0)
		if result.Replayed || decision == execution.KeepCurrent {
			if result.Replayed {
				return nil
			}
			if err := insertAudit(ctx, tx, "SUBJECT", input.SubjectID, "TASK_CANCELLATION_NOOP", "TASK", input.TaskID, "SUCCEEDED", input.RequestID, input.Now); err != nil {
				return err
			}
		} else if decision == execution.CancelQueued {
			result.State = "CANCELLED"
			result.CancellationRequestID = input.RequestID
			if _, err := tx.ExecContext(ctx, `
                INSERT INTO task_executions(
                    execution_id, task_id, node_id, agent_id, state, revision,
                    reconciliation_required, process_evidence_json, result_summary_json,
                    cancellation_request_id, cancellation_requested_at, cancellation_deadline, cancellation_reason,
                    created_at, started_at, finished_at, updated_at
                )
                SELECT ?, t.task_id, t.node_id, NULL, 'CANCELLED', 1, 0,
                       json(?), NULL, ?, ?, ?, 'USER_REQUEST', ?, NULL, ?, ?
                FROM tasks t WHERE t.task_id = ?
			`, result.ExecutionID, `{"errorCode":"`+ExecutionErrorCancelledByRequest+`"}`, input.RequestID, utcText(input.Now), utcText(input.Deadline), utcText(input.Now), utcText(input.Now), utcText(input.Now), input.TaskID); err != nil {
				return fmt.Errorf("create cancelled task execution: %w", err)
			}
			if err := insertAudit(ctx, tx, "SUBJECT", input.SubjectID, "TASK_CANCELLED", "TASK", input.TaskID, "SUCCEEDED", input.RequestID, input.Now); err != nil {
				return err
			}
			result.CancelRequested = false
		} else if decision == execution.RequestStop || decision == execution.AwaitStop {
			if decision == execution.RequestStop {
				result.State = "CANCELLING"
				result.CancellationRequestID = input.RequestID
				result.CancellationDeadline = input.Deadline
				result.CancelRequested = true
				if _, err := tx.ExecContext(ctx, `
                    UPDATE task_executions
                    SET state = 'CANCELLING', revision = revision + 1,
                        cancellation_request_id = ?, cancellation_requested_at = ?, cancellation_deadline = ?, cancellation_reason = 'USER_REQUEST', updated_at = ?
                    WHERE execution_id = ? AND state IN ('STARTING', 'RUNNING')
                `, input.RequestID, utcText(input.Now), utcText(input.Deadline), utcText(input.Now), currentExecutionID); err != nil {
					return fmt.Errorf("request task cancellation: %w", err)
				}
				if err := insertAudit(ctx, tx, "SUBJECT", input.SubjectID, "TASK_CANCELLATION_REQUESTED", "TASK_EXECUTION", currentExecutionID, "SUCCEEDED", input.RequestID, input.Now); err != nil {
					return err
				}
			}
			result.CancelRequested = true
		} else {
			return ErrEventRejected
		}
		if !result.Replayed {
			status := 202
			if result.State != "CANCELLING" {
				status = 200
			}
			if _, err := tx.ExecContext(ctx, `
                INSERT INTO request_idempotency(
                    subject_id, operation, idempotency_key, request_digest, result_status,
                    resource_kind, resource_id, response_json, created_at, expires_at
                ) VALUES (?, 'CANCEL_TASK', ?, ?, ?, 'TASK_EXECUTION', ?, '{}', ?, ?)
            `, input.SubjectID, input.IdempotencyKey, input.RequestDigest, status, result.ExecutionID, utcText(input.Now), utcText(input.Now.Add(24*time.Hour))); err != nil {
				return fmt.Errorf("write task cancellation idempotency: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return TaskCancellationResult{}, err
	}
	return result, nil
}

// PollExecutionControl 只返回当前 Agent、租约和信封摘要绑定的取消意图。
// 过期取消请求不会继续等待进程，而是失败关闭为需要核对的 FAILED。
func (s *Store) PollExecutionControl(ctx context.Context, input ExecutionControlPoll) (ExecutionControl, error) {
	if s == nil || s.db == nil || !validExecutionControlPoll(input) {
		return ExecutionControl{}, ErrEventRejected
	}
	control := ExecutionControl{}
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var state, requestID, deadline string
		err := tx.QueryRowContext(ctx, `
                SELECT e.state, COALESCE(e.cancellation_request_id, ''), COALESCE(e.cancellation_deadline, '')
                FROM task_executions e
	            JOIN execution_leases l ON l.execution_id = e.execution_id AND l.lease_id = ? AND l.lease_epoch = ?
	            WHERE e.execution_id = ? AND e.agent_id = ? AND l.agent_id = ?
	              AND l.status IN ('ISSUED', 'ACKNOWLEDGED', 'ACTIVE') AND l.expires_at > ?
	        `, input.LeaseID, input.LeaseEpoch, input.ExecutionID, input.AgentID, input.AgentID, utcText(input.Now)).Scan(
			&state, &requestID, &deadline,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrEventRejected
		}
		if err != nil {
			return fmt.Errorf("read execution cancellation control: %w", err)
		}
		expectedDigest, err := executionTaskEnvelopeDigest(ctx, tx, input.ExecutionID, nil)
		if err != nil || subtle.ConstantTimeCompare([]byte(expectedDigest), []byte(input.EnvelopeDigest)) != 1 {
			return ErrEventRejected
		}
		if state != "CANCELLING" || requestID == "" || deadline == "" {
			return nil
		}
		deadlineAt, err := time.Parse(time.RFC3339Nano, deadline)
		if err != nil {
			return ErrEventRejected
		}
		if !deadlineAt.After(input.Now) {
			evidence := `{"errorCode":"` + ExecutionErrorCancelTimeout + `"}`
			if _, err := tx.ExecContext(ctx, `
                UPDATE task_executions SET state = 'FAILED', reconciliation_required = 1, process_evidence_json = json(?), finished_at = ?, updated_at = ?
                WHERE execution_id = ? AND state = 'CANCELLING'
            `, evidence, utcText(input.Now), utcText(input.Now), input.ExecutionID); err != nil {
				return fmt.Errorf("project cancellation timeout: %w", err)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE execution_leases SET status = 'RELEASED', released_at = ? WHERE execution_id = ? AND lease_id = ? AND lease_epoch = ?`, utcText(input.Now), input.ExecutionID, input.LeaseID, input.LeaseEpoch); err != nil {
				return fmt.Errorf("release cancellation timeout lease: %w", err)
			}
			return insertAudit(ctx, tx, "SYSTEM", serverAuditActor, "TASK_CANCELLATION_TIMEOUT", "TASK_EXECUTION", input.ExecutionID, "FAILED", "cancel-timeout-"+input.ExecutionID, input.Now)
		}
		control.CancelRequested = true
		control.CancellationRequestID = requestID
		control.CancellationDeadline = deadlineAt
		return nil
	})
	if err != nil {
		return ExecutionControl{}, err
	}
	return control, nil
}
