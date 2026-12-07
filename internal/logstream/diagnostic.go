package logstream

import (
	"errors"

	"ob-data-orch/internal/servicelog"
)

// StorageCause 把本机任务日志故障和正常保留期清理区分开。
func StorageCause(err error, fallback servicelog.Cause) servicelog.Cause {
	if cause := servicelog.ClassifiedCause(err); cause.Code != "" {
		return cause
	}
	switch {
	case errors.Is(err, ErrStorageCorrupt):
		return servicelog.Cause{Code: "LOG_STORAGE_INCONSISTENT", Message: "任务日志段或持久索引不一致"}
	case errors.Is(err, ErrPolicyRejected):
		return servicelog.Cause{Code: "LOG_REDACTION_REJECTED", Message: "任务日志未通过脱敏策略校验"}
	case errors.Is(err, ErrRecordTooLarge):
		return servicelog.Cause{Code: "LOG_RECORD_TOO_LARGE", Message: "日志记录超过允许大小"}
	case errors.Is(err, ErrBatchTooLarge):
		return servicelog.Cause{Code: "LOG_BATCH_TOO_LARGE", Message: "日志批次超过允许大小"}
	case errors.Is(err, ErrInvalidInput):
		return servicelog.Cause{Code: "LOG_STORAGE_INPUT_INVALID", Message: "任务日志存储参数或索引位置无效"}
	case errors.Is(err, ErrRetentionExpired):
		return servicelog.Cause{Code: "LOG_RETENTION_EXPIRED", Message: "该范围的任务日志已按保留策略清理"}
	case errors.Is(err, ErrBatchGap):
		return servicelog.Cause{Code: "LOG_BATCH_OUT_OF_ORDER", Message: "已登记的日志位置之前仍缺少记录"}
	case errors.Is(err, ErrBatchConflict):
		return servicelog.Cause{Code: "LOG_BATCH_CONFLICT", Message: "日志范围或摘要与已确认记录冲突"}
	default:
		return servicelog.Diagnose(err, fallback)
	}
}

func storageFailure(err error, code, message string) error {
	cause := StorageCause(err, servicelog.Cause{})
	return cause.ForOperation(code, message).Wrap(err)
}
