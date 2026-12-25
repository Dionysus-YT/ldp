package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"ldp/internal/server/schedulingpolicy"
)

func TestSchedulingChangeRecordsEquivalence(t *testing.T) {
	ctx := context.Background()
	const key = "synthetic-shared-scheduling-key"
	const reason = "合成调度写入"
	operations := []struct {
		operation, objectID, action, stateQuery, value string
		write                                          func(*Store, string, string, time.Time) (schedulingpolicy.Receipt, error)
	}{
		{
			"CHANGE_SCHEDULING_POLICY", "platform-executions", "SCHEDULING_POLICY_CHANGED",
			`SELECT revision, COALESCE(CAST(max_concurrent_executions AS TEXT), '') FROM platform_scheduling_policy WHERE policy_id='platform-executions'`, "8",
			func(s *Store, requestID, reason string, at time.Time) (schedulingpolicy.Receipt, error) {
				input := schedulingChange(8)
				input.IdempotencyKey, input.RequestID, input.Reason, input.At = key, requestID, reason, at
				return s.ChangeSchedulingPolicy(ctx, input)
			},
		},
		{
			"CHANGE_SCHEDULING_TIMING", "execution-timing", "SCHEDULING_TIMING_CHANGED",
			`SELECT revision, COALESCE(CAST(startup_seconds AS TEXT), '') FROM platform_scheduling_timing_policy WHERE policy_id='execution-timing'`, "30",
			func(s *Store, requestID, reason string, at time.Time) (schedulingpolicy.Receipt, error) {
				input := timingChange()
				input.IdempotencyKey, input.RequestID, input.Reason, input.At = key, requestID, reason, at
				return s.ChangeSchedulingTiming(ctx, input)
			},
		},
		{
			"CHANGE_CANDIDATE_ORDER", "candidate-order", "CANDIDATE_ORDER_CHANGED",
			`SELECT revision, candidate_order FROM platform_scheduling_candidate_policy WHERE policy_id='candidate-order'`, schedulingpolicy.OnlineFirst,
			func(s *Store, requestID, reason string, at time.Time) (schedulingpolicy.Receipt, error) {
				input := candidateChange()
				input.IdempotencyKey, input.RequestID, input.Reason, input.At = key, requestID, reason, at
				return s.ChangeCandidatePolicy(ctx, input)
			},
		},
	}

	t.Run("同键隔离与重启重放", func(t *testing.T) {
		s, path := openTestStore(t)
		seedBaseFixture(t, s)
		if err := s.BootstrapPermissionOwner(ctx, "subject-1", testTime); err != nil {
			t.Fatal(err)
		}
		for _, op := range operations {
			receipt, err := op.write(s, "synthetic-first-"+op.objectID, reason, testTime)
			if err != nil || receipt != (schedulingpolicy.Receipt{Revision: 2, Changed: true}) {
				t.Fatalf("%s 的首次写入或回执被其他操作干扰：%+v, %v", op.operation, receipt, err)
			}
		}
		var count int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM request_idempotency WHERE subject_id='subject-1' AND idempotency_key=?`, key).Scan(&count); err != nil || count != 3 {
			t.Fatalf("同键应分别产生三个回执：%d, %v", count, err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		reopened, err := Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		defer reopened.Close()
		for _, op := range operations {
			var object, resource, created, expires string
			var status int
			if err := reopened.db.QueryRow(`SELECT resource_id,resource_kind,result_status,created_at,expires_at
				FROM request_idempotency WHERE subject_id='subject-1' AND operation=? AND idempotency_key=?`,
				op.operation, key).Scan(&object, &resource, &status, &created, &expires); err != nil ||
				object != op.objectID || resource != "PLATFORM_SETTING" || status != 200 ||
				created != utcText(testTime) || expires != utcText(testTime.Add(24*time.Hour)) {
				t.Fatalf("%s 的持久回执对象或生命周期不符：%q %q %d %q %q, %v", op.operation, object, resource, status, created, expires, err)
			}
			var value string
			var revision int64
			if err := reopened.db.QueryRow(op.stateQuery).Scan(&revision, &value); err != nil || revision != 2 || value != op.value {
				t.Fatalf("%s 重启后配置不符：%d %q, %v", op.operation, revision, value, err)
			}
			receipt, err := op.write(reopened, "synthetic-replay-"+op.objectID, reason, testTime.Add(time.Hour))
			if err != nil || receipt != (schedulingpolicy.Receipt{Revision: 2, Changed: true, Replayed: true}) {
				t.Fatalf("%s 重启重放未识别原回执：%+v, %v", op.operation, receipt, err)
			}
			assertSchedulingChangeAudits(t, reopened, op.action, op.objectID, "synthetic-first-"+op.objectID, 1, 0)
			assertSchedulingChangeAudits(t, reopened, op.action, op.objectID, "synthetic-replay-"+op.objectID, 0, 0)
			if _, err = op.write(reopened, "synthetic-conflict-"+op.objectID, "合成异摘要", testTime); !errors.Is(err, schedulingpolicy.ErrIdempotency) {
				t.Fatalf("%s 同键异摘要未拦截：%v", op.operation, err)
			}
			assertSchedulingChangeAudits(t, reopened, op.action, op.objectID, "synthetic-conflict-"+op.objectID, 0, 1)
		}
		if _, err := reopened.db.Exec(`DELETE FROM subject_grants WHERE subject_id='subject-1' AND grant_code='ROLE_SYSTEM_ADMIN'`); err != nil {
			t.Fatal(err)
		}
		for _, op := range operations {
			for _, inputReason := range []string{reason, "合成异摘要"} {
				receipt, err := op.write(reopened, "synthetic-denied-"+op.objectID, inputReason, testTime)
				if !errors.Is(err, schedulingpolicy.ErrDenied) || receipt != (schedulingpolicy.Receipt{}) {
					t.Fatalf("%s 撤权后必须先拒绝授权：%+v, %v", op.operation, receipt, err)
				}
			}
			assertSchedulingChangeAudits(t, reopened, op.action, op.objectID, "synthetic-denied-"+op.objectID, 0, 0)
		}
	})

	for _, stage := range []struct{ name, trigger string }{
		{"审计写入", `CREATE TRIGGER reject_synthetic_scheduling_write BEFORE INSERT ON audit_events
			WHEN NEW.result='SUCCEEDED' BEGIN SELECT RAISE(ABORT,'synthetic scheduling audit failure'); END`},
		{"回执写入", `CREATE TRIGGER reject_synthetic_scheduling_write BEFORE INSERT ON request_idempotency
			WHEN NEW.idempotency_key='synthetic-shared-scheduling-key' BEGIN SELECT RAISE(ABORT,'synthetic scheduling receipt failure'); END`},
	} {
		t.Run(stage.name+"失败回滚与恢复", func(t *testing.T) {
			s, _ := openTestStore(t)
			seedBaseFixture(t, s)
			if err := s.BootstrapPermissionOwner(ctx, "subject-1", testTime); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(stage.trigger); err != nil {
				t.Fatal(err)
			}
			for _, op := range operations {
				var before, after string
				var revision int64
				if err := s.db.QueryRow(op.stateQuery).Scan(&revision, &before); err != nil || revision != 1 {
					t.Fatalf("%s 初始配置不符：%d, %v", op.operation, revision, err)
				}
				requestID := "synthetic-retry-" + op.objectID
				receipt, err := op.write(s, requestID, reason, testTime)
				if err == nil || receipt != (schedulingpolicy.Receipt{Revision: 2, Changed: true}) {
					t.Fatalf("%s 应保留原写失败返回值：%+v, %v", op.operation, receipt, err)
				}
				if err := s.db.QueryRow(op.stateQuery).Scan(&revision, &after); err != nil || revision != 1 || before != after {
					t.Fatalf("%s 配置或版本未回滚：%q -> %q, %d, %v", op.operation, before, after, revision, err)
				}
				var receipts int
				if err := s.db.QueryRow(`SELECT COUNT(*) FROM request_idempotency WHERE operation=? AND idempotency_key=?`, op.operation, key).Scan(&receipts); err != nil || receipts != 0 {
					t.Fatalf("%s 失败遗留回执：%d, %v", op.operation, receipts, err)
				}
				assertSchedulingChangeAudits(t, s, op.action, op.objectID, requestID, 0, 1)
			}
			if _, err := s.db.Exec(`DROP TRIGGER reject_synthetic_scheduling_write`); err != nil {
				t.Fatal(err)
			}
			for _, op := range operations {
				requestID := "synthetic-retry-" + op.objectID
				if receipt, err := op.write(s, requestID, reason, testTime); err != nil || receipt != (schedulingpolicy.Receipt{Revision: 2, Changed: true}) {
					t.Fatalf("%s 原请求恢复失败：%+v, %v", op.operation, receipt, err)
				}
				assertSchedulingChangeAudits(t, s, op.action, op.objectID, requestID, 1, 1)
			}
		})
	}
}

func assertSchedulingChangeAudits(t *testing.T, s *Store, action, objectID, requestID string, wantSuccess, wantFailure int) {
	t.Helper()
	var success, failure int
	if err := s.db.QueryRow(`SELECT COUNT(CASE WHEN result='SUCCEEDED' THEN 1 END), COUNT(CASE WHEN result='FAILED' THEN 1 END)
		FROM audit_events WHERE actor_id='subject-1' AND action=? AND object_type='PLATFORM_SETTING' AND object_id=? AND request_id=?`,
		action, objectID, requestID).Scan(&success, &failure); err != nil || success != wantSuccess || failure != wantFailure {
		t.Fatalf("%s 审计数量：got %d/%d, %v, want %d/%d", action, success, failure, err, wantSuccess, wantFailure)
	}
}
