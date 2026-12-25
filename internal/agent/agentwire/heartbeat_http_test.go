package agentwire

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"ldp/internal/servicelog"
)

func TestHTTP连接复用(t *testing.T) {
	var opened, received atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		received.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			opened.Add(1)
		}
	}
	server.Start()
	defer server.Close()
	store := new(StateStore)
	state := &identityState{ServerURL: server.URL}
	request := func() error {
		client, err := store.protocolClient(state)
		if err != nil {
			return err
		}
		_, status, err := client.postWithRetry(context.Background(), "/agent/v2/synthetic", []byte("{}"), nil)
		if err == nil && status != http.StatusNoContent {
			t.Fatalf("响应状态=%d", status)
		}
		return err
	}
	for range 32 {
		if err := request(); err != nil {
			t.Fatal(err)
		}
	}
	if opened.Load() != 1 || received.Load() != 32 {
		t.Fatalf("同一地址下的连接=%d 请求=%d", opened.Load(), received.Load())
	}
}

func TestHeartbeatHTTPRejectionDistinguishesAuthentication(t *testing.T) {
	for _, status := range []int{400, 401, 403, 404, 409, 422, 429, 500, 503} {
		t.Run(fmt.Sprintf("HTTP_%d", status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/agent/v2/heartbeats" {
					t.Error("心跳发送到意外的协议端点")
				}
				w.WriteHeader(status)
				_, _ = w.Write([]byte("synthetic-server-detail"))
			}))
			defer server.Close()
			client, err := new(StateStore).protocolClient(&identityState{ServerURL: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.sendHeartbeat(context.Background(), &identityState{
				ProtocolVersion: Version, AgentID: "synthetic-agent", NodeID: "synthetic-node",
				MachineCredential: []byte("synthetic-machine-credential-0123456789"),
			}, "synthetic-request", Heartbeat{BootID: "synthetic-boot", SentAt: time.Now()})
			want := ErrProtocolRejected
			if status == http.StatusUnauthorized || status == http.StatusForbidden {
				want = ErrAgentAuthenticationDenied
			} else if status >= http.StatusInternalServerError {
				want = ErrControlPlaneUnavailable
			}
			if !errors.Is(err, want) {
				t.Fatalf("错误分类不符合 HTTP %d 的预期", status)
			}
			if status >= http.StatusInternalServerError {
				reason := DescribeFailure(err)
				if reason.Code != "CONTROL_PLANE_HTTP_ERROR" || reason.CauseCode != servicelog.UnclassifiedCauseCode ||
					reason.StatusCode != status || !strings.Contains(reason.Message, fmt.Sprintf("HTTP %d", status)) {
					t.Fatal("服务端服务端错误未保留实际 HTTP 状态")
				}
			}
			if want == ErrProtocolRejected && (!strings.Contains(err.Error(), fmt.Sprintf("HTTP %d", status)) || errors.Is(err, ErrAgentAuthenticationDenied)) {
				t.Fatal("协议拒绝缺少安全状态码或被误报为机器认证失败")
			}
			if strings.Contains(err.Error(), "synthetic-server-detail") || strings.Contains(err.Error(), "synthetic-machine-credential") {
				t.Fatal("诊断错误泄漏响应正文或凭据")
			}
		})
	}
}

func Test服务端DNS故障保留安全分类(t *testing.T) {
	for _, fixture := range []struct {
		err  error
		code string
	}{
		{&net.DNSError{Name: "synthetic-private-host", Err: "synthetic-private-error", IsNotFound: true}, "DNS_LOOKUP_FAILED"},
	} {
		err := classifyControlPlaneIO(fixture.err)
		if reason := DescribeFailure(err); !errors.Is(err, ErrControlPlaneUnavailable) || reason.Code != fixture.code ||
			reason.CauseCode != "" || strings.Contains(err.Error(), "synthetic-private-") {
			t.Fatalf("机器通道错误分类不符或包含外部细节，预期 %s", fixture.code)
		}
	}
}

func Test机器传输未知错误在封装后保留原生错误码(t *testing.T) {
	raw := &net.OpError{Op: "dial", Err: &os.SyscallError{Syscall: "connect", Err: syscall.Errno(60003)}}
	err := classifyControlPlaneIO(raw)
	err = OperationFailure(err, "AGENT_HEARTBEAT_UNCONFIRMED", "Agent 心跳未获服务端确认", err)
	diagnostic := DescribeFailure(err)
	var output bytes.Buffer
	ctx := servicelog.Context(context.Background(), servicelog.New(&output, "ldp_agent", slog.LevelInfo))
	servicelog.Event(ctx, slog.LevelWarn, "heartbeat", "agent.connection_unavailable", diagnostic.Message, diagnostic.Fields()...)
	if line := output.String(); !errors.Is(err, ErrControlPlaneUnavailable) || errors.Is(err, raw) ||
		!strings.Contains(line, "system_error_code=60003 error_code=AGENT_HEARTBEAT_UNCONFIRMED cause_code=UNCLASSIFIED") {
		t.Fatalf("传输分类未保留安全原生码\n%s", line)
	}
}

func Test机器协议拒绝分类只采用已知枚举和安全序号(t *testing.T) {
	for _, test := range []struct {
		body, code, message string
		expected            int64
	}{
		{"{\"code\":\"PRECHECK_LEASE_EXPIRED\",\"message\":\"synthetic-private-detail\"}", "PRECHECK_LEASE_EXPIRED", "预检查租约已到期", 0},
		{"{\"decision\":\"GAP_REQUIRED\",\"expectedSequence\":3,\"message\":\"synthetic-private-detail\"}", "LOG_PREDECESSOR_REQUIRED", "前序日志尚未补齐", 3},
		{"{\"code\":\"SYNTHETIC_PRIVATE_CODE\",\"message\":\"synthetic-private-detail\"}", servicelog.UnclassifiedCauseCode, "与服务端现有状态冲突", 0},
	} {
		err := rejectedHTTPResponse(http.StatusConflict, []byte(test.body))
		reason := DescribeFailure(err)
		if !errors.Is(err, ErrProtocolRejected) || reason.StatusCode != 409 || reason.CauseCode != test.code || reason.ExpectedSeq != test.expected ||
			!strings.Contains(reason.Message, test.message) || strings.Contains(reason.Message, "synthetic-") || strings.Contains(reason.Message, "SYNTHETIC_") {
			t.Fatal("协议拒绝分类、补传位置或脱敏边界错误")
		}
	}
}

func Test服务端HTTP响应区分截断与超限(t *testing.T) {
	for _, test := range []struct {
		name, code string
		write      func(http.ResponseWriter)
	}{
		{"截断", "CONTROL_PLANE_RESPONSE_READ_FAILED", func(w http.ResponseWriter) {
			w.Header().Set("Content-Length", "200")
			_, _ = w.Write([]byte("synthetic-incomplete"))
		}},
		{"超限", "CONTROL_PLANE_RESPONSE_TOO_LARGE", func(w http.ResponseWriter) {
			_, _ = w.Write(bytes.Repeat([]byte("synthetic-"), maximumProtocolResponseBytes/10+1))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { test.write(w) }))
			defer server.Close()
			client, err := new(StateStore).protocolClient(&identityState{ServerURL: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = client.postWithRetry(context.Background(), "/agent/v2/fixture", []byte("{}"), nil)
			reason := DescribeFailure(err)
			if !errors.Is(err, ErrControlPlaneUnavailable) || reason.Code != test.code || reason.StatusCode != http.StatusOK || strings.Contains(reason.Message, "synthetic-") {
				t.Fatal("未区分两种不完整 HTTP 回执")
			}
		})
	}
}

func TestLegacyHeartbeatRejectionPreservesIdentity(t *testing.T) {
	var enrollmentRequests, heartbeatRequests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/agent/v2/admissions:apply":
			enrollmentRequests++
			var request enrollmentExchangeRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error("合成关联请求不能解析")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			writeProtocolResponse(t, w, "ENROLLED", map[string]any{
				"agentId": request.AgentID, "nodeId": "node-1", "protocolVersion": Version,
				"replayed": false,
			})
		case "/agent/v2/heartbeats":
			heartbeatRequests++
			// 模拟旧服务端的严格 DTO：新资源字段在机器认证后被请求解码拒绝。
			var request struct {
				heartbeatRequest
				Payload struct {
					OperatingSystem string `json:"operatingSystem"`
					Architecture    string `json:"architecture"`
					AgentVersion    string `json:"agentVersion"`
					ObservedAt      string `json:"observedAt"`
					CapacityTotal   int    `json:"capacityTotal"`
					CapacityUsed    int    `json:"capacityUsed"`
				} `json:"payload"`
			}
			decoder := json.NewDecoder(r.Body)
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&request); err == nil || !strings.Contains(err.Error(), "memoryTotalBytes") {
				t.Error("旧协议夹具没有拒绝新资源字段")
			}
			if r.Header.Get("Authorization") == "" {
				t.Error("资源心跳未携带机器认证")
			}
			w.WriteHeader(http.StatusBadRequest)
		default:
			t.Error("意外协议端点")
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	store := prepareHTTPEnrollment(t, server)
	if err := store.EnsureEnrollment(context.Background()); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(store.statePath)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	_, err = store.SendHeartbeat(context.Background(), Heartbeat{
		BootID: "synthetic-boot", SentAt: now,
		Facts: EnvironmentFacts{
			OperatingSystem: "WINDOWS", Architecture: "AMD64", AgentVersion: "synthetic", ObservedAt: now,
			CapacityTotal: 16, MemoryTotalBytes: 16 << 30, MemoryAvailableBytes: 8 << 30,
		},
	})
	if !errors.Is(err, ErrProtocolRejected) || errors.Is(err, ErrAgentAuthenticationDenied) {
		t.Fatal("旧服务端拒绝新字段应分类为协议不匹配")
	}
	if err := store.EnsureEnrollment(context.Background()); err != nil {
		t.Fatal("协议拒绝破坏了已关联身份")
	}
	after, err := os.ReadFile(store.statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) || enrollmentRequests != 1 || heartbeatRequests != 1 {
		t.Fatal("协议拒绝改写身份、自动重新注册或重试无效请求")
	}
}

func TestHTTP拒绝旧协议且不跟随重定向(t *testing.T) {
	store := new(StateStore)
	if _, err := store.protocolClient(&identityState{ServerURL: "https://example.test"}); err == nil {
		t.Fatal("不应接受旧协议")
	}
	var received atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { received.Add(1) }))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer source.Close()
	client, err := store.protocolClient(&identityState{ServerURL: source.URL})
	if err != nil {
		t.Fatal(err)
	}
	_, status, err := client.postWithRetry(context.Background(), "/agent/v2/synthetic", []byte("{}"), nil)
	if err != nil || status != http.StatusTemporaryRedirect || received.Load() != 0 {
		t.Fatalf("不应跟随重定向: %d %v", status, err)
	}
}
