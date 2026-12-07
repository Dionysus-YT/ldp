package agentlogqueue

import (
	"errors"

	"ob-data-orch/internal/servicelog"
)

// WithFailure 保留队列操作及可以确认的文件或容量原因。
func WithFailure(err error, code, message string) error {
	if err == nil {
		return nil
	}
	var cause servicelog.Cause
	switch {
	case errors.Is(err, ErrFull):
		cause = servicelog.Cause{Code: "LOG_QUEUE_CAPACITY_EXHAUSTED", Message: "本地日志批次队列已达容量上限"}
	case errors.Is(err, ErrGapFull):
		cause = servicelog.Cause{Code: "LOG_GAP_QUEUE_CAPACITY_EXHAUSTED", Message: "独立日志缺口队列已达容量上限"}
	case errors.Is(err, ErrEvidenceFull):
		cause = servicelog.Cause{Code: "LOG_QUEUE_EVIDENCE_CAPACITY_EXHAUSTED", Message: "日志上传证据账本已达容量限制"}
	case errors.Is(err, ErrCorrupt):
		cause = servicelog.Cause{Code: "LOG_QUEUE_CORRUPT", Message: "本地日志队列文件或已登记位置不一致"}
	case errors.Is(err, ErrInvalidInput):
		cause = servicelog.Cause{Code: "LOG_QUEUE_INPUT_INVALID", Message: "本地日志队列的批次或位置未通过校验"}
	default:
		cause = servicelog.Diagnose(err, servicelog.Cause{})
	}
	if cause.Code != "" {
		cause.Message = message + "，" + cause.Message
	} else {
		cause.Code, cause.Message = code, message
	}
	return cause.Wrap(err)
}
