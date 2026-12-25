package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// CreateExportDraft 原子保存首条切片草稿、审计和创建幂等结果。
// 数据源必须启用且当前连接配置已有成功测试事实，归档、禁用或未验证数据源不能形成新的导出草稿。
func (s *Store) CreateExportDraft(ctx context.Context, input ExportDraftCreate) (ExportDraftCreateResult, error) {
	if err := validateExportDraftCreate(input); err != nil {
		return ExportDraftCreateResult{}, err
	}
	result := ExportDraftCreateResult{DraftID: input.DraftID}
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var digest, existingID string
		err := tx.QueryRowContext(ctx, `
            SELECT request_digest, COALESCE(resource_id, '')
            FROM request_idempotency
            WHERE subject_id = ? AND operation = 'CREATE_EXPORT_DRAFT' AND idempotency_key = ?
        `, input.OwnerSubjectID, input.IdempotencyKey).Scan(&digest, &existingID)
		if err == nil {
			if digest != input.RequestDigest {
				return ErrIdempotencyConflict
			}
			result.DraftID, result.Replayed = existingID, true
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read export draft idempotency: %w", err)
		}
		insert, err := tx.ExecContext(ctx, `
            INSERT INTO task_drafts(
                draft_kind, draft_id, owner_subject_id, data_source_id, node_id, revision,
                tool_version, metadata_version, capability_version, config_version, config_json,
                config_fingerprint, invalidation_json,
                object_scope_json, content_selection_json, data_format_json, output_config_json,
                performance_config_json, filter_config_json, ddl_behavior_json,
                source_task_id, source_derivation, created_at, updated_at
            )
            SELECT 'OBDUMPER_EXPORT', ?, ?, ?, NULLIF(?, ''), 1, ?, ?, ?, ?, ?, ?, ?,
                   COALESCE(NULLIF(?, ''), '{}'), COALESCE(NULLIF(?, ''), '{}'), COALESCE(NULLIF(?, ''), '{}'),
                   COALESCE(NULLIF(?, ''), '{}'), COALESCE(NULLIF(?, ''), '{}'), COALESCE(NULLIF(?, ''), '{}'),
                   COALESCE(NULLIF(?, ''), '{}'), NULLIF(?, ''), NULLIF(?, ''), ?, ?
            WHERE EXISTS (
                SELECT 1 FROM data_sources
                WHERE data_source_id = ? AND state = 'ENABLED'
                  AND last_test_status = 'SUCCEEDED' AND last_test_source = 'AGENT_JDBC'
            )
              AND ((? = '' AND ? = ?) OR EXISTS (SELECT 1 FROM execution_nodes WHERE node_id = ? AND management_state = 'ENABLED'))
        `, input.DraftID, input.OwnerSubjectID, input.DataSourceID, input.NodeID,
			input.ToolVersion, input.MetadataVersion, input.CapabilityVersion, input.ConfigVersion, input.ConfigJSON,
			input.ConfigFingerprint, input.InvalidationJSON,
			input.ObjectScopeJSON, input.ContentSelectionJSON, input.DataFormatJSON, input.OutputConfigJSON,
			input.PerformanceConfigJSON, input.FilterConfigJSON, input.DDLBehaviorJSON,
			input.SourceTaskID, input.SourceDerivation,
			utcText(input.CreatedAt), utcText(input.UpdatedAt),
			input.DataSourceID, input.NodeID, input.CapabilityVersion, ExportEditingCapabilityVersion, input.NodeID)
		if err != nil {
			return fmt.Errorf("insert export draft: %w", err)
		}
		affected, err := insert.RowsAffected()
		if err != nil {
			return fmt.Errorf("read export draft insert result: %w", err)
		}
		if affected != 1 {
			return ErrDataSourceNotFound
		}
		if err := insertAudit(ctx, tx, "SUBJECT", input.OwnerSubjectID, "EXPORT_DRAFT_CREATED", "EXPORT_DRAFT", input.DraftID, "SUCCEEDED", input.RequestID, input.CreatedAt); err != nil {
			return err
		}
		if input.SourceTaskID != "" {
			if err := insertAudit(ctx, tx, "SUBJECT", input.OwnerSubjectID, "TASK_DRAFT_DERIVED", "TASK", input.SourceTaskID, "SUCCEEDED", input.RequestID, input.CreatedAt); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `
            INSERT INTO request_idempotency(
                subject_id, operation, idempotency_key, request_digest, result_status,
                resource_kind, resource_id, response_json, created_at, expires_at
            ) VALUES (?, 'CREATE_EXPORT_DRAFT', ?, ?, 201, 'EXPORT_DRAFT', ?, '{}', ?, ?)
        `, input.OwnerSubjectID, input.IdempotencyKey, input.RequestDigest, input.DraftID,
			utcText(input.CreatedAt), utcText(input.CreatedAt.Add(24*time.Hour))); err != nil {
			return fmt.Errorf("write export draft idempotency: %w", err)
		}
		return nil
	})
	return result, err
}

// GetExportDraft 返回草稿配置与版本事实；对象范围校验由服务端完成。
func (s *Store) GetExportDraft(ctx context.Context, draftID string) (ExportDraft, error) {
	if s == nil || s.db == nil {
		return ExportDraft{}, errors.New("SQLite store is nil")
	}
	var draft ExportDraft
	var createdAt, updatedAt string
	err := s.db.QueryRowContext(ctx, `
        SELECT draft_id, owner_subject_id, data_source_id, COALESCE(node_id, ''), revision,
               tool_version, metadata_version, capability_version, config_version, config_json,
               COALESCE(config_fingerprint, ''), invalidation_json,
               object_scope_json, content_selection_json, data_format_json, output_config_json,
               performance_config_json, filter_config_json, ddl_behavior_json,
               COALESCE(source_task_id, ''), COALESCE(source_derivation, ''),
               created_at, updated_at
        FROM task_drafts WHERE draft_id = ? AND deleted_at IS NULL AND draft_kind = 'OBDUMPER_EXPORT'
    `, draftID).Scan(&draft.DraftID, &draft.OwnerSubjectID, &draft.DataSourceID, &draft.NodeID, &draft.Revision,
		&draft.ToolVersion, &draft.MetadataVersion, &draft.CapabilityVersion, &draft.ConfigVersion, &draft.ConfigJSON,
		&draft.ConfigFingerprint, &draft.InvalidationJSON,
		&draft.ObjectScopeJSON, &draft.ContentSelectionJSON, &draft.DataFormatJSON, &draft.OutputConfigJSON,
		&draft.PerformanceConfigJSON, &draft.FilterConfigJSON, &draft.DDLBehaviorJSON,
		&draft.SourceTaskID, &draft.SourceDerivation,
		&createdAt, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ExportDraft{}, ErrDataSourceNotFound
	}
	if err != nil {
		return ExportDraft{}, fmt.Errorf("read export draft: %w", err)
	}
	var parseErr error
	if draft.CreatedAt, parseErr = time.Parse(time.RFC3339Nano, createdAt); parseErr != nil {
		return ExportDraft{}, fmt.Errorf("parse export draft create time: %w", parseErr)
	}
	if draft.UpdatedAt, parseErr = time.Parse(time.RFC3339Nano, updatedAt); parseErr != nil {
		return ExportDraft{}, fmt.Errorf("parse export draft update time: %w", parseErr)
	}
	draft.CreatedAt, draft.UpdatedAt = draft.CreatedAt.UTC(), draft.UpdatedAt.UTC()
	draft.SubmittedTaskID, err = s.submittedDraftTaskID(ctx, draft.OwnerSubjectID, draft.DraftID, draft.Revision)
	if err != nil {
		return ExportDraft{}, err
	}
	return draft, nil
}

func (s *Store) UpdateDraft(ctx context.Context, input DraftUpdate) (int64, error) {
	if err := validateDraftUpdate(input); err != nil {
		return 0, err
	}
	var revision int64
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `
            UPDATE task_drafts
            SET revision = revision + 1,
                data_source_id = CASE WHEN ? THEN ? ELSE data_source_id END,
                node_id = CASE WHEN ? THEN NULLIF(?, '') ELSE node_id END,
                config_json = ?,
                config_fingerprint = ?,
                invalidation_json = ?,
                config_version = ?,
                metadata_version = COALESCE(NULLIF(?, ''), metadata_version),
                capability_version = COALESCE(NULLIF(?, ''), capability_version),
                object_scope_json = COALESCE(NULLIF(?, ''), '{}'),
                content_selection_json = COALESCE(NULLIF(?, ''), '{}'),
                data_format_json = COALESCE(NULLIF(?, ''), '{}'),
                output_config_json = COALESCE(NULLIF(?, ''), '{}'),
                performance_config_json = COALESCE(NULLIF(?, ''), '{}'),
                filter_config_json = COALESCE(NULLIF(?, ''), '{}'),
                ddl_behavior_json = COALESCE(NULLIF(?, ''), '{}'),
                updated_at = ?
            WHERE draft_id = ? AND revision = ? AND deleted_at IS NULL AND draft_kind = 'OBDUMPER_EXPORT'
              AND (? = '' OR (owner_subject_id = ? AND EXISTS(SELECT 1 FROM auth_subjects a WHERE a.subject_id = ? AND a.account_status = 'ACTIVE')))
              AND (? = 0 OR (capability_version = ? AND source_task_id IS NULL
                AND EXISTS (SELECT 1 FROM data_sources s WHERE s.data_source_id = ? AND s.state = 'ENABLED' AND s.last_test_status = 'SUCCEEDED' AND s.last_test_source = 'AGENT_JDBC')
                AND (? = '' OR EXISTS (SELECT 1 FROM execution_nodes n WHERE n.node_id = ? AND n.management_state = 'ENABLED'))))
        `, input.RebindEditing, input.DataSourceID, input.RebindEditing, input.NodeID,
			input.ConfigJSON, input.ConfigFingerprint, input.InvalidationJSON, input.ConfigVersion, input.MetadataVersion, input.CapabilityVersion,
			input.ObjectScopeJSON, input.ContentSelectionJSON, input.DataFormatJSON, input.OutputConfigJSON,
			input.PerformanceConfigJSON, input.FilterConfigJSON, input.DDLBehaviorJSON,
			utcText(input.UpdatedAt), input.DraftID, input.ExpectedRevision, input.ActorSubjectID, input.ActorSubjectID, input.ActorSubjectID, input.RebindEditing, ExportEditingCapabilityVersion,
			input.DataSourceID, input.NodeID, input.NodeID)
		if err != nil {
			return fmt.Errorf("update export draft: %w", err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("read export draft update result: %w", err)
		}
		if affected != 1 {
			return ErrRevisionConflict
		}
		// 新配置撤销尚未用于任务的旧检查；历史任务的冻结证据不随草稿编辑改写。
		if _, err := tx.ExecContext(ctx, `UPDATE precheck_runs SET status='INVALIDATED' WHERE draft_id=? AND status IN ('PENDING','LEASED','SUCCEEDED') AND NOT EXISTS(SELECT 1 FROM tasks t WHERE t.precheck_id=precheck_runs.precheck_id)`, input.DraftID); err != nil {
			return err
		}
		revision = input.ExpectedRevision + 1
		if input.ActorSubjectID != "" {
			return insertAudit(ctx, tx, "SUBJECT", input.ActorSubjectID, "EXPORT_DRAFT_SAVED", "EXPORT_DRAFT", input.DraftID, "SUCCEEDED", input.RequestID, input.UpdatedAt)
		}
		return nil
	})
	return revision, err
}

func validateDraftUpdate(input DraftUpdate) error {
	if input.DraftID == "" || input.ExpectedRevision < 1 || input.ConfigFingerprint == "" || input.UpdatedAt.IsZero() {
		return errors.New("draft update identity is invalid")
	}
	if (input.MetadataVersion == "") != (input.CapabilityVersion == "") {
		return errors.New("draft metadata update must include capability version")
	}
	if input.RebindEditing && input.DataSourceID == "" {
		return errors.New("editing draft binding is invalid")
	}
	if (input.ActorSubjectID == "") != (input.RequestID == "") {
		return errors.New("draft audit identity is invalid")
	}
	if !validEditingExportMarker(input.ConfigJSON, input.CapabilityVersion) {
		return errors.New("editing draft marker is invalid")
	}
	if !oneOf(input.ConfigVersion, "v5", "v6") {
		return errors.New("draft configuration version is invalid")
	}
	if !isSHA256(input.ConfigFingerprint) {
		return errors.New("draft configuration fingerprint is invalid")
	}
	if err := validateSafeObjectJSON(input.ConfigJSON); err != nil {
		return fmt.Errorf("draft configuration is invalid: %w", err)
	}
	if err := validateSafeObjectJSON(input.InvalidationJSON); err != nil {
		return fmt.Errorf("draft invalidation is invalid: %w", err)
	}
	if err := validateDraftStructuredJSON(input.ObjectScopeJSON, input.ContentSelectionJSON, input.DataFormatJSON, input.OutputConfigJSON, input.PerformanceConfigJSON, input.FilterConfigJSON, input.DDLBehaviorJSON); err != nil {
		return err
	}
	return nil
}

// validateExportDraftCreate 拒绝秘密字段并核对阶段标记；编辑内容摘要与执行能力不能混用。
func validateExportDraftCreate(input ExportDraftCreate) error {
	if input.DraftID == "" || input.OwnerSubjectID == "" || input.DataSourceID == "" || (input.NodeID == "" && input.CapabilityVersion != ExportEditingCapabilityVersion) || input.ToolVersion == "" || input.MetadataVersion == "" || input.CapabilityVersion == "" || input.RequestID == "" || input.IdempotencyKey == "" || input.CreatedAt.IsZero() || input.UpdatedAt.IsZero() {
		return errors.New("export draft create identity is invalid")
	}
	if !validEditingExportMarker(input.ConfigJSON, input.CapabilityVersion) {
		return errors.New("editing draft marker is invalid")
	}
	if !oneOf(input.ConfigVersion, "v5", "v6") {
		return errors.New("export draft configuration version is invalid")
	}
	if !isSHA256(input.ConfigFingerprint) || !isSHA256(input.RequestDigest) {
		return errors.New("export draft create fingerprint is invalid")
	}
	if err := validateSafeObjectJSON(input.ConfigJSON); err != nil {
		return fmt.Errorf("export draft configuration is invalid: %w", err)
	}
	if err := validateSafeObjectJSON(input.InvalidationJSON); err != nil {
		return fmt.Errorf("export draft invalidation is invalid: %w", err)
	}
	if err := validateDraftStructuredJSON(input.ObjectScopeJSON, input.ContentSelectionJSON, input.DataFormatJSON, input.OutputConfigJSON, input.PerformanceConfigJSON, input.FilterConfigJSON, input.DDLBehaviorJSON); err != nil {
		return err
	}
	return nil
}

// validateDraftStructuredJSON 校验 v6 草稿的结构化子配置列。
// 每个值允许为空（写入时回退为 '{}'），非空时必须是安全 JSON 对象。
func validateDraftStructuredJSON(values ...string) error {
	for _, value := range values {
		if value == "" {
			continue
		}
		if err := validateSafeObjectJSON(value); err != nil {
			return fmt.Errorf("draft structured configuration is invalid: %w", err)
		}
	}
	return nil
}
