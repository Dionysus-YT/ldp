package store

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"ldp/internal/executionbudget"
)

func Test租约过期保留可信状态且重复扫描不改写(t *testing.T) {
	for _, state := range []string{"STARTING", "RUNNING", "CANCELLING", "SUCCEEDED", "FAILED", "CANCELLED"} {
		t.Run(state, func(t *testing.T) {
			s, _ := openTestStore(t)
			seedBudgetNode(t, s, 16*executionbudget.GiB)
			submitBudgetTask(t, s, "task-expiry", "")
			claim := budgetClaim("expiry")
			if _, found, err := s.ClaimNextExecution(t.Context(), claim); err != nil || !found {
				t.Fatal("领取失败", err)
			}
			terminal := state == "SUCCEEDED" || state == "FAILED" || state == "CANCELLED"
			var finished any
			if terminal {
				finished = utcText(testTime.Add(3 * time.Minute))
			}
			if _, err := s.db.Exec(`UPDATE task_executions SET state=?, finished_at=? WHERE execution_id=?`, state, finished, claim.ExecutionID); err != nil {
				t.Fatal(err)
			}
			expire := func() error {
				return s.withWrite(t.Context(), func(tx *sql.Tx) error { return expireExecutionLeasesTx(t.Context(), tx, testTime.Add(5*time.Minute)) })
			}
			var firstRevision int64
			for i := 0; i < 2; i++ {
				if err := expire(); err != nil {
					t.Fatal(err)
				}
				var current int64
				if err := s.db.QueryRow(`SELECT revision FROM task_executions WHERE execution_id=?`, claim.ExecutionID).Scan(&current); err != nil {
					t.Fatal(err)
				}
				if i == 0 {
					firstRevision = current
				} else if current != firstRevision {
					t.Fatal("重复扫描增加版本")
				}

			}
			var actual, lease string
			var review bool
			var completed sql.NullString
			var revision int64
			if err := s.db.QueryRow(`SELECT e.state,e.reconciliation_required,e.finished_at,e.revision,l.status FROM task_executions e JOIN execution_leases l ON l.execution_id=e.execution_id WHERE e.execution_id=?`, claim.ExecutionID).Scan(&actual, &review, &completed, &revision, &lease); err != nil {
				t.Fatal(err)
			}
			if actual != state || review == terminal || completed.Valid != terminal || lease != "EXPIRED" {
				t.Fatalf("过期改写事实 state=%s review=%t finished=%t lease=%s", actual, review, completed.Valid, lease)
			}
			if terminal && completed.String != finished {
				t.Fatal("终态时间被改写")
			}
			expected := 0
			if !terminal {
				expected = 1
			}
			assertCount(t, s.db, `SELECT COUNT(*) FROM audit_events WHERE action='TASK_EXECUTION_LEASE_EXPIRED' AND result='SUCCEEDED'`, expected)
			assertCount(t, s.db, `SELECT COUNT(*) FROM audit_events WHERE action='TASK_EXECUTION_LEASE_EXPIRED' AND result='FAILED'`, 0)
			if !terminal {
				usage, err := s.ListNodeBudgetUsages(context.Background())
				if err != nil || usage["node-1"].ReservedBytes == 0 {
					t.Fatal("过期释放预算", err)
				}
				if _, found, err := s.ClaimNextExecution(t.Context(), budgetClaim("another")); err != nil || found {
					t.Fatal("待核对执行被重新领取", err)
				}
			}
		})
	}
}

func Test租约过期审计失败回滚(t *testing.T) {
	s, _ := openTestStore(t)
	seedBudgetNode(t, s, 16*executionbudget.GiB)
	submitBudgetTask(t, s, "task-expiry", "")
	claim := budgetClaim("expiry")
	if _, found, err := s.ClaimNextExecution(t.Context(), claim); err != nil || !found {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TRIGGER synthetic_expiry_audit_failure BEFORE INSERT ON audit_events WHEN NEW.action='TASK_EXECUTION_LEASE_EXPIRED' BEGIN SELECT RAISE(ABORT,'synthetic audit failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.withWrite(t.Context(), func(tx *sql.Tx) error { return expireExecutionLeasesTx(t.Context(), tx, testTime.Add(5*time.Minute)) }); err == nil {
		t.Fatal("审计失败未回滚")
	}
	assertCount(t, s.db, `SELECT COUNT(*) FROM execution_leases WHERE status='ISSUED' AND released_at IS NULL`, 1)
	assertCount(t, s.db, `SELECT COUNT(*) FROM task_executions WHERE state='STARTING' AND reconciliation_required=0 AND finished_at IS NULL`, 1)
}
