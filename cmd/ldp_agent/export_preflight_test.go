package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"ob-data-orch/internal/agentwire"
	"ob-data-orch/internal/precheckworker"
)

func Test空预检查队列不准备JDBC运行时(t *testing.T) {
	operatingSystem, architecture := strings.ToUpper(runtime.GOOS), strings.ToUpper(runtime.GOARCH)
	platform, ok := localCommandPlatform(operatingSystem, architecture)
	if !ok {
		t.Skip("仅验证受支持平台")
	}
	root := t.TempDir()
	serverFixture := 新受控重启补传控制面(t, agentwire.RuntimeConfiguration{
		Platform: string(platform), JavaPath: filepath.Join(root, "java"), ToolHome: root,
		AllowedRoots: []string{root}, Revision: 1, Digest: strings.Repeat("a", 64),
	})
	server := httptest.NewTLSServer(http.HandlerFunc(serverFixture.处理请求))
	defer server.Close()
	state, err := agentwire.OpenStateStore(filepath.Join(root, "identity"))
	if err != nil {
		t.Fatal(err)
	}
	if err := state.PrepareEnrollment(agentwire.EnrollmentConfig{
		ControlPlaneURL: server.URL, CAFile: 写入重启补传服务CA(t, server), NodeID: "restart-replay-node",
		EnrollmentID: "preflight-idle-test", EnrollmentMaterial: []byte("synthetic-enrollment-material-for-idle-preflight"),
	}); err != nil {
		t.Fatal(err)
	}
	if err := state.EnsureEnrollment(context.Background()); err != nil {
		t.Fatal(err)
	}
	runner := configuredExportPreflightRunner{
		stateStore: state, bootID: "boot-idle", operatingSystem: operatingSystem, architecture: architecture,
		lookupEnv: func(key string) (string, bool) {
			if key == "ProgramData" || key == "HOME" {
				t.Error("空队列不应读取私有工作区配置")
			}
			return "", false
		},
	}
	if _, found, err := runner.RunNext(context.Background()); found || err != nil {
		t.Fatalf("空预检查领取 found=%t err=%v", found, err)
	}
}

type exportPreflightRunnerStub struct {
	calls *[]string
	found bool
	err   error
}

func (s *exportPreflightRunnerStub) RunNext(context.Context) (precheckworker.Outcome, bool, error) {
	*s.calls = append(*s.calls, "export-preflight")
	return precheckworker.Outcome{}, s.found, s.err
}

func TestConnectionAndPrecheckRunner按固定顺序领取两类工作(t *testing.T) {
	calls := make([]string, 0, 2)
	runner := connectionAndPrecheckRunner{
		connectionTests: &connectionTestRunnerStub{calls: &calls, found: true},
		prechecks:       &exportPreflightRunnerStub{calls: &calls, found: true},
	}

	_, found, err := runner.RunNext(context.Background())

	if err != nil || !found || !sameAgentCalls(calls, []string{"connection-test", "export-preflight"}) {
		t.Fatalf("RunNext() found=%t err=%v calls=%#v", found, err, calls)
	}
}

func TestConnectionAndPrecheckRunner连接测试失败时仍尝试预检查(t *testing.T) {
	calls := make([]string, 0, 2)
	runner := connectionAndPrecheckRunner{
		connectionTests: &connectionTestRunnerStub{calls: &calls, err: errors.New("synthetic connection test failure")},
		prechecks:       &exportPreflightRunnerStub{calls: &calls, found: true},
	}

	_, found, err := runner.RunNext(context.Background())

	if err == nil || !found || !sameAgentCalls(calls, []string{"connection-test", "export-preflight"}) {
		t.Fatalf("RunNext() found=%t err=%v calls=%#v", found, err, calls)
	}
}
