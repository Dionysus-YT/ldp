package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// templateAuditResource 保持历史导出审计标识，同时为普通导入提供准确的资源与幂等命名空间。
func templateAuditResource(taskType string) string {
	if taskType == "OBLOADER_NORMAL_IMPORT" {
		return "NORMAL_IMPORT_CONFIG_TEMPLATE"
	}
	return "EXPORT_CONFIG_TEMPLATE"
}

// CreateExportConfigTemplate 在同一事务内写入同类型模板、审计与幂等记录。
// 配置不包含凭据、节点、预检查或风险确认；普通导入来源在本事务内再次复验。
func (s *Store) CreateExportConfigTemplate(ctx context.Context, input ExportConfigTemplateCreate) (ExportConfigTemplateCreateResult, error) {
	if err := validateExportConfigTemplateCreate(input); err != nil {
		return ExportConfigTemplateCreateResult{}, err
	}
	result := ExportConfigTemplateCreateResult{TemplateID: input.TemplateID}
	resourceKind := templateAuditResource(input.TaskType)
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var digest, existingID string
		err := tx.QueryRowContext(ctx, `
            SELECT request_digest, COALESCE(resource_id, '')
            FROM request_idempotency
            WHERE subject_id = ? AND operation = ? AND idempotency_key = ?`,
			input.OwnerSubjectID, "CREATE_"+resourceKind, input.IdempotencyKey).Scan(&digest, &existingID)
		switch {
		case err == nil:
			if digest != input.RequestDigest {
				return ErrIdempotencyConflict
			}
			result.TemplateID, result.Replayed = existingID, true
			return nil
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("read export config template idempotency: %w", err)
		}
		if input.TaskType == "OBLOADER_NORMAL_IMPORT" {
			if err := validateNormalImportTemplateSource(ctx, tx, input); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `
            INSERT INTO task_templates(
                template_id, owner_subject_id, display_name, capability_version, config_json,
                config_fingerprint, source_task_id, created_at, updated_at, revision, task_type
            ) VALUES (?, ?, ?, ?, ?, ?, NULLIF(?, ''), ?, ?, 1, ?)
        `, input.TemplateID, input.OwnerSubjectID, input.DisplayName, input.CapabilityVersion, input.ConfigJSON,
			input.ConfigFingerprint, input.SourceTaskID, utcText(input.CreatedAt), utcText(input.UpdatedAt), input.TaskType); err != nil {
			return fmt.Errorf("insert export config template: %w", err)
		}
		if err := grantCreatedObjectScopes(ctx, tx, input.OwnerSubjectID, "TEMPLATE", input.TemplateID, input.CreatedAt); err != nil {
			return err
		}
		if err := insertAudit(ctx, tx, "SUBJECT", input.OwnerSubjectID, resourceKind+"_CREATED", resourceKind, input.TemplateID, "SUCCEEDED", input.RequestID, input.CreatedAt); err != nil {
			return err
		}
		if input.SourceTaskID != "" {
			if err := insertAudit(ctx, tx, "SUBJECT", input.OwnerSubjectID, "TASK_TEMPLATE_SAVED", "TASK", input.SourceTaskID, "SUCCEEDED", input.RequestID, input.CreatedAt); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `
            INSERT INTO request_idempotency(
                subject_id, operation, idempotency_key, request_digest, result_status,
                resource_kind, resource_id, response_json, created_at, expires_at
            ) VALUES (?, ?, ?, ?, 201, ?, ?, '{}', ?, ?)
        `, input.OwnerSubjectID, "CREATE_"+resourceKind, input.IdempotencyKey, input.RequestDigest, resourceKind, input.TemplateID,
			utcText(input.CreatedAt), utcText(input.CreatedAt.Add(24*time.Hour))); err != nil {
			return fmt.Errorf("write export config template idempotency: %w", err)
		}
		return nil
	})
	if err != nil {
		return ExportConfigTemplateCreateResult{}, err
	}
	return result, nil
}

// ListExportConfigTemplates 返回当前角色及范围可见的导出模板摘要，不含配置 JSON。
func (s *Store) ListExportConfigTemplates(ctx context.Context, ownerSubjectID string) ([]ExportConfigTemplate, error) {
	return s.listConfigTemplates(ctx, ownerSubjectID, true)
}

// ListConfigTemplates 返回当前主体可见的两类模板摘要，不包含配置或绑定事实。
func (s *Store) ListConfigTemplates(ctx context.Context, ownerSubjectID string) ([]ExportConfigTemplate, error) {
	return s.listConfigTemplates(ctx, ownerSubjectID, false)
}

func (s *Store) listConfigTemplates(ctx context.Context, ownerSubjectID string, exportOnly bool) ([]ExportConfigTemplate, error) {
	if ownerSubjectID == "" {
		return nil, errors.New("template owner is required")
	}
	predicate := ""
	if exportOnly {
		predicate = " AND task_type='OBDUMPER_EXPORT'"
	}
	rows, err := s.db.QueryContext(ctx, `
        SELECT template_id, owner_subject_id, display_name, capability_version, '' , config_fingerprint,
               COALESCE(source_task_id, ''), revision, created_at, updated_at, task_type
        FROM task_templates WHERE `+templatePermissionPredicate("READ")+predicate+` ORDER BY created_at DESC,template_id DESC`, ownerSubjectID)
	if err != nil {
		return nil, fmt.Errorf("list export config templates: %w", err)
	}
	defer rows.Close()
	var templates []ExportConfigTemplate
	for rows.Next() {
		var template ExportConfigTemplate
		var configJSON string
		var createdAt, updatedAt string
		if err := rows.Scan(&template.TemplateID, &template.OwnerSubjectID, &template.DisplayName, &template.CapabilityVersion,
			&configJSON, &template.ConfigFingerprint, &template.SourceTaskID, &template.Revision, &createdAt, &updatedAt, &template.TaskType); err != nil {
			return nil, fmt.Errorf("scan export config template: %w", err)
		}
		if template.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt); err != nil {
			return nil, fmt.Errorf("parse export config template create time: %w", err)
		}
		if template.UpdatedAt, err = time.Parse(time.RFC3339Nano, updatedAt); err != nil {
			return nil, fmt.Errorf("parse export config template update time: %w", err)
		}
		// 共享模板不披露来源任务；获得模板职责不等于获得历史任务读取权。
		if template.OwnerSubjectID != ownerSubjectID {
			template.SourceTaskID = ""
		}
		templates = append(templates, template)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate export config templates: %w", err)
	}
	return templates, nil
}

// GetAuthorizedExportConfigTemplate 供服务端内部读取当前授权模板，配置不直接返回浏览器。
// 类型核对可使用管理职责，真正派生仍须在入口单独检查模板使用权限；无权与不存在同错。
func (s *Store) GetAuthorizedExportConfigTemplate(ctx context.Context, templateID, subjectID string) (ExportConfigTemplate, error) {
	if templateID == "" || subjectID == "" {
		return ExportConfigTemplate{}, ErrDataSourceNotFound
	}
	var template ExportConfigTemplate
	var createdAt, updatedAt string
	err := s.db.QueryRowContext(ctx, `
        SELECT template_id, owner_subject_id, display_name, capability_version, config_json, config_fingerprint,
               COALESCE(source_task_id, ''), revision, created_at, updated_at, task_type
        FROM task_templates WHERE template_id = ? AND `+templatePermissionPredicate("READ"), templateID, subjectID).
		Scan(&template.TemplateID, &template.OwnerSubjectID, &template.DisplayName, &template.CapabilityVersion, &template.ConfigJSON,
			&template.ConfigFingerprint, &template.SourceTaskID, &template.Revision, &createdAt, &updatedAt, &template.TaskType)
	if errors.Is(err, sql.ErrNoRows) {
		return ExportConfigTemplate{}, ErrDataSourceNotFound
	}
	if err != nil {
		return ExportConfigTemplate{}, fmt.Errorf("read authorized export config template: %w", err)
	}
	if template.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt); err != nil {
		return ExportConfigTemplate{}, fmt.Errorf("parse export config template create time: %w", err)
	}
	if template.UpdatedAt, err = time.Parse(time.RFC3339Nano, updatedAt); err != nil {
		return ExportConfigTemplate{}, fmt.Errorf("parse export config template update time: %w", err)
	}
	if template.OwnerSubjectID != subjectID {
		template.SourceTaskID = ""
	}
	return template, nil
}

// UpdateExportConfigTemplate 只允许版本保护的模板名称更新；配置内容不可变。
func (s *Store) UpdateExportConfigTemplate(ctx context.Context, input ExportConfigTemplateUpdate) (int64, error) {
	if input.TemplateID == "" || input.ActorSubjectID == "" || input.ExpectedRevision < 1 || input.RequestID == "" || strings.TrimSpace(input.DisplayName) == "" || len(input.DisplayName) > 256 || input.UpdatedAt.IsZero() {
		return 0, errors.New("export config template update is invalid")
	}
	revision := int64(0)
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var owner, taskType string
		var currentRevision int64
		if err := tx.QueryRowContext(ctx, `SELECT owner_subject_id, revision, task_type FROM task_templates WHERE template_id = ?`, input.TemplateID).Scan(&owner, &currentRevision, &taskType); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrDataSourceNotFound
			}
			return fmt.Errorf("read export config template for update: %w", err)
		}
		if err := checkTemplateManagement(ctx, tx, input.ActorSubjectID, input.TemplateID); err != nil {
			return err
		}
		if currentRevision != input.ExpectedRevision {
			return ErrRevisionConflict
		}
		if _, err := tx.ExecContext(ctx, `UPDATE task_templates SET display_name = ?, revision = revision + 1, updated_at = ? WHERE template_id = ?`,
			strings.TrimSpace(input.DisplayName), utcText(input.UpdatedAt), input.TemplateID); err != nil {
			return fmt.Errorf("update export config template: %w", err)
		}
		revision = currentRevision + 1
		kind := templateAuditResource(taskType)
		return insertAudit(ctx, tx, "SUBJECT", input.ActorSubjectID, kind+"_RENAMED", kind, input.TemplateID, "SUCCEEDED", input.RequestID, input.UpdatedAt)
	})
	return revision, err
}

// DeleteExportConfigTemplate 在同一事务复验模板管理职责和版本；无权与不存在同错。
func (s *Store) DeleteExportConfigTemplate(ctx context.Context, templateID, actorSubjectID string, expectedRevision int64, requestID string, deletedAt time.Time) error {
	if templateID == "" || actorSubjectID == "" || expectedRevision < 1 || requestID == "" || deletedAt.IsZero() {
		return errors.New("export config template deletion is invalid")
	}
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		var owner, taskType string
		var revision int64
		if err := tx.QueryRowContext(ctx, `SELECT owner_subject_id, revision, task_type FROM task_templates WHERE template_id = ?`, templateID).Scan(&owner, &revision, &taskType); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrDataSourceNotFound
			}
			return fmt.Errorf("read export config template for deletion: %w", err)
		}
		if err := checkTemplateManagement(ctx, tx, actorSubjectID, templateID); err != nil {
			return err
		}
		if revision != expectedRevision {
			return ErrRevisionConflict
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM task_templates WHERE template_id = ?`, templateID); err != nil {
			return fmt.Errorf("delete export config template: %w", err)
		}
		kind := templateAuditResource(taskType)
		return insertAudit(ctx, tx, "SUBJECT", actorSubjectID, kind+"_DELETED", kind, templateID, "SUCCEEDED", requestID, deletedAt)
	})
}

// validateExportConfigTemplateCreate 校验模板创建输入：名称、指纹与安全配置 JSON。
func validateExportConfigTemplateCreate(input ExportConfigTemplateCreate) error {
	if input.TaskType != "OBDUMPER_EXPORT" && input.TaskType != "OBLOADER_NORMAL_IMPORT" {
		return errors.New("模板类型不受支持")
	}
	if input.TemplateID == "" || input.OwnerSubjectID == "" || strings.TrimSpace(input.DisplayName) == "" || len(input.DisplayName) > 256 ||
		input.CapabilityVersion == "" || !isSHA256(input.ConfigFingerprint) || input.RequestID == "" || input.IdempotencyKey == "" || !isSHA256(input.RequestDigest) || input.CreatedAt.IsZero() {
		return errors.New("export config template create is incomplete")
	}
	if err := validateSafeObjectJSON(input.ConfigJSON); err != nil {
		return fmt.Errorf("export config template config is invalid: %w", err)
	}
	return nil
}
