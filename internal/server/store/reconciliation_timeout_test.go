package store

import (
	"testing"
	"time"
)

func Test启动核对后节点重启冻结首个失联期限(t *testing.T) {
	ctx := t.Context()
	s, path := openTestStore(t)
	seedTimingNode(t, s)
	setTestTiming(t, s, nil, timingSeconds(15), nil)
	submitBudgetTask(t, s, "startup", "4G")
	if _, ok, err := s.ClaimNextExecution(ctx, timingClaim("startup")); err != nil || !ok {
		t.Fatal("领取失败", err)
	}
	scan := func(now time.Time, want int) {
		t.Helper()
		if n, err := s.ReconcileSchedulingTimeouts(ctx, now, 2*time.Minute); err != nil || n != want {
			t.Fatalf("扫描变更=%d，预期 %d: %v", n, want, err)
		}
	}
	scan(timingTestNow.Add(15*time.Second), 1)
	assertCount(t, s.db, "SELECT COUNT(*) FROM execution_recoveries WHERE deadline IS NOT NULL", 0)
	restart := func(boot string, at time.Time) {
		t.Helper()
		_, err := s.RecordAgentHeartbeat(ctx, AgentHeartbeat{AgentID: "agent-1", NodeID: "node-1", ProtocolVersion: "agent-v2", BootID: boot, RequestID: "heartbeat-" + boot, ObservedAt: at, ReceivedAt: at, CapacityTotal: 1, Facts: AgentEnvironmentFacts{OperatingSystem: "WINDOWS", Architecture: "AMD64", AgentVersion: "agent-test-v1", ObservedAt: at}})
		if err != nil {
			t.Fatal("重启心跳失败", err)
		}
	}
	lost := timingTestNow.Add(20 * time.Second)
	restart("boot-2", lost)
	deadline := lost.Add(24 * time.Hour)
	checkDeadline := func() {
		t.Helper()
		var got string
		if err := s.db.QueryRow("SELECT deadline FROM execution_recoveries WHERE execution_id='execution-startup'").Scan(&got); err != nil || got != utcText(deadline) {
			t.Fatalf("首次失联期限未冻结: %q %v", got, err)
		}
	}
	checkDeadline()
	if _, err := s.db.Exec("UPDATE platform_scheduling_timing_policy SET reconciliation_seconds=21600"); err != nil {
		t.Fatal(err)
	}
	restart("boot-3", lost.Add(time.Second))
	checkDeadline()
	assertCount(t, s.db, "SELECT COUNT(*) FROM audit_events WHERE action='TASK_EXECUTION_RECONCILIATION_REQUIRED'", 1)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	s = reopened
	scan(deadline.Add(-time.Nanosecond), 0)
	checkDeadline()
	assertCount(t, s.db, "SELECT COUNT(*) FROM task_executions WHERE state='STARTING' AND reconciliation_required=1 AND finished_at IS NULL", 1)
	scan(deadline, 1)
	scan(deadline.Add(time.Second), 0)
	assertCount(t, s.db, "SELECT COUNT(*) FROM task_executions WHERE state='TIMED_OUT' AND reconciliation_required=0 AND finished_at IS NOT NULL", 1)
	assertCount(t, s.db, "SELECT COUNT(*) FROM audit_events WHERE action='TASK_EXECUTION_TIMED_OUT'", 1)
}

func Test核对超时审计失败保留额度与写入保护(t *testing.T) {
	ctx := t.Context()
	s, _ := openTestStore(t)
	seedBudgetNode(t, s, 64<<30)
	for _, id := range []string{"a", "b"} {
		if err := s.SubmitTask(ctx, independentTaskProof(t, s, validTaskSubmission(id))); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok, err := s.ClaimNextExecution(ctx, budgetClaim("first")); err != nil || !ok {
		t.Fatal("首次领取失败", err)
	}
	lost := testTime.Add(5 * time.Minute)
	if _, err := s.ReconcileSchedulingTimeouts(ctx, lost, 2*time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("CREATE TRIGGER reject_timeout BEFORE INSERT ON audit_events WHEN NEW.action='TASK_EXECUTION_TIMED_OUT' BEGIN SELECT RAISE(ABORT,'synthetic audit failure'); END"); err != nil {
		t.Fatal(err)
	}
	due := lost.Add(24 * time.Hour)
	if n, err := s.ReconcileSchedulingTimeouts(ctx, due, 2*time.Minute); err == nil || n != 0 {
		t.Fatal("超时审计失败未回滚", n, err)
	}
	checkHeld := func(want int) {
		t.Helper()
		if held, _, err := schedulingUsage(ctx, s.db); err != nil || held != want {
			t.Fatal("并发占用异常", held, err)
		}
		if blocked, err := writeConflict(ctx, s.db, "b"); err != nil || !blocked {
			t.Fatal("写入保护被提前解除", err)
		}
	}
	checkHeld(1)
	assertCount(t, s.db, "SELECT COUNT(*) FROM task_executions WHERE reconciliation_required=1 AND finished_at IS NULL", 1)
	if _, err := s.db.Exec("DROP TRIGGER reject_timeout"); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ReconcileSchedulingTimeouts(ctx, due, 2*time.Minute); err != nil || n != 1 {
		t.Fatal("重试未成功", n, err)
	}
	checkHeld(0)
	assertCount(t, s.db, "SELECT COUNT(*) FROM audit_events WHERE action='TASK_EXECUTION_TIMED_OUT'", 1)
}
