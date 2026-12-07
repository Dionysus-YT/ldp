package servicelog

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

func Test运行日志保留单行边界和安全字段(t *testing.T) {
	var output bytes.Buffer
	logger := New(&output, "ldp_agent", slog.LevelInfo)
	observed := time.Date(2026, 11, 6, 10, 1, 4, 247000000, time.FixedZone("fixture", 8*60*60))
	record := slog.NewRecord(observed, slog.LevelError, "进程退出\r\n伪造 | 字段", 0)
	record.AddAttrs(slog.String("component", "execution"), slog.String("event", "execution.process_exited"),
		slog.String("execution_id", "70000000-0000-4000-8000-000000000001"),
		slog.String("agent_request_id", "synthetic-untrusted-value"),
		slog.Any("error", errors.New("synthetic-credential")), slog.String("headers", "synthetic-token"),
		slog.Int("exit_code", 1), slog.String("error_code", "TOOL_EXIT_NONZERO"))
	if err := logger.Handler().Handle(context.Background(), record); err != nil {
		t.Fatal(err)
	}
	want := "2026-11-06T02:01:04.247Z ERROR [ldp_agent/execution] 进程退出\\r\\n伪造 \\u007c 字段 | event=execution.process_exited execution_id=70000000-0000-4000-8000-000000000001 exit_code=1 error_code=TOOL_EXIT_NONZERO schema_version=1\n"
	if output.String() != want {
		t.Fatalf("日志格式或白名单不符\n实际 %q\n预期 %q", output.String(), want)
	}
	logger.Error("synthetic-free-form-secret")
	Event(Context(context.Background(), logger), slog.LevelDebug, "execution", "execution.claim_empty", "本轮没有可领取的执行")
	if output.String() != want {
		t.Fatal("默认阈值写出了调试日志或无事件自由文本")
	}
}

func Test运行配置诊断只保留摘要和正数位置(t *testing.T) {
	var output bytes.Buffer
	ctx := Context(context.Background(), New(&output, "ldp_agent", slog.LevelInfo))
	digest := strings.Repeat("a", 64)
	Event(ctx, slog.LevelWarn, "telemetry", "agent.telemetry_unavailable", "配置目录采样失败",
		slog.String("configuration_digest", digest), slog.String("previous_configuration_digest", `E:\synthetic-private-path`),
		slog.Int64("configuration_revision", 2), slog.Int64("previous_configuration_revision", -1), slog.Int("data_root_index", 1))
	line := output.String()
	if !strings.Contains(line, "configuration_digest="+digest+" configuration_revision=2 data_root_index=1") ||
		strings.Contains(line, "previous_configuration_") || strings.Contains(line, "synthetic-private-path") {
		t.Fatal("运行配置诊断字段超出安全边界或未写入")
	}
}

func Test连续故障按首次摘要和恢复记录(t *testing.T) {
	var output bytes.Buffer
	ctx := Context(context.Background(), New(&output, "ldp_server", slog.LevelInfo))
	started := time.Date(2026, 11, 6, 2, 0, 0, 0, time.UTC)
	var failures FailureSeries
	fail := func(at time.Time) {
		failures.Fail(ctx, slog.LevelWarn, "scheduler", "scheduler.reconciliation_deferred", "核对暂未完成", at,
			slog.String("error_code", "SCHEDULING_RECONCILIATION_FAILED"))
	}
	fail(started)
	fail(started.Add(time.Second))
	fail(started.Add(5 * time.Minute))
	failures.Recover(ctx, "scheduler", "scheduler.reconciliation_recovered", "核对已恢复", started.Add(6*time.Minute))
	failures.Recover(ctx, "scheduler", "scheduler.reconciliation_recovered", "核对已恢复", started.Add(7*time.Minute))
	lines := strings.Split(strings.TrimSpace(output.String()), "\n")
	if len(lines) != 3 || !strings.Contains(lines[0], "failure_count=1 duration_ms=0") ||
		!strings.Contains(lines[1], "failure_count=3 duration_ms=300000") ||
		!strings.Contains(lines[2], "event=scheduler.reconciliation_recovered failure_count=3 duration_ms=360000") {
		t.Fatalf("连续故障摘要不符\n%s", output.String())
	}
}

func Test连续故障变更错误码时立即记录(t *testing.T) {
	var output bytes.Buffer
	ctx := Context(context.Background(), New(&output, "ldp_agent", slog.LevelInfo))
	var series FailureSeries
	start := time.Now()
	for index, code := range []string{"TCP_CONNECTION_REFUSED", "TCP_CONNECTION_REFUSED", "TLS_AUTHORITY_UNTRUSTED"} {
		series.Fail(ctx, slog.LevelWarn, "heartbeat", "agent.connection_unavailable", "本轮心跳未获确认",
			start.Add(time.Duration(index)*time.Second), slog.String("error_code", code))
	}
	if line := output.String(); strings.Count(line, "\n") != 2 || !strings.Contains(line, "error_code=TLS_AUTHORITY_UNTRUSTED failure_count=3") {
		t.Fatalf("原因变化被同类故障摘要吞掉\n%s", line)
	}
}

func Test未分类监听失败保留安全上下文(t *testing.T) {
	err := &net.OpError{Op: "listen", Err: &os.SyscallError{Syscall: "bind", Err: syscall.Errno(60001)}}
	cause := ListenCause(err)
	var output bytes.Buffer
	ctx := Context(context.Background(), New(&output, "ldp_server", slog.LevelInfo))
	fields := append(cause.Fields(err), slog.String("stage", "listen"), slog.String("listen_address", "127.0.0.1:8443"))
	Event(ctx, slog.LevelError, "service", "service.listen_failed", cause.Message, fields...)
	for _, want := range []string{"TCP 监听未建立", "error_code=LISTEN_BIND_FAILED", "cause_code=UNCLASSIFIED", "system_error_code=60001", "listen_address=127.0.0.1:8443"} {
		if !strings.Contains(output.String(), want) {
			t.Fatalf("缺少安全诊断 %q\n%s", want, output.String())
		}
	}
	t.Log(output.String())
}

func Test未分类标记和系统错误码经过错误替换仍可记录(t *testing.T) {
	raw := &os.PathError{Op: "write", Path: "synthetic-private-path", Err: syscall.Errno(60002)}
	base := errors.New("固定操作错误")
	cause := Diagnose(raw, Cause{}).ForOperation("FIXTURE_WRITE_FAILED", "文件写入失败")
	err := cause.Wrap(base)
	var output bytes.Buffer
	ctx := Context(context.Background(), New(&output, "ldp_agent", slog.LevelInfo))
	cause = Diagnose(err, Cause{})
	Event(ctx, slog.LevelError, "logging", "log.write_failed", cause.Message, cause.Fields(err)...)
	if line := output.String(); !errors.Is(err, base) || errors.Is(err, raw) ||
		!strings.Contains(line, "system_error_code=60002 error_code=FIXTURE_WRITE_FAILED cause_code=UNCLASSIFIED") ||
		strings.Contains(line, "synthetic-private-path") {
		t.Fatalf("替换底层错误后诊断或安全边界不符\n%s", line)
	}
}

func Test连续未分类故障按原生错误码区分(t *testing.T) {
	var output bytes.Buffer
	ctx := Context(context.Background(), New(&output, "ldp_server", slog.LevelInfo))
	var series FailureSeries
	start := time.Now()
	for index, codes := range [][2]int{{60001, 1}, {60001, 1}, {60002, 1}, {60002, 2}, {60002, 2}} {
		cause := Cause{Code: "FIXTURE_WRITE_FAILED", CauseCode: UnclassifiedCauseCode, SQLiteResultCode: codes[1]}
		series.Fail(ctx, slog.LevelWarn, "logging", "log.write_failed", "持久化写入失败",
			start.Add(time.Duration(index)*time.Second), cause.Fields(syscall.Errno(codes[0]))...)
	}
	lines := strings.Split(strings.TrimSpace(output.String()), "\n")
	if len(lines) != 3 || !strings.Contains(lines[1], "system_error_code=60002 sqlite_result_code=1") ||
		!strings.Contains(lines[2], "system_error_code=60002 sqlite_result_code=2") {
		t.Fatalf("不同原生错误码被合并或同类错误未合并\n%s", output.String())
	}
}
