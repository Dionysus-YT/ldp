package controlplane

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ob-data-orch/internal/buildinfo"
	"ob-data-orch/internal/credential"
	"ob-data-orch/internal/store"
)

func TestCatalogQueryResponsePendingClaimDeadline(t *testing.T) {
	now := time.Date(2026, 9, 30, 1, 0, 0, 0, time.UTC)
	base := store.DataSourceConnectionTestRun{
		Status: "PENDING", CreatedAt: now.Add(-store.ExportObjectCatalogClaimTimeout), ValidUntil: now.Add(time.Minute),
	}
	if got := catalogQueryResponse(base, now)["status"]; got != "EXPIRED" {
		t.Fatalf("超过领取期限的查询状态 = %v", got)
	}
	base.CreatedAt = base.CreatedAt.Add(time.Nanosecond)
	if got := catalogQueryResponse(base, now)["status"]; got != "PENDING" {
		t.Fatalf("领取期限内的查询状态 = %v", got)
	}
	base.Status = "LEASED"
	base.CreatedAt = now.Add(-store.ExportObjectCatalogClaimTimeout - time.Minute)
	if got := catalogQueryResponse(base, now)["status"]; got != "LEASED" {
		t.Fatalf("已领取的查询不应受排队期限影响: %v", got)
	}
}

func Test导出数据库目录只接受空数据库名和受限类型(t *testing.T) {
	base := exportObjectCatalogRequest{NodeID: "synthetic-node", ObjectType: "DATABASE", Keyword: "app"}
	if !validExportCatalogRequest(base) {
		t.Fatal("应允许有界数据库目录查询")
	}
	base.Database = "synthetic_db"
	if validExportCatalogRequest(base) {
		t.Fatal("数据库目录不应接受指定数据库名")
	}
	base.ObjectType = "TABLE"
	if !validExportCatalogRequest(base) {
		t.Fatal("指定数据库的表查询应保持可用")
	}
	base.Database = ""
	if validExportCatalogRequest(base) {
		t.Fatal("表目录不能扩大到全库查询")
	}
	base.ObjectType = "SCHEMA"
	if validExportCatalogRequest(base) {
		t.Fatal("未知元数据类型必须失败关闭")
	}
}

func Test目录秘密槽位复验使用范围(t *testing.T) {
	for _, tc := range []struct {
		name, operation, slot, source, node string
		allowed                             bool
	}{
		{"目录允许使用范围", "EXPORT_OBJECT_CATALOG", "DATABASE_CONNECTION", "source-allowed", "node-1", true},
		{"基础测试仍需管理范围", "CONNECTION_TEST", "DATABASE_CONNECTION", "source-allowed", "node-1", false},
		{"目录拒绝系统槽位", "EXPORT_OBJECT_CATALOG", "SYS_CONNECTION", "source-allowed", "node-1", false},
		{"目录拒绝已撤销的数据源范围", "EXPORT_OBJECT_CATALOG", "DATABASE_CONNECTION", "source-revoked", "node-1", false},
		{"目录拒绝已撤销的节点范围", "EXPORT_OBJECT_CATALOG", "DATABASE_CONNECTION", "source-allowed", "node-revoked", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			secrets := &catalogSecretTestStore{connection: store.EncryptedDataSourceConnectionTestDatabaseConnection{
				OperationKind: tc.operation, DataSourceID: tc.source, NodeID: tc.node, OwnerSubjectID: "subject-1",
				Host: "192.0.2.70", Port: 2881, Username: []byte("synthetic-user"),
				CredentialID: "credential-1", Revision: 1, KeyID: "key-1",
			}}
			decryptor := &catalogSecretTestDecryptor{}
			handler := NewHandlerWithDependencies(buildinfo.Info{}, Dependencies{
				Authorizer: sliceAuthorizer{},
				AgentProtocol: &recordingAgentProtocol{identity: store.AgentIdentity{
					AgentID: "agent-1", NodeID: "node-1", ProtocolVersion: "agent-v1",
				}},
				AgentConnectionTests: secrets, ConnectionTestSecrets: secrets,
				ConnectionTestTTL: time.Minute, Decryptor: decryptor,
			})
			body := fmt.Sprintf(`{"protocolVersion":"agent-v1","agentId":"agent-1","nodeId":"node-1","bootId":"boot-1","requestId":"catalog-secret-request","sentAt":"2026-01-02T03:04:05Z","payloadType":"DATA_SOURCE_CONNECTION_TEST_RESOLVE_SECRET_SLOTS","payload":{"leaseId":"lease-1","leaseEpoch":1,"bindingDigest":"%s","slot":"%s"}}`, strings.Repeat("a", 64), tc.slot)
			request := httptest.NewRequest(http.MethodPost, "/agent/v1/data-source-connection-tests/test-1/secret-slots:resolve", strings.NewReader(body))
			request.Header.Set("Authorization", "Bearer "+strings.Repeat("m", 32))
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			status, calls := http.StatusConflict, 0
			if tc.allowed {
				status, calls = http.StatusOK, 1
			}
			if response.Code != status || decryptor.calls != calls || len(secrets.outcomes) != 1 || secrets.outcomes[0].Succeeded != tc.allowed {
				t.Fatalf("HTTP=%d, 解密次数=%d, 回执数=%d", response.Code, decryptor.calls, len(secrets.outcomes))
			}
		})
	}
}

type catalogSecretTestStore struct {
	AgentDataSourceConnectionTestStore
	connection store.EncryptedDataSourceConnectionTestDatabaseConnection
	outcomes   []store.DataSourceConnectionTestSecretResolutionOutcome
}

func (s *catalogSecretTestStore) ResolveDataSourceConnectionTestDatabaseConnection(context.Context, store.DataSourceConnectionTestSecretResolutionRequest) (store.EncryptedDataSourceConnectionTestDatabaseConnection, error) {
	return s.connection, nil
}

func (s *catalogSecretTestStore) ResolveDataSourceConnectionTestSysCredential(context.Context, store.DataSourceConnectionTestSecretResolutionRequest) (store.EncryptedDataSourceConnectionTestDatabaseConnection, error) {
	return s.connection, nil
}

func (s *catalogSecretTestStore) FinishDataSourceConnectionTestSecretResolution(_ context.Context, outcome store.DataSourceConnectionTestSecretResolutionOutcome) error {
	s.outcomes = append(s.outcomes, outcome)
	return nil
}

type catalogSecretTestDecryptor struct{ calls int }

func (d *catalogSecretTestDecryptor) Decrypt(credential.Envelope) ([]byte, error) {
	d.calls++
	return []byte("synthetic-password"), nil
}
