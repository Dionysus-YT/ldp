package servicelog

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"syscall"
)

// UnclassifiedCauseCode 标记已确认失败操作、但未识别底层原因的诊断。
const UnclassifiedCauseCode = "UNCLASSIFIED"

// Cause 是可直接写入运行日志的固定诊断，不携带底层错误文本。
type Cause struct {
	Code, Message string
	// CauseCode 是可选的下层分类，未识别时使用 UnclassifiedCauseCode。
	CauseCode string
	// SQLiteResultCode 只接收驱动提供的数值结果码。
	SQLiteResultCode int
	systemErrorCode  syscall.Errno
}

type classifiedError struct {
	error
	cause Cause
}

func (e classifiedError) Unwrap() error { return e.error }

// WithCause 给错误附加固定诊断，保留原有错误匹配和调用方可见的错误文本。
func WithCause(err error, code, message string) error {
	return (Cause{Code: code, Message: message}).Wrap(err)
}

// WithOperationFailure 保留失败操作及底层诊断，并维持原有错误匹配。
func WithOperationFailure(err error, code, message string) error {
	return Diagnose(err, Cause{}).ForOperation(code, message).Wrap(err)
}

// Wrap 保留错误匹配和安全诊断，调用方可使用原有的领域错误作为 err。
func (c Cause) Wrap(err error) error {
	if err == nil {
		return nil
	}
	return classifiedError{error: err, cause: c.WithSystemError(err)}
}

// ClassifiedCause 只读取错误产生位置明确附加的诊断。
func ClassifiedCause(err error) Cause {
	var classified classifiedError
	if errors.As(err, &classified) {
		return classified.cause
	}
	return Cause{}
}

// Diagnose 使用固定分类或可验证的系统原因。fallback 必须指出具体操作及其失败影响。
func Diagnose(err error, fallback Cause) Cause {
	if cause := ClassifiedCause(err); cause.Code != "" {
		return cause
	}
	if errors.Is(err, context.Canceled) {
		return Cause{Code: "OPERATION_CANCELLED", Message: "操作已取消"}
	}
	if cause := FileCause(err); cause.Code != "" {
		return cause.WithSystemError(err)
	}
	if cause := NetworkCause(err); cause.Code != "" {
		return cause.WithSystemError(err)
	}
	if err != nil {
		fallback.CauseCode = UnclassifiedCauseCode
	}
	return fallback.WithSystemError(err)
}

// WithSystemError 提取数值系统错误码，以便在替换底层错误前保留诊断线索。
func (c Cause) WithSystemError(err error) Cause {
	if c.systemErrorCode == 0 && err != nil {
		c.systemErrorCode = ClassifiedCause(err).systemErrorCode
		if c.systemErrorCode == 0 {
			errors.As(err, &c.systemErrorCode)
		}
	}
	return c
}

// ReasonCode 返回诊断作为另一个失败操作的原因时应使用的分类。
func (c Cause) ReasonCode() string {
	if c.CauseCode != "" {
		return c.CauseCode
	}
	return c.Code
}

// ForOperation 把现有诊断作为指定操作的下层原因，保留已取得的数值错误码。
func (c Cause) ForOperation(code, message string) Cause {
	if c.Message != "" {
		message += "，" + c.Message
	}
	c.CauseCode = c.ReasonCode()
	c.Code, c.Message = code, message
	return c
}

// EvidenceFields 返回可用的数值错误码。
func (c Cause) EvidenceFields(err error) []slog.Attr {
	var fields []slog.Attr
	if number := c.WithSystemError(err).systemErrorCode; number != 0 {
		fields = append(fields, slog.Int64("system_error_code", int64(number)))
	}
	if c.SQLiteResultCode != 0 {
		fields = append(fields, slog.Int("sqlite_result_code", c.SQLiteResultCode))
	}
	return fields
}

// Fields 返回操作分类、可用的下层分类及数值错误码。
func (c Cause) Fields(err error) []slog.Attr {
	fields := append(c.EvidenceFields(err), slog.String("error_code", c.Code))
	if c.CauseCode != "" {
		fields = append(fields, slog.String("cause_code", c.CauseCode))
	}
	return fields
}

// ListenCause 只根据系统错误类别判断监听失败原因。
func ListenCause(err error) Cause {
	switch nativeCause(err) {
	case "address_in_use":
		return Cause{Code: "LISTEN_ADDRESS_IN_USE", Message: "监听端口已被占用"}
	case "address_unavailable":
		return Cause{Code: "LISTEN_ADDRESS_UNAVAILABLE", Message: "监听地址在本机不可用"}
	case "access_denied":
		return Cause{Code: "LISTEN_ACCESS_DENIED", Message: "系统拒绝绑定监听地址"}
	}
	var addressError *net.AddrError
	var dnsError *net.DNSError
	switch {
	case errors.Is(err, fs.ErrPermission):
		return Cause{Code: "LISTEN_ACCESS_DENIED", Message: "系统拒绝绑定监听地址"}
	case errors.As(err, &addressError):
		return Cause{Code: "LISTEN_ADDRESS_INVALID", Message: "监听地址或端口无效"}
	case errors.As(err, &dnsError) && strings.HasPrefix(dnsError.Name, "tcp/"):
		return Cause{Code: "LISTEN_PORT_UNKNOWN", Message: "系统无法解析监听端口名"}
	case dnsError != nil:
		return Cause{Code: "LISTEN_RESOLUTION_FAILED", Message: "监听主机名解析失败"}
	default:
		return Cause{Code: "LISTEN_BIND_FAILED", Message: "TCP 监听未建立", CauseCode: UnclassifiedCauseCode}
	}
}

// FileCause 识别可确认的文件系统原因，未知错误由调用点给出操作级诊断。
func FileCause(err error) Cause {
	switch {
	case errors.Is(err, fs.ErrPermission):
		return Cause{Code: "FILE_ACCESS_DENIED", Message: "文件或目录访问被拒绝"}
	case errors.Is(err, fs.ErrNotExist):
		return Cause{Code: "FILE_NOT_FOUND", Message: "所需文件或目录不存在"}
	case errors.Is(err, fs.ErrExist):
		return Cause{Code: "FILE_ALREADY_EXISTS", Message: "目标文件或目录已存在"}
	case errors.Is(err, fs.ErrClosed):
		return Cause{Code: "FILE_ALREADY_CLOSED", Message: "文件句柄已关闭"}
	case errors.Is(err, io.ErrShortWrite):
		return Cause{Code: "FILE_SHORT_WRITE", Message: "文件未完整写入"}
	}
	switch nativeCause(err) {
	case "disk_full":
		return Cause{Code: "DISK_FULL", Message: "磁盘空间不足"}
	case "disk_quota":
		return Cause{Code: "DISK_QUOTA_EXCEEDED", Message: "运行账户或目录已达到磁盘配额"}
	case "read_only":
		return Cause{Code: "FILESYSTEM_READ_ONLY", Message: "文件系统为只读"}
	case "file_in_use":
		return Cause{Code: "FILE_IN_USE", Message: "文件被占用，系统拒绝当前操作"}
	case "invalid_directory":
		return Cause{Code: "FILE_PATH_NOT_DIRECTORY", Message: "路径中的目录不是有效目录"}
	case "file_io":
		return Cause{Code: "FILESYSTEM_IO_ERROR", Message: "系统报告文件设备读写错误"}
	case "path_too_long":
		return Cause{Code: "FILE_PATH_TOO_LONG", Message: "文件路径长度超过系统限制"}
	case "handle_limit":
		return Cause{Code: "FILE_HANDLE_LIMIT", Message: "系统或进程文件句柄已达上限"}
	}
	return Cause{}
}

// NetworkCause 识别网络或证书错误，不读取原始地址、证书内容和请求材料。
func NetworkCause(err error) Cause {
	var networkError net.Error
	var dnsError *net.DNSError
	var certificateError *tls.CertificateVerificationError
	var hostnameError x509.HostnameError
	var authorityError x509.UnknownAuthorityError
	var invalidCertificate x509.CertificateInvalidError
	var tlsRecordError tls.RecordHeaderError
	var operation *net.OpError
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &networkError) && networkError.Timeout():
		return Cause{Code: "OPERATION_TIMEOUT", Message: "请求超时"}
	case errors.As(err, &hostnameError):
		return Cause{Code: "TLS_HOSTNAME_MISMATCH", Message: "服务地址与证书名称不匹配"}
	case errors.As(err, &authorityError):
		return Cause{Code: "TLS_AUTHORITY_UNTRUSTED", Message: "证书签发链不受信任"}
	case errors.As(err, &invalidCertificate) && invalidCertificate.Reason == x509.Expired:
		return Cause{Code: "TLS_CERTIFICATE_TIME_INVALID", Message: "证书不在有效期内"}
	case errors.As(err, &certificateError):
		return Cause{Code: "TLS_CERTIFICATE_VERIFICATION_FAILED", Message: "TLS 证书校验失败"}
	case errors.As(err, &tlsRecordError):
		return Cause{Code: "TLS_RECORD_INVALID", Message: "对端响应不符合 TLS 记录格式"}
	case errors.Is(err, http.ErrSchemeMismatch):
		return Cause{Code: "HTTPS_SCHEME_MISMATCH", Message: "HTTPS 请求收到了明文 HTTP 响应"}
	case errors.As(err, &dnsError):
		return Cause{Code: "DNS_LOOKUP_FAILED", Message: "主机名解析失败"}
	}
	switch nativeCause(err) {
	case "connection_refused":
		return Cause{Code: "TCP_CONNECTION_REFUSED", Message: "目标拒绝 TCP 连接"}
	case "connection_reset":
		return Cause{Code: "TCP_CONNECTION_RESET", Message: "TCP 连接被对端重置"}
	case "network_unreachable":
		return Cause{Code: "NETWORK_UNREACHABLE", Message: "本机没有到目标网络或主机的可用路由"}
	}
	if errors.As(err, &operation) && operation.Op == "dial" {
		return Cause{Code: "TCP_DIAL_FAILED", Message: "TCP 连接未建立", CauseCode: UnclassifiedCauseCode}
	}
	return Cause{}
}
