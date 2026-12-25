package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"ldp/internal/directload"
)

// SubmitTaskIdempotent 在同一事务中写入不可变任务、审计和幂等结果。
func (s *Store) SubmitTaskIdempotent(ctx context.Context, input TaskSubmission, idempotencyKey, requestDigest string) (TaskSubmissionResult, error) {
	if err := validateTaskSubmission(input); err != nil {
		return TaskSubmissionResult{}, err
	}
	if len(idempotencyKey) < 16 || !isSHA256(requestDigest) {
		return TaskSubmissionResult{}, errors.New("task submission idempotency is invalid")
	}
	result := TaskSubmissionResult{TaskID: input.TaskID}
	operation := taskSubmissionOperation(input.TaskType)
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var digest, existingID string
		err := tx.QueryRowContext(ctx, `SELECT request_digest, COALESCE(resource_id, '') FROM request_idempotency WHERE subject_id = ? AND operation = ? AND idempotency_key = ?`, input.CreatorSubjectID, operation, idempotencyKey).Scan(&digest, &existingID)
		if err == nil {
			if digest != requestDigest {
				return ErrIdempotencyConflict
			}
			if err := authorizeTaskSubmissionReceipt(ctx, tx, existingID, input.CreatorSubjectID); err != nil {
				return err
			}
			result.TaskID, result.Replayed = existingID, true
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read task submission idempotency: %w", err)
		}
		if err := s.submitTaskTx(ctx, tx, input); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO request_idempotency(subject_id, operation, idempotency_key, request_digest, result_status, resource_kind, resource_id, response_json, created_at, expires_at) VALUES (?, ?, ?, ?, 201, 'TASK', ?, '{}', ?, ?)`, input.CreatorSubjectID, operation, idempotencyKey, requestDigest, input.TaskID, utcText(input.SubmittedAt), utcText(input.SubmittedAt.Add(24*time.Hour))); err != nil {
			return fmt.Errorf("write task submission idempotency: %w", err)
		}
		return nil
	})
	return result, err
}

// submitTaskTx 在写事务内复核资格并冻结任务。
func (s *Store) submitTaskTx(ctx context.Context, tx *sql.Tx, input TaskSubmission) error {
	precheck, err := readStoredPrecheck(ctx, tx, input.PrecheckID)
	if errors.Is(err, ErrPrecheckLeaseRejected) {
		return ErrPrecheckInvalid
	}
	if err != nil {
		return err
	}
	// 普通导入/导出同一草稿修订只能冻结一次；旁路继续使用其独立证明消费规则。
	if input.TaskType != directload.TaskType {
		var consumed bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM task_submissions WHERE draft_id=? AND draft_revision=? AND task_type IN ('OBDUMPER_EXPORT','OBLOADER_NORMAL_IMPORT'))`, precheck.Binding.DraftID, precheck.Binding.DraftRevision).Scan(&consumed); err != nil {
			return err
		}
		if consumed {
			return ErrTaskSubmissionConflict
		}
	}
	sysReference, validSys := snapshotSysCredential(input.SnapshotJSON)
	if !validSys || sysReference.CredentialID != precheck.Binding.SysCredentialID || sysReference.Revision != precheck.Binding.SysCredentialRevision {
		return ErrPrecheckInvalid
	}
	if err := validateCurrentPrecheckBinding(ctx, tx, precheck.Binding.BindingAgentID, precheck.Binding); err != nil {
		if errors.Is(err, ErrPrecheckLeaseRejected) {
			return ErrPrecheckInvalid
		}
		return err
	}
	// 提交必须取得当前清单及当前静态额度证据。
	if err := validateSubmissionPrecheckProof(ctx, tx, precheck.Binding); err != nil {
		return err
	}
	if err := validateTaskPrecheckKind(ctx, tx, input, precheck.Binding); err != nil {
		return err
	}
	expert := submissionNeedsExpert(input)
	permissionRevision, permissionSnapshot, err := taskSubmissionPermissions(ctx, tx, input.CreatorSubjectID, input.DataSourceID, input.NodeID, input.TaskType, expert)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `
            INSERT INTO tasks(
                task_id, creator_subject_id, data_source_id, node_id, precheck_id,
                credential_id, credential_revision, config_fingerprint, tool_version,
                metadata_version, capability_version, snapshot_version, snapshot_json, storage_credential_id, storage_credential_revision,
                parent_task_id, derivation_kind, submitted_at, task_type,
                submitted_permission_revision, submitted_permission_scope_json
            )
            SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, ?
            WHERE EXISTS (
                SELECT 1
                FROM precheck_runs
                WHERE precheck_id = ?
                  AND status = 'SUCCEEDED'
                  AND integrity_status = 'COMPLETE'
                  AND data_source_id = ?
                  AND node_id = ?
                  AND credential_id = ?
                  AND credential_revision = ?
                  AND config_fingerprint = ?
                  AND valid_until > ?
			  AND node_facts_revision > 0
			  AND binding_agent_id IS NOT NULL
			  AND binding_digest IS NOT NULL
			  AND length(binding_digest) = 64
			  AND binding_digest NOT GLOB '*[^0-9a-f]*'
			  AND EXISTS (
			      SELECT 1
			      FROM agents AS binding_agent
			      JOIN execution_nodes AS binding_node ON binding_node.node_id = binding_agent.node_id
			      WHERE binding_agent.agent_id = precheck_runs.binding_agent_id
			        AND binding_agent.node_id = precheck_runs.node_id
			        AND binding_agent.status = 'ACTIVE'
			        AND binding_agent.facts_revision = precheck_runs.node_facts_revision
			        AND binding_node.management_state = 'ENABLED'
			  )
            )
        `,
		input.TaskID, input.CreatorSubjectID, input.DataSourceID, input.NodeID, input.PrecheckID,
		input.CredentialID, input.CredentialRevision, input.ConfigFingerprint, input.ToolVersion,
		input.MetadataVersion, input.CapabilityVersion, input.SnapshotVersion, input.SnapshotJSON, nullableString(input.StorageCredentialID), nullableInt64(input.StorageCredentialRevision),
		input.ParentTaskID, input.DerivationKind, utcText(input.SubmittedAt), input.TaskType,
		permissionRevision, permissionSnapshot,
		input.PrecheckID, input.DataSourceID, input.NodeID, input.CredentialID,
		input.CredentialRevision, input.ConfigFingerprint, utcText(input.SubmittedAt),
	)
	if err != nil {
		return fmt.Errorf("insert immutable task: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read task submission result: %w", err)
	}
	if affected != 1 {
		return ErrPrecheckInvalid
	}
	// 草稿消费、冻结、展示事实和审计共享事务，任何一步失败均不得留下回执。
	submission, err := tx.ExecContext(ctx, `INSERT INTO task_submissions(task_id,task_type,draft_id,draft_revision,precheck_id)
        VALUES(?,?,?,?,?) ON CONFLICT DO NOTHING`, input.TaskID, input.TaskType, precheck.Binding.DraftID, precheck.Binding.DraftRevision, input.PrecheckID)
	if err != nil {
		return fmt.Errorf("record task submission: %w", err)
	}
	if n, err := submission.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrTaskSubmissionConflict
	}
	if err := insertExecutionPlan(ctx, tx, input, expert); err != nil {
		return err
	}
	if err := insertTaskDisplayFacts(ctx, tx, input.TaskID, input.DataSourceID, input.NodeID, utcText(input.SubmittedAt)); err != nil {
		return err
	}
	if err := insertAudit(ctx, tx, "SUBJECT", input.AuditActorID, "TASK_SUBMITTED", "TASK", input.TaskID, "SUCCEEDED", input.RequestID, input.SubmittedAt); err != nil {
		return err
	}
	return nil
}
