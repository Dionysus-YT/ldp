package migrate

import (
	"context"
	"strings"
	"testing"
	"testing/fstest"

	"ldp/migrations/ldp"
)

func Test新库默认策略与账本保护(t *testing.T) {
	ctx := context.Background()
	fresh := openTestDatabase(t)
	if err := ApplyLDP(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	for table, id := range map[string]string{
		"ordinary_log_retention_policy":        "ordinary-task-logs",
		"platform_scheduling_policy":           "platform-executions",
		"platform_scheduling_timing_policy":    "execution-timing",
		"platform_scheduling_candidate_policy": "candidate-order",
	} {
		var count int
		if err := fresh.QueryRow("SELECT count(*) FROM "+table+" WHERE policy_id=? AND revision=1", id).Scan(&count); err != nil || count != 1 {
			t.Fatalf("%s 默认策略异常: %d %v", table, count, err)
		}
	}
	if _, err := fresh.Exec("UPDATE schema_migrations SET checksum=lower(hex(randomblob(32))) WHERE version=1"); err == nil {
		t.Fatal("迁移账本可被改写")
	}
	forged := openTestDatabase(t)
	if _, err := forged.Exec("PRAGMA application_id=0x4C445032; CREATE TABLE schema_migrations(version INTEGER,checksum TEXT); INSERT INTO schema_migrations VALUES(1,'invalid')"); err != nil {
		t.Fatal(err)
	}
	if ApplyLDP(ctx, forged) == nil || CheckLDP(ctx, forged, false) == nil {
		t.Fatal("错误摘要未被拒绝")
	}
}

func Test拒绝非V2库且不写入迁移账本(t *testing.T) {
	ctx := context.Background()
	for _, setup := range []string{"CREATE TABLE existing(id INTEGER)", "PRAGMA application_id=0x4C445031"} {
		db := openTestDatabase(t)
		if _, err := db.Exec(setup); err != nil {
			t.Fatal(err)
		}
		if CheckLDP(ctx, db, false) == nil || ApplyLDP(ctx, db) == nil {
			t.Fatal("接受了不兼容数据库")
		}
		var n int
		if err := db.QueryRow("SELECT COUNT(*) FROM sqlite_schema WHERE name='schema_migrations'").Scan(&n); err != nil || n != 0 {
			t.Fatal("不兼容库被写入", err)
		}
	}
}

func Test新装约束拒绝已有业务行且保留原表(t *testing.T) {
	ctx := context.Background()

	db := openTestDatabase(t)
	entries, err := ldp.Files.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	previous := fstest.MapFS{}
	for _, entry := range entries {
		if entry.Name() >= "0005_" {
			continue
		}
		body, err := ldp.Files.ReadFile(entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		previous[entry.Name()] = &fstest.MapFile{Data: body}
	}
	if err := ApplyFS(ctx, db, previous); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO auth_subjects VALUES ('owner','local-owner','合成用户','ACTIVE',NULL,'t','t');
 INSERT INTO task_templates(template_id,owner_subject_id,display_name,capability_version,config_json,config_fingerprint,created_at,updated_at) VALUES ('t','owner','合成模板','v','{}',?,'t','t')`, strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	if err := ApplyLDP(ctx, db); err == nil || !strings.Contains(err.Error(), "new_installation_required") {
		t.Fatal("非空表未拒绝", err)
	}
	var name string
	if err := db.QueryRow("SELECT display_name FROM task_templates WHERE template_id='t'").Scan(&name); err != nil || name != "合成模板" {
		t.Fatal("原模板丢失", err)
	}
	if err := CheckLDP(ctx, db, true); err != nil {
		t.Fatal(err)
	}
}
