package store

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestTaskDerivationSourceScopeAndTransaction(t *testing.T) {
	s, _ := openTestStore(t)
	seedBaseFixture(t, s)
	ctx := context.Background()
	input := validTaskSubmission("source-task")
	if err := s.SubmitTask(ctx, input); err != nil {
		t.Fatal(err)
	}
	now := utcText(testTime)
	for _, statement := range []string{
		`INSERT INTO auth_subjects VALUES
			('allowed', 'ext-allowed', '合成授权', 'ACTIVE', NULL, ?, ?),
			('scope-only', 'ext-scope-only', '合成无角色', 'ACTIVE', NULL, ?, ?),
			('disabled', 'ext-disabled', '合成停用', 'DISABLED', NULL, ?, ?)`,
		`INSERT INTO subject_grants VALUES ('allowed', 'ROLE_OPERATOR', 'subject-1', ?), ('disabled', 'ROLE_OPERATOR', 'subject-1', ?)`,
		`INSERT INTO subject_object_scopes VALUES
			('allowed', 'TASK_OPERATE_BY_DATA_SOURCE', 'source-1', 'subject-1', ?),
			('scope-only', 'TASK_OPERATE_BY_DATA_SOURCE', 'source-1', 'subject-1', ?),
			('disabled', 'TASK_OPERATE_BY_DATA_SOURCE', 'source-1', 'subject-1', ?)`,
	} {
		args := make([]any, strings.Count(statement, "?"))
		for i := range args {
			args[i] = now
		}
		if _, err := s.db.ExecContext(ctx, statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	want := TaskDerivationSource{
		TaskID: input.TaskID, CreatorSubjectID: input.CreatorSubjectID, DataSourceID: input.DataSourceID, NodeID: input.NodeID,
		PrecheckID: input.PrecheckID, CredentialID: input.CredentialID, CredentialRevision: input.CredentialRevision,
		ConfigFingerprint: input.ConfigFingerprint, ToolVersion: input.ToolVersion, MetadataVersion: input.MetadataVersion,
		CapabilityVersion: input.CapabilityVersion, SnapshotVersion: input.SnapshotVersion, SnapshotJSON: input.SnapshotJSON,
		PlannedArgvJSON: input.PlannedArgvJSON, PlannedCommandRedacted: input.PlannedCommandRedacted,
		TaskType: "OBDUMPER_EXPORT", State: "WAITING_SCHEDULE", SubmittedAt: input.SubmittedAt.UTC(),
	}
	for _, entry := range []struct {
		name string
		read func(context.Context, string, string) (TaskDerivationSource, error)
	}{
		{"连接", s.GetAuthorizedTaskDerivationSource},
		{"事务", func(ctx context.Context, taskID, subjectID string) (TaskDerivationSource, error) {
			return readTaskDerivationSourceTx(ctx, tx, taskID, subjectID)
		}},
	} {
		for _, test := range []struct {
			task, subject string
			allowed       bool
		}{
			{input.TaskID, "subject-1", true},
			{input.TaskID, "allowed", true},
			{input.TaskID, "scope-only", false},
			{input.TaskID, "disabled", false},
			{input.TaskID, "missing-subject", false},
			{"missing-task", "subject-1", false},
		} {
			t.Run(entry.name+"/"+test.task+"/"+test.subject, func(t *testing.T) {
				got, err := entry.read(ctx, test.task, test.subject)
				if !test.allowed {
					if err != ErrDataSourceNotFound || got != (TaskDerivationSource{}) {
						t.Fatalf("无权与缺行必须返回同一错误和空投影，got %#v, %v", got, err)
					}
					return
				}
				if err != nil || got != want {
					t.Fatalf("冻结字段、排队状态或空值投影错误，got %#v, %v", got, err)
				}
			})
		}
	}

	insertSyntheticDerivationSource(t, ctx, tx, "derived-task", utcText(input.SubmittedAt))
	summaryJSON := `{"result":"FAILED","fileCount":1,"totalBytes":4,"files":[{"path":"synthetic.csv","size":4}],"checkpointPresent":true,"observedAt":"` + now + `"}`
	if _, err := tx.ExecContext(ctx, `INSERT INTO task_executions(execution_id,task_id,node_id,state,revision,process_evidence_json,result_summary_json,created_at,updated_at)
		VALUES ('derived-execution','derived-task','node-1','FAILED',1,'{"plannedActualMatch":"MISMATCHED"}',?,?,?)`, summaryJSON, now, now); err != nil {
		t.Fatal(err)
	}
	want.TaskID, want.ParentTaskID, want.DerivationKind = "derived-task", "source-task", "CHECKPOINT_RESUME"
	want.StorageCredentialID, want.StorageCredentialRevision = "synthetic-storage", 3
	want.State, want.ReconciliationRequired = "FAILED", true
	want.ResultSummary = &ExecutionResultSummary{
		Result: "FAILED", FileCount: 1, TotalBytes: 4, Files: []ExecutionResultFile{{Path: "synthetic.csv", Size: 4}},
		CheckpointPresent: true, ObservedAt: testTime.UTC(),
	}
	if got, err := readTaskDerivationSourceTx(ctx, tx, want.TaskID, "allowed"); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("事务应读到尚未提交的派生事实，got %#v, %v", got, err)
	}
	if got, err := s.GetAuthorizedTaskDerivationSource(ctx, want.TaskID, "allowed"); err != ErrDataSourceNotFound || got != (TaskDerivationSource{}) {
		t.Fatalf("连接不应读到未提交数据，got %#v, %v", got, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetAuthorizedTaskDerivationSource(ctx, want.TaskID, "allowed"); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("提交后投影应与事务内一致，got %#v, %v", got, err)
	}
}

func TestTaskDerivationSourceErrorMapping(t *testing.T) {
	ctx := context.Background()
	for _, s := range []*Store{nil, {}} {
		if got, err := s.GetAuthorizedTaskDerivationSource(ctx, "", ""); err == nil || err.Error() != "SQLite store is nil" || got != (TaskDerivationSource{}) {
			t.Fatalf("nil 校验优先于空参数，got %#v, %v", got, err)
		}
	}
	s, _ := openTestStore(t)
	seedBaseFixture(t, s)
	if err := s.SubmitTask(ctx, validTaskSubmission("source-task")); err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]string{{"  ", "subject-1"}, {"source-task", "\t"}} {
		if got, err := s.GetAuthorizedTaskDerivationSource(ctx, pair[0], pair[1]); err != ErrDataSourceNotFound || got != (TaskDerivationSource{}) {
			t.Fatalf("空参数映射错误，got %#v, %v", got, err)
		}
	}
	insertSyntheticDerivationSource(t, ctx, s.db, "bad-time", "invalid-synthetic-time")
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	connResult, connErr := s.GetAuthorizedTaskDerivationSource(ctx, "bad-time", "subject-1")
	txResult, txErr := readTaskDerivationSourceTx(ctx, tx, "bad-time", "subject-1")
	for _, entry := range []struct {
		got TaskDerivationSource
		err error
	}{{connResult, connErr}, {txResult, txErr}} {
		var parseErr *time.ParseError
		if entry.got != (TaskDerivationSource{}) || !errors.As(entry.err, &parseErr) || !strings.HasPrefix(entry.err.Error(), "parse task derivation submission time: ") {
			t.Fatalf("时间解码错误的包装不符，got %#v, %v", entry.got, entry.err)
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if got, err := s.GetAuthorizedTaskDerivationSource(canceled, "source-task", "subject-1"); got != (TaskDerivationSource{}) || !errors.Is(err, context.Canceled) || err.Error() != "read authorized task derivation source: "+context.Canceled.Error() {
		t.Fatalf("连接查询错误的映射不符，got %#v, %v", got, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if got, err := readTaskDerivationSourceTx(ctx, tx, "source-task", "subject-1"); got != (TaskDerivationSource{}) || !errors.Is(err, sql.ErrTxDone) || err.Error() != "read task derivation source: "+sql.ErrTxDone.Error() {
		t.Fatalf("事务查询错误的映射不符，got %#v, %v", got, err)
	}
}

func insertSyntheticDerivationSource(t *testing.T, ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, taskID, submittedAt string) {
	t.Helper()
	if _, err := db.ExecContext(ctx, `INSERT INTO tasks(task_id,creator_subject_id,data_source_id,node_id,precheck_id,credential_id,credential_revision,
		config_fingerprint,tool_version,metadata_version,capability_version,snapshot_version,snapshot_json,
		submitted_at,parent_task_id,derivation_kind,storage_credential_id,storage_credential_revision,task_type)
		SELECT ?,creator_subject_id,data_source_id,node_id,precheck_id,credential_id,credential_revision,
		config_fingerprint,tool_version,metadata_version,capability_version,snapshot_version,snapshot_json,
		?,task_id,'CHECKPOINT_RESUME','synthetic-storage',3,task_type FROM tasks WHERE task_id='source-task'`, taskID, submittedAt); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO execution_plans SELECT ?,planned_argv_json,planned_command_redacted,heap_bytes,requirements_json,plan_digest FROM execution_plans WHERE task_id='source-task'", taskID); err != nil {
		t.Fatal(err)
	}
}
