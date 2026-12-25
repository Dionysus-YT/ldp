package store

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"ldp/internal/directload"
	"ldp/internal/importdomain"
	"ldp/internal/outputpath"
)

func Test逻辑写入范围(t *testing.T) {
	target := func(kind, source, node, platform, snapshot, file string) writeTarget {
		t.Helper()
		argv, _ := json.Marshal([]string{"--file-path", file})
		value, err := plannedWriteTarget(kind, source, node, platform, snapshot, string(argv))
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	export := func(node, platform, file string) writeTarget {
		return target("OBDUMPER_EXPORT", "source", node, platform, "{}", file)
	}
	local := export("node", outputpath.PlatformWindowsAMD64, "/E:/Data/out")
	bucket := export("node", outputpath.PlatformLinuxAMD64, "oss://a/key?endpoint=https://STORE")
	normal := target(importdomain.TaskType, "source", "node", "", `{"config":{"database":"db","scope":"SPECIFIC"},"inputManifest":{"files":[{"object":"a"},{"object":"b"}],"fileCount":2}}`, "")
	direct := func(source, db, table string) writeTarget {
		snapshot, _ := json.Marshal(map[string]any{"config": map[string]string{"database": db, "table": table}})
		return target(directload.TaskType, source, "other", "", string(snapshot), "")
	}
	all := target(importdomain.TaskType, "source", "node", "", `{"config":{"database":"db","scope":"ALL"}}`, "")
	unknown := target(importdomain.TaskType, "source", "node", "", `{"config":{"database":"db","scope":"SPECIFIC"}}`, "")
	for _, tc := range []struct {
		name string
		a, b writeTarget
		want bool
	}{
		{"同节点父子目录", local, export("node", outputpath.PlatformWindowsAMD64, "/e:/data/OUT/sub"), true},
		{"同节点相似目录", local, export("node", outputpath.PlatformWindowsAMD64, "/E:/Data/output"), false},
		{"跨节点目录", local, export("other", outputpath.PlatformWindowsAMD64, "/E:/Data/out"), false},
		{"跨节点对象前缀", bucket, export("other", outputpath.PlatformLinuxAMD64, "s3://a/key/sub?endpoint=store"), true},
		{"不同端点", bucket, export("other", outputpath.PlatformLinuxAMD64, "oss://a/key?endpoint=other"), false},
		{"不同桶", bucket, export("other", outputpath.PlatformLinuxAMD64, "oss://b/key?endpoint=store"), false},
		{"不同前缀", bucket, export("other", outputpath.PlatformLinuxAMD64, "oss://a/other?endpoint=store"), false},
		{"普通与旁路交集", normal, direct("source", "db", "B"), true},
		{"普通与旁路无交集", normal, direct("source", "db", "c"), false},
		{"整库", all, direct("source", "db", "c"), true},
		{"未知范围", unknown, direct("source", "db", "c"), true},
		{"不同数据库", unknown, direct("source", "db2", "c"), false},
		{"不同数据源", all, direct("other", "db", "a"), false},
		{"导出与导入", all, local, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.a.overlaps(tc.b) != tc.want || tc.b.overlaps(tc.a) != tc.want {
				t.Fatal("双向范围判定不符合预期")
			}
		})
	}
}

func Test并发领取同一目标表只允许一个(t *testing.T) {
	ctx := t.Context()
	s, task, _, _ := normalImportSubmissionFixture(t, ctx, false, true)
	setTestSchedulingLimit(t, s, 2)
	if err := s.SubmitTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	task.TaskID = "other-normal"
	task.RequestID = "other-request"
	if err := s.SubmitTask(ctx, independentTaskProof(t, s, task)); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	type result struct {
		found bool
		err   error
	}
	results := make(chan result, 2)
	for _, id := range []string{"first", "second"} {
		go func() {
			in := budgetClaim(id)
			in.TaskType = importdomain.TaskType
			<-start
			_, found, err := s.ClaimNextExecution(ctx, in)
			results <- result{found, err}
		}()
	}
	close(start)
	a, b := <-results, <-results
	if a.err != nil || b.err != nil || a.found == b.found {
		t.Fatal("并发领取未互斥", a.err, b.err)
	}
	assertCount(t, s.db, "SELECT COUNT(*) FROM task_executions", 1)
	assertCount(t, s.db, "SELECT COUNT(*) FROM execution_resource_allocations", 1)
}

func Test跳过目录冲突且保留顺序(t *testing.T) {
	ctx := t.Context()
	s, _ := openTestStore(t)
	seedBudgetNode(t, s, 64<<30)
	for _, id := range []string{"a", "b", "c", "d"} {
		task := independentTaskProof(t, s, validTaskSubmission(id))
		dir := map[string]string{"a": "data", "b": "data/sub", "c": "other", "d": "last"}[id]
		task.PlannedArgvJSON = strings.Replace(task.PlannedArgvJSON, "/E:/tmp/output", "/E:/tmp/"+dir, 1)
		if err := s.SubmitTask(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	claim := func(id string) {
		t.Helper()
		g, ok, err := s.ClaimNextExecution(ctx, budgetClaim(id))
		if err != nil || !ok || g.TaskID != id {
			t.Fatalf("预期 %s 实际 %s %v", id, g.TaskID, err)
		}
	}
	claim("a")
	if blocked, err := writeConflict(ctx, s.db, "b"); err != nil || !blocked {
		t.Fatal("等待原因未反映目录冲突", err)
	}
	claim("c")
	if _, err := s.AppendAuthenticatedExecutionEvent(ctx, "agent-1", ExecutionEvent{EventID: "no-start", ExecutionID: "execution-a", LeaseID: "lease-a", LeaseEpoch: 1, EventSeq: 2, EventType: "START_REJECTED", PayloadJSON: `{"noProcess":true}`, ReceivedAt: testTime.Add(3 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	claim("b")
}

func Test超时后仍保护重叠写入直到确认停止(t *testing.T) {
	ctx := t.Context()
	s, _ := openTestStore(t)
	seedBudgetNode(t, s, 64<<30)
	for _, id := range []string{"first", "second"} {
		if err := s.SubmitTask(ctx, independentTaskProof(t, s, validTaskSubmission(id))); err != nil {
			t.Fatal(err)
		}
	}
	submitBudgetTask(t, s, "unrelated", "")
	grant, found, err := s.ClaimNextExecution(ctx, budgetClaim("first"))
	if err != nil || !found || grant.TaskID != "first" {
		t.Fatal("首次领取失败", err)
	}
	if err := s.withWrite(ctx, func(tx *sql.Tx) error {
		if err := expireExecutionLeasesTx(ctx, tx, testTime.Add(5*time.Minute)); err != nil {
			return err
		}
		_, err := finishRecoveryTimeouts(ctx, tx, testTime.Add(26*time.Hour))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	assertCount(t, s.db, "SELECT count(*) FROM task_executions WHERE state='TIMED_OUT'", 1)
	if blocked, err := writeConflict(ctx, s.db, "second"); err != nil || !blocked {
		t.Fatal("超时解除写入冲突", err)
	}
	if blocked, err := writeConflict(ctx, s.db, "unrelated"); err != nil || blocked {
		t.Fatal("误拦截无关写入", err)
	}
	if blocked, err := agentRecoveryPending(ctx, s.db, "agent-1"); err != nil || !blocked {
		t.Fatal("原节点监管未恢复仍可领取", err)
	}
	if _, err := s.db.Exec("UPDATE execution_recoveries SET stopped_at=? WHERE execution_id=?", utcText(testTime.Add(27*time.Hour)), grant.ExecutionID); err != nil {
		t.Fatal(err)
	}
	if blocked, err := writeConflict(ctx, s.db, "second"); err != nil || blocked {
		t.Fatal("确认停止后未解除写入冲突", err)
	}
	if blocked, err := agentRecoveryPending(ctx, s.db, "agent-1"); err != nil || blocked {
		t.Fatal("确认停止后原节点仍被阻断", err)
	}
}

func Test预算不足不可按写入冲突跳过队首(t *testing.T) {
	s, _ := openTestStore(t)
	seedBudgetNode(t, s, 16<<30)
	submitBudgetTask(t, s, "a", "8G")
	submitBudgetTask(t, s, "b", "8G")
	submitBudgetTask(t, s, "c", "1G")
	if _, ok, err := s.ClaimNextExecution(t.Context(), budgetClaim("first")); err != nil || !ok {
		t.Fatal("首次领取失败", err)
	}
	if _, ok, err := s.ClaimNextExecution(t.Context(), budgetClaim("second")); err != nil || ok {
		t.Fatal("队首预算不足仍跳过队首领取", err)
	}
	assertCount(t, s.db, "SELECT count(*) FROM task_waiting_index", 2)
}
