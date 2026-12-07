package store

import (
	"context"
	"database/sql"
	"io/fs"
	"path/filepath"
	"testing"
	"testing/fstest"

	"ob-data-orch/internal/migrate"
	"ob-data-orch/migrations"
)

func Test等待任务索引前向回填并与执行事务同步(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", sqliteDSN(filepath.Join(t.TempDir(), "pre-0044.db"), ""))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	database := &Store{db: db}
	previous := fstest.MapFS{}
	entries, err := fs.ReadDir(migrations.Files, ".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() >= "0044_" {
			continue
		}
		body, err := migrations.Files.ReadFile(entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		previous[entry.Name()] = &fstest.MapFile{Data: body}
	}
	if err := migrate.ApplyFS(ctx, db, previous); err != nil {
		t.Fatal(err)
	}
	seedBaseFixture(t, database)
	seedOverviewTask(t, database, "synthetic-old-terminal", "subject-1", "SUCCEEDED", testTime)
	seedOverviewTask(t, database, "synthetic-old-waiting", "subject-1", "WAITING_SCHEDULE", testTime)
	if err := migrate.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	assertCount(t, db, `SELECT COUNT(*) FROM task_waiting_index`, 1)
	assertCount(t, db, `SELECT COUNT(*) FROM task_waiting_index WHERE task_id='synthetic-old-waiting'`, 1)
	seedOverviewTask(t, database, "synthetic-new-waiting", "subject-1", "WAITING_SCHEDULE", testTime)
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
