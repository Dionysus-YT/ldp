package agentwire

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestCheckRequestPreparationFailureOrder(t *testing.T) {
	ctx := context.Background()
	invalidCalls := []struct {
		name string
		call func(*StateStore) error
	}{
		{"领取预检查", func(s *StateStore) error {
			_, _, err := s.ClaimNextPrecheck(ctx, PrecheckClaimNext{})
			return err
		}},
		{"确认预检查", func(s *StateStore) error {
			return s.AcknowledgePrecheckLease(ctx, PrecheckLeaseAcknowledgement{})
		}},
		{"解析预检查数据库槽位", func(s *StateStore) error {
			_, err := s.ResolvePrecheckDatabaseConnection(ctx, PrecheckSecretSlotRequest{})
			return err
		}},
		{"解析预检查存储槽位", func(s *StateStore) error {
			_, err := s.ResolvePrecheckStorageCredential(ctx, PrecheckSecretSlotRequest{})
			return err
		}},
		{"完成预检查", func(s *StateStore) error {
			_, err := s.CompletePrecheck(ctx, PrecheckCompletion{})
			return err
		}},
		{"领取连接测试", func(s *StateStore) error {
			_, _, err := s.ClaimNextDataSourceConnectionTest(ctx, DataSourceConnectionTestClaimNext{})
			return err
		}},
		{"确认连接测试", func(s *StateStore) error {
			return s.AcknowledgeDataSourceConnectionTestLease(ctx, DataSourceConnectionTestLeaseAcknowledgement{})
		}},
		{"解析连接测试数据库槽位", func(s *StateStore) error {
			_, err := s.ResolveDataSourceConnectionTestDatabaseConnection(ctx, DataSourceConnectionTestSecretSlotRequest{})
			return err
		}},
		{"解析连接测试SYS槽位", func(s *StateStore) error {
			_, err := s.ResolveDataSourceConnectionTestSysConnection(ctx, DataSourceConnectionTestSecretSlotRequest{})
			return err
		}},
		{"完成连接测试", func(s *StateStore) error {
			_, err := s.CompleteDataSourceConnectionTest(ctx, DataSourceConnectionTestCompletion{})
			return err
		}},
	}
	checkInvalid := func(name string, s *StateStore, want error, code string) {
		t.Run(name, func(t *testing.T) {
			for _, entry := range invalidCalls {
				t.Run(entry.name, func(t *testing.T) {
					err := entry.call(s)
					if !errors.Is(err, want) || code != "" && DescribeFailure(err).Code != code {
						t.Fatalf("预期 %v (%s)，got %v", want, code, err)
					}
				})
			}
		})
	}
	empty, err := OpenStateStore(filepath.Join(t.TempDir(), "agent-security"))
	if err != nil {
		t.Fatal(err)
	}
	checkInvalid("缺身份先于畸形载荷", empty, ErrIdentityUnavailable, "")

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		switch r.URL.Path {
		case "/agent/v2/admissions:apply":
			var input enrollmentExchangeRequest
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Error("合成关联载荷无法解码")
				http.Error(w, "invalid", http.StatusBadRequest)
				return
			}
			writeProtocolResponse(t, w, "ENROLLED", map[string]any{
				"agentId": input.AgentID, "nodeId": "node-1", "protocolVersion": Version,
				"replayed": false,
			})
		case "/agent/v2/prechecks:claim-next", "/agent/v2/data-source-connection-tests:claim-next":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("意外请求路径 %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	s := prepareHTTPEnrollment(t, server)
	state, found, err := s.loadState()
	if err != nil || !found {
		t.Fatalf("合成身份不可读取：%v", err)
	}
	state.destroy()
	rename := func(from, to string) {
		t.Helper()
		if err := os.Rename(from, to); err != nil {
			t.Fatal(err)
		}
	}
	checkInvalid("待入网先于畸形载荷", s, ErrEnrollmentPending, "")
	if requests.Load() != 0 {
		t.Fatalf("待入网检查发出了网络请求：%d", requests.Load())
	}
	if err := s.EnsureEnrollment(ctx); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	validClaims := []struct {
		name string
		call func() (bool, error)
	}{
		{"预检查", func() (bool, error) {
			_, found, err := s.ClaimNextPrecheck(ctx, PrecheckClaimNext{BootID: "synthetic-boot", SentAt: now})
			return found, err
		}},
		{"连接测试", func() (bool, error) {
			_, found, err := s.ClaimNextDataSourceConnectionTest(ctx, DataSourceConnectionTestClaimNext{BootID: "synthetic-boot", SentAt: now})
			return found, err
		}},
	}
	for _, entry := range validClaims {
		if found, err := entry.call(); err != nil || found {
			t.Fatalf("%s 的合成 HTTP 领取应返回空队列：%t, %v", entry.name, found, err)
		}
	}
	requestsBeforeFailures := requests.Load()
	if requestsBeforeFailures != 3 {
		t.Fatalf("预期一条关联和两条领取，got %d", requestsBeforeFailures)
	}
	checkInvalid("拒绝畸形载荷", s, ErrProtocolRejected, "")
	rename(s.rootKeyPath, s.rootKeyPath+".inactive")
	checkInvalid("身份读取错误先于畸形载荷", s, ErrIdentityUnavailable, "AGENT_IDENTITY_ROOT_KEY_MISSING")
	if requests.Load() != requestsBeforeFailures {
		t.Fatalf("失败路径发出了请求：%d -> %d", requestsBeforeFailures, requests.Load())
	}
}
