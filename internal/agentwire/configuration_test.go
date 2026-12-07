package agentwire

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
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

	"ob-data-orch/internal/servicelog"
)

func Test慢配置同步允许并发领取但执行占用时延后应用(t *testing.T) {
	root := t.TempDir()
	initial := RuntimeConfiguration{Platform: "LINUX_AMD64", ToolHome: root, JavaPath: filepath.Join(root, "java"), AllowedRoots: []string{root}, Revision: 1}
	if filepath.VolumeName(root) != "" {
		initial.Platform = "WINDOWS_AMD64"
	}
	initial.Digest = runtimeConfigurationDigest(initial)
	next := initial
	next.Revision++
	next.ToolHome = filepath.Join(root, "updated-tool")
	next.Digest = runtimeConfigurationDigest(next)
	first, resume := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(first)
			select {
			case <-resume:
			case <-r.Context().Done():
				return
			}
		}
		if err := json.NewEncoder(w).Encode(map[string]any{"requestId": "synthetic-sync", "serverTime": time.Now().UTC().Format(time.RFC3339Nano), "status": "CONFIGURED", "payload": next}); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	var log bytes.Buffer
	ctx = servicelog.Context(ctx, servicelog.New(&log, "synthetic-agent", slog.LevelInfo))
	state, err := OpenStateStore(filepath.Join(root, "state"))
	if err != nil {
		t.Fatal(err)
	}
	identity := identityState{FormatVersion: identityStateFormatVersion, ControlPlaneURL: server.URL, CAFile: writeServerCA(t, server),
		ProtocolVersion: Version, AgentID: "synthetic-agent", NodeID: "synthetic-node",
		MachineCredential: []byte("synthetic-machine-configuration-0123456789"), RuntimeConfiguration: initial}
	defer identity.destroy()
	if err := state.saveState(&identity); err != nil {
		t.Fatal(err)
	}
	func() {
		release, ok := state.TryHoldRuntimeConfiguration()
		if !ok {
			t.Fatal("原配置尚无更新时未能取得执行读锁")
		}
		defer release()
		done := make(chan error, 1)
		go func() { done <- state.SyncRuntimeConfiguration(ctx) }()
		select {
		case <-first:
		case <-ctx.Done():
			t.Fatal("已有执行读锁时配置请求未发出")
		}
		if releaseConcurrent, ok := state.TryHoldRuntimeConfiguration(); ok {
			releaseConcurrent()
		} else {
			t.Fatal("HTTP 等待期间提前阻止了领取")
		}
		close(resume)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		actual, err := state.RuntimeConfiguration()
		if err != nil || actual.Revision != initial.Revision {
			t.Fatalf("占用期间改变了运行时配置: revision=%d err=%v", actual.Revision, err)
		}
		if releasePending, ok := state.TryHoldRuntimeConfiguration(); ok {
			releasePending()
			t.Fatal("已确认有配置更新时仍允许新领取抢占读锁")
		}
		if err := state.SyncRuntimeConfiguration(ctx); err != nil {
			t.Fatal(err)
		}
	}()
	if err := state.SyncRuntimeConfiguration(ctx); err != nil {
		t.Fatal(err)
	}
	actual, err := state.RuntimeConfiguration()
	if err != nil || actual.Revision != next.Revision || actual.Digest != next.Digest {
		t.Fatalf("执行结束后候选配置未应用: revision=%d err=%v", actual.Revision, err)
	}
	if release, ok := state.TryHoldRuntimeConfiguration(); ok {
		release()
	} else {
		t.Fatal("配置应用后未恢复领取")
	}
	entries := log.String()
	if strings.Count(entries, "agent.runtime_configuration_deferred") != 1 ||
		!strings.Contains(entries, "RUNTIME_CONFIGURATION_IN_USE") || !strings.Contains(entries, "agent.runtime_configuration_applied") ||
		!strings.Contains(entries, initial.Digest) || !strings.Contains(entries, next.Digest) ||
		strings.Contains(entries, "updated-tool") || strings.Contains(entries, "synthetic-machine-configuration-") {
		t.Fatal("配置同步诊断缺少安全的前后摘要或没有合并重复等待")
	}
}

func TestConfigurationRejectsDigestRollbackAndCrossPlatform(t *testing.T) {
	initial := RuntimeConfiguration{Platform: "WINDOWS_AMD64", ToolHome: `E:\synthetic\tools`, JavaPath: `C:\synthetic\java\bin\java.exe`, AllowedRoots: []string{`E:\synthetic\exports`}, Revision: 2}
	opposite := RuntimeConfiguration{Platform: "LINUX_AMD64", ToolHome: "/synthetic/tools", JavaPath: "/synthetic/java/bin/java", AllowedRoots: []string{"/synthetic/exports"}}
	if runtime.GOOS != "windows" {
		initial, opposite = opposite, initial
		initial.Platform = "LINUX_" + strings.ToUpper(runtime.GOARCH)
		initial.Revision = 2
	}
	initial.Digest = runtimeConfigurationDigest(initial)
	configuration := initial
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer synthetic-machine-configuration-0123456789" {
			w.WriteHeader(401)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"requestId": "synthetic-sync", "serverTime": time.Now().UTC().Format(time.RFC3339Nano), "status": "CONFIGURED", "payload": configuration})
	}))
	defer server.Close()
	directory := t.TempDir()
	ca := filepath.Join(directory, "ca.pem")
	os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600)
	state, _ := OpenStateStore(filepath.Join(directory, "state"))
	identity := identityState{FormatVersion: identityStateFormatVersion, ControlPlaneURL: server.URL, CAFile: ca, ProtocolVersion: Version, AgentID: "agent-config", NodeID: "node-config", MachineCredential: []byte("synthetic-machine-configuration-0123456789"), RuntimeConfiguration: initial}
	defer identity.destroy()
	if err := state.saveState(&identity); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"digest", "rollback", "platform", "same-version"} {
		configuration = initial
		configuration.Revision = 3
		switch kind {
		case "digest":
			configuration.ToolHome = filepath.Join(initial.ToolHome, "changed")
		case "rollback":
			configuration.Revision = 1
		case "platform":
			configuration.Platform = opposite.Platform
			configuration.ToolHome = opposite.ToolHome
			configuration.JavaPath = opposite.JavaPath
			configuration.AllowedRoots = opposite.AllowedRoots
			configuration.Digest = runtimeConfigurationDigest(configuration)
		case "same-version":
			configuration.Revision = 2
			configuration.ToolHome = filepath.Join(initial.ToolHome, "changed")
			configuration.Digest = runtimeConfigurationDigest(configuration)
		}
		if err := state.SyncRuntimeConfiguration(context.Background()); err == nil {
			t.Fatalf("无效配置被接受: %s", kind)
		}
		actual, err := state.RuntimeConfiguration()
		if err != nil || actual.Digest != initial.Digest {
			t.Fatal("失败后改变原配置")
		}
	}
}
