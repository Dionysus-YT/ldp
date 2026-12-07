package servicelog

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"ob-data-orch/internal/identifier"
)

// LevelEnv 是两端部署时读取的最低运行日志级别。
const LevelEnv = "OB_DATA_ORCH_LOG_LEVEL"

// Level 使用 INFO 作为缺省级别，非法配置由启动入口明确报告。
func Level(value string) (slog.Level, error) {
	switch strings.ToUpper(strings.TrimSpace(value)) {
	case "DEBUG":
		return slog.LevelDebug, nil
	case "", "INFO":
		return slog.LevelInfo, nil
	case "WARN":
		return slog.LevelWarn, nil
	case "ERROR":
		return slog.LevelError, nil
	default:
		return slog.LevelInfo, errors.New("运行日志级别配置无效")
	}
}

// New 将固定消息和白名单字段渲染为单行 UTF-8 运行日志。
func New(output io.Writer, service string, minimum slog.Level) *slog.Logger {
	return slog.New(&handler{sink: &sink{output: output}, service: service, minimum: minimum})
}

type sink struct {
	mu     sync.Mutex
	output io.Writer
}

type handler struct {
	sink    *sink
	service string
	minimum slog.Level
	attrs   []slog.Attr
	grouped bool
}

func (h *handler) Enabled(_ context.Context, level slog.Level) bool { return level >= h.minimum }

func (h *handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	copy := *h
	if !h.grouped {
		copy.attrs = append(append([]slog.Attr(nil), h.attrs...), attrs...)
	}
	return &copy
}

func (h *handler) WithGroup(name string) slog.Handler {
	copy := *h
	copy.grouped = copy.grouped || name != ""
	return &copy
}

func (h *handler) Handle(_ context.Context, record slog.Record) error {
	type field struct{ key, value string }
	component, event := "", ""
	fields := make([]field, 0, len(h.attrs)+record.NumAttrs())
	positions := make(map[string]int, cap(fields))
	add := func(attr slog.Attr) bool {
		switch attr.Key {
		case "component":
			component = attr.Value.String()
		case "event":
			event = attr.Value.String()
		default:
			if value := fieldValue(attr); value != "" {
				if i, exists := positions[attr.Key]; exists {
					fields[i].value = value
				} else {
					positions[attr.Key] = len(fields)
					fields = append(fields, field{attr.Key, value})
				}
			}
		}
		return true
	}
	for _, attr := range h.attrs {
		add(attr)
	}
	if !h.grouped {
		record.Attrs(add)
	}
	// 只有显式登记事件的调用可以输出消息，通用 slog 消息不会进入运行日志。
	if !token(component, "abcdefghijklmnopqrstuvwxyz0123456789_") || !token(event, "abcdefghijklmnopqrstuvwxyz0123456789_.") {
		return nil
	}
	var line strings.Builder
	line.WriteString(record.Time.UTC().Format("2006-01-02T15:04:05.000Z"))
	line.WriteByte(' ')
	level := record.Level.String()
	line.WriteString(level)
	if len(level) < 5 {
		line.WriteByte(' ')
	}
	line.WriteString(" [")
	line.WriteString(h.service)
	line.WriteByte('/')
	line.WriteString(component)
	line.WriteString("] ")
	line.WriteString(escapeMessage(record.Message))
	line.WriteString(" | event=")
	line.WriteString(event)
	for _, field := range fields {
		line.WriteByte(' ')
		line.WriteString(field.key)
		line.WriteByte('=')
		line.WriteString(field.value)
	}
	line.WriteString(" schema_version=1\n")
	h.sink.mu.Lock()
	defer h.sink.mu.Unlock()
	written, err := io.WriteString(h.sink.output, line.String())
	if err == nil && written != line.Len() {
		return io.ErrShortWrite
	}
	return err
}

func escapeMessage(value string) string {
	var escaped strings.Builder
	for _, char := range value {
		switch {
		case char == '|':
			escaped.WriteString("\\u007c")
		case unicode.IsControl(char) || char == '\u2028' || char == '\u2029':
			quoted := strconv.QuoteRuneToASCII(char)
			escaped.WriteString(quoted[1 : len(quoted)-1])
		default:
			escaped.WriteRune(char)
		}
	}
	return escaped.String()
}

// 字段名单和类型在输出端再次约束，拒绝任意对象、错误原文和未验证的标识。
func fieldValue(attr slog.Attr) string {
	value := attr.Value
	switch attr.Key {
	case "request_id", "agent_request_id", "task_id", "execution_id", "agent_id", "node_id", "boot_id", "stream_id", "precheck_id", "connection_test_id", "environment_check_id":
		if value.Kind() == slog.KindString && identifier.IsCanonicalUUIDV4(value.String()) {
			return value.String()
		}
	case "error_code", "cause_code", "state", "previous_state", "event_type", "source_kind", "task_type", "tool", "check":
		if value.Kind() == slog.KindString && token(value.String(), "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_") {
			return value.String()
		}
	case "stage", "category":
		if value.Kind() == slog.KindString && token(value.String(), "abcdefghijklmnopqrstuvwxyz0123456789_") {
			return value.String()
		}
	case "version", "commit":
		if value.Kind() == slog.KindString && token(value.String(), "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789.-_+") {
			return value.String()
		}
	case "configuration_digest", "previous_configuration_digest":
		if value.Kind() == slog.KindString && len(value.String()) == 64 && token(value.String(), "0123456789abcdef") {
			return value.String()
		}
	case "configuration_revision", "previous_configuration_revision", "data_root_index":
		if value.Kind() == slog.KindInt64 && value.Int64() > 0 {
			return strconv.FormatInt(value.Int64(), 10)
		}
	case "target_platform":
		switch value.String() {
		case "windows-x86_64", "linux-x86_64", "linux-aarch64":
			return value.String()
		}
	case "method":
		if value.Kind() == slog.KindString && token(value.String(), "ABCDEFGHIJKLMNOPQRSTUVWXYZ") {
			return value.String()
		}
	case "route":
		if value.Kind() == slog.KindString && token(value.String(), "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-/{}:.") {
			return value.String()
		}
	case "listen_address":
		if value.Kind() == slog.KindString {
			host, port, err := net.SplitHostPort(value.String())
			if err == nil && (host == "" || net.ParseIP(host) != nil) && token(port, "0123456789") {
				return value.String()
			}
		}
	case "lease_epoch", "event_seq", "source_epoch", "first_seq", "last_seq", "expected_seq", "duration_ms", "exit_code", "status_code", "failure_count", "batch_count", "system_error_code", "sqlite_result_code":
		if value.Kind() == slog.KindInt64 {
			return strconv.FormatInt(value.Int64(), 10)
		}
	case "retryable", "real_execution_enabled", "normal_import_enabled", "direct_load_enabled", "replayed", "reconciliation_required", "server_commit_observed":
		if value.Kind() == slog.KindBool {
			return strconv.FormatBool(value.Bool())
		}
	}
	return ""
}

func token(value, alphabet string) bool {
	return len(value) > 0 && len(value) <= 128 && strings.IndexFunc(value, func(char rune) bool {
		return !strings.ContainsRune(alphabet, char)
	}) < 0
}

type contextKey struct{}

// Context 为本次服务运行或请求绑定日志记录器。
func Context(ctx context.Context, logger *slog.Logger) context.Context {
	if logger == nil {
		return ctx
	}
	return context.WithValue(ctx, contextKey{}, logger)
}

// Logger 返回当前运行或请求绑定的日志记录器。
func Logger(ctx context.Context) *slog.Logger {
	logger, _ := ctx.Value(contextKey{}).(*slog.Logger)
	return logger
}

// With 为后续记录附加已经确定的请求或执行关联字段。
func With(ctx context.Context, attrs ...any) context.Context {
	if logger := Logger(ctx); logger != nil {
		return Context(ctx, logger.With(attrs...))
	}
	return ctx
}

// Event 记录已发生的固定事件。调用点使用固定消息和经过分类的字段。
func Event(ctx context.Context, level slog.Level, component, event, message string, attrs ...slog.Attr) {
	if logger := Logger(ctx); logger != nil && logger.Enabled(ctx, level) {
		fields := make([]slog.Attr, 0, len(attrs)+2)
		fields = append(fields, slog.String("component", component), slog.String("event", event))
		logger.LogAttrs(ctx, level, message, append(fields, attrs...)...)
	}
}

// FailureSeries 汇总同一循环的连续失败，只在首次、间隔到期或恢复时产生记录。
// 由拥有该循环的单个 goroutine 使用。
type FailureSeries struct {
	started  time.Time
	reported time.Time
	count    int
	last     failureIdentity
}

type failureIdentity struct {
	event, message, code, cause, stage string
	status, systemError, sqliteResult  int64
}

// Fail 立即记录首次失败或原因变化，其余同类失败合并。调用方仅在确有后续重试时提供 retryable。
func (s *FailureSeries) Fail(ctx context.Context, level slog.Level, component, event, message string, now time.Time, attrs ...slog.Attr) {
	// 消息由调用点按操作与原因生成，不含每次重试的标识或计数。
	current := failureIdentity{event: event, message: message}
	for _, attr := range attrs {
		switch attr.Key {
		case "error_code":
			current.code = attr.Value.String()
		case "cause_code":
			current.cause = attr.Value.String()
		case "stage":
			current.stage = attr.Value.String()
		case "status_code":
			if attr.Value.Kind() == slog.KindInt64 {
				current.status = attr.Value.Int64()
			}
		case "system_error_code":
			if attr.Value.Kind() == slog.KindInt64 {
				current.systemError = attr.Value.Int64()
			}
		case "sqlite_result_code":
			if attr.Value.Kind() == slog.KindInt64 {
				current.sqliteResult = attr.Value.Int64()
			}
		}
	}
	s.count++
	if s.started.IsZero() {
		s.started = now
	} else if current == s.last && now.Sub(s.reported) < 5*time.Minute {
		return
	}
	s.reported = now
	s.last = current
	Event(ctx, level, component, event, message, append(attrs, slog.Int("failure_count", s.count), slog.Int64("duration_ms", now.Sub(s.started).Milliseconds()))...)
}

// Recover 在确有此前失败时记录恢复，并清除该故障周期。
func (s *FailureSeries) Recover(ctx context.Context, component, event, message string, now time.Time, attrs ...slog.Attr) {
	if s.started.IsZero() {
		return
	}
	Event(ctx, slog.LevelInfo, component, event, message, append(attrs, slog.Int("failure_count", s.count), slog.Int64("duration_ms", now.Sub(s.started).Milliseconds()))...)
	*s = FailureSeries{}
}
