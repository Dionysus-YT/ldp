package store

import (
	"context"
	"database/sql"
	"errors"

	"ldp/internal/server/task"
)

// ErrTaskSubmissionConflict 表示同一草稿修订已经冻结任务，不能以新请求再次执行。
var ErrTaskSubmissionConflict = errors.New("draft revision has already been submitted")

// TaskSubmissionLookup 绑定原始提交意图；只读取回执，不重新校验已消费证明的时效。
type TaskSubmissionLookup = task.TaskSubmissionLookup

func taskSubmissionOperation(kind string) string {
	switch kind {
	case "OBLOADER_NORMAL_IMPORT":
		return "SUBMIT_NORMAL_IMPORT_DRAFT"
	case "OBLOADER_DIRECT_LOAD":
		return "SUBMIT_DIRECT_LOAD_DRAFT"
	case "OBDUMPER_EXPORT":
		return "SUBMIT_EXPORT_DRAFT"
	default:
		return ""
	}
}

// 两个消费维度使用与部分唯一索引完全相同的谓词，避免按草稿查回执时扫描全部任务。
func submissionScope(proof string) (string, []any) {
	if proof != "" {
		return "s.task_type='OBLOADER_DIRECT_LOAD' AND s.precheck_id=?", []any{proof}
	}
	return "s.task_type IN ('OBDUMPER_EXPORT','OBLOADER_NORMAL_IMPORT')", nil
}

// LookupTaskSubmission 在当前所有者与权限范围内找回原回执，不能以历史成功绕过撤权。
func (s *Store) LookupTaskSubmission(ctx context.Context, input TaskSubmissionLookup) (TaskSubmissionResult, error) {
	if (input.TaskType != "OBDUMPER_EXPORT" && input.TaskType != "OBLOADER_NORMAL_IMPORT" && input.TaskType != "OBLOADER_DIRECT_LOAD") || input.SubjectID == "" || input.DraftID == "" || input.DraftRevision < 1 || input.PrecheckID == "" || len(input.IdempotencyKey) < 16 || len(input.IdempotencyKey) > 200 || !isSHA256(input.RequestDigest) {
		return TaskSubmissionResult{}, ErrIdempotencyConflict
	}
	var result TaskSubmissionResult
	// 只读快照统一回执与权限事实；新冻结仍在 submitTaskTx 的写事务内再次检查消费状态。
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	err = func() error {
		var digest, id string
		err := tx.QueryRowContext(ctx, `SELECT request_digest,COALESCE(resource_id,'') FROM request_idempotency WHERE subject_id=? AND operation=? AND idempotency_key=?`, input.SubjectID, taskSubmissionOperation(input.TaskType), input.IdempotencyKey).Scan(&digest, &id)
		if err == nil {
			if digest != input.RequestDigest {
				return ErrIdempotencyConflict
			}
			var matched bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks t JOIN precheck_runs p ON p.precheck_id=t.precheck_id JOIN task_drafts d ON d.draft_id=p.draft_id WHERE t.task_id=? AND t.creator_subject_id=? AND t.task_type=? AND p.draft_id=? AND p.draft_revision=? AND p.precheck_id=? AND d.owner_subject_id=? AND d.deleted_at IS NULL)`, id, input.SubjectID, input.TaskType, input.DraftID, input.DraftRevision, input.PrecheckID, input.SubjectID).Scan(&matched); err != nil {
				return err
			}
			if !matched {
				return ErrIdempotencyConflict
			}
			if err := authorizeTaskSubmissionReceipt(ctx, tx, id, input.SubjectID); err != nil {
				return err
			}
			result = TaskSubmissionResult{TaskID: id, Replayed: true}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// 只检查首次受理，不将检查点继续视为草稿消费。旁路按证明区分。
		var existing, proof string
		if input.TaskType == "OBLOADER_DIRECT_LOAD" {
			proof = input.PrecheckID
		}
		scope, args := submissionScope(proof)
		args = append([]any{input.DraftID, input.DraftRevision, input.SubjectID}, args...)
		err = tx.QueryRowContext(ctx, `SELECT s.task_id FROM task_submissions s
 JOIN task_drafts d ON d.draft_id=s.draft_id
 WHERE s.draft_id=? AND s.draft_revision=? AND d.owner_subject_id=? AND d.deleted_at IS NULL
 AND `+scope, args...).Scan(&existing)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := authorizeTaskSubmissionReceipt(ctx, tx, existing, input.SubjectID); err != nil {
			return err
		}
		return ErrTaskSubmissionConflict
	}()
	if err == nil {
		err = tx.Commit()
	}
	return result, err
}

// authorizeTaskSubmissionReceipt 在同一事务内复验当前提交权限，不要求历史证明或凭据仍有效。
func authorizeTaskSubmissionReceipt(ctx context.Context, tx *sql.Tx, id, subject string) error {
	var allowed bool
	if err := tx.QueryRowContext(ctx, `SELECT `+taskPermissionEligibility("t")+` FROM tasks t WHERE t.task_id=? AND t.creator_subject_id=?`, id, subject).Scan(&allowed); err != nil || !allowed {
		return ErrClaimIneligible
	}
	return nil
}

// 原始受理以消费记录为准，派生执行不参与草稿回执查询。
func (s *Store) submittedDraftTaskID(ctx context.Context, owner, draft string, revision int64) (string, error) {
	return s.submittedTaskID(ctx, owner, draft, revision, "")
}

func (s *Store) submittedTaskID(ctx context.Context, owner, draft string, revision int64, proof string) (string, error) {
	var id string
	scope, args := submissionScope(proof)
	args = append([]any{draft, revision, owner, owner}, args...)
	err := s.db.QueryRowContext(ctx, `SELECT t.task_id FROM task_submissions s JOIN tasks t ON t.task_id=s.task_id
 JOIN task_drafts d ON d.draft_id=s.draft_id
 WHERE s.draft_id=? AND s.draft_revision=? AND t.creator_subject_id=? AND d.owner_subject_id=? AND d.deleted_at IS NULL
 AND `+scope+" AND "+taskPermissionEligibility("t"), args...).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// MatchesSubmissionReceipt 只为原主体、原证明和原键投影已受理结果，读取不产生新提交。
func (s *Store) MatchesSubmissionReceipt(ctx context.Context, owner, proof, id, key string) bool {
	if len(key) < 16 || len(key) > 200 || id == "" {
		return false
	}
	var ok bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM request_idempotency i JOIN task_submissions s ON s.task_id=i.resource_id
 JOIN tasks t ON t.task_id=s.task_id JOIN task_drafts d ON d.draft_id=s.draft_id
 WHERE i.subject_id=? AND i.idempotency_key=? AND i.resource_kind='TASK'
 AND s.precheck_id=? AND s.task_id=? AND t.creator_subject_id=i.subject_id AND d.owner_subject_id=i.subject_id AND d.deleted_at IS NULL
 AND i.operation=CASE s.task_type WHEN 'OBDUMPER_EXPORT' THEN 'SUBMIT_EXPORT_DRAFT' WHEN 'OBLOADER_NORMAL_IMPORT' THEN 'SUBMIT_NORMAL_IMPORT_DRAFT' WHEN 'OBLOADER_DIRECT_LOAD' THEN 'SUBMIT_DIRECT_LOAD_DRAFT' END
 AND `+taskPermissionEligibility("t")+")", owner, key, proof, id).Scan(&ok)
	return err == nil && ok
}
