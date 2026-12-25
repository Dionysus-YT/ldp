package store

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestPrecheckSecretResolutionTransactionEquivalence(t *testing.T) {
	ctx := context.Background()
	slots := []struct {
		name    string
		resolve func(*Store, PrecheckSecretResolutionRequest) (bool, error)
	}{
		{"数据库", func(s *Store, input PrecheckSecretResolutionRequest) (bool, error) {
			material, err := s.ResolvePrecheckDatabaseConnection(ctx, input)
			defer material.Destroy()
			if err != nil {
				return !reflect.ValueOf(material).IsZero(), err
			}
			return material.CredentialID == "credential-1" && material.OwnerSubjectID == "subject-1" &&
				material.NodeID == "node-1" && len(material.Ciphertext) != 0, nil
		}},
		{"存储", func(s *Store, input PrecheckSecretResolutionRequest) (bool, error) {
			material, err := s.ResolvePrecheckStorageCredential(ctx, input)
			defer material.Destroy()
			if err != nil {
				return !reflect.ValueOf(material).IsZero(), err
			}
			return material.StorageCredentialID == "storage-precheck-1" && material.Provider == "OSS" &&
				material.Revision == 1 && material.OwnerSubjectID == "subject-1" && material.NodeID == "node-1" &&
				len(material.AccessKeyCiphertext) != 0 && len(material.SecretKeyCiphertext) != 0, nil
		}},
	}
	for index, slot := range slots {
		t.Run(slot.name, func(t *testing.T) {
			for _, failure := range []struct {
				name, table, prefix string
			}{
				{"审计", "audit_events", "append precheck secret resolution audit:"},
				{"回执", "agent_precheck_secret_resolution_receipts", "write precheck secret resolution receipt:"},
			} {
				t.Run(failure.name+"写入失败后原请求可重试", func(t *testing.T) {
					s, input, _ := dualPrecheckSecretSlotFixture(t)
					if _, err := s.db.ExecContext(ctx, `CREATE TRIGGER reject_synthetic_precheck_resolution
						BEFORE INSERT ON `+failure.table+`
						WHEN NEW.request_id = 'synthetic-resolve'
						BEGIN SELECT RAISE(ABORT, 'synthetic precheck resolution write failure'); END`); err != nil {
						t.Fatal(err)
					}
					if anyMaterial, err := slot.resolve(s, input); err == nil || !strings.HasPrefix(err.Error(), failure.prefix) || anyMaterial {
						t.Fatalf("写入失败应返回原错误且无载荷，got %v, material=%t", err, anyMaterial)
					}
					assertPrecheckResolutionWrites(t, s, input, 0)
					if _, err := s.db.ExecContext(ctx, `DROP TRIGGER reject_synthetic_precheck_resolution`); err != nil {
						t.Fatal(err)
					}
					for range 2 {
						if valid, err := slot.resolve(s, input); err != nil || !valid {
							t.Fatalf("原请求重试及重放应得到当前冻结信封，got %v, valid=%t", err, valid)
						}
						assertPrecheckResolutionWrites(t, s, input, 1)
					}
				})
			}
			t.Run("跨槽位冲突及过期持久化", func(t *testing.T) {
				s, input, expiresAt := dualPrecheckSecretSlotFixture(t)
				if valid, err := slot.resolve(s, input); err != nil || !valid {
					t.Fatalf("原槽位应取得冻结信封，got %v, valid=%t", err, valid)
				}
				other := slots[1-index]
				conflict := input
				conflict.RequestDigest = strings.Repeat("f", 64)
				for _, now := range []time.Time{input.Now, expiresAt} {
					conflict.Now = now
					if anyMaterial, err := other.resolve(s, conflict); !errors.Is(err, ErrIdempotencyConflict) || anyMaterial {
						t.Fatalf("跨槽位请求冲突应先于过期结果且不返回材料，got %v, material=%t", err, anyMaterial)
					}
					run, err := s.GetPrecheckRun(ctx, input.PrecheckID)
					if err != nil || run.Status != "LEASED" {
						t.Fatalf("冲突应回滚本轮过期写入，got %q, %v", run.Status, err)
					}
					assertPrecheckResolutionWrites(t, s, input, 1)
				}
				late := input
				late.RequestID, late.Now = "synthetic-late-resolve", expiresAt
				for range 2 {
					if anyMaterial, err := slot.resolve(s, late); !errors.Is(err, ErrPrecheckLeaseExpired) || anyMaterial {
						t.Fatalf("迟到解析应返回过期错误且不返回材料，got %v, material=%t", err, anyMaterial)
					}
					run, err := s.GetPrecheckRun(ctx, input.PrecheckID)
					if err != nil || run.Status != "EXPIRED" || run.IntegrityStatus != "INCOMPLETE" {
						t.Fatalf("过期状态未提交，got %q/%q, %v", run.Status, run.IntegrityStatus, err)
					}
					var expiryAudits int
					if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action='EXPORT_PRECHECK_EXPIRED' AND object_id=?`, input.PrecheckID).Scan(&expiryAudits); err != nil || expiryAudits != 1 {
						t.Fatalf("过期审计应只提交一次，got %d, %v", expiryAudits, err)
					}
					assertPrecheckResolutionWrites(t, s, late, 0)
					assertPrecheckResolutionWrites(t, s, input, 1)
				}
			})
		})
	}
}

// 同一合成对象存储草稿具备两个槽位，夹具只访问临时 SQLite。
func dualPrecheckSecretSlotFixture(t *testing.T) (*Store, PrecheckSecretResolutionRequest, time.Time) {
	t.Helper()
	s, _ := openTestStore(t)
	seedBaseFixture(t, s)
	ctx := context.Background()
	if _, err := s.CreateStorageCredential(ctx, StorageCredentialCreate{
		StorageCredentialID: "storage-precheck-1", OwnerSubjectID: "subject-1", DisplayName: "合成对象存储凭据", Provider: "OSS",
		AccessKey: EncryptedStorageSecret{CredentialID: "synthetic-access", Revision: 1, KeyID: "key-1", Nonce: []byte{31}, Ciphertext: []byte{32}},
		SecretKey: EncryptedStorageSecret{CredentialID: "synthetic-secret", Revision: 1, KeyID: "key-1", Nonce: []byte{33}, Ciphertext: []byte{34}},
		RequestID: "synthetic-create-storage", IdempotencyKey: "synthetic-idem-storage", RequestDigest: testFingerprint, CreatedAt: testTime,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO task_drafts(draft_kind,draft_id,owner_subject_id,data_source_id,node_id,revision,tool_version,metadata_version,capability_version,config_version,config_json,config_fingerprint,invalidation_json,created_at,updated_at)
		VALUES ('OBDUMPER_EXPORT','synthetic-storage-draft','subject-1','source-1','node-1',1,'4.3.5-RELEASE','obdumper-4.3.5-slice-v7','export-odp-full-csv-v1','v6',?,?,'{}',?,?)`,
		storageDraftConfigJSON, testFingerprint, utcText(testTime), utcText(testTime)); err != nil {
		t.Fatal(err)
	}
	const precheckID = "synthetic-dual-slot"
	if _, err := s.CreatePrecheck(ctx, PrecheckCreate{
		PrecheckRun: PrecheckRun{
			PrecheckID: precheckID, DraftID: "synthetic-storage-draft", DraftRevision: 1, ConfigFingerprint: testFingerprint,
			DataSourceID: "source-1", NodeID: "node-1", CredentialID: "credential-1", CredentialRevision: 1,
			StorageCredentialID: "storage-precheck-1", StorageCredentialRevision: 1,
			CreatedAt: testTime, ValidUntil: testTime.Add(10 * time.Minute),
		},
		CreatorSubjectID: "subject-1", RequestID: "synthetic-create-precheck", IdempotencyKey: "synthetic-idem-precheck", RequestDigest: testFingerprint,
	}); err != nil {
		t.Fatal(err)
	}
	now := testTime.Add(time.Minute)
	grant, err := s.ClaimPrecheck(ctx, PrecheckClaim{
		AgentID: "agent-1", NodeID: "node-1", PrecheckID: precheckID, LeaseID: "synthetic-lease",
		RequestID: "synthetic-claim", RequestDigest: strings.Repeat("a", 64), LeaseTTL: 2 * time.Minute, Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AcknowledgePrecheck(ctx, PrecheckAcknowledgement{
		AgentID: "agent-1", PrecheckID: precheckID, LeaseID: grant.LeaseID, LeaseEpoch: grant.LeaseEpoch,
		BindingDigest: grant.Binding.BindingDigest, RequestID: "synthetic-ack", RequestDigest: strings.Repeat("b", 64), Now: now.Add(time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	return s, PrecheckSecretResolutionRequest{
		AgentID: "agent-1", PrecheckID: precheckID, LeaseID: grant.LeaseID, LeaseEpoch: grant.LeaseEpoch,
		BindingDigest: grant.Binding.BindingDigest, RequestID: "synthetic-resolve", RequestDigest: strings.Repeat("c", 64), Now: now.Add(2 * time.Second),
	}, grant.ExpiresAt
}

func assertPrecheckResolutionWrites(t *testing.T, s *Store, input PrecheckSecretResolutionRequest, want int) {
	t.Helper()
	var receipts, audits int
	if err := s.db.QueryRow(`SELECT
		(SELECT COUNT(*) FROM agent_precheck_secret_resolution_receipts WHERE agent_id=? AND request_id=?),
		(SELECT COUNT(*) FROM audit_events WHERE action='EXPORT_PRECHECK_SECRET_RESOLVE_REQUESTED' AND object_id=? AND request_id=?)`,
		input.AgentID, input.RequestID, input.PrecheckID, input.RequestID).Scan(&receipts, &audits); err != nil || receipts != want || audits != want {
		t.Fatalf("同一请求的回执和审计数量：got %d/%d, %v, want %d/%d", receipts, audits, err, want, want)
	}
}

func Test预检查存储轮换阻断解析及完成(t *testing.T) {
	for _, stage := range []string{"读取前", "完成前", "重放前"} {
		t.Run(stage, func(t *testing.T) {
			s, r, _ := dualPrecheckSecretSlotFixture(t)
			ctx := t.Context()
			finish := func() error {
				return s.FinishPrecheckSecretResolution(ctx, PrecheckSecretResolutionOutcome{
					AgentID: r.AgentID, PrecheckID: r.PrecheckID, LeaseID: r.LeaseID, LeaseEpoch: r.LeaseEpoch, BindingDigest: r.BindingDigest, RequestID: r.RequestID, RequestDigest: r.RequestDigest, Succeeded: true, Now: r.Now,
				})
			}
			read := func() error {
				m, err := s.ResolvePrecheckStorageCredential(ctx, r)
				defer m.Destroy()
				if err != nil && (len(m.AccessKeyCiphertext) != 0 || len(m.SecretKeyCiphertext) != 0) {
					t.Fatal("拒绝后仍返回存储材料")
				}
				return err
			}
			if stage != "读取前" {
				if err := read(); err != nil {
					t.Fatal(err)
				}
			}
			if stage == "重放前" {
				for range 2 {
					if err := finish(); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := rotateSyntheticStorage(t, s, "storage-precheck-1", r.Now); err != nil {
				t.Fatal(err)
			}
			r.Now = r.Now.Add(time.Second)
			if err := read(); !errors.Is(err, ErrPrecheckLeaseRejected) {
				t.Error("旧修订读取未被拒绝", err)
			}
			if stage == "读取前" {
				assertPrecheckResolutionWrites(t, s, r, 0)
				return
			}
			if err := finish(); !errors.Is(err, ErrPrecheckLeaseRejected) {
				t.Error("旧修订完成未被拒绝", err)
			}
			if stage == "重放前" {
				assertCount(t, s.db, "SELECT COUNT(*) FROM agent_precheck_secret_resolution_receipts WHERE status='RESOLVED'", 1)
				assertCount(t, s.db, "SELECT COUNT(*) FROM audit_events WHERE action='EXPORT_PRECHECK_SECRET_RESOLVED'", 1)
			} else {
				assertCount(t, s.db, "SELECT COUNT(*) FROM agent_precheck_secret_resolution_receipts WHERE status='FAILED'", 1)
			}
		})
	}
}
