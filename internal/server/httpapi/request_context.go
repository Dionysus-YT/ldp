package httpapi

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"time"

	"ldp/internal/servicelog"
)

type requestIDResponseWriter struct {
	http.ResponseWriter
	value     string
	status    int
	code      string
	message   safeErrorMessage
	retryable bool
	cause     error
	writeErr  error
}

// WriteHeader 保留最终 HTTP 状态，同时将原有写入交给底层响应。
func (w *requestIDResponseWriter) WriteHeader(status int) {
	if w.status == 0 && (status >= 200 || status == http.StatusSwitchingProtocols) {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

// Write 记录隐式的 200，保持底层的内容类型推断和写入语义。
func (w *requestIDResponseWriter) Write(content []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(content)
	if w.writeErr == nil {
		w.writeErr = err
		if err == nil && n != len(content) {
			w.writeErr = io.ErrShortWrite
		}
	}
	return n, err
}

// RequestID 返回入口已经生成的请求标识，使同一 HTTP 请求的响应、审计和幂等记录可以稳定关联。
func (w *requestIDResponseWriter) RequestID() string {
	return w.value
}

// Unwrap 保留底层 ResponseWriter，避免请求标识包装破坏标准库对底层响应能力的识别。
func (w *requestIDResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// decodeBrowserJSON 统一约束非草稿写请求的体积和字段集合。
func decodeBrowserJSON(w http.ResponseWriter, r *http.Request, target any) bool {
	if err := decodeRequestJSON(w, r, target, 1<<20); err != nil {
		writeDependencyError(w, http.StatusBadRequest, "REQUEST_INVALID", "请求字段无效", false, err)
		return false
	}
	return true
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	})
}

// withRequestID 在认证、解析或写入前生成唯一请求标识。
// 系统熵源不可用时必须停止请求，不能以固定值、时间戳或计数器继续写入审计事实。
func withRequestID(generate func() (string, error), logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		ctx := servicelog.Context(r.Context(), logger)
		value, err := generate()
		if err != nil {
			writeRequestIDUnavailable(w)
			cause := servicelog.Diagnose(err, servicelog.Cause{}).ForOperation("REQUEST_ID_UNAVAILABLE", "请求标识生成失败")
			servicelog.Event(ctx, slog.LevelError, "http", "http.request_failed", cause.Message,
				append(cause.Fields(err), slog.Int("status_code", http.StatusServiceUnavailable))...)
			return
		}
		ctx = servicelog.With(ctx, slog.String("request_id", value))
		request := r.WithContext(ctx)
		response := &requestIDResponseWriter{ResponseWriter: w, value: value}
		defer recordHTTPPanic(request, response, started)
		next.ServeHTTP(response, request)
		recordHTTPResult(request, response, time.Since(started))
	})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		if response, ok := w.(*requestIDResponseWriter); ok && response.writeErr == nil {
			response.writeErr = servicelog.WithCause(err, "HTTP_RESPONSE_ENCODE_FAILED", "服务端未能编码 JSON 响应")
		}
	}
}

type fieldErrorResponse struct {
	Field   string `json:"field"`
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
}

// safeErrorMessage 仅接收服务端定义的固定诊断，禁止传入请求值、响应正文和 err.Error()。
type safeErrorMessage string

func setHTTPFailure(w http.ResponseWriter, code string, message safeErrorMessage, retryable bool, cause error) {
	if response, ok := w.(*requestIDResponseWriter); ok {
		response.code, response.message, response.retryable, response.cause = code, message, retryable, cause
	}
}

// writeErrorWithFields 统一保持错误信封结构，并只返回可安全关联到表单字段的校验信息。
func writeErrorWithFields(w http.ResponseWriter, status int, code string, message safeErrorMessage, retryable bool, fieldErrors []fieldErrorResponse) {
	setHTTPFailure(w, code, message, retryable, nil)
	if fieldErrors == nil {
		fieldErrors = []fieldErrorResponse{}
	}
	writeJSON(w, status, map[string]any{
		"requestId":   requestID(w),
		"code":        code,
		"message":     message,
		"retryable":   retryable,
		"fieldErrors": fieldErrors,
		"safeDetails": map[string]any{},
	})
}

func writeError(w http.ResponseWriter, status int, code string, message safeErrorMessage, retryable bool) {
	writeErrorWithFields(w, status, code, message, retryable, nil)
}

// writeDependencyError 仅在本机日志中补充依赖错误的分类，API 错误信封维持既有投影。
func writeDependencyError(w http.ResponseWriter, status int, code string, message safeErrorMessage, retryable bool, cause error) {
	writeError(w, status, code, message, retryable)
	if response, ok := w.(*requestIDResponseWriter); ok {
		response.cause = cause
	}
}

// writeRequestIDUnavailable 是请求尚未进入业务边界时的失败关闭响应。
// 此时没有可安全复用的 UUID，因此明确省略 requestId，调用方只能重试整个请求。
func writeRequestIDUnavailable(w http.ResponseWriter) {
	writeJSON(w, http.StatusServiceUnavailable, map[string]any{
		"code":        "REQUEST_ID_UNAVAILABLE",
		"message":     "服务暂时不可用",
		"retryable":   true,
		"fieldErrors": []fieldErrorResponse{},
		"safeDetails": map[string]any{},
	})
}

// writeDataSourceNameUnavailable 只指出可修正的输入字段，不透露冲突记录是否存在、已归档或不可见。
func writeDataSourceNameUnavailable(w http.ResponseWriter) {
	writeErrorWithFields(w, http.StatusUnprocessableEntity, "DATA_SOURCE_NAME_UNAVAILABLE", "数据源名称不可用，请更换后重试", false, []fieldErrorResponse{{
		Field: "displayName", Code: "DATA_SOURCE_NAME_UNAVAILABLE", Message: "数据源名称不可用，请更换后重试",
	}})
}

// writeExecutionNodeNameUnavailable 只定位可修正的名称字段，不泄露冲突节点是否存在、归档或不可见。
func writeExecutionNodeNameUnavailable(w http.ResponseWriter) {
	writeErrorWithFields(w, http.StatusUnprocessableEntity, "EXECUTION_NODE_NAME_UNAVAILABLE", "执行节点名称不可用，请更换后重试", false, []fieldErrorResponse{{
		Field: "displayName", Code: "EXECUTION_NODE_NAME_UNAVAILABLE", Message: "执行节点名称不可用，请更换后重试",
	}})
}

func requestID(w http.ResponseWriter) string {
	if carrier, ok := w.(interface{ RequestID() string }); ok {
		return carrier.RequestID()
	}
	return ""
}
