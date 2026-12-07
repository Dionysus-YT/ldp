package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"ob-data-orch/internal/agentlocalpreflight"
	"ob-data-orch/internal/agentwire"
	"ob-data-orch/internal/nodefacts"
)

func Test首次关联创建私有工作区且拒绝文件占位(t *testing.T) {
	root := t.TempDir()
	operatingSystem, architecture := strings.ToUpper(runtime.GOOS), strings.ToUpper(runtime.GOARCH)
	platform, ok := localCommandPlatform(operatingSystem, architecture)
	if !ok {
		t.Skip("本机平台不属于发行目标")
	}
	configuration := agentwire.RuntimeConfiguration{Platform: string(platform), ToolHome: filepath.Join(root, "tools"), JavaPath: filepath.Join(root, "java", "bin", "java"), AllowedRoots: []string{filepath.Join(root, "io")}, Revision: 1, Digest: strings.Repeat("a", 64)}
	control := 新受控重启补传控制面(t, configuration)
	server := httptest.NewTLSServer(http.HandlerFunc(control.处理请求))
	t.Cleanup(server.Close)
	store, err := agentwire.OpenStateStore(filepath.Join(root, "identity"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PrepareEnrollment(agentwire.EnrollmentConfig{ControlPlaneURL: server.URL, CAFile: 写入重启补传服务CA(t, server), EnrollmentID: "cold-workspace-enrollment", NodeID: "restart-replay-node", EnrollmentMaterial: []byte("synthetic-cold-workspace-enrollment-material")}); err != nil {
		t.Fatal(err)
	}
	if err := store.EnsureEnrollment(context.Background()); err != nil {
		t.Fatal(err)
	}
	values := map[string]string{"HOME": filepath.Join(root, "home"), "ProgramData": filepath.Join(root, "program-data"), "SystemRoot": root, "HADOOP_HOME": filepath.Join(root, "hadoop")}
	lookup := func(key string) (string, bool) { value, found := values[key]; return value, found }
	loaded, _, err := agentRuntimeFromState(store, lookup, operatingSystem, architecture)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(loaded.WorkspaceRoot)
	if err != nil || !info.IsDir() || runtime.GOOS != "windows" && info.Mode().Perm() != 0o700 {
		t.Fatal("首次关联未创建仅运行账户可访问的私有根目录")
	}
	t.Run("缺失任务数据目录不判为工具布局异常", func(t *testing.T) {
		launcher, ok := agentlocalpreflight.ToolLauncherPath(configuration.ToolHome, platform, "obdumper")
		if !ok {
			t.Fatal("当前测试平台没有固定导出入口")
		}
		files := []string{configuration.JavaPath, launcher, filepath.Join(configuration.ToolHome, "lib", "oceanbase-client-2.4.14.jar")}
		if runtime.GOOS == "windows" {
			files = append(files, filepath.Join(values["HADOOP_HOME"], "bin", "hadoop.dll"), filepath.Join(values["HADOOP_HOME"], "bin", "winutils.exe"))
		}
		for _, file := range files {
			if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, []byte("synthetic"), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := os.Stat(configuration.AllowedRoots[0]); !os.IsNotExist(err) {
			t.Fatal("缺失目录夹具必须保持不存在")
		}
		if err := environmentRuntimeValidator(store, lookup, operatingSystem, architecture).Validate(context.Background()); err != nil {
			t.Fatalf("数据目录采样影响了独立的工具布局结论: %v", err)
		}
	})
	if err := os.Remove(loaded.WorkspaceRoot); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(loaded.WorkspaceRoot, []byte("synthetic-file"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := agentRuntimeFromState(store, lookup, operatingSystem, architecture); err == nil {
		t.Fatal("文件占位未阻断运行时初始化")
	}
}

type observedConnectionRunner struct{ connectionTestRunnerStub }

func (r observedConnectionRunner) ExecutionObservation() *nodefacts.ExecutionObservation {
	return &nodefacts.ExecutionObservation{Active: []nodefacts.ActiveExecution{{ExecutionID: "synthetic-execution", LeaseID: "synthetic-lease", LeaseEpoch: 1, LastEventSeq: 3}}}
}
func (r observedConnectionRunner) LogQueueStats() *nodefacts.LogQueue {
	return &nodefacts.LogQueue{PendingBatches: 2, PendingBytes: 1024, LastUploadResult: "UNKNOWN"}
}

func TestAgent主循环将进程和执行队列采集接入心跳(t *testing.T) {
	calls := []string{}
	heartbeat := &heartbeatProtocolStub{calls: &calls}
	runner := observedConnectionRunner{connectionTestRunnerStub{calls: &calls}}
	if err := runAgentProtocolLoop(context.Background(), heartbeat, &runner, "synthetic-boot", "WINDOWS", "AMD64", time.Minute, time.Second, true, testLogger()); err != nil {
		t.Fatal(err)
	}
	facts := heartbeat.input.Facts
	if facts.StartedAt == nil || !facts.StartedAt.Equal(agentStartedAt) || facts.StartedAt.After(facts.ObservedAt) || facts.ExecutionObservation.Active[0].LastEventSeq != 3 || facts.LogQueue.PendingBatches != 2 {
		t.Fatal("装配层没有采集真实诊断端口")
	}
}
