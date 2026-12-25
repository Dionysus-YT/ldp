package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// parseExecutionResultSummary 只把受控结果摘要 JSON 还原为安全投影。
// 空值、损坏 JSON 或越界字段返回 nil（失败关闭），绝不把未校验内容暴露给调用方。
func parseExecutionResultSummary(value sql.NullString) *ExecutionResultSummary {
	if !value.Valid || value.String == "" {
		return nil
	}
	var payload struct {
		NormalImport bool   `json:"normalImport"`
		DirectLoad   bool   `json:"directLoad"`
		Result       string `json:"result"`
		FileCount    uint64 `json:"fileCount"`
		TotalBytes   uint64 `json:"totalBytes"`
		Files        []struct {
			Path string `json:"path"`
			Size uint64 `json:"size"`
		} `json:"files"`
		CheckpointPresent *bool  `json:"checkpointPresent"`
		ObservedAt        string `json:"observedAt"`
	}
	if json.Unmarshal([]byte(value.String), &payload) != nil || (payload.Result != "VERIFIED" && payload.Result != "FAILED") {
		return nil
	}
	// 普通导入没有输出文件，不能把缺省数值投影为导出结果；其终态和证据由执行事实展示。
	if payload.NormalImport || payload.DirectLoad {
		return nil
	}
	if payload.Files != nil && len(payload.Files) > 100 {
		return nil
	}
	files := make([]ExecutionResultFile, 0, len(payload.Files))
	for _, file := range payload.Files {
		if file.Path == "" || len(file.Path) > 512 || strings.ContainsAny(file.Path, "\x00\r\n") || strings.HasPrefix(file.Path, "/") || strings.Contains(file.Path, "../") || strings.HasSuffix(file.Path, "/..") || strings.Contains(file.Path, "..\\") {
			return nil
		}
		files = append(files, ExecutionResultFile{Path: file.Path, Size: file.Size})
	}
	observedAt, err := parseTaskListTime(payload.ObservedAt, false)
	if err != nil {
		return nil
	}
	summary := &ExecutionResultSummary{Result: payload.Result, FileCount: payload.FileCount, TotalBytes: payload.TotalBytes, Files: files, ObservedAt: observedAt}
	if payload.CheckpointPresent != nil {
		summary.CheckpointPresent = *payload.CheckpointPresent
	}
	return summary
}

// GetTaskSummary 返回任务的冻结非敏感投影；服务端必须在调用后校验创建者范围。
func (s *Store) GetTaskSummary(ctx context.Context, taskID string) (TaskSummary, error) {
	if s == nil || s.db == nil {
		return TaskSummary{}, errors.New("SQLite store is nil")
	}
	var summary TaskSummary
	var submittedAt, startedAt, finishedAt, updatedAt string
	err := s.db.QueryRowContext(ctx, `
		SELECT t.task_id, t.creator_subject_id, t.data_source_id, t.node_id, t.precheck_id,
		       t.config_fingerprint, t.tool_version, t.metadata_version, t.capability_version,
		       t.snapshot_version, t.task_type,
		       COALESCE(json_extract(t.snapshot_json, '$.config.database'), json_extract(t.snapshot_json, '$.database'), ''),
		       COALESCE(json_extract(t.snapshot_json, '$.config.table'), json_extract(t.snapshot_json, '$.table'), ''),
		       CASE WHEN t.task_type='OBLOADER_NORMAL_IMPORT' AND json_extract(t.snapshot_json,'$.config.content')='DDL_ONLY' THEN 'DDL' ELSE COALESCE(json_extract(t.snapshot_json, '$.config.format'),json_extract(t.snapshot_json, '$.format'), '') END,
		       t.planned_command_redacted, COALESCE(e.state, 'WAITING_SCHEDULE'),
		       COALESCE(e.execution_id, ''), COALESCE(e.reconciliation_required, 0),
		       t.submitted_at, COALESCE(e.started_at, ''), COALESCE(e.finished_at, ''),
		       COALESCE(e.updated_at, t.submitted_at)
        FROM planned_tasks t
        LEFT JOIN task_executions e ON e.task_id = t.task_id
        WHERE t.task_id = ?
    `, taskID).Scan(&summary.TaskID, &summary.CreatorSubjectID, &summary.DataSourceID, &summary.NodeID,
		&summary.PrecheckID, &summary.ConfigFingerprint, &summary.ToolVersion, &summary.MetadataVersion,
		&summary.CapabilityVersion, &summary.SnapshotVersion, &summary.TaskType, &summary.Database, &summary.Table, &summary.Format,
		&summary.PlannedCommandRedacted, &summary.State, &summary.ExecutionID, &summary.ReconciliationRequired,
		&submittedAt, &startedAt, &finishedAt, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return TaskSummary{}, ErrDataSourceNotFound
	}
	if err != nil {
		return TaskSummary{}, fmt.Errorf("read task summary: %w", err)
	}
	if summary.SubmittedAt, err = parseTaskListTime(submittedAt, true); err != nil {
		return TaskSummary{}, fmt.Errorf("parse task submission time: %w", err)
	}
	if summary.StartedAt, err = parseTaskListTime(startedAt, false); err != nil {
		return TaskSummary{}, fmt.Errorf("parse task start time: %w", err)
	}
	if summary.FinishedAt, err = parseTaskListTime(finishedAt, false); err != nil {
		return TaskSummary{}, fmt.Errorf("parse task finish time: %w", err)
	}
	if summary.UpdatedAt, err = parseTaskListTime(updatedAt, true); err != nil {
		return TaskSummary{}, fmt.Errorf("parse task update time: %w", err)
	}
	return summary, nil
}

// GetAuthorizedTaskSummary 只在当前主体拥有任务或具备对应数据源任务范围时返回详情投影。
// 无权对象与不存在对象使用同一错误，避免调用方泄露任务存在性。
func (s *Store) GetAuthorizedTaskSummary(ctx context.Context, taskID, subjectID string) (TaskSummary, error) {
	return s.readTaskSummary(ctx, taskID, subjectID, false)
}

// GetGlobalTaskSummary 仅供已复验全局读取能力的服务端使用，不改变秘密解析或任务操作权限。
func (s *Store) GetGlobalTaskSummary(ctx context.Context, taskID, subjectID string) (TaskSummary, error) {
	return s.readTaskSummary(ctx, taskID, subjectID, true)
}

func (s *Store) readTaskSummary(ctx context.Context, taskID, subjectID string, globalRead bool) (TaskSummary, error) {
	if s == nil || s.db == nil {
		return TaskSummary{}, errors.New("SQLite store is nil")
	}
	if strings.TrimSpace(taskID) == "" || strings.TrimSpace(subjectID) == "" {
		return TaskSummary{}, ErrDataSourceNotFound
	}
	var summary TaskSummary
	var submittedAt, startedAt, finishedAt, updatedAt, cancellationRequestedAt, cancellationDeadline string
	var cancellationRequestID sql.NullString
	var resultSummaryJSON, processEvidenceJSON, progressJSON sql.NullString
	var outputKind, outputPath string
	err := s.db.QueryRowContext(ctx, `
		SELECT t.task_id, t.creator_subject_id, t.data_source_id, t.node_id, t.precheck_id,
		       t.config_fingerprint, t.tool_version, t.metadata_version, t.capability_version,
		       t.snapshot_version, t.task_type,
		       COALESCE(json_extract(t.snapshot_json, '$.config.database'), json_extract(t.snapshot_json, '$.database'), ''),
		       COALESCE(json_extract(t.snapshot_json, '$.config.table'), json_extract(t.snapshot_json, '$.table'), ''),
		       CASE WHEN t.task_type='OBLOADER_NORMAL_IMPORT' AND json_extract(t.snapshot_json,'$.config.content')='DDL_ONLY' THEN 'DDL' ELSE COALESCE(json_extract(t.snapshot_json, '$.config.format'),json_extract(t.snapshot_json, '$.format'), '') END,
		       t.planned_command_redacted, COALESCE(e.state, 'WAITING_SCHEDULE'),
		       COALESCE(e.execution_id, ''), COALESCE(e.reconciliation_required, 0),
		       COALESCE(e.cancellation_request_id, ''), COALESCE(e.cancellation_requested_at, ''), COALESCE(e.cancellation_deadline, ''),
		       t.submitted_at, COALESCE(e.started_at, ''), COALESCE(e.finished_at, ''),
		       COALESCE(e.updated_at, t.submitted_at), e.result_summary_json, e.process_evidence_json,
		       COALESCE(json_extract(t.snapshot_json, '$.config.outputConfig.outputKind'), 'LOCAL'),
		       COALESCE(json_extract(t.snapshot_json, '$.filePath'), ''),
		       COALESCE(t.parent_task_id, ''), COALESCE(t.derivation_kind, ''), e.progress_json
        FROM planned_tasks t
        LEFT JOIN task_executions e ON e.task_id = t.task_id
        WHERE t.task_id = ?
          AND EXISTS (
              SELECT 1 FROM auth_subjects subject
              WHERE subject.subject_id = ? AND subject.account_status = 'ACTIVE'
          )
          AND (
              (? = 1 AND `+managedGlobalTaskRead()+`) OR (t.creator_subject_id = ? AND `+managedTaskOwnerRead("t")+`)
              OR EXISTS (
                  SELECT 1 FROM subject_object_scopes task_scope
                  WHERE task_scope.subject_id = ?
                    AND task_scope.scope_type = 'TASK_OPERATE_BY_DATA_SOURCE' AND `+managedTaskOperatorRead("task_scope")+`
                    AND task_scope.object_id = t.data_source_id
              )
          )
    `, taskID, subjectID, globalRead, subjectID, subjectID, subjectID).Scan(&summary.TaskID, &summary.CreatorSubjectID, &summary.DataSourceID, &summary.NodeID,
		&summary.PrecheckID, &summary.ConfigFingerprint, &summary.ToolVersion, &summary.MetadataVersion,
		&summary.CapabilityVersion, &summary.SnapshotVersion, &summary.TaskType, &summary.Database, &summary.Table, &summary.Format,
		&summary.PlannedCommandRedacted, &summary.State, &summary.ExecutionID, &summary.ReconciliationRequired,
		&cancellationRequestID, &cancellationRequestedAt, &cancellationDeadline,
		&submittedAt, &startedAt, &finishedAt, &updatedAt, &resultSummaryJSON, &processEvidenceJSON, &outputKind, &outputPath,
		&summary.ParentTaskID, &summary.DerivationKind, &progressJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return TaskSummary{}, ErrDataSourceNotFound
	}
	if err != nil {
		return TaskSummary{}, fmt.Errorf("read authorized task summary: %w", err)
	}
	if summary.State == "WAITING_SCHEDULE" {
		summary.SchedulingWaitReason = s.taskSchedulingWaitReason(ctx)
		pending := []TaskListItem{{TaskID: taskID, State: summary.State}}
		if err := projectTaskWait(ctx, s.db, pending, &summary); err != nil {
			return TaskSummary{}, err
		}
		summary.WaitingReasonCode = pending[0].WaitingReasonCode
	} else if summary.ExecutionID != "" && (summary.ReconciliationRequired || summary.State == "TIMED_OUT") {
		err := s.db.QueryRowContext(ctx, `SELECT COALESCE(actual_result,''),COALESCE(recovered_at,''),COALESCE(deadline,'') FROM execution_recoveries WHERE execution_id=?`, summary.ExecutionID).Scan(&summary.ActualResult, &summary.RecoveredAt, &summary.ReconciliationDeadline)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return TaskSummary{}, err
		}
	}

	summary.ResultSummary = parseExecutionResultSummary(resultSummaryJSON)
	summary.ProcessEvidence = parseExecutionProcessEvidence(processEvidenceJSON.String)
	summary.Progress = projectTaskProgress(progressJSON.String, summary.TaskType, summary.ReconciliationRequired)
	summary.CancellationRequestID = cancellationRequestID.String
	if cancellationRequestedAt != "" {
		summary.CancellationRequested = true
	}
	if cancellationDeadline != "" {
		if summary.CancellationDeadline, err = parseTaskListTime(cancellationDeadline, false); err != nil {
			return TaskSummary{}, fmt.Errorf("parse task cancellation deadline: %w", err)
		}
	}
	if summary.TaskType == "OBDUMPER_EXPORT" {
		summary.OutputLocation = projectTaskOutputLocation(outputKind, outputPath, summary.CreatorSubjectID == subjectID)
	}
	if summary.SubmittedAt, err = parseTaskListTime(submittedAt, true); err != nil {
		return TaskSummary{}, fmt.Errorf("parse task submission time: %w", err)
	}
	if summary.StartedAt, err = parseTaskListTime(startedAt, false); err != nil {
		return TaskSummary{}, fmt.Errorf("parse task start time: %w", err)
	}
	if summary.FinishedAt, err = parseTaskListTime(finishedAt, false); err != nil {
		return TaskSummary{}, fmt.Errorf("parse task finish time: %w", err)
	}
	if summary.UpdatedAt, err = parseTaskListTime(updatedAt, true); err != nil {
		return TaskSummary{}, fmt.Errorf("parse task update time: %w", err)
	}
	return summary, nil
}

// CountAuthorizedTaskSummaries 只统计当前主体在任务列表可读取范围内的任务。
// 调用方只能据此派生授权范围的页数，不能将原始总数作为全局任务数量返回。
func (s *Store) CountAuthorizedTaskSummaries(ctx context.Context, subjectID string) (int, error) {
	if s == nil || s.db == nil {
		return 0, errors.New("SQLite store is nil")
	}
	if strings.TrimSpace(subjectID) == "" {
		return 0, errors.New("task count subject is invalid")
	}
	var total int
	err := s.db.QueryRowContext(ctx, `
        SELECT COUNT(*)
        FROM tasks t
        WHERE EXISTS (
              SELECT 1 FROM auth_subjects subject
              WHERE subject.subject_id = ? AND subject.account_status = 'ACTIVE'
          )
          AND (
              t.creator_subject_id = ?
              OR EXISTS (
                  SELECT 1 FROM subject_object_scopes task_scope
                  WHERE task_scope.subject_id = ?
                    AND task_scope.scope_type = 'TASK_OPERATE_BY_DATA_SOURCE' AND `+managedTaskOperatorRead("task_scope")+`
                    AND task_scope.object_id = t.data_source_id
              )
          )
    `, subjectID, subjectID, subjectID).Scan(&total)
	if err != nil {
		return 0, fmt.Errorf("count authorized tasks: %w", err)
	}
	return total, nil
}

func parseTaskListTime(value string, required bool) (time.Time, error) {
	if value == "" && !required {
		return time.Time{}, nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}, err
	}
	return parsed.UTC(), nil
}
