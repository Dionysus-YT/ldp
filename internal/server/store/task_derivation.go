package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// GetAuthorizedTaskDerivationSource 只在当前主体拥有任务或具备对应数据源任务范围时
// 返回派生操作需要的冻结任务事实（配置/argv/执行摘要，不含凭据明文与日志原文）。
// 无权对象与不存在对象使用同一错误。
func (s *Store) GetAuthorizedTaskDerivationSource(ctx context.Context, taskID, subjectID string) (TaskDerivationSource, error) {
	if s == nil || s.db == nil {
		return TaskDerivationSource{}, errors.New("SQLite store is nil")
	}
	if strings.TrimSpace(taskID) == "" || strings.TrimSpace(subjectID) == "" {
		return TaskDerivationSource{}, ErrDataSourceNotFound
	}
	return queryTaskDerivationSource(ctx, s.db, taskID, subjectID, "read authorized task derivation source")
}

// DeriveTaskFromCheckpoint 从失败导出任务的冻结快照创建检查点继续任务：
// 新任务继承原快照/凭据/节点/预检查绑定，追加官方 --retry，并记录 parent_task_id/derivation_kind。
// 资格条件：执行终态 FAILED、结果摘要确认 dump.ckpt 存在、原预检查曾成功完成。
// 当前事实（数据源/凭据/节点/Agent 事实版本）仍在领取执行时由 ClaimNextExecution 复验。
func (s *Store) DeriveTaskFromCheckpoint(ctx context.Context, input CheckpointResumeDerivation) (CheckpointResumeResult, error) {
	if err := validateCheckpointResumeDerivation(input); err != nil {
		return CheckpointResumeResult{}, err
	}
	result := CheckpointResumeResult{TaskID: input.TaskID}
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var digest, existingID string
		err := tx.QueryRowContext(ctx, `
            SELECT request_digest, COALESCE(resource_id, '')
            FROM request_idempotency
            WHERE subject_id = ? AND operation = 'RESUME_EXPORT_TASK' AND idempotency_key = ?`,
			input.CreatorSubjectID, input.IdempotencyKey).Scan(&digest, &existingID)
		switch {
		case err == nil:
			if digest != input.RequestDigest {
				return ErrIdempotencyConflict
			}
			result.TaskID, result.Replayed = existingID, true
			if err := tx.QueryRowContext(ctx, `SELECT node_id FROM tasks WHERE task_id = ?`, existingID).Scan(&result.NodeID); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return ErrCheckpointResumeUnavailable
				}
				return fmt.Errorf("read checkpoint resume replay node: %w", err)
			}
			return nil
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("read checkpoint resume idempotency: %w", err)
		}
		source, err := readTaskDerivationSourceTx(ctx, tx, input.SourceTaskID, input.CreatorSubjectID)
		if err != nil {
			return err
		}
		result.NodeID = source.NodeID
		// 检查点继续仅属于导出；导入快照不能借历史结果字段转为导出并追加 --retry。
		if source.TaskType != "OBDUMPER_EXPORT" || source.ReconciliationRequired || source.State != "FAILED" || source.ResultSummary == nil || !source.ResultSummary.CheckpointPresent {
			return ErrCheckpointResumeUnavailable
		}
		var precheckStatus, precheckIntegrity string
		if err := tx.QueryRowContext(ctx, `SELECT status, integrity_status FROM precheck_runs WHERE precheck_id = ?`, source.PrecheckID).Scan(&precheckStatus, &precheckIntegrity); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrPrecheckInvalid
			}
			return fmt.Errorf("read checkpoint resume precheck: %w", err)
		}
		if precheckStatus != "SUCCEEDED" || precheckIntegrity != "COMPLETE" {
			return ErrPrecheckInvalid
		}
		var argv []string
		if err := json.Unmarshal([]byte(source.PlannedArgvJSON), &argv); err != nil || len(argv) == 0 {
			return ErrCheckpointResumeUnavailable
		}
		for _, token := range argv {
			if token == "--retry" {
				return ErrCheckpointResumeUnavailable
			}
		}
		resumedArgv := append(append([]string(nil), argv...), "--retry")
		if !validExecutionArgv(resumedArgv) {
			return ErrCheckpointResumeUnavailable
		}
		resumedArgvJSON, err := json.Marshal(resumedArgv)
		if err != nil {
			return fmt.Errorf("encode checkpoint resume argv: %w", err)
		}
		// 脱敏命令只追加固定官方令牌；原命令已通过密码遮蔽校验。
		resumedCommand := strings.TrimSpace(source.PlannedCommandRedacted) + " --retry"
		expertRequired, err := resumedTaskNeedsExpert(ctx, tx, source)
		if err != nil {
			return err
		}
		permissionRevision, permissionSnapshot, err := taskSubmissionPermissions(ctx, tx, input.CreatorSubjectID, source.DataSourceID, source.NodeID, source.TaskType, expertRequired)
		if err != nil {
			return err
		}
		insert, err := tx.ExecContext(ctx, `
            INSERT INTO tasks(
                task_id, creator_subject_id, data_source_id, node_id, precheck_id,
                credential_id, credential_revision, config_fingerprint, tool_version,
                metadata_version, capability_version, snapshot_version, snapshot_json, storage_credential_id, storage_credential_revision,
                task_type, parent_task_id, derivation_kind, submitted_at, submitted_permission_revision, submitted_permission_scope_json
            ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'CHECKPOINT_RESUME', ?, ?, ?)
        `, input.TaskID, input.CreatorSubjectID, source.DataSourceID, source.NodeID, source.PrecheckID,
			source.CredentialID, source.CredentialRevision, source.ConfigFingerprint, source.ToolVersion,
			source.MetadataVersion, source.CapabilityVersion, source.SnapshotVersion, source.SnapshotJSON, nullableString(source.StorageCredentialID), nullableInt64(source.StorageCredentialRevision),
			source.TaskType, source.TaskID, utcText(input.Now), permissionRevision, permissionSnapshot)
		if err != nil {
			return fmt.Errorf("insert checkpoint resume task: %w", err)
		}
		affected, err := insert.RowsAffected()
		if err != nil {
			return fmt.Errorf("read checkpoint resume insert result: %w", err)
		}
		if affected != 1 {
			return ErrCheckpointResumeUnavailable
		}
		if err := insertExecutionPlan(ctx, tx, TaskSubmission{TaskID: input.TaskID, TaskType: source.TaskType,
			NodeID: source.NodeID, DataSourceID: source.DataSourceID, PrecheckID: source.PrecheckID, StorageCredentialID: source.StorageCredentialID,
			ConfigFingerprint: source.ConfigFingerprint, ToolVersion: source.ToolVersion, MetadataVersion: source.MetadataVersion, CapabilityVersion: source.CapabilityVersion,
			SnapshotJSON: source.SnapshotJSON, PlannedArgvJSON: string(resumedArgvJSON), PlannedCommandRedacted: resumedCommand}, expertRequired); err != nil {
			return err
		}
		if err := insertTaskDisplayFacts(ctx, tx, input.TaskID, source.DataSourceID, source.NodeID, utcText(input.Now)); err != nil {
			return err
		}
		if err := insertAudit(ctx, tx, "SUBJECT", input.AuditActorID, "TASK_RESUMED_FROM_CHECKPOINT", "TASK", input.TaskID, "SUCCEEDED", input.RequestID, input.Now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
            INSERT INTO request_idempotency(
                subject_id, operation, idempotency_key, request_digest, result_status,
                resource_kind, resource_id, response_json, created_at, expires_at
            ) VALUES (?, 'RESUME_EXPORT_TASK', ?, ?, 201, 'TASK', ?, '{}', ?, ?)
        `, input.CreatorSubjectID, input.IdempotencyKey, input.RequestDigest, input.TaskID,
			utcText(input.Now), utcText(input.Now.Add(24*time.Hour))); err != nil {
			return fmt.Errorf("write checkpoint resume idempotency: %w", err)
		}
		return nil
	})
	if err != nil {
		return CheckpointResumeResult{}, err
	}
	return result, nil
}

// readTaskDerivationSourceTx 在同一事务内按授权谓词读取冻结任务事实（与 GetAuthorizedTaskDerivationSource 同口径）。
func readTaskDerivationSourceTx(ctx context.Context, tx *sql.Tx, taskID, subjectID string) (TaskDerivationSource, error) {
	return queryTaskDerivationSource(ctx, tx, taskID, subjectID, "read task derivation source")
}

// queryTaskDerivationSource 在调用方提供的连接或事务上使用同一授权谓词和冻结字段投影。
func queryTaskDerivationSource(ctx context.Context, reader sqlQueryReader, taskID, subjectID, readErrorPrefix string) (TaskDerivationSource, error) {
	var source TaskDerivationSource
	var submittedAt string
	var resultSummaryJSON sql.NullString
	var storageCredentialID sql.NullString
	var storageCredentialRevision sql.NullInt64
	err := reader.QueryRowContext(ctx, `
        SELECT t.task_id, t.creator_subject_id, t.data_source_id, t.node_id, t.precheck_id,
               t.credential_id, t.credential_revision, t.config_fingerprint, t.tool_version,
               t.metadata_version, t.capability_version, t.snapshot_version, t.snapshot_json,
               t.planned_argv_json, t.planned_command_redacted, COALESCE(e.state, 'WAITING_SCHEDULE'), CASE WHEN e.reconciliation_required = 1 OR json_extract(e.process_evidence_json, '$.plannedActualMatch') = 'MISMATCHED' THEN 1 ELSE 0 END,
               COALESCE(t.parent_task_id, ''), COALESCE(t.derivation_kind, ''), t.submitted_at,
               e.result_summary_json, t.storage_credential_id, t.storage_credential_revision, t.task_type
        FROM planned_tasks t
        LEFT JOIN task_executions e ON e.task_id = t.task_id
        WHERE t.task_id = ?
          AND EXISTS (
              SELECT 1 FROM auth_subjects subject
              WHERE subject.subject_id = ? AND subject.account_status = 'ACTIVE'
          )
          AND (
              t.creator_subject_id = ?
              OR EXISTS (
                  SELECT 1 FROM subject_object_scopes task_scope
                  WHERE task_scope.subject_id = ?
                    AND task_scope.scope_type = 'TASK_OPERATE_BY_DATA_SOURCE' AND `+managedTaskOperatorRead("task_scope")+`
                    AND task_scope.object_id = t.data_source_id
              )
          )
    `, taskID, subjectID, subjectID, subjectID).Scan(&source.TaskID, &source.CreatorSubjectID, &source.DataSourceID, &source.NodeID,
		&source.PrecheckID, &source.CredentialID, &source.CredentialRevision, &source.ConfigFingerprint, &source.ToolVersion,
		&source.MetadataVersion, &source.CapabilityVersion, &source.SnapshotVersion, &source.SnapshotJSON,
		&source.PlannedArgvJSON, &source.PlannedCommandRedacted, &source.State, &source.ReconciliationRequired,
		&source.ParentTaskID, &source.DerivationKind, &submittedAt, &resultSummaryJSON,
		&storageCredentialID, &storageCredentialRevision, &source.TaskType)
	if errors.Is(err, sql.ErrNoRows) {
		return TaskDerivationSource{}, ErrDataSourceNotFound
	}
	if err != nil {
		return TaskDerivationSource{}, fmt.Errorf("%s: %w", readErrorPrefix, err)
	}
	source.ResultSummary = parseExecutionResultSummary(resultSummaryJSON)
	if source.SubmittedAt, err = parseTaskListTime(submittedAt, true); err != nil {
		return TaskDerivationSource{}, fmt.Errorf("parse task derivation submission time: %w", err)
	}
	if storageCredentialID.Valid {
		source.StorageCredentialID = storageCredentialID.String
	}
	if storageCredentialRevision.Valid {
		source.StorageCredentialRevision = storageCredentialRevision.Int64
	}
	if source.State == "WAITING_SCHEDULE" {
		if err := reader.QueryRowContext(ctx, `SELECT NOT (`+currentTaskCredentials+`) FROM tasks t WHERE task_id=?`, taskID).Scan(&source.CredentialRotated); err != nil {
			return TaskDerivationSource{}, err
		}
	}
	return source, nil
}

// validateCheckpointResumeDerivation 校验检查点继续请求的固定输入。
func validateCheckpointResumeDerivation(input CheckpointResumeDerivation) error {
	if validAgentOpaqueValue(input.TaskID, 256) && validAgentOpaqueValue(input.CreatorSubjectID, 256) && validAgentOpaqueValue(input.AuditActorID, 256) && validAgentOpaqueValue(input.SourceTaskID, 256) && validAgentOpaqueValue(input.RequestID, 256) && validAgentOpaqueValue(input.IdempotencyKey, 256) && isSHA256(input.RequestDigest) && !input.Now.IsZero() {
		return nil
	}
	return errors.New("checkpoint resume derivation is invalid")
}
