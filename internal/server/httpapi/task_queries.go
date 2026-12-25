package httpapi

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"ldp/internal/identifier"
	"ldp/internal/server/exportdomain"
	"ldp/internal/server/identity"
	"ldp/internal/server/store"
	"ldp/internal/server/task"
)

// parseTaskReadPath 只将固定读取后缀解释为任务只读投影。
// 任务标识和资源后缀必须分别完整匹配，避免路径被扩展成任意子资源入口。
func parseTaskReadPath(path string) (string, string, bool) {
	const prefix = "/api/v2/tasks/"
	value := strings.TrimPrefix(path, prefix)
	if value == "" || value == path {
		return "", "", false
	}
	for suffix, projection := range map[string]string{
		"/snapshot":         "snapshot",
		"/command-evidence": "command-evidence",
		"/execution":        "execution",
		"/logs/stream":      "logs-stream",
		"/operations":       "operations",
		"/logs":             "logs",
	} {
		if strings.HasSuffix(value, suffix) {
			taskID := strings.TrimSuffix(value, suffix)
			return taskID, projection, taskID != "" && !strings.Contains(taskID, "/")
		}
	}
	return value, "overview", !strings.Contains(value, "/")
}

// taskOverviewResponse 是任务详情页头所需的最小不可变标识，不混入配置、命令或执行状态。
// EX-I8：派生关系只下发来源任务标识与派生方式，不展开来源任务的其他事实。
type taskOverviewResponse struct {
	WaitingReasonCodes     []string               `json:"waitingReasonCodes,omitempty"`
	WaitingReasonCode      string                 `json:"waitingReasonCode,omitempty"`
	ActualResult           string                 `json:"actualResult,omitempty"`
	RecoveredAt            string                 `json:"recoveredAt,omitempty"`
	ReconciliationDeadline string                 `json:"reconciliationDeadline,omitempty"`
	DerivedTasks           []taskRelationResponse `json:"derivedTasks,omitempty"`
	DerivedTaskCount       int                    `json:"derivedTaskCount,omitempty"`
	// Presentation 复用列表的安全展示投影与服务端操作资格，不返回配置或凭据。
	Presentation   *taskListResponse `json:"presentation,omitempty"`
	ID             string            `json:"id"`
	Type           string            `json:"type"`
	DataSourceID   string            `json:"dataSourceId"`
	NodeID         string            `json:"nodeId"`
	PrecheckID     string            `json:"precheckId"`
	SubmittedAt    string            `json:"submittedAt"`
	ParentTaskID   string            `json:"parentTaskId,omitempty"`
	DerivationKind string            `json:"derivationKind,omitempty"`
}

// validTaskPathID 只接受任务路径标识的受限形态。
func validTaskPathID(value string) bool {
	return value != "" && !strings.Contains(value, "/") && !strings.Contains(value, ":")
}

// taskSnapshotResponse 只返回已实现导出格式可安全解释的冻结配置事实。
// 五步字段走白名单，路径仅创建者可见；凭据只标记脱敏，完整原始快照及引用不下发。
// 历史快照的字段来源未记录，保持 UNKNOWN，不按当前配置补造。
type taskSnapshotResponse struct {
	Groups            []store.TaskSnapshotGroup `json:"groups,omitempty"`
	Type              string                    `json:"type"`
	SnapshotVersion   string                    `json:"snapshotVersion"`
	DataSourceID      string                    `json:"dataSourceId"`
	NodeID            string                    `json:"nodeId"`
	PrecheckID        string                    `json:"precheckId"`
	ObjectSummary     string                    `json:"objectSummary,omitempty"`
	Format            string                    `json:"format"`
	ConfigFingerprint string                    `json:"configFingerprint"`
	ToolVersion       string                    `json:"toolVersion"`
	MetadataVersion   string                    `json:"metadataVersion"`
	CapabilityVersion string                    `json:"capabilityVersion"`
	ParentTaskID      string                    `json:"parentTaskId,omitempty"`
	DerivedFromTaskID string                    `json:"derivedFromTaskId,omitempty"`
	TemplateID        string                    `json:"templateId,omitempty"`
}

// taskCommandEvidenceResponse 只允许浏览器读取提交时冻结的脱敏计划命令。
// 实际启动 argv、秘密槽位和未验证的进程载荷不能通过该接口返回。
type taskCommandEvidenceResponse struct {
	Kind      string `json:"kind"`
	Command   string `json:"command"`
	Redaction string `json:"redaction"`
}

// taskExecutionResponse 只携带平台已经确认的执行状态和时间事实。
// 阶段、进度和结果解析尚无可靠映射时必须显式标为 UNAVAILABLE。
// EX-I8：ResultSummary 只投影 Agent 观察到的文件/字节/检查点事实，不含路径原文、内容或秘密。
type taskExecutionResponse struct {
	SchedulingWaitReason   string                      `json:"schedulingWaitReason,omitempty"`
	Progress               *store.TaskProgress         `json:"progress,omitempty"`
	State                  string                      `json:"state"`
	ExecutionID            string                      `json:"executionId,omitempty"`
	ReconciliationRequired bool                        `json:"reconciliationRequired"`
	StageEvidence          string                      `json:"stageEvidence"`
	ProgressEvidence       string                      `json:"progressEvidence"`
	StartedAt              string                      `json:"startedAt,omitempty"`
	FinishedAt             string                      `json:"finishedAt,omitempty"`
	UpdatedAt              string                      `json:"updatedAt"`
	ExitCode               *int                        `json:"exitCode,omitempty"`
	ElapsedMilliseconds    *int64                      `json:"elapsedMs,omitempty"`
	ErrorCode              string                      `json:"errorCode,omitempty"`
	ErrorSummary           string                      `json:"errorSummary,omitempty"`
	CancelAvailable        bool                        `json:"cancelAvailable"`
	CancelRequested        bool                        `json:"cancelRequested"`
	CancelDeadline         string                      `json:"cancelDeadline,omitempty"`
	PlannedActualMatch     string                      `json:"plannedActualMatch,omitempty"`
	OutputLocation         *taskOutputLocationResponse `json:"outputLocation,omitempty"`
	ResultSummary          *taskResultSummaryResponse  `json:"resultSummary,omitempty"`
}

// taskCancellationResponse 是取消请求的最小无秘密回执。
type taskCancellationResponse struct {
	TaskID                string `json:"taskId"`
	ExecutionID           string `json:"executionId,omitempty"`
	State                 string `json:"state"`
	CancellationRequestID string `json:"cancellationRequestId,omitempty"`
	CancellationDeadline  string `json:"cancellationDeadline,omitempty"`
	CancelRequested       bool   `json:"cancelRequested"`
	Replayed              bool   `json:"replayed"`
}

// taskOutputLocationResponse 是任务输出位置的授权投影；Value 只在创建者范围内返回。
type taskOutputLocationResponse struct {
	Kind      string `json:"kind"`
	Value     string `json:"value,omitempty"`
	Redaction string `json:"redaction"`
}

// taskResultSummaryResponse 是任务级结果摘要的安全投影。
type taskResultSummaryResponse struct {
	Result            string                   `json:"result"`
	FileCount         *uint64                  `json:"fileCount"`
	TotalBytes        *uint64                  `json:"totalBytes"`
	Files             []taskResultFileResponse `json:"files"`
	CheckpointPresent bool                     `json:"checkpointPresent"`
	ObservedAt        string                   `json:"observedAt"`
}

// taskResultFileResponse 是单个结果文件的相对路径与字节数；相对路径不含节点绝对路径前缀。
type taskResultFileResponse struct {
	Path string `json:"path"`
	Size uint64 `json:"size"`
}

// newTaskResultSummaryResponse 只把本地核验结果投影为具体数量；远端当前只证明工具完成。
// 未知输出类型不展示结果摘要，历史 0/空列表不能被解释成已逐项验证。
func newTaskResultSummaryResponse(summary *store.ExecutionResultSummary, output *store.TaskOutputLocation, taskType string) *taskResultSummaryResponse {
	if summary == nil {
		return nil
	}
	response := &taskResultSummaryResponse{Result: summary.Result, CheckpointPresent: summary.CheckpointPresent, ObservedAt: summary.ObservedAt.UTC().Format(time.RFC3339Nano)}
	kind := ""
	if output != nil {
		kind = output.Kind
	}
	// 两类导入不产生导出位置；保留其既有完成证据，浏览器只展示导入结论。
	if output == nil && (taskType == "OBLOADER_NORMAL_IMPORT" || taskType == "OBLOADER_DIRECT_LOAD") {
		kind = "LOCAL"
	}
	switch kind {
	case "OSS", "S3", "COS", "OBS":
		response.CheckpointPresent = false
		return response
	case "LOCAL":
		response.FileCount, response.TotalBytes = &summary.FileCount, &summary.TotalBytes
		response.Files = make([]taskResultFileResponse, 0, len(summary.Files))
		for _, file := range summary.Files {
			response.Files = append(response.Files, taskResultFileResponse{Path: file.Path, Size: file.Size})
		}
		return response
	default:
		return nil
	}
}

// executionErrorSummary 把固定错误码转换为稳定中文摘要，绝不把工具原始错误写入响应。
func executionErrorSummary(code, taskType string) string {
	tool := "OBDUMPER"
	if taskType == "OBLOADER_NORMAL_IMPORT" || taskType == "OBLOADER_DIRECT_LOAD" {
		tool = "OBLOADER"
	}
	switch code {
	case store.ExecutionErrorStartRejected:
		return "Agent 未能启动受控 " + tool + " 进程。"
	case store.ExecutionErrorProcessExitNonZero:
		return "受控 " + tool + " 进程返回了非零退出码。"
	case store.ExecutionErrorProcessWaitFailed:
		return "进程回收或脱敏输出采集未完成。"
	case store.ExecutionErrorToolFailed:
		return tool + " 已报告失败终态。"
	case store.ExecutionErrorResultVerification:
		if taskType == "OBDUMPER_EXPORT" {
			return "导出结果未通过平台核验。请核对所选范围是否有可导出对象，以及输出文件是否完整。"
		}
		return "进程已结束，但输出结果未通过平台核验。"
	case store.ExecutionErrorEvidenceUnavailable:
		return "执行证据不完整，需要人工核对。"
	case store.ExecutionErrorCancelledByRequest:
		return "任务已按用户请求取消。"
	case store.ExecutionErrorCancelTimeout:
		return "取消请求在规定时间内未完成，需要人工核对。"
	case store.ExecutionErrorCancelFailed:
		return "受控进程树未能完成终止，需要人工核对。"
	default:
		return ""
	}
}

// executionElapsedMilliseconds 只在开始和结束时间都可信时返回耗时，未知时保持缺省。
func executionElapsedMilliseconds(startedAt, finishedAt time.Time) *int64 {
	if startedAt.IsZero() || finishedAt.IsZero() || finishedAt.Before(startedAt) {
		return nil
	}
	value := finishedAt.Sub(startedAt).Milliseconds()
	return &value
}

// loadAuthorizedTaskSummary 对每个任务只读投影重新执行服务端范围校验。
// 请求之间不能复用浏览器端的“已授权”结论，避免权限变更后继续泄露冻结事实。
func (s *Server) loadAuthorizedTaskSummary(w http.ResponseWriter, r *http.Request, principal identity.Principal, taskID string) (store.TaskSummary, bool) {
	if s.tasks == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置任务查询依赖", false)
		return store.TaskSummary{}, false
	}
	summary, err := s.readTaskSummary(r.Context(), principal, taskID)
	if errors.Is(err, store.ErrDataSourceNotFound) {
		notFound(w, r)
		return store.TaskSummary{}, false
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "TASK_QUERY_UNAVAILABLE", "任务暂时不可用", true, err)
		return store.TaskSummary{}, false
	}
	return summary, true
}

// 与领取边界保持一致：证明到期即失效，心跳恰在阈值上仍有效。
func (s *Server) taskDetailWaitReasons(ctx context.Context, summary store.TaskSummary, now time.Time) []string {
	if summary.State != "WAITING_SCHEDULE" {
		return nil
	}
	reasons := summary.WaitingReasonCodes
	if summary.WaitingNodeOffline {
		reasons = append(reasons, "NODE_OFFLINE")
	} else if !summary.WaitingLastHeartbeat.IsZero() {
		if ttl, err := s.currentHeartbeatTimeout(ctx); err == nil && ttl > 0 && summary.WaitingLastHeartbeat.Before(now.Add(-ttl)) {
			reasons = append(reasons, "NODE_OFFLINE")
		}
	}
	if !summary.WaitingProofUntil.IsZero() && !summary.WaitingProofUntil.After(now) {
		reasons = append(reasons, "PRECHECK_EXPIRED")
	}
	return reasons
}

// getTask 只返回任务详情页头的最小安全标识。
func (s *Server) getTask(w http.ResponseWriter, r *http.Request, principal identity.Principal, taskID string) {
	summary, ok := s.loadAuthorizedTaskSummary(w, r, principal, taskID)
	if !ok {
		return
	}
	response := taskOverviewResponse{
		WaitingReasonCodes: s.taskDetailWaitReasons(r.Context(), summary, time.Now().UTC()),
		WaitingReasonCode:  summary.WaitingReasonCode, ActualResult: summary.ActualResult, RecoveredAt: summary.RecoveredAt, ReconciliationDeadline: summary.ReconciliationDeadline,
		ID: summary.TaskID, Type: projectedTaskType(summary), DataSourceID: summary.DataSourceID, NodeID: summary.NodeID,
		PrecheckID: summary.PrecheckID, SubmittedAt: summary.SubmittedAt.Format(time.RFC3339Nano),
		ParentTaskID: summary.ParentTaskID, DerivationKind: summary.DerivationKind,
	}
	if reader, supported := s.tasks.(interface {
		ListTaskSummaries(context.Context, store.TaskListQuery) ([]store.TaskListItem, error)
	}); supported {
		items, err := reader.ListTaskSummaries(r.Context(), store.TaskListQuery{TaskID: taskID, SubjectID: principal.ID, GlobalRead: s.hasGlobalTaskRead(r.Context(), principal), Limit: 1})
		if err != nil {
			writeDependencyError(w, http.StatusServiceUnavailable, "TASK_QUERY_UNAVAILABLE", "任务概览暂时不可读取", true, err)
			return
		}
		if len(items) != 1 {
			notFound(w, r)
			return
		}
		presentation := s.taskListProjection(items[0], principal.ID)
		response.Presentation = &presentation
	}
	if reader, supported := s.tasks.(interface {
		CountFilteredTaskSummaries(context.Context, store.TaskListQuery) (int, error)
		ListTaskSummaries(context.Context, store.TaskListQuery) ([]store.TaskListItem, error)
	}); supported {
		query := store.TaskListQuery{ParentTaskID: taskID, SubjectID: principal.ID, GlobalRead: s.hasGlobalTaskRead(r.Context(), principal), Limit: 100}
		count, err := reader.CountFilteredTaskSummaries(r.Context(), query)
		if err != nil {
			writeDependencyError(w, 503, "TASK_RELATIONS_UNAVAILABLE", "派生关系暂时不可读取", true, err)
			return
		}
		if count > 0 {
			items, err := reader.ListTaskSummaries(r.Context(), query)
			if err != nil {
				writeDependencyError(w, 503, "TASK_RELATIONS_UNAVAILABLE", "派生关系暂时不可读取", true, err)
				return
			}
			if len(items) > 100 {
				items = items[:100]
			}
			for _, item := range items {
				response.DerivedTasks = append(response.DerivedTasks, taskRelationResponse{ID: item.TaskID, DisplayName: taskDisplayName(item.Database, item.Table, item.ScopeKind), State: item.State})
			}
			response.DerivedTaskCount = count
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "item": response})
}

// getTaskSnapshot 返回已提交配置的最小安全快照，不把 SQLite 中的完整 JSON 透传给浏览器。
func (s *Server) getTaskSnapshot(w http.ResponseWriter, r *http.Request, principal identity.Principal, taskID string) {
	summary, ok := s.loadAuthorizedTaskSummary(w, r, principal, taskID)
	if !ok {
		return
	}
	var groups []store.TaskSnapshotGroup
	if reader, supported := s.tasks.(interface {
		GetAuthorizedTaskSnapshotGroups(context.Context, string, string, bool) ([]store.TaskSnapshotGroup, error)
	}); supported {
		var err error
		groups, err = reader.GetAuthorizedTaskSnapshotGroups(r.Context(), taskID, principal.ID, s.hasGlobalTaskRead(r.Context(), principal))
		if err != nil {
			writeDependencyError(w, http.StatusServiceUnavailable, "TASK_SNAPSHOT_UNAVAILABLE", "冻结配置暂时不可读取", true, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "item": taskSnapshotResponse{
		Groups: groups,
		Type:   projectedTaskType(summary), SnapshotVersion: summary.SnapshotVersion, DataSourceID: summary.DataSourceID, NodeID: summary.NodeID, PrecheckID: summary.PrecheckID,
		ObjectSummary: taskObjectSummary(summary.Database, summary.Table), Format: summary.Format,
		ConfigFingerprint: summary.ConfigFingerprint, ToolVersion: summary.ToolVersion, MetadataVersion: summary.MetadataVersion,
		CapabilityVersion: summary.CapabilityVersion,
	}})
}

// getTaskCommandEvidence 返回默认脱敏的计划命令；实际命令证据尚未建立，不能伪造或回退为执行 argv。
func (s *Server) getTaskCommandEvidence(w http.ResponseWriter, r *http.Request, principal identity.Principal, taskID string) {
	summary, ok := s.loadAuthorizedTaskSummary(w, r, principal, taskID)
	if !ok {
		return
	}
	if !safePlannedCommandEvidence(summary.PlannedCommandRedacted) {
		writeError(w, http.StatusServiceUnavailable, "TASK_COMMAND_EVIDENCE_UNAVAILABLE", "任务命令证据不符合展示安全规则", false)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "item": taskCommandEvidenceResponse{
		Kind: "PLANNED", Command: summary.PlannedCommandRedacted, Redaction: "PASSWORD_ONLY",
	}})
}

// safePlannedCommandEvidence 在服务端输出前再次验证密码占位符。
// 即使历史任务记录被意外污染，也不能把 `-p` 的实际值或长参数密码形式发送到浏览器。
func safePlannedCommandEvidence(command string) bool {
	if len(command) == 0 || len(command) > 64<<10 {
		return false
	}
	fields := strings.Fields(command)
	for index := 0; index < len(fields); index++ {
		field := fields[index]
		if strings.HasPrefix(strings.ToLower(field), "--password") || strings.HasPrefix(strings.ToLower(field), "password=") {
			return false
		}
		if field == "-p" {
			// Linux 唯一生成器会为通配符加单引号；只认可这两种精确占位形态，不能放宽为任意带引号的值。
			if index+1 >= len(fields) || fields[index+1] != "******" && fields[index+1] != "'******'" {
				return false
			}
			index++
			continue
		}
		if strings.HasPrefix(field, "-p") {
			return false
		}
	}
	return true
}

// getTaskExecution 返回可复核的状态投影，不解析或返回进程事件与结果摘要原文。
func (s *Server) getTaskExecution(w http.ResponseWriter, r *http.Request, principal identity.Principal, taskID string) {
	summary, ok := s.loadAuthorizedTaskSummary(w, r, principal, taskID)
	if !ok {
		return
	}
	stage, progress := taskProgressEvidence(summary.Progress)
	response := taskExecutionResponse{
		SchedulingWaitReason: summary.SchedulingWaitReason,
		State:                summary.State, ExecutionID: summary.ExecutionID, ReconciliationRequired: summary.ReconciliationRequired,
		StageEvidence: stage, ProgressEvidence: progress, Progress: summary.Progress, StartedAt: optionalTaskTime(summary.StartedAt),
		FinishedAt: optionalTaskTime(summary.FinishedAt), UpdatedAt: summary.UpdatedAt.Format(time.RFC3339Nano),
		ElapsedMilliseconds: executionElapsedMilliseconds(summary.StartedAt, summary.FinishedAt),
		ResultSummary:       newTaskResultSummaryResponse(summary.ResultSummary, summary.OutputLocation, summary.TaskType),
		CancelAvailable:     !summary.ReconciliationRequired && (summary.State == "WAITING_SCHEDULE" || summary.State == "STARTING" || summary.State == "RUNNING"),
		CancelRequested:     summary.CancellationRequested || summary.State == "CANCELLING",
	}
	if !summary.CancellationDeadline.IsZero() {
		response.CancelDeadline = summary.CancellationDeadline.Format(time.RFC3339Nano)
	}
	if summary.ProcessEvidence != nil {
		response.ExitCode = summary.ProcessEvidence.ExitCode
		response.PlannedActualMatch = summary.ProcessEvidence.PlannedActualMatch
		response.ErrorCode = summary.ProcessEvidence.ErrorCode
		response.ErrorSummary = executionErrorSummary(summary.ProcessEvidence.ErrorCode, projectedTaskType(summary))
	}
	if response.ErrorCode == "" && summary.State == "FAILED" {
		response.ErrorCode = store.ExecutionErrorEvidenceUnavailable
		response.ErrorSummary = executionErrorSummary(response.ErrorCode, projectedTaskType(summary))
	}
	if summary.OutputLocation != nil {
		response.OutputLocation = &taskOutputLocationResponse{Kind: summary.OutputLocation.Kind, Value: summary.OutputLocation.Value, Redaction: summary.OutputLocation.Redaction}
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "item": response})
}

// cancelTask 创建一次可重放、自动失效的取消意图；真实进程终止由 Agent 在租约内完成。
func (s *Server) cancelTask(w http.ResponseWriter, r *http.Request, principal identity.Principal, taskID string) {
	if s.cancellations == nil || s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "CANCEL_NOT_CONFIGURED", "当前环境未配置真实执行取消能力", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(key) < 16 || len(key) > 200 {
		writeError(w, http.StatusBadRequest, "IDEMPOTENCY_KEY_INVALID", "幂等键格式无效", false)
		return
	}
	executionID, err := identifier.NewUUIDV4()
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "REQUEST_ID_UNAVAILABLE", "请求标识暂时不可用", true, err)
		return
	}
	action := task.Action{TaskID: taskID, SubjectID: principal.ID, RequestID: requestID(w), Key: key, Now: time.Now().UTC()}
	result, err := action.Cancel(r.Context(), s.cancellations, executionID)
	switch {
	case errors.Is(err, store.ErrDataSourceNotFound):
		notFound(w, r)
		return
	case errors.Is(err, store.ErrIdempotencyConflict):
		writeError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "幂等键对应的请求内容不一致", false)
		return
	case errors.Is(err, store.ErrEventRejected):
		writeError(w, http.StatusConflict, "TASK_CANCELLATION_REJECTED", "任务当前状态不允许取消", false)
		return
	case err != nil:
		writeDependencyError(w, http.StatusServiceUnavailable, "TASK_CANCELLATION_UNAVAILABLE", "取消请求暂时不可用", true, err)
		return
	}
	response := taskCancellationResponse{TaskID: result.TaskID, ExecutionID: result.ExecutionID, State: result.State, CancellationRequestID: result.CancellationRequestID, CancelRequested: result.CancelRequested, Replayed: result.Replayed}
	if !result.CancellationDeadline.IsZero() {
		response.CancellationDeadline = result.CancellationDeadline.Format(time.RFC3339Nano)
	}
	status := http.StatusOK
	if result.State == "CANCELLING" {
		status = http.StatusAccepted
	}
	writeJSON(w, status, map[string]any{"requestId": requestID(w), "item": response})
}

// taskDerivationRequest 是派生草稿操作的请求体：只接受两种受控派生方式。
type taskDerivationRequest struct {
	Derivation string `json:"derivation"`
}

// rebuildTaskDraft 从已确认终态的冻结快照重建 v6 草稿，按领域规则区分可编辑新建与从头执行。
// 不复制凭据明文、预检查结果、风险确认、日志或执行事实；提交时仍按当前工具版本与参数元数据重新校验，
// 并生成新的预检查与风险确认。
func (s *Server) rebuildTaskDraft(w http.ResponseWriter, r *http.Request, principal identity.Principal, taskID string) {
	if s.tasks == nil || s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置任务派生依赖", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(key) < 16 || len(key) > 200 {
		writeError(w, http.StatusBadRequest, "IDEMPOTENCY_KEY_INVALID", "幂等键格式无效", false)
		return
	}
	var request taskDerivationRequest
	if !decodeBrowserJSON(w, r, &request) {
		return
	}
	if request.Derivation != "REBUILD_FROM_CONFIG" && request.Derivation != "RERUN_FROM_SCRATCH" {
		writeError(w, http.StatusBadRequest, "REQUEST_INVALID", "派生方式无效", false)
		return
	}
	source, err := s.tasks.GetAuthorizedTaskDerivationSource(r.Context(), taskID, principal.ID)
	if err != nil {
		if errors.Is(err, store.ErrDataSourceNotFound) {
			notFound(w, r)
			return
		}
		writeDependencyError(w, http.StatusServiceUnavailable, "TASK_QUERY_UNAVAILABLE", "任务暂时不可用", true, err)
		return
	}
	if source.TaskType == "OBLOADER_DIRECT_LOAD" {
		s.rebuildDirectLoadDraft(w, r, principal, source, request.Derivation, key)
		return
	}
	if source.TaskType == "OBLOADER_NORMAL_IMPORT" {
		s.rebuildNormalImportDraft(w, r, principal, source, request.Derivation, key)
		return
	}
	if s.drafts == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置导出草稿依赖", false)
		return
	}
	if source.TaskType != "OBDUMPER_EXPORT" || !(exportdomain.CanDeriveTaskDraft(source.State, source.ReconciliationRequired, request.Derivation) || source.CredentialRotated && !source.ReconciliationRequired && request.Derivation == "REBUILD_FROM_CONFIG") {
		writeError(w, http.StatusUnprocessableEntity, "TASK_DERIVATION_UNAVAILABLE", "当前任务状态不允许此派生操作", false)
		return
	}
	if source.SnapshotVersion != "v2" {
		writeError(w, http.StatusUnprocessableEntity, "TASK_DERIVATION_UNSUPPORTED", "该任务快照版本不支持派生草稿", false)
		return
	}
	var stored struct {
		Config *store.ExportConfig `json:"config"`
	}
	if err := json.Unmarshal([]byte(source.SnapshotJSON), &stored); err != nil || stored.Config == nil {
		writeError(w, http.StatusServiceUnavailable, "TASK_SNAPSHOT_UNAVAILABLE", "任务快照暂时不可用", true)
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeDataSourceUse, source.DataSourceID) != nil || identity.Can(r.Context(), s.authorizer, principal, identity.ScopeNodeUse, source.NodeID) != nil {
		notFound(w, r)
		return
	}
	writeRequest := exportDraftWriteRequest{ConfigVersion: "v6", DataSourceID: source.DataSourceID, NodeID: source.NodeID, Config: stored.Config}
	normalized, err := normalizeExportDraftRequest(writeRequest)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "EXPORT_DRAFT_REJECTED", "来源任务配置不符合当前可派生边界", false)
		return
	}
	preview, _, _, err := s.generateNewExportDraft(r.Context(), normalized)
	if errors.Is(err, errGeneralizedGeneratorUnavailable) {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置泛化导出能力", false)
		return
	}
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "EXPORT_DRAFT_REJECTED", "来源任务配置不符合当前可派生边界", false)
		return
	}
	configVersion, configJSON, structured, err := buildDraftPersistence(writeRequest, normalized)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "EXPORT_DRAFT_REJECTED", "来源任务配置不符合当前可派生边界", false)
		return
	}
	draftID := newOpaqueID()
	if draftID == "" {
		writeError(w, http.StatusServiceUnavailable, "IDENTIFIER_UNAVAILABLE", "服务暂时不可用", true)
		return
	}
	now := time.Now().UTC()
	created, err := s.drafts.CreateExportDraft(r.Context(), store.ExportDraftCreate{
		ExportDraft: store.ExportDraft{
			DraftID: draftID, OwnerSubjectID: principal.ID, DataSourceID: source.DataSourceID, NodeID: source.NodeID,
			ToolVersion: preview.ToolVersion, MetadataVersion: preview.MetadataVersion, CapabilityVersion: preview.CapabilityVersion,
			ConfigVersion: configVersion, ConfigJSON: configJSON, ConfigFingerprint: preview.ConfigFingerprint, InvalidationJSON: `{}`,
			ObjectScopeJSON: structured.ObjectScopeJSON, ContentSelectionJSON: structured.ContentSelectionJSON, DataFormatJSON: structured.DataFormatJSON,
			OutputConfigJSON: structured.OutputConfigJSON, PerformanceConfigJSON: structured.PerformanceConfigJSON,
			FilterConfigJSON: structured.FilterConfigJSON, DDLBehaviorJSON: structured.DDLBehaviorJSON,
			SourceTaskID: source.TaskID, SourceDerivation: request.Derivation,
			CreatedAt: now, UpdatedAt: now,
		},
		RequestID: requestID(w), IdempotencyKey: key, RequestDigest: task.DerivationDigest(taskID, request.Derivation),
	})
	if err != nil {
		if errors.Is(err, store.ErrIdempotencyConflict) {
			writeError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "幂等键已用于不同请求", false)
			return
		}
		if errors.Is(err, store.ErrDataSourceNotFound) {
			writeError(w, http.StatusUnprocessableEntity, "DERIVED_DRAFT_SOURCE_UNAVAILABLE", "数据源或执行节点当前不可用于新草稿，请先恢复其可用性", false)
			return
		}
		writeDependencyError(w, http.StatusServiceUnavailable, "DERIVED_DRAFT_CREATE_FAILED", "派生草稿创建失败", true, err)
		return
	}
	status := http.StatusCreated
	if created.Replayed {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]any{"requestId": requestID(w), "draftId": created.DraftID, "sourceTaskId": source.TaskID, "derivation": request.Derivation, "taskType": "OBDUMPER_EXPORT", "replayed": created.Replayed})
}

// resumeTaskFromCheckpoint 从失败导出任务的冻结快照创建检查点继续任务（EX-I8）：
// 新任务继承原快照并追加官方 --retry。创建任务不延长原预检查证明的有效期，领取时仍须核验。
// 资格条件由仓储层复验：失败终态 + dump.ckpt 存在 + 原预检查曾成功完成。
func (s *Server) resumeTaskFromCheckpoint(w http.ResponseWriter, r *http.Request, principal identity.Principal, taskID string) {
	if s.tasks == nil || s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置任务派生依赖", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(key) < 16 || len(key) > 200 {
		writeError(w, http.StatusBadRequest, "IDEMPOTENCY_KEY_INVALID", "幂等键格式无效", false)
		return
	}
	derivedTaskID := newOpaqueID()
	if derivedTaskID == "" {
		writeError(w, http.StatusServiceUnavailable, "IDENTIFIER_UNAVAILABLE", "服务暂时不可用", true)
		return
	}
	action := task.Action{TaskID: taskID, SubjectID: principal.ID, RequestID: requestID(w), Key: key, Now: time.Now().UTC()}
	result, err := action.Resume(r.Context(), s.tasks, derivedTaskID)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrDataSourceNotFound):
			notFound(w, r)
		case errors.Is(err, store.ErrCheckpointResumeUnavailable):
			writeError(w, http.StatusUnprocessableEntity, "CHECKPOINT_RESUME_UNAVAILABLE", "不满足检查点继续条件：任务不是失败终态，或输出目录没有可读 dump.ckpt，或快照已携带 --retry", false)
		case errors.Is(err, store.ErrPrecheckInvalid):
			writeError(w, http.StatusUnprocessableEntity, "CHECKPOINT_PRECHECK_UNAVAILABLE", "原预检查已失效，不能从检查点继续", false)
		case errors.Is(err, store.ErrIdempotencyConflict):
			writeError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "幂等键已用于不同请求", false)
		default:
			writeDependencyError(w, http.StatusServiceUnavailable, "TASK_DERIVATION_UNAVAILABLE", "检查点继续暂时不可用", true, err)
		}
		return
	}
	status := http.StatusCreated
	if result.Replayed {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]any{"requestId": requestID(w), "id": result.TaskID, "parentTaskId": taskID, "derivationKind": "CHECKPOINT_RESUME", "replayed": result.Replayed})
}

const taskListDefaultPageSize = 10

type taskListCursor struct {
	SubjectDigest string `json:"subjectDigest"`
	SubmittedAt   string `json:"submittedAt"`
	TaskID        string `json:"taskId"`
}

// taskListResponse 是任务中心允许展示的最小字段集合。
// 阶段和进度没有可靠证据时只返回 UNAVAILABLE，不能从状态或时间猜测百分比。
type taskListResponse struct {
	WaitingReasonCode      string              `json:"waitingReasonCode,omitempty"`
	Progress               *store.TaskProgress `json:"progress,omitempty"`
	ID                     string              `json:"id"`
	Type                   string              `json:"type"`
	DataSourceID           string              `json:"dataSourceId"`
	ObjectSummary          string              `json:"objectSummary,omitempty"`
	State                  string              `json:"state"`
	StageEvidence          string              `json:"stageEvidence"`
	ProgressEvidence       string              `json:"progressEvidence"`
	ReconciliationRequired bool                `json:"reconciliationRequired"`
	NodeID                 string              `json:"nodeId"`
	OwnedByCurrentUser     bool                `json:"ownedByCurrentUser"`
	SubmittedAt            string              `json:"submittedAt"`
	StartedAt              string              `json:"startedAt,omitempty"`
	FinishedAt             string              `json:"finishedAt,omitempty"`
	UpdatedAt              string              `json:"updatedAt"`
	// 以下为任务中心展示事实（DEC-050）：名称来自提交时冻结的展示事实，空值表示历史名称不可用。
	DisplayName       string   `json:"displayName"`
	DataSourceName    string   `json:"dataSourceName,omitempty"`
	DataSourceDeleted bool     `json:"dataSourceDeleted"`
	Environment       string   `json:"environment,omitempty"`
	NodeName          string   `json:"nodeName,omitempty"`
	NodeDeleted       bool     `json:"nodeDeleted"`
	CreatorName       string   `json:"creatorName,omitempty"`
	CancelRequested   bool     `json:"cancelRequested"`
	AvailableActions  []string `json:"availableActions"`
}

// listTasks 只返回当前主体拥有或按数据源明确授权的任务。
// 总页数同样仅基于该授权范围计算，不能作为全局任务数量或无权对象发现通道。
func (s *Server) listTasks(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if s.tasks == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置任务查询依赖", false)
		return
	}
	pageSize, ok := taskListPageSize(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "TASK_PAGE_SIZE_INVALID", "任务列表每页条数无效", false)
		return
	}
	query := store.TaskListQuery{SubjectID: principal.ID, Limit: pageSize, NodeID: r.URL.Query().Get("nodeId"), OwnedOnly: r.URL.Query().Get("scope") == "MINE"}
	query.GlobalRead = !query.OwnedOnly && s.hasGlobalTaskRead(r.Context(), principal)
	if r.URL.Query().Get("scope") == "ALL" && !query.GlobalRead {
		writeError(w, http.StatusForbidden, "TASK_SCOPE_DENIED", "当前身份无权读取全部任务", false)
		return
	}
	if len(r.URL.Query()["nodeId"]) > 1 || len(r.URL.Query()["scope"]) > 1 || len(query.NodeID) > 256 || strings.ContainsAny(query.NodeID, "/\\\r\n") || (r.URL.Query().Get("scope") != "" && r.URL.Query().Get("scope") != "ALL" && !query.OwnedOnly) {
		writeError(w, http.StatusBadRequest, "TASK_FILTER_INVALID", "任务查询范围无效", false)
		return
	}
	if err := parseTaskListFilters(r.URL.Query(), &query); err != nil {
		writeError(w, http.StatusBadRequest, "TASK_FILTER_INVALID", "任务筛选条件无效", false)
		return
	}
	if err := authorizeTaskCreatorFilter(&query); err != nil {
		writeError(w, http.StatusForbidden, "TASK_SCOPE_DENIED", "当前身份无权按其他创建人筛选", false)
		return
	}
	cursorSubject := taskListFilterDigestSubject(query)
	if cursorValue := strings.TrimSpace(r.URL.Query().Get("cursor")); cursorValue != "" {
		cursor, ok := decodeTaskListCursor(cursorValue, cursorSubject)
		if !ok {
			writeError(w, http.StatusBadRequest, "CURSOR_INVALID", "任务列表游标无效", false)
			return
		}
		query.BeforeSubmitted = cursor.BeforeSubmitted
		query.BeforeTaskID = cursor.BeforeTaskID
	}
	// 计数与列表共用同一授权及筛选谓词；缺少筛选计数能力的依赖失败关闭，不回退为未筛选总数。
	filtered, available := s.tasks.(interface {
		CountFilteredTaskSummaries(context.Context, store.TaskListQuery) (int, error)
	})
	if !available {
		writeError(w, http.StatusServiceUnavailable, "TASK_QUERY_UNAVAILABLE", "任务筛选暂时不可用", true)
		return
	}
	totalTasks, err := filtered.CountFilteredTaskSummaries(r.Context(), query)
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "TASK_QUERY_UNAVAILABLE", "任务列表暂时不可用", true, err)
		return
	}
	items, err := s.tasks.ListTaskSummaries(r.Context(), query)
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "TASK_QUERY_UNAVAILABLE", "任务列表暂时不可用", true, err)
		return
	}
	nextCursor := ""
	if len(items) > pageSize {
		last := items[pageSize-1]
		nextCursor = encodeTaskListCursor(cursorSubject, last.SubmittedAt, last.TaskID)
		items = items[:pageSize]
	}
	responses := make([]taskListResponse, 0, len(items))
	for _, item := range items {
		responses = append(responses, s.taskListProjection(item, principal.ID))
	}
	var nextCursorResponse any
	if nextCursor != "" {
		nextCursorResponse = nextCursor
	}
	totalPages := totalTasks / pageSize
	if totalTasks%pageSize != 0 {
		totalPages++
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "items": responses, "nextCursor": nextCursorResponse, "totalPages": totalPages})
}

// taskListPageSize 只接受经过产品确认的有限页大小，避免读取接口退化为无界数据枚举。
func taskListPageSize(r *http.Request) (int, bool) {
	values, present := r.URL.Query()["limit"]
	if !present {
		return taskListDefaultPageSize, true
	}
	if len(values) != 1 {
		return 0, false
	}
	limit, err := strconv.Atoi(strings.TrimSpace(values[0]))
	if err != nil {
		return 0, false
	}
	switch limit {
	case 10, 20, 50:
		return limit, true
	default:
		return 0, false
	}
}

func decodeTaskListCursor(value, subjectID string) (store.TaskListQuery, bool) {
	if len(value) > 2048 {
		return store.TaskListQuery{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || len(raw) > 1024 {
		return store.TaskListQuery{}, false
	}
	var cursor taskListCursor
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cursor); err != nil {
		return store.TaskListQuery{}, false
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return store.TaskListQuery{}, false
	}
	submittedAt, err := time.Parse(time.RFC3339Nano, cursor.SubmittedAt)
	if err != nil || subtle.ConstantTimeCompare([]byte(cursor.SubjectDigest), []byte(taskListSubjectDigest(subjectID))) != 1 ||
		strings.TrimSpace(cursor.TaskID) == "" || strings.ContainsAny(cursor.TaskID, "/\\") {
		return store.TaskListQuery{}, false
	}
	return store.TaskListQuery{BeforeSubmitted: submittedAt.UTC(), BeforeTaskID: cursor.TaskID}, true
}

func encodeTaskListCursor(subjectID string, submittedAt time.Time, taskID string) string {
	raw, err := json.Marshal(taskListCursor{SubjectDigest: taskListSubjectDigest(subjectID), SubmittedAt: submittedAt.UTC().Format(time.RFC3339Nano), TaskID: taskID})
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func taskListSubjectDigest(subjectID string) string {
	digest := sha256.Sum256([]byte("task-list-cursor-v1|" + subjectID))
	return hex.EncodeToString(digest[:])
}

func taskObjectSummary(database, table string) string {
	if database == "" {
		return table
	}
	if table == "" {
		return database
	}
	return database + "." + table
}

func optionalTaskTime(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.UTC().Format(time.RFC3339Nano)
}
