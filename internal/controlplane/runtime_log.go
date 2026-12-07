package controlplane

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"ob-data-orch/internal/credential"
	"ob-data-orch/internal/identity"
	"ob-data-orch/internal/logstream"
	"ob-data-orch/internal/servicelog"
	"ob-data-orch/internal/store"
)

func httpRequestFields(r *http.Request, duration time.Duration) []slog.Attr {
	method := r.Method
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodHead, http.MethodOptions:
	default:
		method = "OTHER"
	}
	// 模式来自服务端注册表，只取路径模板，不读取请求 URL 或查询串。
	_, route, hasMethod := strings.Cut(r.Pattern, " ")
	if !hasMethod {
		route = r.Pattern
	}
	return []slog.Attr{slog.String("method", method), slog.String("route", route), slog.Int64("duration_ms", duration.Milliseconds())}
}

func recordHTTPResult(r *http.Request, response *requestIDResponseWriter, duration time.Duration) {
	status := response.status
	if status == 0 {
		status = http.StatusOK
	}
	fields := append(httpRequestFields(r, duration), slog.Int("status_code", status))
	if response.writeErr != nil {
		cause := servicelog.Diagnose(response.writeErr, servicelog.Cause{Code: "HTTP_RESPONSE_WRITE_FAILED", Message: "HTTP 响应写入不完整"})
		level := slog.LevelWarn
		if errors.Is(r.Context().Err(), context.Canceled) {
			level = slog.LevelDebug
			cause = servicelog.Cause{Code: "HTTP_CLIENT_DISCONNECTED", Message: "客户端断开，响应发送中断"}
		}
		servicelog.Event(r.Context(), level, "http", "http.response_incomplete", cause.Message,
			append(fields, cause.Fields(response.writeErr)...)...)
	}
	level, event, message := slog.LevelDebug, "http.request_completed", "HTTP 请求处理完成"
	if status >= 400 {
		code := response.code
		message = string(response.message)
		event = "http.request_rejected"
		if status >= 500 && !strings.HasSuffix(code, "_GATED") && !strings.HasSuffix(code, "_NOT_CONFIGURED") && !strings.HasSuffix(code, "_DISABLED") {
			level, event = slog.LevelError, "http.request_failed"
		}
		var diagnostic servicelog.Cause
		if code == "" {
			code, message = bareHTTPFailure(status)
			if status >= 500 {
				diagnostic.CauseCode = servicelog.UnclassifiedCauseCode
			}
		} else if code == "IDENTIFIER_UNAVAILABLE" {
			message = "操作标识生成失败"
			diagnostic.CauseCode = servicelog.UnclassifiedCauseCode
		}
		fields = append(fields, slog.String("error_code", code), slog.Bool("retryable", response.retryable))
		if cause := response.cause; cause != nil {
			diagnostic = store.SQLiteCause(cause)
			if diagnostic.Code == "" {
				diagnostic = httpFailureCause(cause)
			}
			if diagnostic.Message != "" {
				message += "，" + diagnostic.Message
			}
			fields = append(fields, diagnostic.EvidenceFields(cause)...)
		}
		if reason := diagnostic.ReasonCode(); reason != "" {
			fields = append(fields, slog.String("cause_code", reason))
		}
	} else if response.writeErr != nil {
		return
	}
	servicelog.Event(r.Context(), level, "http", event, message, fields...)
}

func httpFailureCause(err error) servicelog.Cause {
	switch {
	case errors.Is(err, credential.ErrUnknownKey):
		return servicelog.Cause{Code: "CREDENTIAL_KEY_UNAVAILABLE", Message: "所需凭据密钥在当前密钥环中不可用"}
	case errors.Is(err, credential.ErrDecryptDenied):
		return servicelog.Cause{Code: "CREDENTIAL_DECRYPT_REJECTED", Message: "加密凭据未通过解密或绑定校验"}
	case errors.Is(err, credential.ErrInvalidReference):
		return servicelog.Cause{Code: "CREDENTIAL_REFERENCE_INVALID", Message: "凭据引用未通过格式校验"}
	default:
		return logstream.StorageCause(err, servicelog.Cause{})
	}
}

func decodeRequestJSON(w http.ResponseWriter, r *http.Request, target any, maximum int64) error {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maximum))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		var limit *http.MaxBytesError
		var syntax *json.SyntaxError
		var mismatch *json.UnmarshalTypeError
		switch {
		case errors.As(err, &limit):
			return servicelog.WithCause(err, "HTTP_JSON_BODY_TOO_LARGE", "JSON 请求体超过本路由大小上限")
		case errors.Is(err, io.EOF):
			return servicelog.WithCause(err, "HTTP_JSON_BODY_EMPTY", "JSON 请求体为空")
		case errors.Is(err, io.ErrUnexpectedEOF), errors.As(err, &syntax):
			return servicelog.WithCause(err, "HTTP_JSON_SYNTAX_INVALID", "请求 JSON 格式错误或内容不完整")
		case errors.As(err, &mismatch):
			return servicelog.WithCause(err, "HTTP_JSON_FIELD_TYPE_INVALID", "请求 JSON 字段类型不符合约定")
		default:
			return servicelog.WithCause(err, "HTTP_JSON_FIELDS_REJECTED", "请求 JSON 未通过本路由的固定字段约束")
		}
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			return servicelog.WithCause(err, "HTTP_JSON_BODY_TOO_LARGE", "JSON 请求体超过本路由大小上限")
		}
		return servicelog.WithCause(errors.New("extra JSON content"), "HTTP_JSON_TRAILING_CONTENT", "JSON 请求体含多余内容")
	}
	return nil
}

func recordTaskLogStreamEnd(r *http.Request, taskID string, err error) {
	if r.Context().Err() != nil {
		return
	}
	level := slog.LevelError
	cause := store.SQLiteCause(err)
	if cause.Code == "" {
		cause = logstream.StorageCause(err, servicelog.Cause{Code: "LOG_STREAM_PAGE_UNAVAILABLE", Message: "无法生成下一页已确认任务日志"})
	}
	switch {
	case errors.Is(err, identity.ErrUnauthenticated):
		level = slog.LevelDebug
		cause = servicelog.Cause{Code: "LOG_STREAM_SESSION_ENDED", Message: "浏览器会话已失效，停止发送任务日志"}
	case errors.Is(err, identity.ErrDenied), errors.Is(err, store.ErrDataSourceNotFound):
		level = slog.LevelDebug
		cause = servicelog.Cause{Code: "LOG_STREAM_TASK_UNAVAILABLE", Message: "任务日志读取范围未通过复验，停止发送"}
	case errors.Is(err, logstream.ErrRetentionExpired):
		level = slog.LevelDebug
	}
	servicelog.Event(r.Context(), level, "log_storage", "log.stream_ended", "任务日志流已关闭，"+cause.Message,
		append(cause.Fields(err), slog.String("task_id", taskID))...)
}

func bareHTTPFailure(status int) (string, string) {
	switch status {
	case http.StatusMethodNotAllowed:
		return "HTTP_METHOD_NOT_ALLOWED", "路由不接受当前 HTTP 方法"
	case http.StatusNotFound:
		return "HTTP_ROUTE_NOT_FOUND", "未找到匹配的 HTTP 路由"
	case http.StatusRequestEntityTooLarge:
		return "HTTP_BODY_TOO_LARGE", "HTTP 请求体超过允许大小"
	default:
		number := strconv.Itoa(status)
		return "HTTP_STATUS_" + number, "HTTP 处理器以状态 " + number + " 结束请求"
	}
}

// recordHTTPPanic 使用请求上下文记录中止，再交给 net/http 按原有方式关闭连接或流。
func recordHTTPPanic(r *http.Request, response *requestIDResponseWriter, started time.Time) {
	if failure := recover(); failure != nil {
		if failure != http.ErrAbortHandler {
			fields := append(httpRequestFields(r, time.Since(started)), slog.String("error_code", "HTTP_HANDLER_PANIC"))
			if response.status != 0 {
				fields = append(fields, slog.Int("status_code", response.status))
			}
			servicelog.Event(r.Context(), slog.LevelError, "http", "http.handler_panicked", "HTTP 处理器异常，请求中止", fields...)
		}
		panic(http.ErrAbortHandler)
	}
}

// HTTPErrorLog 将 net/http 自身的诊断转换为固定类别，避免写入地址、原始异常和 panic 内容。
func HTTPErrorLog(ctx context.Context) *log.Logger {
	return log.New(httpErrorWriter{ctx}, "", 0)
}

type httpErrorWriter struct{ ctx context.Context }

// Write 只使用标准库诊断的类别前缀，丢弃其自由文本。
func (w httpErrorWriter) Write(content []byte) (int, error) {
	switch {
	case bytes.HasPrefix(content, []byte("http: TLS handshake error")):
		cause := tlsHandshakeCause(content)
		servicelog.Event(w.ctx, slog.LevelDebug, "http", "http.tls_handshake_failed", cause.Message, cause.Fields(nil)...)
	case bytes.HasPrefix(content, []byte("http: panic serving")):
		servicelog.Event(w.ctx, slog.LevelError, "http", "http.handler_panicked", "HTTP 请求处理异常中止",
			slog.String("error_code", "HTTP_HANDLER_PANIC"))
	case bytes.HasPrefix(content, []byte("http: Accept error")):
		servicelog.Event(w.ctx, slog.LevelWarn, "http", "http.accept_deferred", "HTTP 接收连接失败，待重试",
			slog.String("error_code", "HTTP_ACCEPT_RETRY"), slog.String("cause_code", servicelog.UnclassifiedCauseCode), slog.Bool("retryable", true))
	case bytes.Contains(content, []byte("superfluous response.WriteHeader")):
		servicelog.Event(w.ctx, slog.LevelWarn, "http", "http.duplicate_response_header", "HTTP 响应头重复写入，保留首次状态",
			slog.String("error_code", "HTTP_DUPLICATE_RESPONSE_HEADER"))
	default:
		servicelog.Event(w.ctx, slog.LevelWarn, "http", "http.server_diagnostic", "HTTP 运行时诊断未分类",
			slog.String("error_code", "HTTP_RUNTIME_DIAGNOSTIC_UNMAPPED"), slog.String("cause_code", servicelog.UnclassifiedCauseCode))
	}
	return len(content), nil
}

func tlsHandshakeCause(content []byte) servicelog.Cause {
	// net/http 的握手诊断仅提供文本。只匹配协议栈生成的固定原因，不采纳对端内容。
	switch {
	case bytes.HasSuffix(content, []byte("client sent an HTTP request to an HTTPS server\n")):
		return servicelog.Cause{Code: "TLS_PLAINTEXT_HTTP", Message: "客户端向 HTTPS 端口发送了明文 HTTP"}
	case bytes.HasSuffix(content, []byte("remote error: tls: unknown certificate authority\n")):
		return servicelog.Cause{Code: "TLS_PEER_CA_UNTRUSTED", Message: "客户端拒绝了服务端证书的签发机构"}
	case bytes.HasSuffix(content, []byte("remote error: tls: bad certificate\n")):
		return servicelog.Cause{Code: "TLS_PEER_CERTIFICATE_REJECTED", Message: "客户端拒绝了服务端证书"}
	case bytes.HasSuffix(content, []byte("i/o timeout\n")):
		return servicelog.Cause{Code: "TLS_HANDSHAKE_TIMEOUT", Message: "TLS 握手超过连接期限"}
	case bytes.HasSuffix(content, []byte(": EOF\n")), bytes.HasSuffix(content, []byte(": unexpected EOF\n")):
		return servicelog.Cause{Code: "TLS_PEER_DISCONNECTED", Message: "对端在 TLS 握手完成前关闭连接"}
	default:
		return servicelog.Cause{Code: "TLS_HANDSHAKE_ABORTED", Message: "TLS 握手未完成，连接未进入 HTTP 请求处理", CauseCode: servicelog.UnclassifiedCauseCode}
	}
}
