package logstream

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"ob-data-orch/internal/servicelog"
)

func Test普通日志保留配置失败关闭(t *testing.T) {
	for _, value := range []int{0, 7, 30, 365} {
		days, err := RetentionDays(value)
		if err != nil || days < 7 || days > 365 {
			t.Fatalf("有效配置 %d=%d err=%v", value, days, err)
		}
	}
	for _, value := range []int{-1, 1, 6, 366, 10000} {
		if _, err := RetentionDays(value); err == nil {
			t.Fatalf("非法保留天数被接受：%d", value)
		}
	}
}

type failedRetentionPolicy struct{}

func (failedRetentionPolicy) WithPolicy(context.Context, func(int) error) error {
	return servicelog.WithCause(errors.New("synthetic-private-retention"), "LOG_RETENTION_COMPLETION_UNCONFIRMED", "日志段文件不存在，清理账本未确认完成")
}

func Test保留清理区分文件已删和账本未完成(t *testing.T) {
	var output bytes.Buffer
	ctx := servicelog.Context(context.Background(), servicelog.New(&output, "ldp_server", slog.LevelInfo))
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	new(PersistentStore).RunRetention(ctx, failedRetentionPolicy{}, func(error) { cancel() })
	if line := output.String(); !strings.Contains(line, "日志段文件不存在，清理账本未确认完成，待重试 |") ||
		!strings.Contains(line, "error_code=LOG_RETENTION_COMPLETION_UNCONFIRMED retryable=true") || strings.Contains(line, "synthetic-") {
		t.Fatalf("日志清理诊断错误\n%s", line)
	}
}
