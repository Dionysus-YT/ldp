package httpapi

import (
	"errors"
	"net/http"
	"time"

	"ldp/internal/server/store"
	"ldp/internal/server/task"
)

// replayTaskSubmission 在新冻结前找回原意图；调用前完成浏览器身份、对象范围与确认校验。
func (s *Server) replayTaskSubmission(w http.ResponseWriter, r *http.Request, input task.TaskSubmissionLookup, run task.PrecheckRun) bool {
	result, err := task.Begin(r.Context(), s.tasks, input, run, time.Now().UTC())
	if err != nil {
		switch {
		case errors.Is(err, task.ErrPrecheckInvalid):
			writeError(w, 422, "PRECHECK_REQUIRED", "预检查已失效，请重新执行", false)
		case errors.Is(err, store.ErrClaimIneligible), errors.Is(err, store.ErrDataSourceNotFound):
			notFound(w, r)
		case errors.Is(err, store.ErrIdempotencyConflict):
			writeError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "幂等键已用于不同请求", false)
		case errors.Is(err, store.ErrTaskSubmissionConflict):
			writeError(w, http.StatusConflict, "SUBMISSION_CONFLICT", "当前草稿版本已提交，请查看已提交任务", false)
		default:
			writeDependencyError(w, http.StatusServiceUnavailable, "TASK_SUBMISSION_UNAVAILABLE", "提交结果暂时无法核对，请使用原请求重试", true, err)
		}
		return true
	}
	if result.TaskID == "" {
		return false
	}
	if input.TaskType == "OBLOADER_DIRECT_LOAD" {
		writeJSON(w, http.StatusCreated, map[string]any{"id": result.TaskID, "replayed": true, "state": "WAITING_SCHEDULE", "type": input.TaskType})
		return true
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "id": result.TaskID, "replayed": true, "state": "WAITING_SCHEDULE", "type": input.TaskType})
	return true
}

// 普通预检读取展示当前受理关系，网络失败后的定向回读必须匹配原提交键。
func (s *Server) showReceipt(r *http.Request, owner, proof, id string) bool {
	if id == "" {
		return false
	}
	keys := r.Header.Values("Idempotency-Key")
	if len(keys) == 0 {
		return true
	}
	return len(keys) == 1 && s.tasks != nil && s.tasks.MatchesSubmissionReceipt(r.Context(), owner, proof, id, keys[0])
}
