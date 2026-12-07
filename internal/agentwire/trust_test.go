package agentwire

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"ob-data-orch/internal/servertrust"
)

func trustFixtureCertificate(t *testing.T, key *ecdsa.PrivateKey, name string) []byte {
	t.Helper()
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(1, 0, 0), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func Test信任更名只修改路径且保留机器凭据与幂等状态(t *testing.T) {
	directory := t.TempDir()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	oldPath, newPath := filepath.Join(directory, servertrust.LegacyFileName), filepath.Join(directory, servertrust.FileName)
	if os.WriteFile(oldPath, trustFixtureCertificate(t, key, servertrust.LegacyCommonName), 0o600) != nil || os.WriteFile(newPath, trustFixtureCertificate(t, key, servertrust.CommonName), 0o600) != nil {
		t.Fatal("无法写入合成 CA")
	}
	store, err := OpenStateStore(filepath.Join(directory, "identity"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PrepareEnrollment(EnrollmentConfig{ControlPlaneURL: "https://synthetic.example.test", CAFile: oldPath, EnrollmentID: "synthetic-enrollment", NodeID: "synthetic-node", EnrollmentMaterial: []byte("synthetic-trust-enrollment-material-0123456789")}); err != nil {
		t.Fatal(err)
	}
	before, _, err := store.loadState()
	if err != nil {
		t.Fatal(err)
	}
	defer before.destroy()
	rootBefore, _ := os.ReadFile(store.rootKeyPath)
	defer zeroBytes(rootBefore)
	if err := store.MigrateServerCA(directory); err != nil {
		t.Fatal(err)
	}
	after, _, err := store.loadState()
	if err != nil {
		t.Fatal(err)
	}
	defer after.destroy()
	rootAfter, _ := os.ReadFile(store.rootKeyPath)
	defer zeroBytes(rootAfter)
	if after.CAFile != newPath || before.AgentID != after.AgentID || before.NodeID != after.NodeID || before.ExchangeRequestID != after.ExchangeRequestID || !bytes.Equal(before.MachineCredential, after.MachineCredential) || !bytes.Equal(before.EnrollmentMaterial, after.EnrollmentMaterial) || !bytes.Equal(rootBefore, rootAfter) {
		t.Fatal("名称迁移改变了机器凭据、关联幂等状态或根密钥")
	}
	first, _ := os.ReadFile(store.statePath)
	defer zeroBytes(first)
	if err := store.MigrateServerCA(directory); err != nil {
		t.Fatal(err)
	}
	second, _ := os.ReadFile(store.statePath)
	defer zeroBytes(second)
	if !bytes.Equal(first, second) {
		t.Fatal("幂等重试改写已迁移身份")
	}
	pool, err := loadRootCAs(newPath)
	if err != nil || len(pool.Subjects()) != 2 {
		t.Fatal("同公钥旧根未用于有序升级兼容")
	}
	other, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldPath, trustFixtureCertificate(t, other, servertrust.LegacyCommonName), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadRootCAs(newPath); err == nil {
		t.Fatal("并排的其他公钥被加入信任池")
	}
}

func Test不同公钥的路径迁移不修改原身份(t *testing.T) {
	directory := t.TempDir()
	oldPath, newPath := filepath.Join(directory, servertrust.LegacyFileName), filepath.Join(directory, servertrust.FileName)
	for _, path := range []string{oldPath, newPath} {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil || os.WriteFile(path, trustFixtureCertificate(t, key, servertrust.CommonName), 0o600) != nil {
			t.Fatal("合成 CA 准备失败")
		}
	}
	store, err := OpenStateStore(filepath.Join(directory, "identity"))
	if err != nil {
		t.Fatal(err)
	}
	state := identityState{FormatVersion: identityStateFormatVersion, ControlPlaneURL: "https://synthetic.example.test", CAFile: oldPath, ProtocolVersion: Version, AgentID: "synthetic-agent", NodeID: "synthetic-node", MachineCredential: []byte("synthetic-machine-credential-0123456789")}
	defer state.destroy()
	if err := store.saveState(&state); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(store.statePath)
	defer zeroBytes(before)
	if err := store.MigrateServerCA(directory); err == nil {
		t.Fatal("不同公钥被接受为名称迁移")
	}
	after, _ := os.ReadFile(store.statePath)
	defer zeroBytes(after)
	if !bytes.Equal(before, after) {
		t.Fatal("失败的迁移改写了原身份")
	}
}

func Test显式目录迁移保留原凭据并拒绝错误AAD(t *testing.T) {
	base := t.TempDir()
	previousBundle := filepath.Join(base, "previous")
	previous := filepath.Join(previousBundle, "data", "agent-security")
	store, err := OpenStateStore(previous)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(previousBundle, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(previousBundle, servertrust.LegacyFileName), trustFixtureCertificate(t, key, servertrust.LegacyCommonName), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.PrepareEnrollment(EnrollmentConfig{ControlPlaneURL: "https://synthetic.example.test", CAFile: filepath.Join(previousBundle, servertrust.LegacyFileName), EnrollmentID: "synthetic-relocation", NodeID: "synthetic-node", EnrollmentMaterial: []byte("synthetic-relocation-enrollment-material")}); err != nil {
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
	if original.AgentID != after.AgentID || original.NodeID != after.NodeID || original.ControlPlaneURL != after.ControlPlaneURL || original.ExchangeRequestID != after.ExchangeRequestID || !bytes.Equal(original.MachineCredential, after.MachineCredential) || !bytes.Equal(original.EnrollmentMaterial, after.EnrollmentMaterial) || !bytes.Equal(originalKey, retainedKey) || after.CAFile != filepath.Join(currentBundle, servertrust.LegacyFileName) {
		t.Fatal("目录绑定迁移改变了原机器身份或未同步包内 CA 路径")
	}
}
