package migrate

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"ldp/migrations/ldp"

	_ "modernc.org/sqlite"
)

// TestApplyCreatesStrictSchema 验证全部现行迁移、STRICT 表与幂等重放。
func TestApplyCreatesStrictSchema(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openTestDatabase(t)

	if err := ApplyLDP(ctx, db); err != nil {
		t.Fatalf("ApplyLDP() first run: %v", err)
	}
	if err := ApplyLDP(ctx, db); err != nil {
		t.Fatalf("ApplyLDP() idempotent run: %v", err)
	}

	var tableCount, strictCount int
	err := db.QueryRowContext(ctx, `
        SELECT COUNT(*), COALESCE(SUM(strict), 0)
        FROM pragma_table_list
        WHERE schema = 'main' AND type = 'table' AND name NOT LIKE 'sqlite_%'
    `).Scan(&tableCount, &strictCount)
	if err != nil {
		t.Fatalf("count tables: %v", err)
	}
	if tableCount != 47 || strictCount != 47 {
		t.Fatalf("数据库表 = %d，STRICT 表 = %d，期望均为 47", tableCount, strictCount)
	}

	var migrationCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&migrationCount); err != nil {
		t.Fatalf("count migrations: %v", err)
	}
	if migrationCount != 8 {
		t.Fatalf("迁移数量 = %d，期望 8", migrationCount)
	}
	for _, table := range []string{
		"data_source_connection_test_runs",
		"agent_data_source_connection_test_receipts",
		"agent_data_source_connection_test_secret_resolution_receipts",
	} {
		var strict int
		if err := db.QueryRowContext(ctx, `
            SELECT strict
            FROM pragma_table_list
            WHERE schema = 'main' AND name = ?
        `, table).Scan(&strict); err != nil || strict != 1 {
			t.Fatalf("connection-test table %s strict=%d err=%v, want 1 and nil", table, strict, err)
		}
	}

	rows, err := db.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		t.Fatalf("foreign key check: %v", err)
	}
	defer rows.Close()
	if rows.Next() {
		t.Fatal("foreign key check returned a violation")
	}
}

// TestApplyRejectsChangedChecksum 验证历史迁移篡改被校验和拒绝，而非误触未来版本检查。
func TestApplyRejectsChangedChecksum(t *testing.T) {
	ctx := context.Background()
	db := openTestDatabase(t)
	if err := ApplyLDP(ctx, db); err != nil {
		t.Fatal(err)
	}
	tampered := fstest.MapFS{}
	names, err := fs.Glob(ldp.Files, "*.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		data, err := ldp.Files.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if name == "0001_baseline.sql" {
			data = append(data, ' ')
		}
		tampered[name] = &fstest.MapFile{Data: data}
	}
	if err := ApplyFS(ctx, db, tampered); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("ApplyFS() error = %v, want checksum mismatch", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE schema_migrations SET checksum = checksum WHERE version = 1`); err == nil {
		t.Fatal("updating immutable migration history unexpectedly succeeded")
	}
}

func TestApplyRejectsDisabledForeignKeys(t *testing.T) {
	t.Parallel()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open SQLite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := ApplyLDP(context.Background(), db); err == nil || !strings.Contains(err.Error(), "foreign_keys") {
		t.Fatalf("ApplyLDP() error = %v, want foreign_keys failure", err)
	}
}

func openTestDatabase(t *testing.T) *sql.DB {
	t.Helper()
	path := filepath.ToSlash(filepath.Join(t.TempDir(), "metadata.db"))
	dsn := fmt.Sprintf("file:%s?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open SQLite: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return db
}
