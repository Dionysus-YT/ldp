package deployment

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"sync"
	"time"

	"ob-data-orch/internal/servicelog"
)

// TLSConfig 使用持久信任根和自动续期的服务证书，Agent 升级无需重新分发信任。
func TLSConfig(directory, publicURL string) (*tls.Config, error) {
	parsed, err := validatePublicURL(publicURL)
	if err != nil {
		return nil, err
	}
	authority, err := loadServerAuthority(directory)
	if err != nil {
		return nil, err
	}
	key, ca := authority.key, authority.root
	var mu sync.Mutex
	var certificate *tls.Certificate
	getCertificate := func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		mu.Lock()
		defer mu.Unlock()
		now := time.Now()
		if now.Before(ca.NotBefore) || !now.Add(24*time.Hour).Before(ca.NotAfter) {
			return nil, servicelog.WithCause(errors.New("服务信任根已过期"), "SERVER_CA_TIME_INVALID", "控制面 CA 尚未生效或剩余有效期不足 24 小时，无法签发 HTTPS 证书")
		}
		if certificate != nil && now.Add(30*24*time.Hour).Before(certificate.Leaf.NotAfter) {
			return certificate, nil
		}
		private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		serial, err := randomSerial()
		if err != nil {
			return nil, err
		}
		template := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: parsed.Hostname()}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(90 * 24 * time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
		if ip := net.ParseIP(parsed.Hostname()); ip != nil {
			template.IPAddresses = []net.IP{ip}
		} else {
			template.DNSNames = []string{parsed.Hostname()}
		}
		der, err := x509.CreateCertificate(rand.Reader, template, ca, private.Public(), key)
		if err != nil {
			return nil, err
		}
		leaf, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, err
		}
		certificate = &tls.Certificate{Certificate: append([][]byte{der}, authority.chain...), PrivateKey: private, Leaf: leaf}
		return certificate, nil
	}
	if _, err := getCertificate(nil); err != nil {
		return nil, err
	}
	return &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: getCertificate}, nil
}

func randomSerial() (*big.Int, error) {
	return rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
}
