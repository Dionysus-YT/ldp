package agentexecution

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"ob-data-orch/internal/agentexec"
	"ob-data-orch/internal/agentlogqueue"
	"ob-data-orch/internal/agentwire"
	"ob-data-orch/internal/servicelog"
)

func executionQueueError(err error, code, message string) error {
	cause := servicelog.ClassifiedCause(agentlogqueue.WithFailure(err, code, message))
	return cause.Wrap(ErrExecutionRejected)
}

func executionLeaseRejection(grant agentwire.ExecutionGrant, taskType string, now time.Time) servicelog.Cause {
	switch {
	case !validGrant(grant):
		return servicelog.Cause{Code: "EXECUTION_GRANT_INVALID", Message: "执行租约完整性或绑定校验失败，工具未启动"}
	case !now.Before(grant.ExpiresAt):
		return servicelog.Cause{Code: "EXECUTION_LEASE_EXPIRED", Message: "执行租约过期，工具未启动"}
	case executionTaskType(taskType) != executionTaskType(grant.TaskType):
		return servicelog.Cause{Code: "EXECUTION_TASK_TYPE_MISMATCH", Message: "任务类型与领取能力不匹配，工具未启动"}
	default:
		return servicelog.Cause{}
	}
}

var startFailureByStage = map[string]servicelog.Cause{
	"argument_validation":            {Code: "EXECUTION_ARGUMENT_DIGEST_FAILED", Message: "任务参数摘要计算失败"},
	"path_validation":                {Code: "EXECUTION_PATH_VALIDATION_FAILED", Message: "任务输入、输出或辅助路径校验失败"},
	"workspace_create":               {Code: "EXECUTION_WORKSPACE_CREATE_FAILED", Message: "私有执行工作区创建失败"},
	"secret_resolution":              {Code: "EXECUTION_SECRET_RESOLUTION_UNCONFIRMED", Message: "执行凭据槽位解析未确认"},
	"secret_slot_validation":         {Code: "EXECUTION_SECRET_SLOT_INVALID", Message: "凭据槽位与任务参数或类型不匹配"},
	"security_material_generate":     {Code: "EXECUTION_SECURITY_MATERIAL_INVALID", Message: "任务安全材料生成失败"},
	"security_material_write":        {Code: "EXECUTION_SECURITY_MATERIAL_WRITE_FAILED", Message: "任务安全材料写入未确认"},
	"storage_configuration_generate": {Code: "EXECUTION_STORAGE_CONFIGURATION_INVALID", Message: "对象存储工具配置生成失败"},
	"storage_configuration_write":    {Code: "EXECUTION_STORAGE_CONFIGURATION_WRITE_FAILED", Message: "对象存储配置写入未确认"},
	"java_validation":                {Code: "EXECUTION_JAVA_DIGEST_FAILED", Message: "Java 程序摘要校验失败"},
	"log_redaction":                  {Code: "EXECUTION_LOG_POLICY_REJECTED", Message: "任务日志脱敏策略生成失败"},
	"import_input_recheck":           {Code: "IMPORT_INPUT_RECHECK_FAILED", Message: "普通导入输入文件或辅助路径复核失败"},
	"direct_load_input_recheck":      {Code: "DIRECT_LOAD_INPUT_RECHECK_FAILED", Message: "旁路导入输入文件或辅助路径复核失败"},
	"lease_expired":                  {Code: "EXECUTION_LEASE_EXPIRED", Message: "工具启动前执行租约过期"},
	"runtime_launch_validation":      {Code: "EXECUTION_LAUNCH_VALIDATION_FAILED", Message: "Java 直接启动校验失败"},
	"process_start":                  {Code: "EXECUTION_PROCESS_START_FAILED", Message: "工具进程启动失败"},
}

func recordExecutionStartFailure(ctx context.Context, stage string, err error) {
	base := startFailureByStage[stage]
	diagnostic := agentwire.OperationDiagnostic(base.Code, base.Message, err)
	fields := append(diagnostic.Fields(), slog.String("stage", stage), slog.Int64("event_seq", 3))
	level := slog.LevelWarn
	if stage == "process_start" {
		level = slog.LevelError
	}
	servicelog.Event(ctx, level, "execution", "execution.start_rejected", diagnostic.Message+"，启动中止", fields...)
}

func recordExecutionProtocolFailure(ctx context.Context, stage string, err error) {
	if ctx.Err() == nil {
		reason := agentwire.DescribeFailure(err)
		operation := "执行事件回执未确认"
		switch stage {
		case "lease_ack":
			operation = "执行租约未确认，工具未启动"
		case "control_poll":
			operation = "启动前执行控制状态查询失败"
		}
		servicelog.Event(ctx, slog.LevelWarn, "execution", "execution.protocol_failed", operation+"，"+reason.Message,
			append(reason.Fields(), slog.String("stage", stage))...)
	}
}

func recordProcessExit(ctx context.Context, exited bool, exitCode int, waitErr error, cancelled, treeObserved bool, duration time.Duration) {
	fields := []slog.Attr{slog.Int64("duration_ms", duration.Milliseconds())}
	if !exited {
		cause := servicelog.Diagnose(waitErr, servicelog.Cause{Code: "PROCESS_EXIT_UNCONFIRMED", Message: "工具进程退出未确认"})
		servicelog.Event(ctx, slog.LevelError, "execution", "execution.exit_unverified", cause.Message+"，执行待核对",
			append(fields, cause.Fields(waitErr)...)...)
		return
	}
	fields = append(fields, slog.Int("exit_code", exitCode))
	level, message := slog.LevelInfo, "工具进程退出"
	switch {
	case cancelled && treeObserved:
		message = "进程树终止请求已受理，工具主进程退出"
	case cancelled:
		level, message = slog.LevelWarn, "工具主进程退出，进程树终止未确认"
		fields = append(fields, slog.String("error_code", "CANCEL_TREE_UNCONFIRMED"))
	case ctx.Err() != nil:
		message = "Agent 停止期间工具主进程退出"
	case exitCode != 0:
		level, message = slog.LevelError, "工具进程退出码非零"
		fields = append(fields, slog.String("error_code", "TOOL_EXIT_NONZERO"))
		if errors.Is(waitErr, agentexec.ErrDirectJavaOutputFailed) {
			cause := servicelog.Diagnose(waitErr, servicelog.Cause{Code: "TOOL_OUTPUT_COLLECTION_FAILED", Message: "工具输出未完整采集"})
			message += "，" + cause.Message
			fields = append(fields, slog.String("cause_code", cause.ReasonCode()))
			fields = append(fields, cause.EvidenceFields(waitErr)...)
		}
	case errors.Is(waitErr, agentexec.ErrDirectJavaOutputFailed):
		cause := servicelog.Diagnose(waitErr, servicelog.Cause{Code: "TOOL_OUTPUT_COLLECTION_FAILED", Message: "工具输出未完整采集"})
		level, message = slog.LevelError, "工具进程退出，"+cause.Message
		fields = append(fields, cause.Fields(waitErr)...)
	case waitErr != nil:
		cause := servicelog.Diagnose(waitErr, servicelog.Cause{}).ForOperation("TOOL_EVIDENCE_FAILED", "工具进程退出，证据收尾失败")
		level, message = slog.LevelError, cause.Message
		fields = append(fields, cause.Fields(waitErr)...)
	}
	servicelog.Event(ctx, level, "execution", "execution.process_exited", message, fields...)
}

func recordUnverifiedToolEvidence(ctx context.Context, logs *logUploader, complete bool, terminal servicelog.Cause) {
	switch {
	case complete:
		recordUnverifiedResult(ctx, terminal)
	case logs.collected():
		recordUnverifiedResult(ctx, servicelog.Cause{Code: "LOG_UPLOAD_UNCONFIRMED", Message: "本地日志采集完整，上传未全部确认"})
	default:
		recordUnverifiedResult(ctx, servicelog.Cause{Code: "LOG_COLLECTION_INCOMPLETE", Message: "任务日志采集证据不完整"})
	}
}

func recordUnverifiedResult(ctx context.Context, cause servicelog.Cause) {
	if ctx.Err() == nil {
		servicelog.Event(ctx, slog.LevelError, "execution", "execution.result_unverified", cause.Message,
			append([]slog.Attr{slog.String("stage", "result_validation")}, cause.Fields(nil)...)...)
	}
}
