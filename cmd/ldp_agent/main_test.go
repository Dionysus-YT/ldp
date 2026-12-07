package main

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ob-data-orch/internal/agentconnectiontest"
	"ob-data-orch/internal/agenttelemetry"
	"ob-data-orch/internal/agentwire"
	"ob-data-orch/internal/buildinfo"
	"ob-data-orch/internal/config"
	"ob-data-orch/internal/controlplane"
	"ob-data-orch/internal/servicelog"
	"ob-data-orch/internal/store"
)

func TestReadEnrollmentMaterialAcceptsOnlyBoundedStandardInput(t *testing.T) {
	material, err := readEnrollmentMaterial(bytes.NewBufferString("  synthetic-enrollment-material-0123456789\n"))
	if err != nil {
		t.Fatalf("readEnrollmentMaterial() error = %v", err)
	}
	if string(material) != "synthetic-enrollment-material-0123456789" {
		t.Fatal("关联材料未按预期读取")
	}
	if _, err := readEnrollmentMaterial(bytes.NewBuffer(make([]byte, 4097))); err == nil {
		t.Fatal("超长关联材料被接受")
	}
}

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

func TestRunWithContext在本机TLS控制面完成Agent关联和心跳(t *testing.T) {
	ctx := context.Background()
	database, err := store.Open(ctx, filepath.Join(t.TempDir(), "control-plane.db"))
	if err != nil {
		t.Fatalf("打开本机控制面存储失败: %v", err)
	}
	defer database.Close()
	dependencies, session := localTLSDependencies(t, ctx, database)
	var serverLog bytes.Buffer
	dependencies.Logger = servicelog.New(&serverLog, buildinfo.ServerName, slog.LevelDebug)
	server := &localTLSControlPlane{
		Server:  httptest.NewTLSServer(controlplane.NewHandlerWithDependencies(buildinfo.Info{Version: "local-tls-test"}, dependencies)),
		browser: session,
	}
	defer server.Close()

	createdNodeID := createLocalTLSExecutionNode(t, ctx, server)
	issued := issueLocalTLSEnrollment(t, ctx, server, createdNodeID)
	caFile := writeLocalTLSControlPlaneCA(t, server.Server)
	stateDirectory := filepath.Join(t.TempDir(), "agent-security")
	environment := map[string]string{
		"OB_DATA_ORCH_ENABLE_REAL_EXECUTION":              "true",
		"OB_DATA_ORCH_ENABLE_AGENT_EXPORT_PREFLIGHT":      "true",
		config.AgentControlPlaneURLEnvironmentVariable:    server.URL,
		config.AgentControlPlaneCAFileEnvironmentVariable: caFile,
		config.AgentStateDirectoryEnvironmentVariable:     stateDirectory,
	}
	lookupEnv := func(key string) (string, bool) {
		value, ok := environment[key]
		return value, ok
	}
	registrationCode := testRegistrationCode(t, createdNodeID, issued.EnrollmentID, issued.EnrollmentMaterial)
	var agentLog, terminal bytes.Buffer
	logCtx := servicelog.Context(ctx, servicelog.New(&agentLog, buildinfo.AgentName, slog.LevelDebug))
	if err := runWithContext(logCtx, []string{"-register", "-once"}, bytes.NewBufferString(registrationCode), &terminal, lookupEnv); err != nil {
		t.Fatalf("Agent 本机关联与心跳失败: %v", err)
	}
	server.Close()
	prompt := "请粘贴一次性 Agent 注册码后按 Enter。"
	if !strings.Contains(terminal.String(), prompt) || strings.Contains(agentLog.String(), prompt) ||
		strings.Contains(agentLog.String(), registrationCode) || strings.Contains(serverLog.String(), registrationCode) {
		t.Fatal("交互提示、运行日志与关联材料未正确隔离")
	}
	var heartbeatRequest string
	for _, line := range strings.Split(agentLog.String(), "\n") {
		if strings.Contains(line, "route=/agent/v1/heartbeats ") {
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
		t.Fatal("控制面未保存已关联 Agent 的首次心跳事实")
	}
	_, operatingSystem, architecture := localTLSPlatform(t)
	if node.Agent.EnvironmentFacts.OperatingSystem != operatingSystem || node.Agent.EnvironmentFacts.Architecture != architecture || node.Agent.CapacityTotal != agenttelemetry.ExecutionWorkerLimit() || node.Agent.CapacityUsed != 0 {
		t.Fatal("控制面保存的 Agent 心跳事实不符合本机单次关联预期")
	}
}

func localTLSPlatform(t *testing.T) (platform, operatingSystem, architecture string) {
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
		t.Fatalf("本机 TLS 关联夹具不支持运行平台 %s/%s", runtime.GOOS, runtime.GOARCH)
		return "", "", ""
	}
}

func createLocalTLSExecutionNode(t *testing.T, ctx context.Context, server *localTLSControlPlane) string {
	t.Helper()
	platform, operatingSystem, _ := localTLSPlatform(t)
	allowedRoot, toolHome, javaPath := "/synthetic/exports", "/synthetic/ob-loader-dumper-4.3.5", "/synthetic/java/bin/java"
	if operatingSystem == "WINDOWS" {
		allowedRoot, toolHome, javaPath = `E:\synthetic\exports`, `E:\synthetic\ob-loader-dumper-4.3.5`, `C:\synthetic\java\bin\java.exe`
	}
	body, err := json.Marshal(map[string]any{
		"displayName": "Local TLS Node", "platform": platform,
		"allowedRoots": []string{allowedRoot}, "toolHome": toolHome, "javaPath": javaPath,
	})
	if err != nil {
		t.Fatalf("编码合成节点请求失败: %v", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/api/v1/execution-nodes", bytes.NewReader(body))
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
	return payload.ID
}

func issueLocalTLSEnrollment(t *testing.T, ctx context.Context, server *localTLSControlPlane, nodeID string) struct {
	EnrollmentID       string `json:"enrollmentId"`
	EnrollmentMaterial string `json:"enrollmentMaterial"`
} {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/api/v1/execution-nodes/"+nodeID+":enrollments", nil)
	if err != nil {
		t.Fatalf("创建关联材料请求失败: %v", err)
	}
	server.browser.authorize(request)
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatalf("发送关联材料请求失败: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusCreated || response.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("关联材料响应不符合失败关闭边界: status=%d", response.StatusCode)
	}
	var payload struct {
		EnrollmentID       string `json:"enrollmentId"`
		EnrollmentMaterial string `json:"enrollmentMaterial"`
	}
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil || payload.EnrollmentID == "" || len(payload.EnrollmentMaterial) < 32 {
		t.Fatal("关联材料响应未返回可用的一次性材料")
	}
	return payload
}

func writeLocalTLSControlPlaneCA(t *testing.T, server *httptest.Server) string {
	t.Helper()
	certificate := server.Certificate()
	if certificate == nil {
		t.Fatal("本机 TLS 控制面未提供证书")
	}
	parsed, err := x509.ParseCertificate(certificate.Raw)
	if err != nil {
		t.Fatalf("解析本机 TLS 证书失败: %v", err)
	}
	path := filepath.Join(t.TempDir(), "ldp_server-ca.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: parsed.Raw}), 0o600); err != nil {
		t.Fatalf("写入本机 TLS CA 失败: %v", err)
	}
	return path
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
