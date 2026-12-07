package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"ob-data-orch/internal/deployment"
	"ob-data-orch/internal/servertrust"
)

func Test安装器迁移CA文件与配置且保留旧信任及能力选择(t *testing.T) {
	source, target := t.TempDir(), t.TempDir()
	if _, err := deployment.TLSConfig(source, "https://synthetic.example.test"); err != nil {
		t.Fatal(err)
	}
	public, err := os.ReadFile(filepath.Join(source, servertrust.FileName))
	if err != nil {
		t.Fatal(err)
	}
	oldPath := filepath.Join(target, servertrust.LegacyFileName)
	if err := os.WriteFile(oldPath, public, 0o644); err != nil {
		t.Fatal(err)
	}
	config := bundledAgentConfig{FormatVersion: "agent-bundle-config-v1", ControlPlaneURL: "https://synthetic.example.test", ControlPlaneCAFile: servertrust.LegacyFileName, StateDirectory: "data/agent-security", RealExecutionEnabled: true, NormalImportExecutionEnabled: false, DirectLoadProbeEnabled: true, DirectLoadExecutionEnabled: false}
	body, _ := json.Marshal(config)
	configPath := filepath.Join(target, agentBundleConfigFileName)
	if err := os.WriteFile(configPath, body, 0o644); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := prepareBundledTrustMigration(target, source); err != nil {
			t.Fatal(err)
		}
	}
	migrated, err := loadBundledAgentControlPlane(target, func(string) (string, bool) { return "", false })
	if err != nil || migrated.CAFile != filepath.Join(target, servertrust.FileName) || migrated.URL != config.ControlPlaneURL {
		t.Fatal("新名称未进入实际包配置")
	}
	updated, _ := os.ReadFile(configPath)
	var result bundledAgentConfig
	if json.Unmarshal(updated, &result) != nil || result.NormalImportExecutionEnabled || result.DirectLoadExecutionEnabled || !result.RealExecutionEnabled || !result.DirectLoadProbeEnabled || result.StateDirectory != config.StateDirectory {
		t.Fatal("迁移改变已有能力选择或身份目录")
	}
	legacy, _ := os.ReadFile(oldPath)
	current, _ := os.ReadFile(filepath.Join(target, servertrust.FileName))
	if !bytes.Equal(legacy, public) || !bytes.Equal(current, public) {
		t.Fatal("原信任未保留或公开证书未一致分发")
	}
	other := t.TempDir()
	if _, err := deployment.TLSConfig(other, "https://synthetic.example.test"); err != nil {
		t.Fatal(err)
	}
	if err := prepareBundledTrustMigration(target, other); err == nil {
		t.Fatal("升级来源替换了签名公钥")
	}
	after, _ := os.ReadFile(configPath)
	if !bytes.Equal(after, updated) {
		t.Fatal("失败的信任迁移改写了原配置")
	}
}
