package agentwire

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func Test显式目录迁移保留原凭据并拒绝错误AAD(t *testing.T) {
	base := t.TempDir()
	previousBundle := filepath.Join(base, "previous")
	previous := filepath.Join(previousBundle, "data", "agent-security")
	store, err := OpenStateStore(previous)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(previousBundle, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := store.PrepareEnrollment(EnrollmentConfig{ServerURL: "http://synthetic.example.test"}); err != nil {
		t.Fatal(err)
	}
	original, _, err := store.loadState()
	if err != nil {
		t.Fatal(err)
	}
	defer original.destroy()
	originalKey, _ := os.ReadFile(store.rootKeyPath)
	defer zeroBytes(originalKey)
	currentBundle := filepath.Join(base, "current")
	if err := os.Rename(previousBundle, currentBundle); err != nil {
		t.Fatal(err)
	}
	current, err := OpenStateStore(filepath.Join(currentBundle, "data", "agent-security"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := current.loadState(); err == nil {
		t.Fatal("目录移动后没有保持 AAD 路径绑定")
	}
	before, _ := os.ReadFile(current.statePath)
	defer zeroBytes(before)
	if err := current.RelocateBundledIdentity(filepath.Join(base, "wrong", "data", "agent-security")); err == nil {
		t.Fatal("错误旧路径被当作原身份接受")
	}
	unchanged, _ := os.ReadFile(current.statePath)
	defer zeroBytes(unchanged)
	if !bytes.Equal(before, unchanged) {
		t.Fatal("失败的迁移改写原密文")
	}
	if err := current.RelocateBundledIdentity(previous); err != nil {
		t.Fatal(err)
	}
	after, _, err := current.loadState()
	if err != nil {
		t.Fatal(err)
	}
	defer after.destroy()
	retainedKey, _ := os.ReadFile(current.rootKeyPath)
	defer zeroBytes(retainedKey)
	if original.AgentID != after.AgentID || original.NodeID != after.NodeID || original.ServerURL != after.ServerURL || original.ExchangeRequestID != after.ExchangeRequestID || !bytes.Equal(original.MachineCredential, after.MachineCredential) || !bytes.Equal(originalKey, retainedKey) {
		t.Fatal("目录绑定迁移改变了原机器身份")
	}
}
