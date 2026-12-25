package store

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"
)

func Test迟到事件不改超时终态(t *testing.T) {
	for _, result := range []string{"SUCCEEDED", "FAILED", "期限内恢复"} {
		t.Run(result, func(t *testing.T) {
			ctx := t.Context()
			s, _ := openTestStore(t)
			seedBaseFixture(t, s)
			r := syntheticExecutionSecretRequest(t, s, false)
			recordRotationEvidence(t, s, r, "PROCESS_STARTED")
			now := r.Now.Add(10 * time.Minute)
			if err := s.withWrite(ctx, func(tx *sql.Tx) error {
				if err := expireExecutionLeasesTx(ctx, tx, now); err != nil {
					return err
				}
				if result == "期限内恢复" {
					return nil
				}
				now = now.Add(25 * time.Hour)
				_, err := finishRecoveryTimeouts(ctx, tx, now)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			var finish sql.NullString
			if err := s.db.QueryRow("SELECT finished_at FROM task_executions WHERE execution_id=?", r.ExecutionID).Scan(&finish); err != nil {
				t.Fatal(err)
			}
			event := ExecutionEvent{EventID: "late-exit", ExecutionID: r.ExecutionID, LeaseID: r.LeaseID, LeaseEpoch: r.LeaseEpoch, EventSeq: 4, EventType: "PROCESS_EXITED", PayloadJSON: `{"exitCode":0}`, ReceivedAt: now.Add(time.Minute)}
			send := func() (string, error) { return s.AppendAuthenticatedExecutionEvent(ctx, r.AgentID, event) }
			if _, err := send(); !errors.Is(err, ErrEventRejected) {
				t.Fatal("过期补报未校验摘要", err)
			}
			event.EnvelopeDigest = strings.Repeat("0", 64)
			if _, err := send(); !errors.Is(err, ErrEventRejected) {
				t.Fatal("过期补报接受了错误摘要", err)
			}
			event.EnvelopeDigest = r.EnvelopeDigest
			if _, err := s.AppendAuthenticatedExecutionEvent(ctx, "another-agent", event); !errors.Is(err, ErrEventRejected) {
				t.Fatal("接受异机补报", err)
			}
			if _, err := send(); err != nil {
				t.Fatal("退出证据", err)
			}
			assertCount(t, s.db, "SELECT COUNT(*) FROM execution_recoveries WHERE stopped_at IS NOT NULL AND actual_result='STOPPED'", 1)
			if pending, err := agentRecoveryPending(ctx, s.db, r.AgentID); err != nil || pending {
				t.Fatal("已停止仍拦截", err)
			}
			event.EventID, event.EventSeq, event.EventType, event.PayloadJSON = "terminal", 5, "TOOL_TERMINAL_OBSERVED", `{"terminal":"SUCCEEDED"}`
			if result == "FAILED" {
				event.PayloadJSON = `{"terminal":"FAILED"}`
			}
			if _, err := send(); err != nil {
				t.Fatal(err)
			}
			event.EventID, event.EventSeq, event.EventType, event.PayloadJSON = "result", 6, "RESULT_FACTS_OBSERVED", `{"result":"VERIFIED","fileCount":2,"totalBytes":120,"files":[{"path":"data_1.csv","size":100},{"path":"data_2.csv","size":20}],"checkpointPresent":true}`
			if result == "FAILED" {
				event.PayloadJSON = `{"result":"FAILED","fileCount":0,"totalBytes":0,"files":[],"checkpointPresent":false}`
			}
			for range 2 {
				state, err := send()
				if err != nil {
					t.Fatal(err)
				}
				if result == "期限内恢复" {
					if state != "SUCCEEDED" {
						t.Fatal(state)
					}
					assertCount(t, s.db, "SELECT COUNT(*) FROM execution_recoveries WHERE deadline IS NOT NULL", 0)
				} else {
					if state != "TIMED_OUT" {
						t.Fatal(state)
					}
					var got, actual string
					if err := s.db.QueryRow("SELECT finished_at,actual_result FROM task_executions JOIN execution_recoveries USING(execution_id)").Scan(&got, &actual); err != nil || got != finish.String || actual != result {
						t.Fatal("迟到结果破坏终态", err, actual)
					}
					assertCount(t, s.db, "SELECT COUNT(*) FROM audit_events WHERE action='TASK_EXECUTION_TIMED_OUT'", 1)
				}
			}
			if _, err := s.AppendAuthenticatedExecutionEvent(ctx, "another-agent", event); !errors.Is(err, ErrEventRejected) {
				t.Fatal("接受异机重放", err)
			}
		})
	}
}

func Test有启动证据的续租才解除计时(t *testing.T) {
	ctx := t.Context()
	s, _ := openTestStore(t)
	seedBaseFixture(t, s)
	r := syntheticExecutionSecretRequest(t, s, false)
	if err := s.withWrite(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE task_executions SET reconciliation_required=1"); err != nil {
			return err
		}
		return freezeRecoveryDeadline(ctx, tx, r.ExecutionID, r.Now)
	}); err != nil {
		t.Fatal(err)
	}
	lease := LeaseRenewal{AgentID: r.AgentID, ExecutionID: r.ExecutionID, LeaseID: r.LeaseID, LeaseEpoch: r.LeaseEpoch, EnvelopeDigest: r.EnvelopeDigest, Now: r.Now, ExpiresAt: r.Now.Add(10 * time.Minute)}
	if err := s.RenewExecutionLease(ctx, lease); err != nil {
		t.Fatal(err)
	}
	assertCount(t, s.db, "SELECT COUNT(*) FROM execution_recoveries WHERE deadline IS NOT NULL", 1)
	recordRotationEvidence(t, s, r, "PROCESS_STARTED")
	for range 2 {
		if err := s.RenewExecutionLease(ctx, lease); err != nil {
			t.Fatal(err)
		}
	}
	assertCount(t, s.db, "SELECT COUNT(*) FROM execution_recoveries WHERE deadline IS NOT NULL", 0)
	assertCount(t, s.db, "SELECT COUNT(*) FROM task_executions WHERE state='RUNNING' AND reconciliation_required=0", 1)
	assertCount(t, s.db, "SELECT COUNT(*) FROM audit_events WHERE action='EXECUTION_SUPERVISION_RESTORED'", 1)
}
