package store

import (
	"context"
	"strings"
	"testing"
)

func Test等待任务索引与执行事务同步(t *testing.T) {
	ctx := context.Background()
	store, _ := openTestStore(t)
	seedBudgetNode(t, store, 16<<30)
	db := store.db
	submitBudgetTask(t, store, "synthetic-terminal", "2G")
	for _, query := range []string{"UPDATE tasks SET submitted_at='changed' WHERE task_id='synthetic-terminal'", "DELETE FROM tasks WHERE task_id='synthetic-terminal'"} {
		if _, err := db.ExecContext(ctx, query); err == nil || !strings.Contains(err.Error(), "tasks are immutable") {
			t.Fatalf("任务不可改写约束失效: %v", err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO task_executions(execution_id,task_id,node_id,state,revision,created_at,updated_at) VALUES('old-execution','synthetic-terminal','node-1','SUCCEEDED',1,?,?)`, utcText(testTime), utcText(testTime)); err != nil {
		t.Fatal(err)
	}
	submitBudgetTask(t, store, "synthetic-waiting", "2G")
	assertCount(t, db, `SELECT COUNT(*) FROM task_waiting_index`, 1)
	assertCount(t, db, `SELECT COUNT(*) FROM task_waiting_index WHERE task_id='synthetic-waiting'`, 1)
	submitBudgetTask(t, store, "synthetic-new-waiting", "2G")
	assertCount(t, db, `SELECT COUNT(*) FROM task_waiting_index`, 2)

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	const addExecution = `INSERT INTO task_executions(execution_id,task_id,node_id,state,revision,created_at,updated_at)
		VALUES('synthetic-new-execution','synthetic-new-waiting','node-1','CANCELLED',1,?,?)`
	if _, err := tx.Exec(addExecution, utcText(testTime), utcText(testTime)); err != nil {
		t.Fatal(err)
	}
	var pending int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM task_waiting_index`).Scan(&pending); err != nil || pending != 1 {
		t.Fatalf("执行事务没有同步等待索引：%d %v", pending, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	assertCount(t, db, `SELECT COUNT(*) FROM task_waiting_index`, 2)
	if _, err := db.Exec(addExecution, utcText(testTime), utcText(testTime)); err != nil {
		t.Fatal(err)
	}
	assertCount(t, db, `SELECT COUNT(*) FROM task_waiting_index`, 1)
}
