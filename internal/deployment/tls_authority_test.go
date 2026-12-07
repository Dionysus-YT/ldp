package deployment

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"ob-data-orch/internal/credential"
	"ob-data-orch/internal/servertrust"
)

func legacyAuthorityFixture(t *testing.T, directory string) *x509.Certificate {
	t.Helper()
	seed, err := credential.LoadOrCreateRootKey(filepath.Join(directory, "server-trust-key.json"), "server-trust-v1")
	if err != nil {
		t.Fatal(err)
	}
	defer credential.Zero(seed)
	key, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), seed)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := randomSerial()
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: servertrust.LegacyCommonName}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(5, 0, 0), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, servertrust.LegacyFileName), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return certificate
}

func Test新CA名称及旧信任过渡链支持真实TLS握手(t *testing.T) {
	directory := t.TempDir()
	legacy := legacyAuthorityFixture(t, directory)
	keyPath, oldPath := filepath.Join(directory, "server-trust-key.json"), filepath.Join(directory, servertrust.LegacyFileName)
	keyBefore, _ := os.ReadFile(keyPath)
	defer credential.Zero(keyBefore)
	oldBefore, _ := os.ReadFile(oldPath)
	configuration, err := TLSConfig(directory, "https://orch.example.test:8080")
	if err != nil {
		t.Fatal(err)
	}
	root, rootBytes, err := servertrust.Read(filepath.Join(directory, servertrust.FileName))
	if err != nil || root.Subject.CommonName != servertrust.CommonName || root.Issuer.CommonName != servertrust.CommonName || !root.NotAfter.Equal(legacy.NotAfter) || !bytes.Equal(root.RawSubjectPublicKeyInfo, legacy.RawSubjectPublicKeyInfo) {
		t.Fatal("CA 名称、公钥或有效期迁移不正确")
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	server.TLS = configuration
	server.StartTLS()
	t.Cleanup(server.Close)
	for _, authority := range []*x509.Certificate{legacy, root} {
		pool := x509.NewCertPool()
		pool.AddCert(authority)
		transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "orch.example.test", MinVersion: tls.VersionTLS12}}
		client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
		response, err := client.Get(server.URL)
		if err != nil {
			t.Fatal("新旧信任不能验证真实 TLS 握手", err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		transport.CloseIdleConnections()
		if response.StatusCode != 200 || response.TLS.PeerCertificates[0].Issuer.CommonName != servertrust.CommonName {
			t.Fatal("新主题未用于实际服务证书")
		}
	}
	second, err := TLSConfig(directory, "https://orch.example.test:8080")
	if err != nil {
		t.Fatal(err)
	}
	current, _ := second.GetCertificate(&tls.ClientHelloInfo{})
	intermediates := x509.NewCertPool()
	for _, der := range current.Certificate[1:] {
		certificate, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		intermediates.AddCert(certificate)
	}
	pool := x509.NewCertPool()
	pool.AddCert(legacy)
	if _, err := current.Leaf.Verify(x509.VerifyOptions{Roots: pool, Intermediates: intermediates, DNSName: "wrong.example.test"}); err == nil {
		t.Fatal("过渡链接受错误主机名")
	}
	pool = x509.NewCertPool()
	if _, err := current.Leaf.Verify(x509.VerifyOptions{Roots: pool, Intermediates: intermediates, DNSName: "orch.example.test"}); err == nil {
		t.Fatal("过渡链跳过根信任")
	}
	keyAfter, _ := os.ReadFile(keyPath)
	defer credential.Zero(keyAfter)
	oldAfter, _ := os.ReadFile(oldPath)
	_, rootAfter, err := servertrust.Read(filepath.Join(directory, servertrust.FileName))
	if err != nil || !bytes.Equal(keyBefore, keyAfter) || !bytes.Equal(oldBefore, oldAfter) || !bytes.Equal(rootBytes, rootAfter) {
		t.Fatal("迁移或重启改写已有签名密钥、旧根或稳定新根")
	}
}

func Test全新安装仅创建LDP根且缺少或冲突信任失败关闭(t *testing.T) {
	directory := t.TempDir()
	if _, err := TLSConfig(directory, "https://orch.example.test"); err != nil {
		t.Fatal(err)
	}
	certificate, _, err := servertrust.Read(filepath.Join(directory, servertrust.FileName))
	if err != nil || certificate.Subject.CommonName != servertrust.CommonName {
		t.Fatal("全新安装仍使用旧名称")
	}
	if _, err := os.Stat(filepath.Join(directory, servertrust.LegacyFileName)); !os.IsNotExist(err) {
		t.Fatal("全新安装写入旧文件名")
	}
	legacyDirectory := t.TempDir()
	legacyAuthorityFixture(t, legacyDirectory)
	otherRoot, _ := os.ReadFile(filepath.Join(directory, servertrust.FileName))
	if err := os.WriteFile(filepath.Join(legacyDirectory, servertrust.FileName), otherRoot, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := TLSConfig(legacyDirectory, "https://orch.example.test"); err == nil {
		t.Fatal("不同公钥被当作名称迁移接受")
	}
	if err := os.Remove(filepath.Join(directory, "server-trust-key.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := TLSConfig(directory, "https://orch.example.test"); err == nil {
		t.Fatal("缺少原私钥时生成了替代身份")
	}
}
