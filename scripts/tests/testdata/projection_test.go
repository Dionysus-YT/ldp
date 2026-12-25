package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"testing"
	"time"
)

func compareProjection(t *testing.T, s *Store) {
	rows, err := s.db.Query(`
		SELECT t.task_type, t.planned_argv_json, t.planned_command_redacted,
		       COALESCE(e.state,'WAITING_SCHEDULE'), COALESCE(e.reconciliation_required,0),
		       COALESCE(l.status,''), COALESCE(e.result_summary_json,'{}'),
		       (SELECT count(*) FROM execution_events x WHERE x.execution_id=e.execution_id)
		FROM TASK_TABLE t
		LEFT JOIN task_executions e ON e.task_id=t.task_id
		LEFT JOIN execution_leases l ON l.execution_id=e.execution_id
		ORDER BY t.task_id`)
	if err != nil {
		t.Fatal("读取差分投影失败")
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var kind, argv, display, state, lease, result string
		var review, events int
		if rows.Scan(&kind, &argv, &display, &state, &review, &lease, &result, &events) != nil {
			t.Fatal("投影读取失败")
		}
		var args []string
		var facts any
		if json.Unmarshal([]byte(argv), &args) != nil || json.Unmarshal([]byte(result), &facts) != nil {
			t.Fatal("投影格式错误")
		}
		if obj, ok := facts.(map[string]any); ok {
			if stamp, ok := obj["observedAt"].(string); ok {
				instant, err := time.Parse(time.RFC3339Nano, stamp)
				if err != nil {
					t.Fatal("时间格式错误")
				}
				obj["observedAt"] = instant.UTC().Format(time.RFC3339Nano)
			}
		}
		cmd, _ := json.Marshal([]any{args, display})
		outcome, _ := json.Marshal(facts)
		t.Logf("LDP_DIFF %s %s %d %s %d %x %x", kind, state, review, lease, events, sha256.Sum256(cmd), sha256.Sum256(outcome))
		n++
	}
	if rows.Err() != nil {
		t.Fatal("投影遍历失败")
	}
	t.Logf("LDP_DIFF count %d", n)
}

// 使用两版共有的幂等受理接口，模拟响应丢失后同键重试。
func submitAndReplay(ctx context.Context, s *Store, input TaskSubmission) error {
	const key = "synthetic-diff-submit"
	first, err := s.SubmitTaskIdempotent(ctx, input, key, testFingerprint)
	if err != nil {
		return err
	}
	replay, err := s.SubmitTaskIdempotent(ctx, input, key, testFingerprint)
	if err != nil {
		return err
	}
	if first.Replayed || !replay.Replayed || replay.TaskID != input.TaskID || first.TaskID != input.TaskID {
		return ErrEventRejected
	}
	return nil
}
