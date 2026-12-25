package main

import (
	"os"
	"path/filepath"
	"testing"
)

func Test安装配置三平台使用私有Linux家目录(t *testing.T) {
	for _, operatingSystem := range []string{"windows", "linux"} {
		directory := t.TempDir()
		lookup := bundledExecutionLookup(directory, operatingSystem, func(key string) (string, bool) {
			if key == "HOME" {
				return "synthetic-original-home", true
			}
			return "true", true
		})
		home, _ := lookup("HOME")
		if operatingSystem == "linux" && home != filepath.Join(directory, "data") || operatingSystem == "windows" && home != "synthetic-original-home" {
			t.Fatal("安装运行时使用了错误的家目录")
		}
	}
}

func TestLoadBundledAgentServerRequiresFixedLocalPackage(t *testing.T) {
	bundleDirectory := t.TempDir()
	configBody := []byte(`{"formatVersion":"agent-bundle-config-v1","controlPlaneUrl":"http://127.0.0.1:8080","stateDirectory":"agent-security"}`)
	if err := os.WriteFile(filepath.Join(bundleDirectory, agentBundleConfigFileName), configBody, 0o600); err != nil {
		t.Fatalf("写入测试 Agent 包配置失败: %v", err)
	}
	controlPlane, err := loadBundledAgentServer(bundleDirectory, func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("loadBundledAgentServer() error = %v", err)
	}
	if controlPlane.URL != defaultLocalServerURL || controlPlane.StateDirectory != filepath.Join(bundleDirectory, "agent-security") {
		t.Fatal("Agent 包配置未被严格解析")
	}
}
