package task

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
)

// NewIntent 使用结构化字段绑定用户意图，避免任务名称中的分隔符改变摘要含义。
func NewIntent(subject, kind, key string, run PrecheckRun, name string) TaskSubmissionLookup {
	raw, _ := json.Marshal(struct {
		Kind, DraftID, ProofID, Fingerprint, Name string
		Revision                                  int64
	}{kind, run.DraftID, run.PrecheckID, run.ConfigFingerprint, strings.TrimSpace(name), run.DraftRevision})
	digest := sha256.Sum256(raw)
	return TaskSubmissionLookup{SubjectID: subject, TaskType: kind, DraftID: run.DraftID, DraftRevision: run.DraftRevision, PrecheckID: run.PrecheckID, IdempotencyKey: key, RequestDigest: hex.EncodeToString(digest[:])}
}
