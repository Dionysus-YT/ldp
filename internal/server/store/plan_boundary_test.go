package store

import (
	"context"
	"errors"
	"testing"
)

func Test未引导时不能冻结任务且引导后计划不可篡改(t *testing.T) {
	s, _ := openTestStore(t)
	seedUnmanagedFixture(t, s)
	ctx := context.Background()
	if err := s.SubmitTask(ctx, validTaskSubmission("rejected")); !errors.Is(err, ErrClaimIneligible) {
		t.Fatalf("缺少权限引导: %v", err)
	}
	assertCount(t, s.db, "SELECT COUNT(*) FROM tasks", 0)
	assertCount(t, s.db, "SELECT COUNT(*) FROM execution_plans", 0)
	if err := s.BootstrapPermissionOwner(ctx, "subject-1", testTime); err != nil {
		t.Fatal(err)
	}
	if err := s.SubmitTask(ctx, validTaskSubmission("accepted")); err != nil {
		t.Fatal(err)
	}
	assertCount(t, s.db, "SELECT COUNT(*) FROM planned_tasks", 1)
	for _, q := range []string{"DELETE FROM execution_plans", "UPDATE execution_plans SET planned_argv_json='[]'"} {
		if _, err := s.db.Exec(q); err == nil {
			t.Fatal("执行计划不能更改")
		}
	}
}

func Test执行计划写入失败回滚全部提交事实(t *testing.T) {
	s, _ := openTestStore(t)
	seedBaseFixture(t, s)
	if _, err := s.db.Exec("CREATE TRIGGER fail_plan BEFORE INSERT ON execution_plans BEGIN SELECT RAISE(ABORT,'synthetic failure'); END;"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SubmitTaskIdempotent(context.Background(), validTaskSubmission("rollback"), "synthetic-plan-rollback", testFingerprint); err == nil {
		t.Fatal("执行计划写入失败仍受理")
	}
	for _, table := range []string{"tasks", "execution_plans", "task_submissions", "task_waiting_index", "request_idempotency"} {
		assertCount(t, s.db, "SELECT COUNT(*) FROM "+table, 0)
	}
	assertCount(t, s.db, "SELECT COUNT(*) FROM audit_events WHERE action='TASK_SUBMITTED'", 0)
}

func Test新库强制显式类型与冻结预算(t *testing.T) {
	s, _ := openTestStore(t)
	seedBaseFixture(t, s)
	for table, col := range map[string]string{"tasks": "task_type", "task_drafts": "draft_kind", "task_templates": "task_type"} {
		var required int
		if err := s.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info(?) WHERE name=? AND dflt_value IS NULL AND \"notnull\"=1", table, col).Scan(&required); err != nil || required != 1 {
			t.Fatal(table, err)
		}
	}
	in := validTaskSubmission("heap-plan")
	in.HeapBytes = 1
	if err := s.SubmitTask(context.Background(), in); !errors.Is(err, ErrPrecheckInvalid) {
		t.Fatal("堆需求不匹配未拒绝", err)
	}
	assertCount(t, s.db, "SELECT COUNT(*) FROM tasks", 0)
	in.HeapBytes = 0
	if err := s.SubmitTask(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	assertCount(t, s.db, "SELECT COUNT(*) FROM planned_tasks WHERE heap_bytes>0", 1)
}

func Test冻结证据不一致不得领取(t *testing.T) {
	s, _ := openTestStore(t)
	seedBudgetNode(t, s, 16<<30)
	submitBudgetTask(t, s, "bad-plan", "2G")
	// 只在临时合成库中模拟计划数据损坏，正式库的不可改写触发器另有断言。
	if _, err := s.db.Exec("DROP TRIGGER execution_plans_no_update; UPDATE execution_plans SET requirements_json='{}'"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.ClaimNextExecution(context.Background(), budgetClaim("bad-plan")); ok || !errors.Is(err, ErrClaimIneligible) {
		t.Fatal("计划不一致仍获得租约", err)
	}
	for _, table := range []string{"execution_leases", "task_executions", "execution_resource_allocations", "execution_events", "execution_claim_receipts"} {
		assertCount(t, s.db, "SELECT COUNT(*) FROM "+table, 0)
	}
	assertCount(t, s.db, "SELECT COUNT(*) FROM task_waiting_index", 1)
}
