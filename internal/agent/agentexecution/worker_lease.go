package agentexecution

import (
	"context"
	"log/slog"
	"time"

	"ldp/internal/agent/agentexec"
	"ldp/internal/agent/agentwire"
	"ldp/internal/directload"
	"ldp/internal/servicelog"
)

// maintainExecutionLease 把同一租约的既有续期覆盖到进程、日志收尾和最后状态事件。
// 失败沿用下一周期重试；调用方取消后仍先回收已启动进程，Worker 返回时停止并收回续租协程。
func (w *Worker) maintainExecutionLease(ctx context.Context, grant agentwire.ExecutionGrant) func() {
	renewCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	ticks := w.leaseRenewalTicks
	var ticker *time.Ticker
	if ticks == nil {
		ticker = time.NewTicker(30 * time.Second)
		ticks = ticker.C
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if ticker != nil {
			defer ticker.Stop()
		}
		var failures servicelog.FailureSeries
		for {
			select {
			case <-renewCtx.Done():
				return
			case _, ok := <-ticks:
				if !ok || renewCtx.Err() != nil {
					return
				}
				err := w.Protocol.RenewExecutionLease(renewCtx, agentwire.ExecutionLeaseRenewal{BootID: w.BootID, ExecutionID: grant.ExecutionID, LeaseID: grant.LeaseID, LeaseEpoch: grant.LeaseEpoch, EnvelopeDigest: grant.EnvelopeDigest, SentAt: w.now()})
				if renewCtx.Err() != nil {
					return
				}
				if err != nil {
					reason := agentwire.DescribeFailure(err)
					failures.Fail(renewCtx, slog.LevelWarn, "execution", "execution.lease_renewal_deferred", "执行租约续期未确认，"+reason.Message,
						time.Now(), append(reason.Fields(), slog.Bool("retryable", true))...)
				} else {
					failures.Recover(renewCtx, "execution", "execution.lease_renewal_recovered", "执行租约续期已恢复", time.Now())
				}
			}
		}
	}()
	return func() { cancel(); <-done }
}

// executionWaitResult 区分主进程退出、取消意图和进程树终止证据。
type executionWaitResult struct {
	exited                   bool
	exitCode                 int
	err                      error
	cancelRequested          bool
	treeTerminationConfirmed bool
}

// waitWithExecutionControl 独立于租约续期，负责进程等待与取消轮询。
// 无论网络状态如何都先回收已启动进程，防止清理安全材料时破坏运行中的 Java。
func (w *Worker) waitWithExecutionControl(ctx context.Context, grant agentwire.ExecutionGrant, process *agentexec.DirectJavaProcess) executionWaitResult {
	type waitResult struct {
		exited bool
		code   int
		err    error
	}
	completed := make(chan waitResult, 1)
	go func() {
		exited, code, err := process.Wait()
		completed <- waitResult{exited: exited, code: code, err: err}
	}()
	pollTicker := time.NewTicker(2 * time.Second)
	defer pollTicker.Stop()
	cancelRequested := false
	treeTerminationConfirmed := false
	var controlFailures servicelog.FailureSeries
	for {
		select {
		case result := <-completed:
			return executionWaitResult{exited: result.exited, exitCode: result.code, err: result.err, cancelRequested: cancelRequested, treeTerminationConfirmed: treeTerminationConfirmed}
		case <-pollTicker.C:
			// 旁路服务端提交阶段的取消语义尚未核验，不能借共享轮询强杀并承诺回滚。
			if grant.TaskType == directload.TaskType {
				continue
			}
			if cancelRequested {
				continue
			}
			control, err := w.Protocol.PollExecutionControl(ctx, agentwire.ExecutionControlPoll{BootID: w.BootID, ExecutionID: grant.ExecutionID, LeaseID: grant.LeaseID, LeaseEpoch: grant.LeaseEpoch, EnvelopeDigest: grant.EnvelopeDigest, SentAt: w.now()})
			if err != nil {
				if ctx.Err() == nil {
					reason := agentwire.DescribeFailure(err)
					controlFailures.Fail(ctx, slog.LevelWarn, "execution", "execution.control_poll_deferred", "执行控制状态查询失败，"+reason.Message,
						time.Now(), append(reason.Fields(), slog.Bool("retryable", true))...)
				}
				continue
			}
			controlFailures.Recover(ctx, "execution", "execution.control_poll_recovered", "执行控制状态查询已恢复", time.Now())
			if !control.CancelRequested {
				continue
			}
			cancelRequested = true
			if err := process.Cancel(); err == nil {
				treeTerminationConfirmed = true
			} else {
				reason := servicelog.Diagnose(err, servicelog.Cause{Code: "PROCESS_TREE_CANCEL_FAILED", Message: "终止调用失败"})
				servicelog.Event(ctx, slog.LevelError, "execution", "execution.cancel_unconfirmed", "进程树终止未确认，"+reason.Message,
					reason.Fields(err)...)
			}
		case <-ctx.Done():
			// exec.CommandContext 已绑定同一上下文；仍继续等待，直到子进程已被回收。
			ctx = context.Background()
		}
	}
}
