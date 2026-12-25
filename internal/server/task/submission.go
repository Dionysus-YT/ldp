// Package task 编排服务端任务用例，事务由调用方提供。
package task

import (
	"context"
	"time"

	"ldp/internal/commandgen"
	"ldp/internal/server/plan"
)

// 回执恢复先于时效判断。新冻结仍由写事务复查当前权限、证明与消费范围。
func CurrentProof(run PrecheckRun, now time.Time) bool {
	return run.Status == "SUCCEEDED" && run.IntegrityStatus == "COMPLETE" && run.ValidUntil.After(now)
}

// SubmissionWriter 只允许以原意图执行原子提交。
type SubmissionWriter interface {
	SubmitTaskIdempotent(context.Context, TaskSubmission, string, string) (TaskSubmissionResult, error)
}

// Submit 在新冻结前验证绑定，专属规则由各业务入口核验，事务内仍须重新检查。
// 计划只由本次生成器结果构造，不接受外部传入的命令、版本或指纹。
func Submit(ctx context.Context, writer SubmissionWriter, requestID string, now time.Time, intent TaskSubmissionLookup, run PrecheckRun, preview commandgen.Result, input TaskSubmission) (TaskSubmissionResult, error) {
	if intent.SubjectID == "" || intent.PrecheckID == "" || intent.DraftID == "" || intent.DraftRevision < 1 || preview.ConfigFingerprint == "" {
		return TaskSubmissionResult{}, ErrPrecheckInvalid
	}
	if !CurrentProof(run, now) || run.DraftID != intent.DraftID || run.DraftRevision != intent.DraftRevision || run.PrecheckID != intent.PrecheckID || run.ConfigFingerprint != preview.ConfigFingerprint {
		return TaskSubmissionResult{}, ErrPrecheckInvalid
	}
	frozen, err := plan.Freeze(intent.TaskType, preview)
	if err != nil {
		return TaskSubmissionResult{}, ErrPrecheckInvalid
	}
	input.HeapBytes = frozen.HeapBytes
	input.PlannedArgvJSON = frozen.ArgvJSON
	input.TaskType = frozen.TaskType
	input.CreatorSubjectID = intent.SubjectID
	input.AuditActorID = intent.SubjectID
	input.RequestID = requestID
	input.SubmittedAt = now
	input.PrecheckID = run.PrecheckID
	input.CredentialID = run.CredentialID
	input.CredentialRevision = run.CredentialRevision
	input.ConfigFingerprint = frozen.ConfigFingerprint
	input.ToolVersion = frozen.ToolVersion
	input.MetadataVersion = frozen.MetadataVersion
	input.CapabilityVersion = frozen.CapabilityVersion
	input.PlannedCommandRedacted = frozen.RedactedCommand
	return writer.SubmitTaskIdempotent(ctx, input, intent.IdempotencyKey, intent.RequestDigest)
}

type ReceiptReader interface {
	LookupTaskSubmission(context.Context, TaskSubmissionLookup) (TaskSubmissionResult, error)
}

// Begin 在通过入口权限和确认后，先匹配原受理记录。只有新意图才要求证明仍在有效期内。
func Begin(ctx context.Context, reader ReceiptReader, intent TaskSubmissionLookup, run PrecheckRun, now time.Time) (TaskSubmissionResult, error) {
	if run.PrecheckID == "" || run.PrecheckID != intent.PrecheckID || run.DraftID != intent.DraftID || run.DraftRevision != intent.DraftRevision {
		return TaskSubmissionResult{}, ErrPrecheckInvalid
	}
	result, err := reader.LookupTaskSubmission(ctx, intent)
	if err != nil || result.TaskID != "" {
		return result, err
	}
	if !CurrentProof(run, now) {
		return TaskSubmissionResult{}, ErrPrecheckInvalid
	}
	return TaskSubmissionResult{}, nil
}
