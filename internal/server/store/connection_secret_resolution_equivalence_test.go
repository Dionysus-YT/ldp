package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// Test连接测试槽位回执与审计等价 用临时 SQLite 同时锁定普通和 SYS 槽位的事务边界。
func Test连接测试槽位回执与审计等价(t *testing.T) {
	type resolver func(*Store, context.Context, DataSourceConnectionTestSecretResolutionRequest) (EncryptedDataSourceConnectionTestDatabaseConnection, error)
	for _, tc := range []struct {
		name, auditAction string
		resolve, other    resolver
	}{
		{"普通", "DATA_SOURCE_CONNECTION_TEST_SECRET_RESOLVE_REQUESTED", (*Store).ResolveDataSourceConnectionTestDatabaseConnection, (*Store).ResolveDataSourceConnectionTestSysCredential},
		{"SYS", "DATA_SOURCE_CONNECTION_TEST_SYS_SECRET_RESOLVE_REQUESTED", (*Store).ResolveDataSourceConnectionTestSysCredential, (*Store).ResolveDataSourceConnectionTestDatabaseConnection},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := openTestStore(t)
			seedBaseFixture(t, s)
			ctx := t.Context()
			if _, err := s.UpdateDataSource(ctx, DataSourceUpdate{
				DataSourceID: "source-1", ActorSubjectID: "subject-1", ExpectedRevision: 1,
				DisplayName: "Synthetic Source", NormalizedName: "synthetic source", Environment: "TEST",
				ConnectionKind: "ODP", CompatibilityMode: "MYSQL", Host: "127.0.0.1", Port: 2881,
				ClusterName: "synthetic-cluster", TenantName: "synthetic-tenant", Username: "synthetic_user",
				SysUser:     "synthetic_sys",
				SysPassword: &EncryptedDataSourcePassword{CredentialID: "synthetic-sys-credential", Revision: 1, KeyID: "key-1", Nonce: []byte{7}, Ciphertext: []byte{8}},
				RequestID:   "synthetic-slot-source-update", UpdatedAt: testTime,
			}); err != nil {
				t.Fatalf("配置合成 SYS 凭据: %v", err)
			}
			prepareConnectionTestAgentFacts(t, s)
			created := syntheticDataSourceConnectionTestInput("synthetic-slot-receipt", "AGENT_JDBC")
			created.ExpectedDataSourceRevision = 2
			if _, err := s.RequestDataSourceConnectionTest(ctx, created); err != nil {
				t.Fatalf("创建合成连接测试: %v", err)
			}
			grant := claimAndAcknowledgeDataSourceConnectionTest(t, s, created.ConnectionTestID, testTime.Add(time.Minute))
			request := DataSourceConnectionTestSecretResolutionRequest{
				AgentID: "agent-1", ConnectionTestID: created.ConnectionTestID, LeaseID: grant.LeaseID, LeaseEpoch: grant.LeaseEpoch,
				BindingDigest: grant.Binding.BindingDigest, RequestID: "synthetic-slot-request", RequestDigest: strings.Repeat("a", 64),
				Now: testTime.Add(2 * time.Minute),
			}
			assertResolved := func(input DataSourceConnectionTestSecretResolutionRequest) {
				t.Helper()
				connection, err := tc.resolve(s, ctx, input)
				defer connection.Destroy()
				if err != nil || len(connection.Ciphertext) == 0 {
					t.Fatalf("解析合成槽位失败: %v", err)
				}
			}
			assertAudit := func(requestID string) {
				t.Helper()
				var count int
				var action, result string
				err := s.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MAX(action), ''), COALESCE(MAX(result), '')
					FROM audit_events WHERE request_id = ?`, requestID).Scan(&count, &action, &result)
				if err != nil || count != 1 || action != tc.auditAction || result != "SUCCEEDED" {
					t.Fatalf("审计应恰好记录一次原槽位动作: count=%d action=%q result=%q err=%v", count, action, result, err)
				}
			}

			assertResolved(request)
			assertResolved(request)
			conflict := request
			// HTTP 请求摘要包含槽位，因此不同槽位复用请求键时摘要必须不同。
			conflict.RequestDigest = strings.Repeat("b", 64)
			rejected, err := tc.other(s, ctx, conflict)
			rejected.Destroy()
			if !errors.Is(err, ErrIdempotencyConflict) {
				t.Fatalf("跨槽位复用请求键应产生幂等冲突: %v", err)
			}
			assertAudit(request.RequestID)

			// 只在本用例的临时库注入审计失败，回执必须和失败的审计一起回滚。
			if _, err := s.db.ExecContext(ctx, `CREATE TRIGGER synthetic_slot_audit_failure BEFORE INSERT ON audit_events
				WHEN NEW.request_id = 'synthetic-slot-audit-failure'
				BEGIN SELECT RAISE(ABORT, 'synthetic slot audit failure'); END`); err != nil {
				t.Fatalf("安装合成审计故障触发器: %v", err)
			}
			request.RequestID = "synthetic-slot-audit-failure"
			failed, err := tc.resolve(s, ctx, request)
			hasMaterial := len(failed.Username) != 0 || len(failed.Ciphertext) != 0 || len(failed.Nonce) != 0
			failed.Destroy()
			if err == nil || !strings.Contains(err.Error(), "synthetic slot audit failure") || hasMaterial {
				t.Fatalf("审计失败应返回错误且不返回连接材料: %v", err)
			}
			var receipts, audits int
			err = s.db.QueryRowContext(ctx, `SELECT
				(SELECT COUNT(*) FROM agent_data_source_connection_test_secret_resolution_receipts WHERE agent_id = ? AND request_id = ?),
				(SELECT COUNT(*) FROM audit_events WHERE request_id = ?)`, request.AgentID, request.RequestID, request.RequestID).Scan(&receipts, &audits)
			if err != nil || receipts != 0 || audits != 0 {
				t.Fatalf("审计失败残留回执或审计记录: receipts=%d audits=%d err=%v", receipts, audits, err)
			}
			if _, err := s.db.ExecContext(ctx, `DROP TRIGGER synthetic_slot_audit_failure`); err != nil {
				t.Fatalf("撤除合成审计故障触发器: %v", err)
			}
			assertResolved(request)
			assertAudit(request.RequestID)
		})
	}
}
