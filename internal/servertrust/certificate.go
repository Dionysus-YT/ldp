// Package servertrust 统一服务端 CA 的名称及本地公钥材料校验，不读取签名私钥或机器凭据。
package servertrust

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"os"

	"ob-data-orch/internal/servicelog"
)

const (
	// FileName 是新安装、Agent 下载包和本机健康检查的唯一 CA 文件名。
	FileName = "ldp_server-ca.pem"
	// CommonName 是新 CA 和兼容过渡证书的正式主题名称。
	CommonName = "LDP Server CA"
	// LegacyFileName 只用于读取已有信任，不作为新安装或下载包的默认名称。
	LegacyFileName = "control-plane-ca.pem"
	// LegacyCommonName 限定本产品可自动兼容的旧主题，不能借更名替换任意外部 CA。
	LegacyCommonName = "OB Data Orch"
	// TransitionFileName 保存旧信任签署的新名称过渡证书，仅由服务端使用。
	TransitionFileName = "ldp_server-ca-transition.pem"
)

// Read 只读取有界普通公钥证书，拒绝链接、额外 PEM、私钥和不具备签发能力的材料。
func Read(path string) (*x509.Certificate, []byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, nil, certificateReadError(err, "CA_FILE_STAT_FAILED", "无法检查信任证书文件")
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return nil, nil, servicelog.WithCause(errors.New("服务信任公钥文件无效"), "CA_FILE_TYPE_INVALID", "信任证书须存放在普通文件中")
	}
	if info.Size() < 1 || info.Size() > 64<<10 {
		return nil, nil, servicelog.WithCause(errors.New("服务信任公钥文件无效"), "CA_FILE_SIZE_INVALID", "信任证书文件为空或超过 64 KiB")
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, certificateReadError(err, "CA_FILE_READ_FAILED", "无法读取信任证书文件")
	}
	block, rest := pem.Decode(body)
	if block == nil || block.Type != "CERTIFICATE" || len(block.Headers) != 0 || len(bytes.TrimSpace(rest)) != 0 {
		return nil, nil, servicelog.WithCause(errors.New("服务信任证书格式无效"), "CA_PEM_FORMAT_INVALID", "信任文件未通过单张 PEM 证书格式校验")
	}
	certificate, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, nil, servicelog.WithCause(errors.New("服务信任证书内容无效"), "CA_CERTIFICATE_INVALID", "信任文件中的 X.509 证书无法解析")
	}
	if !certificate.IsCA || !certificate.BasicConstraintsValid || certificate.KeyUsage&x509.KeyUsageCertSign == 0 {
		return nil, nil, servicelog.WithCause(errors.New("服务信任证书不能签发"), "CA_SIGNING_USAGE_INVALID", "信任证书缺少 CA 签发资格")
	}
	return certificate, body, nil
}

func certificateReadError(err error, code, operation string) error {
	cause := servicelog.Diagnose(err, servicelog.Cause{Code: code})
	if cause.Message != "" {
		operation += "，" + cause.Message
	}
	cause.Message = operation
	return cause.Wrap(err)
}

// SameAuthority 比较已解析的自签根，校验和使用复用同一份证书内容。
func SameAuthority(oldCA, newCA *x509.Certificate) error {
	if oldCA == nil || newCA == nil || !bytes.Equal(oldCA.RawSubjectPublicKeyInfo, newCA.RawSubjectPublicKeyInfo) ||
		!bytes.Equal(oldCA.RawSubject, oldCA.RawIssuer) || oldCA.CheckSignatureFrom(oldCA) != nil ||
		!bytes.Equal(newCA.RawSubject, newCA.RawIssuer) || newCA.CheckSignatureFrom(newCA) != nil {
		return errors.New("服务信任公钥不匹配，不能自动迁移")
	}
	return nil
}
