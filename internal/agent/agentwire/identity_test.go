package agentwire

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPrepareEnrollmentEncryptsSecretsBeforeExchange(t *testing.T) {
	store, err := OpenStateStore(filepath.Join(t.TempDir(), "agent-security"))
	if err != nil {
		t.Fatalf("OpenStateStore() error = %v", err)
	}
	if err := store.PrepareEnrollment(EnrollmentConfig{ServerURL: "http://control.example.test"}); err != nil {
		t.Fatalf("PrepareEnrollment() error = %v", err)
	}
	stateContent, err := os.ReadFile(store.statePath)
	if err != nil {
		t.Fatalf("read protected state: %v", err)
	}
	defer zeroBytes(stateContent)
	state, found, err := store.loadState()
	if err != nil {
		t.Fatalf("loadState() error = %v", err)
	}
	defer state.destroy()
	if !found || !state.pendingEnrollment() || state.NodeID != "" || bytes.Contains(stateContent, state.MachineCredential) || len(state.MachineCredential) < 32 || state.ExchangeRequestID == "" {
		t.Fatal("受保护关联状态不完整")
	}
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(store.statePath); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("身份状态权限不安全: %v", err)
		}
	}
}

func Test身份文件损坏或缺少密钥不会进入重新注册(t *testing.T) {
	for _, test := range []struct{ name, code string }{
		{"密钥缺失", "AGENT_IDENTITY_ROOT_KEY_MISSING"},
		{"身份记录损坏", "AGENT_IDENTITY_RECORD_INVALID"},
	} {
		t.Run(test.name, func(t *testing.T) {
			state, err := OpenStateStore(filepath.Join(t.TempDir(), "agent-security"))
			if err != nil {
				t.Fatal(err)
			}
			if err := state.PrepareEnrollment(EnrollmentConfig{ServerURL: "http://127.0.0.1:18443"}); err != nil {
				t.Fatal(err)
			}
			if test.name == "密钥缺失" {
				err = os.Remove(state.rootKeyPath)
			} else {
				err = os.WriteFile(state.statePath, []byte("synthetic-invalid-state"), 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			_, err = state.HasIdentity()
			reason := DescribeFailure(err)
			if !errors.Is(err, ErrIdentityUnavailable) || reason.Code != test.code || strings.Contains(reason.Message, "synthetic-") {
				t.Fatal("身份损坏未独立分类或允许回退注册")
			}
		})
	}
}

func TestPrepareEnrollmentCannotReplaceCompletedIdentity(t *testing.T) {
	store, err := OpenStateStore(filepath.Join(t.TempDir(), "agent-security"))
	if err != nil {
		t.Fatalf("OpenStateStore() error = %v", err)
	}
	completed := identityState{
		FormatVersion:     identityStateFormatVersion,
		ServerURL:         "http://control.example.test",
		ProtocolVersion:   Version,
		AgentID:           "agent-old",
		NodeID:            "node-1",
		MachineCredential: []byte("synthetic-machine-credential-0123456789"),
	}
	if err := store.saveState(&completed); err != nil {
		t.Fatalf("saveState() error = %v", err)
	}
	defer completed.destroy()
	input := EnrollmentConfig{ServerURL: "http://control.example.test"}
	if err := store.PrepareEnrollment(input); !errors.Is(err, ErrIdentityUnavailable) {
		t.Fatalf("PrepareEnrollment() error = %v, want ErrIdentityUnavailable", err)
	}
	state, found, err := store.loadState()
	if err != nil {
		t.Fatalf("loadState() error = %v", err)
	}
	defer state.destroy()
	if !found || state.pendingEnrollment() || state.AgentID != completed.AgentID {
		t.Fatal("覆盖了已接入身份")
	}
}

func TestPrepareEnrollmentRejectsRootKeySymlinkBeforeReadingIt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 创建符号链接需要测试环境的额外权限")
	}
	store, err := OpenStateStore(filepath.Join(t.TempDir(), "agent-security"))
	if err != nil {
		t.Fatalf("OpenStateStore() error = %v", err)
	}
	if err := os.MkdirAll(store.directory, 0o700); err != nil {
		t.Fatalf("create private directory: %v", err)
	}
	externalTarget := filepath.Join(t.TempDir(), "external-root-key")
	if err := os.WriteFile(externalTarget, []byte("not-an-agent-root-key"), 0o600); err != nil {
		t.Fatalf("write external target: %v", err)
	}
	if err := os.Symlink(externalTarget, store.rootKeyPath); err != nil {
		t.Fatalf("create root key symlink: %v", err)
	}
	if err := store.PrepareEnrollment(EnrollmentConfig{ServerURL: "http://control.example.test"}); !errors.Is(err, ErrIdentityUnavailable) {
		t.Fatalf("PrepareEnrollment() error = %v, want ErrIdentityUnavailable", err)
	}
}

func TestEnrollmentRetriesSameRequestIDAfterLostResponse(t *testing.T) {
	var mutex sync.Mutex
	var requests []enrollmentExchangeRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agent/v2/admissions:apply" || r.Method != http.MethodPost {
			t.Fatalf("意外关联请求: %s %s", r.Method, r.URL.Path)
		}
		var request enrollmentExchangeRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("decode enrollment request: %v", err)
		}
		mutex.Lock()
		requests = append(requests, request)
		attempt := len(requests)
		mutex.Unlock()
		if attempt == 1 {
			closeResponseConnection(t, w)
			return
		}
		writeProtocolResponse(t, w, "ENROLLED", map[string]any{
			"agentId": request.AgentID, "nodeId": "node-1", "protocolVersion": Version,
			"replayed": true,
		})
	}))
	defer server.Close()
	store := prepareHTTPEnrollment(t, server)
	if err := store.EnsureEnrollment(context.Background()); err != nil {
		t.Fatalf("EnsureEnrollment() error = %v", err)
	}
	mutex.Lock()
	defer mutex.Unlock()
	if len(requests) != 2 || requests[0].RequestID == "" || requests[0].RequestID != requests[1].RequestID {
		t.Fatalf("关联重试次数或 requestId 不符合预期: %d", len(requests))
	}
	if requests[0].MachineCredential != requests[1].MachineCredential || requests[0].Hostname != requests[1].Hostname {
		t.Fatal("关联重试改变了持久化机器材料")
	}
	state, found, err := store.loadState()
	if err != nil {
		t.Fatalf("loadState() error = %v", err)
	}
	defer state.destroy()
	if !found || state.pendingEnrollment() {
		t.Fatal("关联成功后待关联材料未清除")
	}
}

func TestHeartbeatRetriesWithSameRequestIDAndMachineCredential(t *testing.T) {
	var mutex sync.Mutex
	var enrolled enrollmentExchangeRequest
	var heartbeats []heartbeatRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/agent/v2/admissions:apply":
			var request enrollmentExchangeRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Fatalf("decode enrollment request: %v", err)
			}
			mutex.Lock()
			enrolled = request
			mutex.Unlock()
			writeProtocolResponse(t, w, "ENROLLED", map[string]any{
				"agentId": request.AgentID, "nodeId": "node-1", "protocolVersion": Version,
				"replayed": false,
			})
		case "/agent/v2/heartbeats":
			var request heartbeatRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Fatalf("decode heartbeat request: %v", err)
			}
			mutex.Lock()
			if r.Header.Get("Authorization") != "Bearer "+enrolled.MachineCredential {
				mutex.Unlock()
				t.Fatal("心跳未携带已关联机器凭据")
			}
			heartbeats = append(heartbeats, request)
			attempt := len(heartbeats)
			mutex.Unlock()
			if attempt == 1 {
				closeResponseConnection(t, w)
				return
			}
			writeProtocolResponse(t, w, "ACCEPTED", map[string]any{
				"factsRevision": 2, "environmentStatus": "NOT_CHECKED",
			})
		default:
			t.Fatalf("意外 Agent 请求路径: %s", r.URL.Path)
		}
	}))
	defer server.Close()
	store := prepareHTTPEnrollment(t, server)
	if err := store.EnsureEnrollment(context.Background()); err != nil {
		t.Fatalf("EnsureEnrollment() error = %v", err)
	}
	now := time.Date(2026, 7, 27, 1, 2, 3, 0, time.UTC)
	result, err := store.SendHeartbeat(context.Background(), Heartbeat{
		BootID: "boot-1",
		SentAt: now,
		Facts: EnvironmentFacts{
			OperatingSystem: "WINDOWS", Architecture: "AMD64", AgentVersion: "test-agent", ObservedAt: now,
			CapacityTotal: 1, CapacityUsed: 0,
		},
	})
	if err != nil {
		t.Fatalf("SendHeartbeat() error = %v", err)
	}
	if result.FactsRevision != 2 {
		t.Fatalf("facts revision = %d", result.FactsRevision)
	}
	mutex.Lock()
	defer mutex.Unlock()
	if len(heartbeats) != 2 || heartbeats[0].RequestID == "" || heartbeats[0].RequestID != heartbeats[1].RequestID {
		t.Fatalf("心跳重试未复用 requestId: %#v", heartbeats)
	}
	if heartbeats[0].ProtocolVersion != Version || heartbeats[0].PayloadType != "HEARTBEAT" || heartbeats[0].Payload.CapacityTotal != 1 || heartbeats[0].Payload.CapacityUsed != 0 {
		t.Fatalf("心跳信封不严格: %#v", heartbeats[0])
	}
}

func Test确认回执必须携带对象载荷(t *testing.T) {
	for _, tc := range []struct {
		payload string
		valid   bool
	}{{"{}", true}, {"null", false}, {"[]", false}, {`{"realExecutionEnabled":true}`, false}} {
		body := []byte(`{"requestId":"ack-1","serverTime":"2026-12-22T00:00:00Z","status":"ACKNOWLEDGED","payload":` + tc.payload + `}`)
		env, err := decodeResponseEnvelope(body, "ACKNOWLEDGED")
		if err == nil {
			err = decodeStrictJSON(env.Payload, &struct{}{})
		}
		if (err == nil) != tc.valid {
			t.Fatal("确认载荷未严格校验", tc.payload)
		}
	}
}

func TestEnrollmentRejectsResponseWithoutReplayProof(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request enrollmentExchangeRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("decode enrollment request: %v", err)
		}
		writeProtocolResponse(t, w, "ENROLLED", map[string]any{
			"agentId": request.AgentID, "nodeId": "node-1", "protocolVersion": Version,
		})
	}))
	defer server.Close()
	store := prepareHTTPEnrollment(t, server)
	if err := store.EnsureEnrollment(context.Background()); !errors.Is(err, ErrProtocolRejected) {
		t.Fatalf("EnsureEnrollment() error = %v, want protocol rejection", err)
	}
	state, found, err := store.loadState()
	if err != nil {
		t.Fatalf("loadState() error = %v", err)
	}
	defer state.destroy()
	if !found || !state.pendingEnrollment() {
		t.Fatal("协议响应缺少重放标记后关联状态被错误清除")
	}
}

func TestLoadStateRejectsSymbolicLinkBeforeReadingTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 创建符号链接需要额外的系统权限")
	}
	store, err := OpenStateStore(filepath.Join(t.TempDir(), "agent-security"))
	if err != nil {
		t.Fatalf("OpenStateStore() error = %v", err)
	}
	if err := os.MkdirAll(store.directory, 0o700); err != nil {
		t.Fatalf("create state directory: %v", err)
	}
	target := filepath.Join(t.TempDir(), "unrelated-state")
	if err := os.WriteFile(target, []byte("unrelated-content"), 0o600); err != nil {
		t.Fatalf("write symlink target: %v", err)
	}
	if err := os.Symlink(target, store.statePath); err != nil {
		t.Fatalf("create state symlink: %v", err)
	}
	if _, _, err := store.loadState(); !errors.Is(err, ErrIdentityUnavailable) {
		t.Fatalf("loadState() error = %v, want protected-path rejection", err)
	}
}

func prepareHTTPEnrollment(t *testing.T, server *httptest.Server) *StateStore {
	t.Helper()
	store, err := OpenStateStore(filepath.Join(t.TempDir(), "agent-security"))
	if err != nil {
		t.Fatalf("OpenStateStore() error = %v", err)
	}
	if err := store.PrepareEnrollment(EnrollmentConfig{ServerURL: server.URL}); err != nil {
		t.Fatalf("PrepareEnrollment() error = %v", err)
	}
	return store
}

func closeResponseConnection(t *testing.T, writer http.ResponseWriter) {
	t.Helper()
	hijacker, ok := writer.(http.Hijacker)
	if !ok {
		t.Fatal("HTTP test response writer does not support hijacking")
	}
	connection, _, err := hijacker.Hijack()
	if err != nil {
		t.Fatalf("hijack test response: %v", err)
	}
	_ = connection.Close()
}

func writeProtocolResponse(t *testing.T, writer http.ResponseWriter, status string, payload map[string]any) {
	t.Helper()
	if _, supplied := payload["runtimeConfiguration"]; status == "ENROLLED" && !supplied {
		cfg := RuntimeConfiguration{Platform: strings.ToUpper(runtime.GOOS + "_" + runtime.GOARCH), ToolHome: "/synthetic/tools", JavaPath: "/synthetic/java", AllowedRoots: []string{"/synthetic/data"}, Revision: 1}
		if runtime.GOOS == "windows" {
			cfg.ToolHome = `E:\tools`
			cfg.JavaPath = `C:\java.exe`
			cfg.AllowedRoots = []string{`E:\data`}
		}
		cfg.Digest = cfg.ContentDigest()
		payload["runtimeConfiguration"] = cfg
	}
	writer.Header().Set("Cache-Control", "no-store")
	writer.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(writer).Encode(map[string]any{
		"requestId": "server-request", "serverTime": time.Now().UTC().Format(time.RFC3339Nano), "status": status, "payload": payload,
	}); err != nil {
		t.Fatalf("write protocol response: %v", err)
	}
}

func TestAdmissionRejectsInvalidConfiguration(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request enrollmentExchangeRequest
		if json.NewDecoder(r.Body).Decode(&request) != nil {
			t.Error("报到请求无效")
			return
		}
		writeProtocolResponse(t, w, "ENROLLED", map[string]any{"agentId": request.AgentID, "nodeId": "node-1", "protocolVersion": Version, "replayed": true, "runtimeConfiguration": RuntimeConfiguration{Platform: request.Platform}})
	}))
	defer server.Close()
	store := prepareHTTPEnrollment(t, server)
	if err := store.EnsureEnrollment(context.Background()); !errors.Is(err, ErrProtocolRejected) {
		t.Fatal("无效配置被接受", err)
	}
	state, found, err := store.loadState()
	if err != nil || !found {
		t.Fatal("身份丢失", err)
	}
	defer state.destroy()
	if !state.pendingEnrollment() || state.NodeID != "" {
		t.Fatal("无效配置提前完成接入")
	}
}
