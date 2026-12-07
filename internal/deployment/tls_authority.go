package deployment

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"time"

	"ob-data-orch/internal/credential"
	"ob-data-orch/internal/servertrust"
	"ob-data-orch/internal/servicelog"
)

// serverAuthority 保留原签名密钥，用过渡链兼容仍信任旧主题的浏览器和 Agent。
type serverAuthority struct {
	key   *ecdsa.PrivateKey
	root  *x509.Certificate
	chain [][]byte
}

func loadServerAuthority(directory string) (serverAuthority, error) {
	keyPath := filepath.Join(directory, "server-trust-key.json")
	caPath := filepath.Join(directory, servertrust.FileName)
	legacyPath := filepath.Join(directory, servertrust.LegacyFileName)
	keyExists, err := regularTrustFile(keyPath)
	if err != nil {
		return serverAuthority{}, err
	}
	caExists, err := regularTrustFile(caPath)
	if err != nil {
		return serverAuthority{}, err
	}
	legacyExists, err := regularTrustFile(legacyPath)
	if err != nil {
		return serverAuthority{}, err
	}
	if keyExists != (caExists || legacyExists) {
		return serverAuthority{}, trustError("SERVER_TRUST_MATERIAL_INCOMPLETE", "控制面 CA 与签名密钥缺少其中一项，请恢复原信任文件")
	}
	transitionExists, err := regularTrustFile(filepath.Join(directory, servertrust.TransitionFileName))
	if err != nil {
		return serverAuthority{}, err
	}
	if transitionExists && !legacyExists {
		return serverAuthority{}, trustError("SERVER_TRUST_LEGACY_CA_MISSING", "已存在过渡证书，但旧控制面 CA 缺失，请恢复原信任文件")
	}
	// 文件名更名不改变原密钥载体、保护格式和用途标识，也不生成第二份签名密钥。
	seed, err := credential.LoadOrCreateRootKey(keyPath, "server-trust-v1")
	if err != nil {
		return serverAuthority{}, err
	}
	defer credential.Zero(seed)
	key, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), seed)
	if err != nil {
		return serverAuthority{}, trustError("SERVER_TRUST_KEY_INVALID", "控制面 CA 签名密钥格式无效")
	}
	var legacy *x509.Certificate
	if legacyExists {
		legacy, _, err = servertrust.Read(legacyPath)
		if err != nil {
			return serverAuthority{}, serverCertificateFailure(err, "旧控制面 CA 未通过文件校验")
		}
		if !validOwnAuthority(legacy, key) || legacy.Subject.CommonName != servertrust.LegacyCommonName {
			return serverAuthority{}, trustError("SERVER_LEGACY_CA_AUTHORITY_MISMATCH", "旧控制面 CA 的主题、公钥或自签名与原信任根要求不一致")
		}
	}
	var root *x509.Certificate
	if caExists {
		root, _, err = servertrust.Read(caPath)
		if err != nil {
			return serverAuthority{}, serverCertificateFailure(err, "控制面 CA 未通过文件校验")
		}
		if !validOwnAuthority(root, key) || root.Subject.CommonName != servertrust.CommonName {
			return serverAuthority{}, trustError("SERVER_CA_AUTHORITY_MISMATCH", "控制面 CA 的主题、公钥或自签名与当前签名密钥要求不一致")
		}
	} else {
		template, err := authorityTemplate(legacy)
		if err != nil {
			return serverAuthority{}, err
		}
		root, err = issueAuthority(template, template, key)
		if err != nil {
			return serverAuthority{}, err
		}
		if err := publishAuthority(caPath, root); err != nil {
			return serverAuthority{}, err
		}
	}
	result := serverAuthority{key: key, root: root, chain: [][]byte{root.Raw}}
	if legacy != nil {
		transitionPath := filepath.Join(directory, servertrust.TransitionFileName)
		if !root.NotAfter.Equal(legacy.NotAfter) {
			return serverAuthority{}, trustError("SERVER_CA_VALIDITY_MISMATCH", "更名后的控制面 CA 到期时间与原 CA 不一致")
		}
		var transition *x509.Certificate
		if transitionExists {
			transition, _, err = servertrust.Read(transitionPath)
			if err != nil {
				return serverAuthority{}, serverCertificateFailure(err, "控制面 CA 过渡证书未通过文件校验")
			}
			if !bytes.Equal(transition.RawSubject, root.RawSubject) || !bytes.Equal(transition.RawIssuer, legacy.RawSubject) ||
				!bytes.Equal(transition.RawSubjectPublicKeyInfo, root.RawSubjectPublicKeyInfo) || transition.CheckSignatureFrom(legacy) != nil ||
				!transition.NotAfter.Equal(legacy.NotAfter) {
				return serverAuthority{}, trustError("SERVER_CA_TRANSITION_INVALID", "控制面 CA 过渡证书的签名、身份或有效期未通过核验")
			}
		} else {
			template, err := authorityTemplate(legacy)
			if err != nil {
				return serverAuthority{}, err
			}
			transition, err = issueAuthority(template, legacy, key)
			if err != nil {
				return serverAuthority{}, err
			}
			if err := publishAuthority(transitionPath, transition); err != nil {
				return serverAuthority{}, err
			}
		}
		// 叶证书使用新主题签发；旧客户端沿交叉签发证书到原根，新客户端直接信任新根。
		result.chain = [][]byte{transition.Raw, legacy.Raw}
	}
	return result, nil
}

func serverCertificateFailure(err error, operation string) error {
	cause := servicelog.Diagnose(err, servicelog.Cause{Code: "SERVER_CA_READ_FAILED", Message: "无法取得有效证书"})
	cause.Message = operation + "，" + cause.Message
	return cause.Wrap(err)
}

func regularTrustFile(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return false, trustError("SERVER_TRUST_FILE_TYPE_INVALID", "控制面信任材料须存放在普通文件中")
	}
	return true, nil
}

func validOwnAuthority(certificate *x509.Certificate, key *ecdsa.PrivateKey) bool {
	if certificate == nil || !bytes.Equal(certificate.RawSubject, certificate.RawIssuer) {
		return false
	}
	public, ok := certificate.PublicKey.(*ecdsa.PublicKey)
	return ok && public.Equal(key.Public()) && certificate.CheckSignatureFrom(certificate) == nil
}

func authorityTemplate(legacy *x509.Certificate) (*x509.Certificate, error) {
	serial, err := randomSerial()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	template := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: servertrust.CommonName}, NotBefore: now.Add(-time.Hour), NotAfter: now.AddDate(20, 0, 0), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	if legacy != nil {
		// 名称迁移不能借机延长原根的有效期。
		template.NotBefore, template.NotAfter = legacy.NotBefore, legacy.NotAfter
	}
	return template, nil
}

func issueAuthority(template, parent *x509.Certificate, key *ecdsa.PrivateKey) (*x509.Certificate, error) {
	der, err := x509.CreateCertificate(rand.Reader, template, parent, key.Public(), key)
	if err != nil {
		return nil, err
	}
	return x509.ParseCertificate(der)
}

func publishAuthority(path string, certificate *x509.Certificate) error {
	content := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Raw})
	temporary, err := os.CreateTemp(filepath.Dir(path), ".ldp-ca-*")
	if err != nil {
		return publishTrustError(err, "SERVER_CA_TEMP_CREATE_FAILED", "无法为控制面 CA 建立临时文件")
	}
	defer os.Remove(temporary.Name())
	if _, err := temporary.Write(content); err != nil {
		_ = temporary.Close()
		return publishTrustError(err, "SERVER_CA_WRITE_FAILED", "无法写入控制面 CA 临时文件")
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return publishTrustError(err, "SERVER_CA_SYNC_FAILED", "无法将控制面 CA 临时文件同步到磁盘")
	}
	if err := temporary.Close(); err != nil {
		return publishTrustError(err, "SERVER_CA_CLOSE_FAILED", "无法关闭控制面 CA 临时文件")
	}
	// 同目录硬链接只发布完整新文件，目标存在时拒绝覆盖，兼容迁移可安全重试。
	if err := os.Link(temporary.Name(), path); err != nil {
		return publishTrustError(err, "SERVER_CA_PUBLISH_FAILED", "控制面 CA 未能发布，原有信任文件保留")
	}
	return nil
}

func trustError(code, message string) error {
	return servicelog.WithCause(errors.New(message), code, message)
}

func publishTrustError(err error, code, message string) error {
	return servicelog.WithOperationFailure(err, code, message)
}
