package store

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"
)

func rotateSyntheticStorage(t *testing.T, s *Store, id string, now time.Time) error {
	t.Helper()
	_, err := s.RotateStorageCredential(t.Context(), StorageCredentialRotate{
		StorageCredentialID: id, ActorSubjectID: "subject-1", ExpectedRevision: 1,
		AccessKey: EncryptedStorageSecret{CredentialID: "rotation-ak-2", Revision: 2, KeyID: "key-1", Nonce: []byte{5}, Ciphertext: []byte{6}},
		SecretKey: EncryptedStorageSecret{CredentialID: "rotation-sk-2", Revision: 2, KeyID: "key-1", Nonce: []byte{7}, Ciphertext: []byte{8}},
		RequestID: "rotate-storage", IdempotencyKey: "rotate-storage", RequestDigest: testFingerprint, UpdatedAt: now,
	})
	return err
}

func rotationSubmission(t *testing.T, s *Store, storage bool) TaskSubmission {
	t.Helper()
	submission := validTaskSubmission("task-1")
	if storage {
		if _, err := s.CreateStorageCredential(t.Context(), StorageCredentialCreate{
			StorageCredentialID: "rotation-storage", OwnerSubjectID: "subject-1", DisplayName: "合成轮换凭据", Provider: "OSS",
			AccessKey: EncryptedStorageSecret{CredentialID: "rotation-ak-1", Revision: 1, KeyID: "key-1", Nonce: []byte{1}, Ciphertext: []byte{2}},
			SecretKey: EncryptedStorageSecret{CredentialID: "rotation-sk-1", Revision: 1, KeyID: "key-1", Nonce: []byte{3}, Ciphertext: []byte{4}},
			RequestID: "create-rotation-storage", IdempotencyKey: "create-rotation-storage", RequestDigest: testFingerprint, CreatedAt: testTime,
		}); err != nil {
			t.Fatal(err)
		}
		submission.StorageCredentialID = "rotation-storage"
		submission.StorageCredentialRevision = 1
	}
	return submission
}

func Test领取跳过轮换凭据(t *testing.T) {
	for _, mode := range []string{"存储有效", "存储轮换", "数据库修订变化"} {
		t.Run(mode, func(t *testing.T) {
			s, _ := openTestStore(t)
			seedBudgetNode(t, s, 16<<30)
			task := rotationSubmission(t, s, mode != "数据库修订变化")
			if err := s.SubmitTask(t.Context(), task); err != nil {
				t.Fatal(err)
			}
			expected := task.TaskID
			switch mode {
			case "存储轮换":
				if err := rotateSyntheticStorage(t, s, "rotation-storage", testTime.Add(2*time.Minute)); err != nil {
					t.Fatal(err)
				}
				expected = "task-2"
				submitBudgetTask(t, s, expected, "")
			case "数据库修订变化":
				if _, err := s.db.Exec("UPDATE data_sources SET current_credential_revision=current_credential_revision+1 WHERE data_source_id='source-1'"); err != nil {
					t.Fatal(err)
				}
				expected = ""
			}
			wantReason := ""
			if mode != "存储有效" {
				wantReason = "CREDENTIAL_ROTATED"
			}
			items, err := s.ListTaskSummaries(t.Context(), TaskListQuery{SubjectID: "subject-1", Limit: 10, States: []string{"WAITING_SCHEDULE"}})
			if err != nil {
				t.Fatal(err)
			}
			seen := false
			for _, item := range items {
				if item.TaskID == task.TaskID {
					seen = true
					if item.WaitingReasonCode != wantReason {
						t.Fatalf("列表原因=%q，预期 %q", item.WaitingReasonCode, wantReason)
					}
				} else if item.WaitingReasonCode != "" {
					t.Fatal("轮换影响无关等待任务")
				}
			}
			if !seen {
				t.Fatal("轮换后原等待任务不可见")
			}
			summary, err := s.GetAuthorizedTaskSummary(t.Context(), task.TaskID, "subject-1")
			if err != nil || summary.WaitingReasonCode != wantReason || summary.State != "WAITING_SCHEDULE" {
				t.Fatal("详情与等待列表不一致", err)
			}
			source, err := s.GetAuthorizedTaskDerivationSource(t.Context(), task.TaskID, "subject-1")
			if err != nil || source.CredentialRotated != (wantReason != "") {
				t.Fatal("新建来源与轮换事实不一致", err)
			}
			grant, found, err := s.ClaimNextExecution(t.Context(), budgetClaim("rotation"))
			if err != nil || found != (expected != "") || grant.TaskID != expected {
				t.Fatalf("领取结果 task=%q found=%t err=%v", grant.TaskID, found, err)
			}
		})
	}
}

func Test等待原因优先轮换并保留其他阻塞事实(t *testing.T) {
	ctx := t.Context()
	s, _ := openTestStore(t)
	seedBudgetNode(t, s, 64<<30)
	submit := func(task TaskSubmission) {
		t.Helper()
		if err := s.SubmitTask(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	submit(independentTaskProof(t, s, validTaskSubmission("a")))
	if _, ok, err := s.ClaimNextExecution(ctx, budgetClaim("first")); err != nil || !ok {
		t.Fatal("首次领取失败", err)
	}
	task := rotationSubmission(t, s, true)
	submit(task)
	if err := rotateSyntheticStorage(t, s, "rotation-storage", testTime.Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE agents SET last_heartbeat_at=NULL WHERE agent_id='agent-1'"); err != nil {
		t.Fatal(err)
	}
	items, err := s.ListTaskSummaries(ctx, TaskListQuery{SubjectID: "subject-1", Limit: 10, States: []string{"WAITING_SCHEDULE"}})
	if err != nil || len(items) != 1 || items[0].WaitingReasonCode != "CREDENTIAL_ROTATED" {
		t.Fatal("列表未优先展示需处理项", err)
	}
	summary, err := s.GetAuthorizedTaskSummary(ctx, task.TaskID, "subject-1")
	if err != nil || !summary.WaitingNodeOffline || summary.WaitingProofUntil.IsZero() || strings.Join(summary.WaitingReasonCodes, ",") != "CREDENTIAL_ROTATED,WRITE_CONFLICT" {
		t.Fatal("详情缺少等待事实", err, summary.WaitingReasonCodes)
	}
	if _, err := s.db.Exec("UPDATE agents SET last_heartbeat_at=? WHERE agent_id='agent-1'", utcText(testTime)); err != nil {
		t.Fatal(err)
	}
	summary, err = s.GetAuthorizedTaskSummary(ctx, task.TaskID, "subject-1")
	if err != nil || summary.WaitingNodeOffline || summary.WaitingReasonCode != "CREDENTIAL_ROTATED" {
		t.Fatal("节点恢复误清除轮换原因", err)
	}
}

func syntheticExecutionSecretRequest(t *testing.T, s *Store, storage bool) ExecutionSecretResolutionRequest {
	t.Helper()
	submission := rotationSubmission(t, s, storage)
	if err := s.SubmitTask(t.Context(), submission); err != nil {
		t.Fatal(err)
	}
	return claimRotationRequest(t, s, submission.TaskID)
}

func claimRotationRequest(t *testing.T, s *Store, taskID string) ExecutionSecretResolutionRequest {
	t.Helper()
	claim := validClaim("execution-1", "lease-1", "event-1", "claim-1")
	claim.TaskID = taskID
	if err := s.ClaimTask(t.Context(), claim); err != nil {
		t.Fatal(err)
	}
	digest, err := executionTaskEnvelopeDigest(t.Context(), s.db, claim.ExecutionID, nil)
	if err != nil {
		t.Fatal(err)
	}
	return ExecutionSecretResolutionRequest{AgentID: claim.AgentID, ExecutionID: claim.ExecutionID, LeaseID: claim.LeaseID, LeaseEpoch: 1, EnvelopeDigest: digest, RequestID: "resolve-1", RequestDigest: strings.Repeat("a", 64), Now: testTime.Add(4 * time.Minute)}
}

func syntheticExecutionSecretOutcome(r ExecutionSecretResolutionRequest) ExecutionSecretResolutionOutcome {
	return ExecutionSecretResolutionOutcome{AgentID: r.AgentID, ExecutionID: r.ExecutionID, LeaseID: r.LeaseID, LeaseEpoch: r.LeaseEpoch, EnvelopeDigest: r.EnvelopeDigest, RequestID: r.RequestID, RequestDigest: r.RequestDigest, Succeeded: true, Now: r.Now}
}

func Test凭据变化阻止解析完成及成功重放(t *testing.T) {
	for _, change := range []string{"普通凭据失效", "普通修订变化", "存储修订变化", "租约过期"} {
		for _, replay := range []bool{false, true} {
			t.Run(change+map[bool]string{false: "完成", true: "重放"}[replay], func(t *testing.T) {
				s, _ := openTestStore(t)
				seedBaseFixture(t, s)
				request := syntheticExecutionSecretRequest(t, s, change == "存储修订变化")
				connection, err := s.ResolveExecutionDatabaseConnection(t.Context(), request)
				connection.Destroy()
				if err != nil {
					t.Fatal("正常解析失败", err)
				}
				if change == "存储修订变化" {
					material, err := s.ResolveExecutionStorageCredential(t.Context(), request)
					valid := material.Revision == 1 && len(material.AccessKeyCiphertext) > 0 && len(material.SecretKeyCiphertext) > 0
					material.Destroy()
					if err != nil || !valid {
						t.Fatal("轮换前存储材料缺失", err)
					}
				}
				outcome := syntheticExecutionSecretOutcome(request)
				if replay {
					if err := s.FinishExecutionSecretResolution(t.Context(), outcome); err != nil {
						t.Fatal(err)
					}
				}
				switch change {
				case "普通凭据失效":
					_, err = s.db.Exec(`UPDATE credential_revisions SET status='SUPERSEDED' WHERE credential_id=(SELECT credential_id FROM tasks WHERE task_id='task-1')`)
				case "普通修订变化":
					_, err = s.db.Exec(`UPDATE data_sources SET current_credential_revision=current_credential_revision+1 WHERE data_source_id='source-1'`)
				case "存储修订变化":
					if replay {
						recordRotationEvidence(t, s, request, "PROCESS_STARTED")
					}
					err = rotateSyntheticStorage(t, s, "rotation-storage", request.Now)
				case "租约过期":
					outcome.Now = testTime.Add(9 * time.Minute)
				}
				if err != nil {
					t.Fatal(err)
				}
				if err := s.FinishExecutionSecretResolution(t.Context(), outcome); !errors.Is(err, ErrEventRejected) {
					t.Fatal("旧授权完成被接受", err)
				}
				if change == "存储修订变化" {
					material, err := s.ResolveExecutionStorageCredential(t.Context(), request)
					returned := len(material.AccessKeyCiphertext) > 0 || len(material.SecretKeyCiphertext) > 0
					material.Destroy()
					if !errors.Is(err, ErrEventRejected) || returned {
						t.Fatal("轮换后仍返回存储材料", err)
					}
				}
				var status string
				if err := s.db.QueryRow(`SELECT status FROM execution_secret_resolution_receipts WHERE request_id=?`, request.RequestID).Scan(&status); err != nil {
					t.Fatal(err)
				}
				expected := "AUTHORIZED"
				count := 0
				if replay {
					expected = "RESOLVED"
					count = 1
				}
				if status != expected {
					t.Fatal("拒绝后回执被改写", status)
				}
				assertCount(t, s.db, `SELECT COUNT(*) FROM audit_events WHERE action='EXECUTION_SECRET_RESOLVED'`, count)
				if change != "租约过期" {
					rejected, err := s.ResolveExecutionDatabaseConnection(t.Context(), request)
					hasMaterial := len(rejected.Ciphertext) > 0
					rejected.Destroy()
					if !errors.Is(err, ErrEventRejected) || hasMaterial {
						t.Fatal("变更后仍返回数据库材料", err)
					}
				}
			})
		}
	}
}

func Test执行凭据完成审计失败回滚(t *testing.T) {
	s, _ := openTestStore(t)
	seedBaseFixture(t, s)
	request := syntheticExecutionSecretRequest(t, s, false)
	connection, err := s.ResolveExecutionDatabaseConnection(t.Context(), request)
	connection.Destroy()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TRIGGER synthetic_secret_completion_failure BEFORE INSERT ON audit_events WHEN NEW.action='EXECUTION_SECRET_RESOLVED' BEGIN SELECT RAISE(ABORT,'synthetic audit failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishExecutionSecretResolution(t.Context(), syntheticExecutionSecretOutcome(request)); err == nil {
		t.Fatal("审计失败仍返回成功")
	}
	assertCount(t, s.db, `SELECT COUNT(*) FROM execution_secret_resolution_receipts WHERE status='AUTHORIZED' AND completed_at IS NULL`, 1)
	assertCount(t, s.db, `SELECT COUNT(*) FROM audit_events WHERE action='EXECUTION_SECRET_RESOLVED'`, 0)
	if _, err := s.db.Exec(`DROP TRIGGER synthetic_secret_completion_failure`); err != nil {
		t.Fatal(err)
	}
	outcome := syntheticExecutionSecretOutcome(request)
	for i := 0; i < 2; i++ {
		if err := s.FinishExecutionSecretResolution(t.Context(), outcome); err != nil {
			t.Fatal("恢复后完成及重放失败", err)
		}
	}
	assertCount(t, s.db, `SELECT COUNT(*) FROM execution_secret_resolution_receipts WHERE status='RESOLVED'`, 1)
	assertCount(t, s.db, `SELECT COUNT(*) FROM audit_events WHERE action='EXECUTION_SECRET_RESOLVED'`, 1)
}

func recordRotationEvidence(t *testing.T, s *Store, r ExecutionSecretResolutionRequest, kind string) {
	t.Helper()
	payload := `{"noProcess":true}`
	if kind == "PROCESS_STARTED" {
		payload = `{"pid":42,"startedAt":"2026-07-27T01:00:00Z","executableDigest":"` + strings.Repeat("a", 64) + `","bootId":"boot-1"}`
	}
	for i, event := range []struct{ kind, payload string }{{"LEASE_ACKNOWLEDGED", "{}"}, {kind, payload}} {
		if _, err := s.AppendAuthenticatedExecutionEvent(t.Context(), r.AgentID, ExecutionEvent{
			EventID: "rotation-" + event.kind, ExecutionID: r.ExecutionID, LeaseID: r.LeaseID, LeaseEpoch: r.LeaseEpoch, EventSeq: int64(i + 2), EventType: event.kind, PayloadJSON: event.payload, ReceivedAt: r.Now,
		}); err != nil {
			t.Fatal(event.kind, err)
		}
	}
}

func rotateSyntheticDatabase(t *testing.T, s *Store, now time.Time) error {
	t.Helper()
	_, err := s.UpdateDataSource(t.Context(), DataSourceUpdate{
		DataSourceID: "source-1", ActorSubjectID: "subject-1", ExpectedRevision: 1,
		DisplayName: "Updated Source", NormalizedName: "updated source", Environment: "TEST", ConnectionKind: "ODP", CompatibilityMode: "MYSQL", Host: "127.0.0.8", Port: 2882,
		ClusterName: "updated-cluster", TenantName: "updated-tenant", Username: "updated_user", DefaultDatabase: "updated_db", RequestID: "rotation-database", UpdatedAt: now,
		Password: &EncryptedDataSourcePassword{CredentialID: "credential-1", Revision: 2, KeyID: "key-2", Nonce: []byte{7}, Ciphertext: []byte{8}},
	})
	return err
}

func Test轮换等待启动证据(t *testing.T) {
	for _, kind := range []string{"数据库", "存储"} {
		for _, event := range []string{"PROCESS_STARTED", "START_REJECTED", "回执丢失"} {
			t.Run(kind+event, func(t *testing.T) {
				s, path := openTestStore(t)
				seedBaseFixture(t, s)
				r := syntheticExecutionSecretRequest(t, s, kind == "存储")
				ctx := t.Context()
				m, err := s.ResolveExecutionDatabaseConnection(ctx, r)
				m.Destroy()
				if err != nil {
					t.Fatal(err)
				}
				if err := s.FinishExecutionSecretResolution(ctx, syntheticExecutionSecretOutcome(r)); err != nil {
					t.Fatal(err)
				}
				rotate := func() error {
					if kind == "存储" {
						return rotateSyntheticStorage(t, s, "rotation-storage", r.Now)
					}
					return rotateSyntheticDatabase(t, s, r.Now)
				}
				if err := rotate(); !errors.Is(err, ErrCredentialStartPending) {
					t.Fatal("未确认启动时应阻止轮换", err)
				}
				assertCount(t, s.db, "SELECT COUNT(*) FROM credential_revisions WHERE revision=2", 0)
				assertCount(t, s.db, "SELECT COUNT(*) FROM storage_credential_revisions WHERE revision=2", 0)
				if event == "回执丢失" {
					if err := s.Close(); err != nil {
						t.Fatal(err)
					}
					s, err = Open(ctx, path)
					if err != nil {
						t.Fatal(err)
					}
					defer s.Close()
					r.Now = testTime.Add(9 * time.Minute)
					if err := s.withWrite(ctx, func(tx *sql.Tx) error { return expireExecutionLeasesTx(ctx, tx, r.Now) }); err != nil {
						t.Fatal(err)
					}
					if err := rotate(); !errors.Is(err, ErrCredentialStartPending) {
						t.Fatal("重启及租约过期不能解除冲突", err)
					}
					assertCount(t, s.db, "SELECT COUNT(*) FROM task_executions WHERE state='STARTING' AND reconciliation_required=1", 1)
					return
				}
				recordRotationEvidence(t, s, r, event)
				if err := rotate(); err != nil {
					t.Fatal("取得证据后轮换失败", err)
				}
				if event == "PROCESS_STARTED" {
					assertCount(t, s.db, "SELECT COUNT(*) FROM task_executions WHERE state='RUNNING'", 1)
				}
			})
		}
	}
}

func Test轮换和交付并发只有一方成功(t *testing.T) {
	for _, storage := range []bool{false, true} {
		s, _ := openTestStore(t)
		seedBaseFixture(t, s)
		r := syntheticExecutionSecretRequest(t, s, storage)
		ctx := t.Context()
		m, err := s.ResolveExecutionDatabaseConnection(ctx, r)
		m.Destroy()
		if err != nil {
			t.Fatal(err)
		}
		ready := make(chan struct{})
		finished, rotated := make(chan error, 1), make(chan error, 1)
		go func() {
			<-ready
			finished <- s.FinishExecutionSecretResolution(ctx, syntheticExecutionSecretOutcome(r))
		}()
		go func() {
			<-ready
			if storage {
				rotated <- rotateSyntheticStorage(t, s, "rotation-storage", r.Now)
			} else {
				rotated <- rotateSyntheticDatabase(t, s, r.Now)
			}
		}()
		close(ready)
		finishErr, rotateErr := <-finished, <-rotated
		if finishErr == nil && errors.Is(rotateErr, ErrCredentialStartPending) {
			assertCount(t, s.db, "SELECT COUNT(*) FROM execution_secret_resolution_receipts WHERE status='RESOLVED'", 1)
		} else if rotateErr == nil && errors.Is(finishErr, ErrEventRejected) {
			assertCount(t, s.db, "SELECT COUNT(*) FROM execution_secret_resolution_receipts WHERE status='RESOLVED'", 0)
		} else {
			t.Fatalf("并发交付和轮换结果不互斥 storage=%t finish=%v rotate=%v", storage, finishErr, rotateErr)
		}
	}
}

func Test启动未确认阻止已绑定的sys轮换(t *testing.T) {
	s, id := submittedExpertTask(t)
	r := claimRotationRequest(t, s, id)
	ctx := t.Context()
	m, err := s.ResolveExecutionDatabaseConnection(ctx, r)
	hasSys := m.SysCredential != nil
	m.Destroy()
	if err != nil || !hasSys {
		t.Fatal("未解析冻结的 sys 引用", err)
	}
	if err := s.FinishExecutionSecretResolution(ctx, syntheticExecutionSecretOutcome(r)); err != nil {
		t.Fatal(err)
	}
	input := DataSourceUpdate{
		DataSourceID: "source-1", ActorSubjectID: "subject-1", ExpectedRevision: 1,
		DisplayName: "Updated Source", NormalizedName: "updated source", Environment: "TEST", ConnectionKind: "ODP", CompatibilityMode: "MYSQL", Host: "127.0.0.8", Port: 2882,
		ClusterName: "updated-cluster", TenantName: "updated-tenant", Username: "updated_user", DefaultDatabase: "updated_db", RequestID: "rotation-sys", UpdatedAt: r.Now,
		SysUser: "synthetic_sys", SysPassword: &EncryptedDataSourcePassword{CredentialID: "sys-1", Revision: 2, KeyID: "key-2", Nonce: []byte{7}, Ciphertext: []byte{8}},
	}
	if _, err := s.UpdateDataSource(ctx, input); !errors.Is(err, ErrCredentialStartPending) {
		t.Fatal("sys 轮换未阻断", err)
	}
	recordRotationEvidence(t, s, r, "PROCESS_STARTED")
	if _, err := s.UpdateDataSource(ctx, input); err != nil {
		t.Fatal("已启动后 sys 轮换失败", err)
	}
}
