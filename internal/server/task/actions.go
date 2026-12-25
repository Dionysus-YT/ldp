package task

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"
)

type Action struct {
	SubjectID, TaskID, RequestID, Key string
	Now                               time.Time
}

type CancellationWriter interface {
	RequestTaskCancellation(context.Context, TaskCancellationRequest) (TaskCancellationResult, error)
}
type CheckpointWriter interface {
	DeriveTaskFromCheckpoint(context.Context, CheckpointResumeDerivation) (CheckpointResumeResult, error)
}

func (a Action) Cancel(ctx context.Context, writer CancellationWriter, executionID string) (TaskCancellationResult, error) {
	digest := sha256.Sum256([]byte("CANCEL_TASK|" + a.TaskID))
	return writer.RequestTaskCancellation(ctx, TaskCancellationRequest{
		TaskID: a.TaskID, SubjectID: a.SubjectID, RequestID: a.RequestID, IdempotencyKey: a.Key, RequestDigest: hex.EncodeToString(digest[:]), ExecutionID: executionID, Now: a.Now, Deadline: a.Now.Add(30 * time.Second),
	})
}

func (a Action) Resume(ctx context.Context, writer CheckpointWriter, newID string) (CheckpointResumeResult, error) {
	return writer.DeriveTaskFromCheckpoint(ctx, CheckpointResumeDerivation{
		TaskID: newID, CreatorSubjectID: a.SubjectID, AuditActorID: a.SubjectID, SourceTaskID: a.TaskID, RequestID: a.RequestID, IdempotencyKey: a.Key, RequestDigest: DerivationDigest(a.TaskID, "CHECKPOINT_RESUME"), Now: a.Now,
	})
}

// DerivationDigest 基于来源任务与派生方式生成幂等摘要（不含任何敏感字段）。
func DerivationDigest(taskID, derivation string) string {
	digest := sha256.Sum256([]byte(taskID + "|" + derivation))
	return hex.EncodeToString(digest[:])
}
