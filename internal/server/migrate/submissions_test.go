package migrate

import (
	"testing"

	"ldp/migrations/ldp"
)

// 最小关系夹具只提供消费约束涉及的列，完整冻结及回滚另由仓储测试覆盖。
func Test草稿消费索引与派生边界(t *testing.T) {
	db := openTestDatabase(t)
	_, err := db.Exec(`
 CREATE TABLE export_drafts(draft_id TEXT PRIMARY KEY);
 CREATE TABLE precheck_runs(precheck_id TEXT PRIMARY KEY,draft_id TEXT,draft_revision INTEGER);
 CREATE TABLE tasks(task_id TEXT PRIMARY KEY,task_type TEXT,precheck_id TEXT,derivation_kind TEXT);
 INSERT INTO export_drafts VALUES('e'),('n'),('d');
 INSERT INTO precheck_runs VALUES ('e1','e',1),('e2','e',1),('n1','n',1),('n2','n',1),('d1','d',1),('d2','d',1);
 INSERT INTO tasks VALUES
 ('export','OBDUMPER_EXPORT','e1',NULL),
 ('resume','OBDUMPER_EXPORT','e1','CHECKPOINT_RESUME'),
 ('normal','OBLOADER_NORMAL_IMPORT','n1',NULL),
 ('direct','OBLOADER_DIRECT_LOAD','d1',NULL);
 `)
	if err != nil {
		t.Fatal(err)
	}
	migration, err := ldp.Files.ReadFile("0002_task_submissions.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(string(migration)); err != nil {
		t.Fatal(err)
	}
	var count int
	if err = db.QueryRow("SELECT COUNT(*) FROM task_submissions").Scan(&count); err != nil || count != 3 {
		t.Fatalf("首次消费数量 %d: %v", count, err)
	}
	for _, c := range []struct {
		id, kind, draft, proof string
		allowed                bool
	}{
		{"export2", "OBDUMPER_EXPORT", "e", "e2", false},
		{"normal2", "OBLOADER_NORMAL_IMPORT", "n", "n2", false},
		{"direct2", "OBLOADER_DIRECT_LOAD", "d", "d1", false},
		{"direct3", "OBLOADER_DIRECT_LOAD", "d", "d2", true},
		{"wrong", "OBLOADER_DIRECT_LOAD", "e", "d2", false},
	} {
		if _, err = db.Exec("INSERT INTO tasks VALUES(?,?,?,NULL)", c.id, c.kind, c.proof); err != nil {
			t.Fatal(err)
		}
		_, err = db.Exec("INSERT INTO task_submissions VALUES(?,?,?,1,?)", c.id, c.kind, c.draft, c.proof)
		if (err == nil) != c.allowed {
			t.Errorf("%s 准入不符: %v", c.id, err)
		}
	}
	for _, query := range []string{"DELETE FROM task_submissions", "UPDATE task_submissions SET draft_revision=2", "INSERT INTO task_submissions VALUES('resume','OBDUMPER_EXPORT','e',1,'e1')"} {
		if _, err = db.Exec(query); err == nil {
			t.Errorf("错误接受 %s", query)
		}
	}
}
