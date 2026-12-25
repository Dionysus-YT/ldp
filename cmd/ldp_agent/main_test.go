package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ldp/internal/agent/agentconnectiontest"
	"ldp/internal/agent/agenttelemetry"
	"ldp/internal/agent/agentwire"
	"ldp/internal/agent/config"
	"ldp/internal/buildinfo"
	"ldp/internal/server/httpapi"
	"ldp/internal/server/store"
	"ldp/internal/servicelog"
)

func TestRunWithContextVersionDoesNotRequireIdentityState(t *testing.T) {
	var output bytes.Buffer
	err := runWithContext(context.Background(), []string{"-version"}, bytes.NewReader(nil), &output, func(string) (string, bool) {
		return "", false
	})
	if err != nil {
		t.Fatalf("runWithContext(-version) error = %v", err)
	}
	if !bytes.HasPrefix(output.Bytes(), []byte("ldp_agent ")) {
		t.Fatal("版本输出未使用正式组件名")
	}
}

func TestRunWithContextRejectsEnrollmentArgumentsWithoutEnroll(t *testing.T) {
	err := runWithContext(context.Background(), []string{"-node-id", "node-1"}, bytes.NewReader(nil), &bytes.Buffer{}, func(string) (string, bool) {
		return "", false
	})
	if err == nil {
		t.Fatalf("非关联模式接受节点参数: %v", err)
	}
}

func TestRunWithContext在本机HTTP服务端完成Agent关联和心跳(t *testing.T) {
	ctx := context.Background()
	database, err := store.Open(ctx, filepath.Join(t.TempDir(), "control-plane.db"))
	if err != nil {
		t.Fatalf("打开本机服务端存储失败: %v", err)
	}
	defer database.Close()
	dependencies, session := localHTTPDependencies(t, ctx, database)
	var serverLog bytes.Buffer
	dependencies.Logger = servicelog.New(&serverLog, buildinfo.ServerName, slog.LevelDebug)
	server := &localHTTPControlPlane{
		Server:  httptest.NewServer(httpapi.NewHandlerWithDependencies(buildinfo.Info{Version: "local-http-test"}, dependencies)),
		browser: session,
	}
	defer server.Close()

	stateDirectory := filepath.Join(t.TempDir(), "agent-security")
	environment := map[string]string{
		config.AgentServerURLEnvironmentVariable:      server.URL,
		config.AgentStateDirectoryEnvironmentVariable: stateDirectory,
	}
	lookupEnv := func(key string) (string, bool) {
		value, ok := environment[key]
		return value, ok
	}
	var agentLog, terminal bytes.Buffer
	logCtx := servicelog.Context(ctx, servicelog.New(&agentLog, buildinfo.AgentName, slog.LevelDebug))
	if err := runWithContext(logCtx, []string{"-once"}, nil, &terminal, lookupEnv); err == nil {
		t.Fatal("首次报到未等待批准")
	}
	items, err := database.PendingAdmissions(ctx, time.Now())
	if err != nil || len(items) != 1 || !strings.Contains(terminal.String(), items[0].Code) {
		t.Fatal("申请未显示核对码", err, terminal.String())
	}
	list, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/v2/agent-admissions", nil)
	if err != nil {
		t.Fatal(err)
	}
	server.browser.authorize(list)
	pending, err := server.Client().Do(list)
	if err != nil {
		t.Fatal(err)
	}
	defer pending.Body.Close()
	var admissions struct{ Items []struct{ ID, Code string } }
	if pending.StatusCode != 200 || json.NewDecoder(pending.Body).Decode(&admissions) != nil || len(admissions.Items) != 1 || admissions.Items[0].Code != items[0].Code || admissions.Items[0].ID != items[0].ID {
		t.Fatal("工作台无法核对接入申请")
	}
	createdNodeID := createLocalHTTPExecutionNode(t, ctx, server, items[0].ID, func() {
		state, err := agentwire.OpenStateStore(stateDirectory)
		if err != nil {
			t.Fatal(err)
		}
		if err := state.EnsureEnrollment(ctx); !errors.Is(err, agentwire.ErrAwaitingConfiguration) {
			t.Fatal("批准后未等待配置", err)
		}
	})
	if err := runWithContext(logCtx, []string{"-once"}, nil, &terminal, lookupEnv); err != nil {
		t.Fatalf("Agent 本机关联与心跳失败: %v", err)
	}
	server.Close()
	if strings.Contains(agentLog.String(), items[0].Code) || strings.Contains(serverLog.String(), items[0].Code) {
		t.Fatal("识别码进入日志")
	}
	var heartbeatRequest string
	for _, line := range strings.Split(agentLog.String(), "\n") {
		if strings.Contains(line, "route=/agent/v2/heartbeats ") {
			for _, field := range strings.Fields(line) {
				if strings.HasPrefix(field, "agent_request_id=") {
					heartbeatRequest = field
				}
			}
		}
	}
	if heartbeatRequest == "" || !strings.Contains(serverLog.String(), "event=agent.heartbeat_accepted ") ||
		!strings.Contains(serverLog.String(), " "+heartbeatRequest+" ") {
		t.Fatal("两端缺少同一个机器请求标识")
	}
	node, err := database.GetExecutionNode(ctx, createdNodeID)
	if err != nil {
		t.Fatalf("读取关联后的节点失败: %v", err)
	}
	if node.Agent == nil || node.Agent.AgentID == "" || node.Agent.FactsRevision != 1 {
		t.Fatal("服务端未保存已关联 Agent 的首次心跳事实")
	}
	_, operatingSystem, architecture := localHTTPPlatform(t)
	if node.Agent.EnvironmentFacts.OperatingSystem != operatingSystem || node.Agent.EnvironmentFacts.Architecture != architecture || node.Agent.CapacityTotal != agenttelemetry.ExecutionWorkerLimit() || node.Agent.CapacityUsed != 0 {
		t.Fatal("服务端保存的 Agent 心跳事实不符合本机单次关联预期")
	}
}

func localHTTPPlatform(t *testing.T) (platform, operatingSystem, architecture string) {
	t.Helper()
	// 关联夹具必须与真实运行测试的 Agent 平台一致，且只覆盖项目支持的目标。
	switch runtime.GOOS + "/" + runtime.GOARCH {
	case "windows/amd64":
		return "WINDOWS_AMD64", "WINDOWS", "AMD64"
	case "linux/amd64":
		return "LINUX_AMD64", "LINUX", "AMD64"
	case "linux/arm64":
		return "LINUX_ARM64", "LINUX", "ARM64"
	default:
		t.Fatalf("本机 HTTP 关联夹具不支持运行平台 %s/%s", runtime.GOOS, runtime.GOARCH)
		return "", "", ""
	}
}

func createLocalHTTPExecutionNode(t *testing.T, ctx context.Context, server *localHTTPControlPlane, admission string, afterApproval func()) string {
	t.Helper()
	platform, operatingSystem, _ := localHTTPPlatform(t)
	allowedRoot, toolHome, javaPath := "/synthetic/exports", "/synthetic/ob-loader-dumper-4.3.5", "/synthetic/java/bin/java"
	if operatingSystem == "WINDOWS" {
		allowedRoot, toolHome, javaPath = `E:\synthetic\exports`, `E:\synthetic\ob-loader-dumper-4.3.5`, `C:\synthetic\java\bin\java.exe`
	}
	body, err := json.Marshal(map[string]any{
		"displayName": "Local HTTP Node", "platform": platform,
		"allowedRoots": []string{allowedRoot}, "toolHome": toolHome, "javaPath": javaPath,
	})
	if err != nil {
		t.Fatalf("编码合成节点请求失败: %v", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/api/v2/agent-admissions/"+admission+":approve", bytes.NewBufferString(`{"displayName":"Local HTTP Node","platform":"`+platform+`"}`))
	if err != nil {
		t.Fatalf("创建节点请求失败: %v", err)
	}
	request.Header.Set("Content-Type", "application/json")
	requestID, err := newBootID()
	if err != nil {
		t.Fatal("生成合成节点创建请求标识失败")
	}
	request.Header.Set("Idempotency-Key", requestID)
	server.browser.authorize(request)
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatalf("发送创建节点请求失败: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusCreated || response.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("创建节点响应不符合失败关闭边界: status=%d", response.StatusCode)
	}
	var payload struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil || payload.ID == "" {
		t.Fatal("创建节点响应未返回安全节点标识")
	}
	afterApproval()
	detail, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/v2/execution-nodes/"+payload.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	server.browser.authorize(detail)
	resp, err := server.Client().Do(detail)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var draft struct {
		Item struct {
			ManagementState, AgentAssociationStatus, ToolHome, JavaPath string
			AllowedRoots                                                []string
		}
	}
	if resp.StatusCode != 200 || json.NewDecoder(resp.Body).Decode(&draft) != nil || draft.Item.ManagementState != "DISABLED" || draft.Item.AgentAssociationStatus != "ASSOCIATED" || draft.Item.ToolHome != "" || draft.Item.JavaPath != "" || draft.Item.AllowedRoots == nil || len(draft.Item.AllowedRoots) != 0 {
		t.Fatal("待配置节点详情不符合工作台契约", resp.StatusCode, draft.Item)
	}
	patch, err := http.NewRequestWithContext(ctx, http.MethodPatch, server.URL+"/api/v2/execution-nodes/"+payload.ID, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	server.browser.authorize(patch)
	patch.Header.Set("If-Match", `"rev-1"`)
	patch.Header.Set("Content-Type", "application/json")
	res, err := server.Client().Do(patch)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatal("配置失败", res.StatusCode)
	}
	return payload.ID
}

func TestNewBootIDReturnsCanonicalUUIDV4(t *testing.T) {
	bootID, err := newBootID()
	if err != nil {
		t.Fatalf("newBootID() error = %v", err)
	}
	if len(bootID) != 36 || bootID[8] != '-' || bootID[13] != '-' || bootID[18] != '-' || bootID[23] != '-' || bootID[14] != '4' || (bootID[19] != '8' && bootID[19] != '9' && bootID[19] != 'a' && bootID[19] != 'b') {
		t.Fatalf("boot ID 不是规范 UUIDv4: %q", bootID)
	}
	compact := bootID[0:8] + bootID[9:13] + bootID[14:18] + bootID[19:23] + bootID[24:36]
	if _, err := hex.DecodeString(compact); err != nil {
		t.Fatalf("boot ID 十六进制无效: %q, %v", bootID, err)
	}
}

func TestRunHeartbeatLoop单次模式先确认心跳再运行一条连接测试(t *testing.T) {
	calls := make([]string, 0, 3)
	heartbeat := &heartbeatProtocolStub{calls: &calls}
	runner := &connectionTestRunnerStub{calls: &calls, found: true}
	err := runHeartbeatLoop(
		context.Background(), heartbeat, runner, "boot-1", "WINDOWS", "AMD64",
		time.Minute, true, testLogger(),
	)
	if err != nil {
		t.Fatalf("runHeartbeatLoop() error = %v", err)
	}
	if want := []string{"enroll", "heartbeat", "connection-test"}; !sameAgentCalls(calls, want) {
		t.Fatalf("调用顺序 = %#v，期望 %#v", calls, want)
	}
	if heartbeat.input.BootID != "boot-1" || heartbeat.input.Facts.OperatingSystem != "WINDOWS" || heartbeat.input.Facts.Architecture != "AMD64" {
		t.Fatalf("心跳输入 = %#v", heartbeat.input)
	}
}

func TestRunHeartbeatLoop心跳失败时不领取连接测试(t *testing.T) {
	calls := make([]string, 0, 2)
	wantErr := errors.New("synthetic heartbeat failure")
	heartbeat := &heartbeatProtocolStub{calls: &calls, heartbeatErr: wantErr}
	runner := &connectionTestRunnerStub{calls: &calls}
	err := runHeartbeatLoop(
		context.Background(), heartbeat, runner, "boot-1", "WINDOWS", "AMD64",
		time.Minute, true, testLogger(),
	)
	if !errors.Is(err, wantErr) {
		t.Fatalf("runHeartbeatLoop() error = %v", err)
	}
	if want := []string{"enroll", "heartbeat"}; !sameAgentCalls(calls, want) {
		t.Fatalf("心跳失败后的调用 = %#v，期望 %#v", calls, want)
	}
}

func TestRunHeartbeatLoop长期模式隔离连接测试错误(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := make([]string, 0, 3)
	heartbeat := &heartbeatProtocolStub{calls: &calls}
	runner := &connectionTestRunnerStub{
		calls: &calls,
		err:   agentconnectiontest.ErrGrantRejected,
		afterRun: func() {
			cancel()
		},
	}
	err := runHeartbeatLoop(ctx, heartbeat, runner, "boot-1", "WINDOWS", "AMD64", time.Hour, false, testLogger())
	if err != nil {
		t.Fatalf("runHeartbeatLoop() error = %v", err)
	}
	if want := []string{"enroll", "heartbeat", "connection-test"}; !sameAgentCalls(calls, want) {
		t.Fatalf("长期模式调用 = %#v，期望 %#v", calls, want)
	}
}

func TestRunHeartbeatLoop单次模式暴露连接测试错误(t *testing.T) {
	calls := make([]string, 0, 3)
	heartbeat := &heartbeatProtocolStub{calls: &calls}
	runner := &connectionTestRunnerStub{calls: &calls, err: agentconnectiontest.ErrGrantRejected}
	err := runHeartbeatLoop(
		context.Background(), heartbeat, runner, "boot-1", "WINDOWS", "AMD64",
		time.Minute, true, testLogger(),
	)
	if !errors.Is(err, agentconnectiontest.ErrGrantRejected) {
		t.Fatalf("runHeartbeatLoop() error = %v", err)
	}
}

func TestRunAgentProtocolLoop连接测试不等待下一次心跳(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := make([]string, 0, 4)
	connectionAttempts := 0
	heartbeat := &heartbeatProtocolStub{calls: &calls}
	runner := &connectionTestRunnerStub{
		calls: &calls,
		afterRun: func() {
			connectionAttempts++
			if connectionAttempts == 2 {
				cancel()
			}
		},
	}

	err := runAgentProtocolLoop(ctx, heartbeat, runner, "boot-1", "WINDOWS", "AMD64", time.Hour, time.Millisecond, false, testLogger())
	if err != nil {
		t.Fatalf("runAgentProtocolLoop() error = %v", err)
	}
	if want := []string{"enroll", "heartbeat", "connection-test", "connection-test"}; !sameAgentCalls(calls, want) {
		t.Fatalf("连接测试未在独立周期领取: %#v，期望 %#v", calls, want)
	}
}

func TestRunAgentProtocolLoop拒绝无效连接测试周期(t *testing.T) {
	err := runAgentProtocolLoop(context.Background(), &heartbeatProtocolStub{calls: &[]string{}}, &connectionTestRunnerStub{calls: &[]string{}}, "boot-1", "WINDOWS", "AMD64", time.Minute, 0, false, testLogger())
	if err == nil {
		t.Fatal("零连接测试周期未被拒绝")
	}
}

func Test慢配置同步或心跳响应期间继续领取(t *testing.T) {
	for _, blockSync := range []bool{true, false} {
		name := "心跳响应"
		if blockSync {
			name = "配置同步"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			heartbeat := &slowHeartbeatProtocol{blockSync: blockSync, stalled: make(chan struct{})}
			runner := &pollProgressRunner{}
			done := make(chan error, 1)
			go func() {
				done <- runAgentProtocolLoop(ctx, heartbeat, runner, "synthetic-boot", "WINDOWS", "AMD64", 40*time.Millisecond, 10*time.Millisecond, false, testLogger())
			}()
			select {
			case <-heartbeat.stalled:
			case <-ctx.Done():
				t.Fatal("首次心跳后的请求未进入等待")
			}
			claims, probes := runner.claims.Load(), runner.probes.Load()
			for runner.claims.Load() < claims+5 || runner.probes.Load() < probes+5 {
				select {
				case <-ctx.Done():
					t.Fatal("等待心跳期间领取未继续")
				case <-time.After(10 * time.Millisecond):
				}
			}
			if heartbeat.syncs.Load() != 2 {
				t.Fatal("慢心跳期间并行发出了新的配置同步")
			}
			cancel()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}

type slowHeartbeatProtocol struct {
	blockSync    bool
	stalled      chan struct{}
	syncs, beats atomic.Int32
}

func (*slowHeartbeatProtocol) EnsureEnrollment(context.Context) error { return nil }

func (p *slowHeartbeatProtocol) SyncRuntimeConfiguration(ctx context.Context) error {
	if p.syncs.Add(1) == 2 && p.blockSync {
		return p.wait(ctx)
	}
	return nil
}

func (p *slowHeartbeatProtocol) SendHeartbeat(ctx context.Context, _ agentwire.Heartbeat) (agentwire.HeartbeatResult, error) {
	if p.beats.Add(1) == 2 && !p.blockSync {
		return agentwire.HeartbeatResult{}, p.wait(ctx)
	}
	return agentwire.HeartbeatResult{FactsRevision: 1}, nil
}

func (p *slowHeartbeatProtocol) wait(ctx context.Context) error {
	close(p.stalled)
	<-ctx.Done()
	return ctx.Err()
}

type pollProgressRunner struct {
	probes, claims atomic.Int32
}

func (r *pollProgressRunner) RunNext(context.Context) (agentconnectiontest.Outcome, bool, error) {
	r.probes.Add(1)
	return agentconnectiontest.Outcome{}, false, nil
}

func (r *pollProgressRunner) RunExecutionNext(context.Context) (bool, error) {
	r.claims.Add(1)
	return false, nil
}

func TestRunAgentProtocolLoop慢探针和环境检查期间继续心跳和执行领取(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	calls := []string{}
	heartbeat := &probeIsolationHeartbeat{
		heartbeatProtocolStub: heartbeatProtocolStub{calls: &calls},
		sent:                  make(chan struct{}, 8),
		inspection:            agentwire.HeartbeatResult{EnvironmentCheckID: "check-1", FactsRevision: 9, EnvironmentVersionProbeAllowed: true},
	}
	runner := &blockingProbeRunner{
		started: make(chan struct{}),
		stopped: make(chan struct{}),
		claims:  make(chan struct{}, 8),
	}
	inspection := &blockingEnvironmentCheck{
		started: make(chan agentwire.HeartbeatResult, 1),
		stopped: make(chan struct{}),
	}
	done := make(chan error, 1)
	go func() {
		done <- runAgentProtocolLoop(ctx, heartbeat, runner, "boot-1", "WINDOWS", "AMD64", 10*time.Millisecond, 10*time.Millisecond, false, testLogger(), inspection)
	}()
	await := func(events <-chan struct{}, missing string) {
		t.Helper()
		select {
		case <-events:
		case <-ctx.Done():
			t.Fatal(missing)
		}
	}
	await(runner.started, "探针未启动")
	select {
	case got := <-inspection.started:
		if got != heartbeat.inspection {
			t.Fatal("环境检查没有沿用触发心跳的事实绑定")
		}
	case <-ctx.Done():
		t.Fatal("环境检查未启动")
	}
	await(heartbeat.sent, "初次心跳未发送")
	await(heartbeat.sent, "探针阻塞了后续心跳")
	await(runner.claims, "首次执行领取未发起")
	await(runner.claims, "探针阻塞了后续执行领取")
	if got := runner.attempts.Load(); got != 1 {
		t.Fatalf("探针未退出时运行了 %d 轮", got)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("Agent 未取消并等候探针退出")
	}
	select {
	case <-runner.stopped:
	default:
		t.Fatal("探针在 Agent 退出后仍在运行")
	}
	select {
	case <-inspection.stopped:
	default:
		t.Fatal("环境检查在 Agent 退出后仍在运行")
	}
	if got := inspection.attempts.Load(); got != 1 {
		t.Fatalf("同一环境检查并发运行了 %d 次", got)
	}
}

type probeIsolationHeartbeat struct {
	heartbeatProtocolStub
	sent       chan struct{}
	inspection agentwire.HeartbeatResult
}

func (s *probeIsolationHeartbeat) SendHeartbeat(ctx context.Context, input agentwire.Heartbeat) (agentwire.HeartbeatResult, error) {
	_, err := s.heartbeatProtocolStub.SendHeartbeat(ctx, input)
	select {
	case s.sent <- struct{}{}:
	default:
	}
	return s.inspection, err
}

type blockingEnvironmentCheck struct {
	attempts atomic.Int32
	started  chan agentwire.HeartbeatResult
	stopped  chan struct{}
}

func (r *blockingEnvironmentCheck) Run(ctx context.Context, id string, revision int64) (bool, error) {
	return r.RunWithInspection(ctx, id, revision, false)
}

func (r *blockingEnvironmentCheck) RunWithInspection(ctx context.Context, id string, revision int64, allowed bool) (bool, error) {
	if r.attempts.Add(1) == 1 {
		r.started <- agentwire.HeartbeatResult{EnvironmentCheckID: id, FactsRevision: revision, EnvironmentVersionProbeAllowed: allowed}
		<-ctx.Done()
		close(r.stopped)
	}
	return true, nil
}

type blockingProbeRunner struct {
	attempts atomic.Int32
	started  chan struct{}
	stopped  chan struct{}
	claims   chan struct{}
}

func (r *blockingProbeRunner) RunNext(ctx context.Context) (agentconnectiontest.Outcome, bool, error) {
	if r.attempts.Add(1) == 1 {
		close(r.started)
		<-ctx.Done()
		close(r.stopped)
	}
	return agentconnectiontest.Outcome{}, false, nil
}

func (r *blockingProbeRunner) RunExecutionNext(context.Context) (bool, error) {
	select {
	case r.claims <- struct{}{}:
	default:
	}
	return false, nil
}

type heartbeatProtocolStub struct {
	calls         *[]string
	enrollmentErr error
	heartbeatErr  error
	input         agentwire.Heartbeat
}

func (s *heartbeatProtocolStub) EnsureEnrollment(context.Context) error {
	*s.calls = append(*s.calls, "enroll")
	return s.enrollmentErr
}

func (s *heartbeatProtocolStub) SendHeartbeat(_ context.Context, input agentwire.Heartbeat) (agentwire.HeartbeatResult, error) {
	*s.calls = append(*s.calls, "heartbeat")
	s.input = input
	return agentwire.HeartbeatResult{FactsRevision: 1}, s.heartbeatErr
}

type connectionTestRunnerStub struct {
	calls    *[]string
	found    bool
	err      error
	afterRun func()
}

func (s *connectionTestRunnerStub) RunNext(context.Context) (agentconnectiontest.Outcome, bool, error) {
	*s.calls = append(*s.calls, "connection-test")
	if s.afterRun != nil {
		s.afterRun()
	}
	return agentconnectiontest.Outcome{}, s.found, s.err
}

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func sameAgentCalls(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

// telemetryFailureHeartbeat 验证目录采样失败不能抹掉已应用配置摘要。
type telemetryFailureHeartbeat struct{ heartbeatProtocolStub }

func (s *telemetryFailureHeartbeat) RuntimeConfiguration() (agentwire.RuntimeConfiguration, error) {
	return agentwire.RuntimeConfiguration{Platform: "WINDOWS_AMD64", ToolHome: `E:\synthetic-missing\tools`, JavaPath: `C:\synthetic-missing\java.exe`, AllowedRoots: []string{`Z:\synthetic-nonexistent-root`}, Revision: 1, Digest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, nil
}
func TestHeartbeatReportsConfigurationWhenTelemetryFails(t *testing.T) {
	calls := []string{}
	heartbeat := &telemetryFailureHeartbeat{heartbeatProtocolStub{calls: &calls}}
	runner := &connectionTestRunnerStub{calls: &calls}
	if err := runAgentProtocolLoop(context.Background(), heartbeat, runner, "boot-1", "WINDOWS", "AMD64", time.Minute, time.Second, true, testLogger()); err != nil {
		t.Fatal(err)
	}
	if heartbeat.input.Facts.RuntimeConfigurationDigest != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Fatal("采样失败丢失配置摘要")
	}
}
