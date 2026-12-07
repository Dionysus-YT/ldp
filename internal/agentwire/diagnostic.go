package agentwire

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"ob-data-orch/internal/logstream"
	"ob-data-orch/internal/servicelog"
)

// ErrControlPlaneTimeout 保留网络超时分类，仍匹配控制面暂时不可用的既有重试语义。
var ErrControlPlaneTimeout = fmt.Errorf("控制面请求超时: %w", ErrControlPlaneUnavailable)

// Diagnostic 只携带机器通道的固定诊断、HTTP 状态及已核验的补传位置。
type Diagnostic struct {
	servicelog.Cause
	StatusCode  int
	ExpectedSeq int64
}

// Fields 返回运行日志允许使用的诊断字段。
func (d Diagnostic) Fields() []slog.Attr {
	fields := d.Cause.Fields(nil)
	if d.StatusCode != 0 {
		fields = append(fields, slog.Int("status_code", d.StatusCode))
	}
	if d.ExpectedSeq > 0 {
		fields = append(fields, slog.Int64("expected_seq", d.ExpectedSeq))
	}
	return fields
}

type diagnosticError struct {
	diagnostic Diagnostic
	original   error
}

func (f diagnosticError) Error() string { return f.diagnostic.Message }
func (f diagnosticError) Unwrap() error { return f.original }

// OperationFailure 区分失败操作与下层原因，同时保留调用方原先判断的错误类别。
func OperationFailure(original error, code, message string, err error) error {
	return diagnosticError{diagnostic: OperationDiagnostic(code, message, err), original: original}
}

// OperationDiagnostic 组合具体操作及安全的底层原因。
func OperationDiagnostic(code, message string, err error) Diagnostic {
	if err == nil {
		return Diagnostic{Cause: servicelog.Cause{Code: code, Message: message}}
	}
	reason := DescribeFailure(err)
	if reason.Code == "AGENT_OPERATION_FAILED" {
		reason.Message = ""
	}
	reason.Cause = reason.ForOperation(code, message)
	return reason
}

// DescribeFailure 根据可验证的信号给出原因，忽略外部错误和响应正文。
func DescribeFailure(err error) Diagnostic {
	var failure diagnosticError
	if errors.As(err, &failure) {
		return failure.diagnostic
	}
	cause := servicelog.Diagnose(err, servicelog.Cause{})
	if cause.Code != "" {
		return Diagnostic{Cause: cause}
	}
	code, message := "AGENT_OPERATION_FAILED", "Agent 操作中止，回执未确认"
	switch {
	case errors.Is(err, context.Canceled):
		code, message = "OPERATION_CANCELLED", "操作已取消"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, ErrControlPlaneTimeout):
		code, message = "OPERATION_TIMEOUT", "请求超时"
	case errors.Is(err, ErrControlPlaneUnavailable):
		code, message = "CONTROL_PLANE_UNAVAILABLE", "控制面响应不可用"
	case errors.Is(err, ErrAgentAuthenticationDenied):
		code, message = "AGENT_AUTHENTICATION_DENIED", "控制面拒绝 Agent 机器认证"
	case errors.Is(err, ErrProtocolRejected):
		code, message = "AGENT_PROTOCOL_REJECTED", "机器协议校验失败"
	case errors.Is(err, ErrEnrollmentPending):
		code, message = "AGENT_ENROLLMENT_PENDING", "Agent 关联尚未完成"
	case errors.Is(err, ErrEnrollmentRejected):
		code, message = "AGENT_ENROLLMENT_REJECTED", "控制面拒绝 Agent 关联"
	case errors.Is(err, ErrIdentityUnavailable):
		code, message = "AGENT_IDENTITY_UNAVAILABLE", "Agent 机器身份不可用"
	}
	cause.Code, cause.Message = code, message
	if code != "AGENT_OPERATION_FAILED" {
		cause.CauseCode = ""
	}
	return Diagnostic{Cause: cause}
}

// DiagnosticCode 返回同一诊断的稳定分类。
func DiagnosticCode(err error) string { return DescribeFailure(err).Code }

func controlPlaneResponseFailure(status int, content []byte) error {
	return httpResponseFailure(ErrControlPlaneUnavailable, status, content)
}

func httpResponseFailure(original error, status int, content []byte) error {
	code, detail := "CONTROL_PLANE_HTTP_UNEXPECTED", "响应状态不符合该操作的协议约定"
	switch {
	case status == http.StatusBadRequest || status == http.StatusUnprocessableEntity:
		code, detail = "CONTROL_PLANE_HTTP_REQUEST_REJECTED", "控制面拒绝请求参数或协议内容"
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		code, detail = "CONTROL_PLANE_HTTP_ACCESS_DENIED", "控制面拒绝机器认证或操作权限"
	case status == http.StatusNotFound:
		code, detail = "CONTROL_PLANE_HTTP_NOT_FOUND", "机器协议路由或请求对象不可用"
	case status == http.StatusConflict:
		code, detail = "CONTROL_PLANE_HTTP_CONFLICT", "请求与控制面现有状态冲突"
	case status == http.StatusTooManyRequests:
		code, detail = "CONTROL_PLANE_HTTP_RATE_LIMITED", "控制面限制了请求频率"
	case status >= http.StatusInternalServerError:
		code, detail = "CONTROL_PLANE_HTTP_ERROR", ""
	case status >= 300 && status < 400:
		code, detail = "CONTROL_PLANE_HTTP_REDIRECT", "机器协议不跟随重定向"
	}
	diagnostic := Diagnostic{StatusCode: status}
	if status >= 400 {
		if code == "CONTROL_PLANE_HTTP_ERROR" || code == "CONTROL_PLANE_HTTP_UNEXPECTED" {
			diagnostic.CauseCode = servicelog.UnclassifiedCauseCode
		}
		var reply struct {
			Code             string
			Decision         logstream.BatchDecision
			ExpectedSequence int64
		}
		if json.Unmarshal(content, &reply) == nil {
			if known := safeServerRejections[reply.Code]; known != "" {
				diagnostic.CauseCode, detail = reply.Code, known
			} else if status == http.StatusConflict && reply.Decision == logstream.BatchNeedGap && reply.ExpectedSequence > 0 {
				diagnostic.CauseCode, diagnostic.ExpectedSeq = "LOG_PREDECESSOR_REQUIRED", reply.ExpectedSequence
				detail = "前序日志尚未补齐，控制面未接受当前条目"
			} else if reply.Code != "" {
				diagnostic.CauseCode = servicelog.UnclassifiedCauseCode
			}
		}
	}
	message := fmt.Sprintf("控制面返回 HTTP %d", status)
	if detail != "" {
		message += "，" + detail
	}
	diagnostic.Code, diagnostic.Message = code, message
	return diagnosticError{original: original, diagnostic: diagnostic}
}

func rejectedHTTPResponse(status int, content []byte) error {
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return httpResponseFailure(ErrAgentAuthenticationDenied, status, content)
	}
	return httpResponseFailure(ErrProtocolRejected, status, content)
}

// 机器响应只采纳约定的枚举，忽略正文里的自由文本与任何未认识的代码。
var safeServerRejections = map[string]string{
	"AGENT_AUTHENTICATION_FAILED":          "控制面拒绝 Agent 机器认证",
	"AGENT_REQUEST_INVALID":                "控制面拒绝机器请求的字段或绑定",
	"AGENT_HEARTBEAT_CONFLICT":             "心跳与先前请求冲突",
	"EXECUTION_REQUEST_CONFLICT":           "执行请求与此前请求冲突",
	"EXECUTION_LEASE_REJECTED":             "执行租约或事件顺序未通过控制面校验",
	"EXECUTION_CLAIM_REJECTED":             "当前任务不满足控制面领取条件",
	"PRECHECK_REQUEST_CONFLICT":            "预检查请求与此前请求冲突",
	"PRECHECK_LEASE_EXPIRED":               "预检查租约已到期",
	"PRECHECK_LEASE_REJECTED":              "控制面未接受预检查租约",
	"CONNECTION_TEST_REQUEST_CONFLICT":     "连接测试请求与此前请求冲突",
	"CONNECTION_TEST_LEASE_EXPIRED":        "连接测试租约已到期",
	"CONNECTION_TEST_LEASE_REJECTED":       "控制面未接受连接测试租约",
	"LOG_BATCH_REJECTED":                   "控制面未接受日志批次",
	"LOG_GAP_REJECTED":                     "控制面未接受日志缺口",
	"NORMAL_IMPORT_EXECUTION_GATED":        "控制面未启用普通导入执行",
	"DIRECT_LOAD_EXECUTION_GATED":          "控制面未启用旁路导入执行",
	"EXECUTION_PROTOCOL_UNAVAILABLE":       "控制面未能完成执行协议操作",
	"PRECHECK_PROTOCOL_UNAVAILABLE":        "控制面未能完成预检查协议操作",
	"CONNECTION_TEST_PROTOCOL_UNAVAILABLE": "控制面未能完成连接测试协议操作",
}
