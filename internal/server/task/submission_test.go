package task

import (
	"context"
	"errors"
	"testing"
	"time"

	"ldp/internal/commandgen"
)

type submissionRecorder struct {
	calls       int
	frozen      TaskSubmission
	key, digest string
}

func (r *submissionRecorder) SubmitTaskIdempotent(_ context.Context, input TaskSubmission, key, digest string) (TaskSubmissionResult, error) {
	r.calls++
	r.frozen, r.key, r.digest = input, key, digest
	return TaskSubmissionResult{TaskID: input.TaskID}, nil
}

func Test冻结绑定与到期边界(t *testing.T) {
	now := time.Unix(1000, 0).UTC()
	for _, kind := range []string{"OBDUMPER_EXPORT", "OBLOADER_NORMAL_IMPORT", "OBLOADER_DIRECT_LOAD", ""} {
		intent := TaskSubmissionLookup{SubjectID: "owner", TaskType: kind, DraftID: "d", DraftRevision: 1, PrecheckID: "p", IdempotencyKey: "key", RequestDigest: "digest"}
		preview := commandgen.Result{ConfigFingerprint: "fp", ArgvTemplate: []string{"--csv"}, RedactedCommand: "preview"}
		valid := PrecheckRun{DraftID: "d", DraftRevision: 1, PrecheckID: "p", ConfigFingerprint: "fp", Status: "SUCCEEDED", IntegrityStatus: "COMPLETE", ValidUntil: now.Add(time.Second)}
		for _, change := range []string{"", "revision", "draft", "proof", "fingerprint", "integrity", "status", "expiry"} {
			run := valid
			switch change {
			case "revision":
				run.DraftRevision++
			case "draft":
				run.DraftID = "other"
			case "proof":
				run.PrecheckID = "other"
			case "fingerprint":
				run.ConfigFingerprint = "other"
			case "integrity":
				run.IntegrityStatus = "UNKNOWN"
			case "status":
				run.Status = "FAILED"
			case "expiry":
				run.ValidUntil = now
			}
			r := new(submissionRecorder)
			_, err := Submit(context.Background(), r, "request", now, intent, run, preview, TaskSubmission{TaskID: "t", PlannedArgvJSON: "invalid"})
			if kind == "" || change != "" {
				if !errors.Is(err, ErrPrecheckInvalid) || r.calls != 0 {
					t.Fatalf("拒绝失败 %s %s", kind, change)
				}
			} else if err != nil || r.calls != 1 || r.frozen.TaskType != kind || r.frozen.CreatorSubjectID != "owner" || r.key != "key" || r.digest != "digest" || r.frozen.PlannedArgvJSON != "[\"--csv\"]" || r.frozen.PlannedCommandRedacted != "preview" {
				t.Fatalf("冻结内容异常 %s", kind)
			}
		}
	}
}

type receiptStub struct{ found bool }

func (s receiptStub) LookupTaskSubmission(context.Context, TaskSubmissionLookup) (TaskSubmissionResult, error) {
	if s.found {
		return TaskSubmissionResult{TaskID: "original", Replayed: true}, nil
	}
	return TaskSubmissionResult{}, nil
}
func Test三类任务原意图优先于时效且不能跨证明(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(100, 0)
	for _, kind := range []string{"OBDUMPER_EXPORT", "OBLOADER_NORMAL_IMPORT", "OBLOADER_DIRECT_LOAD"} {
		run := PrecheckRun{DraftID: "draft", DraftRevision: 1, PrecheckID: "proof", ConfigFingerprint: "f", Status: "SUCCEEDED", IntegrityStatus: "COMPLETE", ValidUntil: now}
		intent := NewIntent("s", kind, "key", run, "合成")
		if intent.RequestDigest == NewIntent("s", kind, "key", run, "改名").RequestDigest {
			t.Fatal("名称未绑定")
		}
		if got, err := Begin(ctx, receiptStub{true}, intent, run, now); err != nil || got.TaskID != "original" {
			t.Fatal(kind)
		}
		if _, err := Begin(ctx, receiptStub{}, intent, run, now); !errors.Is(err, ErrPrecheckInvalid) {
			t.Fatal("相等临界值未拒绝")
		}
		run.PrecheckID = "other"
		if _, err := Begin(ctx, receiptStub{true}, intent, run, now); !errors.Is(err, ErrPrecheckInvalid) {
			t.Fatal("跨证明读取")
		}
	}
}
