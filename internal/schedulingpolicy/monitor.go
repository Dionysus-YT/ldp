package schedulingpolicy

import (
	"context"
	"log/slog"
	"time"

	"ob-data-orch/internal/servicelog"
)

// TimeoutReconciler 仅提供标记超时核对的固定能力，不启动或终止进程。
type TimeoutReconciler interface {
	ReconcileSchedulingTimeouts(context.Context, time.Time, time.Duration) (int, error)
}

// RunMonitor 使用固定控制面扫描周期，不把平台领取检查设置用于续租或后台安全核对。
func RunMonitor(ctx context.Context, reconciler TimeoutReconciler, baseline time.Duration, onError func(error)) {
	if reconciler == nil || ctx.Err() != nil {
		return
	}
	var failures servicelog.FailureSeries
	check := func() {
		checkContext, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		_, err := reconciler.ReconcileSchedulingTimeouts(checkContext, time.Now().UTC(), baseline)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			cause := servicelog.Diagnose(err, servicelog.Cause{Code: "SCHEDULING_RECONCILIATION_TRANSACTION_FAILED", Message: "待核对标记提交未确认"})
			failures.Fail(ctx, slog.LevelWarn, "scheduler", "scheduler.reconciliation_deferred", "调度超时核对失败，"+cause.Message+"，待重试",
				time.Now(), append(cause.Fields(err), slog.Bool("retryable", true))...)
			if onError != nil {
				onError(err)
			}
		} else {
			failures.Recover(ctx, "scheduler", "scheduler.reconciliation_recovered", "调度超时核对已恢复", time.Now())
		}
	}
	check()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			check()
		}
	}
}
