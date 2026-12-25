package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"ldp/internal/server/identity"
	"ldp/internal/server/store"
)

// templateWriteRequest 是模板改名/保存请求体；配置内容不可变，只允许名称输入。
type templateWriteRequest struct {
	DisplayName string `json:"displayName"`
}

// templateCreateDraftRequest 是由模板创建草稿的请求体：数据源与执行节点在此时重新选择。
type templateCreateDraftRequest struct {
	DataSourceID string `json:"dataSourceId"`
	NodeID       string `json:"nodeId"`
}

// templateResponse 是模板安全投影：绝不包含配置 JSON 原文（配置只在创建草稿时服务端读取）。
type templateResponse struct {
	// AvailableActions 只描述当前模板的操作资格，不授予底层引用权限；每次写入仍须复验。
	AvailableActions  []string `json:"availableActions"`
	TaskType          string   `json:"taskType"`
	ID                string   `json:"id"`
	DisplayName       string   `json:"displayName"`
	CapabilityVersion string   `json:"capabilityVersion"`
	ConfigFingerprint string   `json:"configFingerprint"`
	SourceTaskID      string   `json:"sourceTaskId,omitempty"`
	Revision          int64    `json:"revision"`
	CreatedAt         string   `json:"createdAt"`
	UpdatedAt         string   `json:"updatedAt"`
}

func newTemplateResponse(template store.ExportConfigTemplate) templateResponse {
	return templateResponse{
		TaskType: template.TaskType,
		ID:       template.TemplateID, DisplayName: template.DisplayName, CapabilityVersion: template.CapabilityVersion,
		ConfigFingerprint: template.ConfigFingerprint, SourceTaskID: template.SourceTaskID, Revision: template.Revision,
		CreatedAt: template.CreatedAt.UTC().Format(time.RFC3339Nano), UpdatedAt: template.UpdatedAt.UTC().Format(time.RFC3339Nano),
	}
}

// listExportConfigTemplates 返回当前主体拥有的模板安全投影（不含配置）。
func (s *Server) listExportConfigTemplates(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if s.templates == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置模板管理", false)
		return
	}
	read := s.templates.ListExportConfigTemplates
	if r.URL.Path == "/api/v2/config-templates" {
		reader, ok := s.templates.(interface {
			ListConfigTemplates(context.Context, string) ([]store.ExportConfigTemplate, error)
		})
		if !ok {
			writeError(w, 503, "TEMPLATE_QUERY_FAILED", "模板查询暂时不可用", false)
			return
		}
		read = reader.ListConfigTemplates
	}
	templates, err := read(r.Context(), principal.ID)
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "TEMPLATE_QUERY_FAILED", "模板查询失败", true, err)
		return
	}
	items := make([]templateResponse, 0, len(templates))
	for _, template := range templates {
		actions := s.templateActions(r.Context(), principal, template)
		// 目录读取后再次失去全部职责时，不继续返回旧摘要或数量。
		if len(actions) == 0 {
			continue
		}
		item := newTemplateResponse(template)
		item.AvailableActions = actions
		items = append(items, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "items": items})
}

// saveTaskTemplate 从成功任务保存模板（EX-I8 模板复用）：
// 只复制非敏感 v6 配置并剥离对象存储凭据引用；不复制凭据、节点、预检查、风险确认、日志或结果。
func (s *Server) saveTaskTemplate(w http.ResponseWriter, r *http.Request, principal identity.Principal, taskID string) {
	if s.templates == nil || s.tasks == nil || s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置模板管理依赖", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeTemplateCreate, "platform") != nil {
		notFound(w, r)
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(key) < 16 || len(key) > 200 {
		writeError(w, http.StatusBadRequest, "IDEMPOTENCY_KEY_INVALID", "幂等键格式无效", false)
		return
	}
	var request templateWriteRequest
	if !decodeBrowserJSON(w, r, &request) {
		return
	}
	displayName := strings.TrimSpace(request.DisplayName)
	if displayName == "" || len(displayName) > 256 {
		writeError(w, http.StatusBadRequest, "REQUEST_INVALID", "模板名称无效", false)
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
	if source.State != "SUCCEEDED" || source.ReconciliationRequired {
		writeError(w, http.StatusUnprocessableEntity, "TASK_NOT_SUCCEEDED", "只有成功任务可以保存为模板", false)
		return
	}
	if source.TaskType == "OBLOADER_NORMAL_IMPORT" {
		s.saveNormalImportTemplate(w, r, principal, source, displayName, key)
		return
	}
	if source.TaskType != "OBDUMPER_EXPORT" {
		writeError(w, http.StatusUnprocessableEntity, "TEMPLATE_SOURCE_UNSUPPORTED", "该任务类型不支持保存为模板", false)
		return
	}
	if source.SnapshotVersion != "v2" {
		writeError(w, http.StatusUnprocessableEntity, "TEMPLATE_SOURCE_UNSUPPORTED", "该任务快照版本不支持保存为模板", false)
		return
	}
	configJSON, err := templateConfigFromSource(source.SnapshotJSON)
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "TASK_SNAPSHOT_UNAVAILABLE", "任务快照暂时不可用", true, err)
		return
	}
	templateID := newOpaqueID()
	if templateID == "" {
		writeError(w, http.StatusServiceUnavailable, "IDENTIFIER_UNAVAILABLE", "服务暂时不可用", true)
		return
	}
	now := time.Now().UTC()
	created, err := s.templates.CreateExportConfigTemplate(r.Context(), store.ExportConfigTemplateCreate{
		ExportConfigTemplate: store.ExportConfigTemplate{TaskType: "OBDUMPER_EXPORT",
			TemplateID: templateID, OwnerSubjectID: principal.ID, DisplayName: displayName,
			CapabilityVersion: source.CapabilityVersion, ConfigJSON: configJSON, ConfigFingerprint: source.ConfigFingerprint,
			SourceTaskID: source.TaskID, CreatedAt: now, UpdatedAt: now,
		},
		RequestID: requestID(w), IdempotencyKey: key, RequestDigest: templateWriteDigest("SAVE_TEMPLATE", taskID, displayName),
	})
	if err != nil {
		if errors.Is(err, store.ErrIdempotencyConflict) {
			writeError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "幂等键已用于不同请求", false)
			return
		}
		writeDependencyError(w, http.StatusServiceUnavailable, "TEMPLATE_CREATE_FAILED", "模板创建失败", true, err)
		return
	}
	status := http.StatusCreated
	if created.Replayed {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]any{"requestId": requestID(w), "id": created.TemplateID, "sourceTaskId": taskID, "replayed": created.Replayed})
}

// templateConfigFromSource 从任务冻结快照解析嵌套 v6 配置并剥离对象存储凭据引用。
// 模板不复制凭据；由模板创建草稿时用户在向导中重新绑定存储凭据。
func templateConfigFromSource(snapshotJSON string) (string, error) {
	var stored struct {
		Config *store.ExportConfig `json:"config"`
	}
	if err := json.Unmarshal([]byte(snapshotJSON), &stored); err != nil || stored.Config == nil {
		return "", errors.New("template source config is unavailable")
	}
	stored.Config.OutputConfig.StorageCredential = nil
	raw, err := json.Marshal(stored.Config)
	if err != nil {
		return "", errors.New("template config encode failed")
	}
	return string(raw), nil
}

// updateExportConfigTemplate 只允许版本保护下的模板改名；配置内容不可变。
func (s *Server) updateExportConfigTemplate(w http.ResponseWriter, r *http.Request, principal identity.Principal, templateID string) {
	if s.templates == nil || s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置模板管理", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	expectedRevision, ok := parseIfMatchRevision(r.Header.Get("If-Match"))
	if !ok {
		writeError(w, http.StatusPreconditionFailed, "REVISION_REQUIRED", "需要有效的模板版本号", false)
		return
	}
	var request templateWriteRequest
	if !decodeBrowserJSON(w, r, &request) {
		return
	}
	displayName := strings.TrimSpace(request.DisplayName)
	if displayName == "" || len(displayName) > 256 {
		writeError(w, http.StatusBadRequest, "REQUEST_INVALID", "模板名称无效", false)
		return
	}
	if !s.templateTypeAllowed(w, r, principal, templateID) {
		return
	}
	revision, err := s.templates.UpdateExportConfigTemplate(r.Context(), store.ExportConfigTemplateUpdate{
		TemplateID: templateID, ActorSubjectID: principal.ID, ExpectedRevision: expectedRevision,
		DisplayName: displayName, RequestID: requestID(w), UpdatedAt: time.Now().UTC(),
	})
	if err != nil {
		if errors.Is(err, store.ErrDataSourceNotFound) {
			notFound(w, r)
			return
		}
		if errors.Is(err, store.ErrRevisionConflict) {
			writeError(w, http.StatusPreconditionFailed, "REVISION_CONFLICT", "模板已发生变化，请刷新后重试", false)
			return
		}
		writeDependencyError(w, http.StatusServiceUnavailable, "TEMPLATE_UPDATE_FAILED", "模板更新失败", true, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "revision": revision})
}

// deleteExportConfigTemplate 删除主体拥有的模板（版本保护；无权与不存在同 404）。
func (s *Server) deleteExportConfigTemplate(w http.ResponseWriter, r *http.Request, principal identity.Principal, templateID string) {
	if s.templates == nil || s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置模板管理", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	expectedRevision, ok := parseIfMatchRevision(r.Header.Get("If-Match"))
	if !ok {
		writeError(w, http.StatusPreconditionFailed, "REVISION_REQUIRED", "需要有效的模板版本号", false)
		return
	}
	if !s.templateTypeAllowed(w, r, principal, templateID) {
		return
	}
	if err := s.templates.DeleteExportConfigTemplate(r.Context(), templateID, principal.ID, expectedRevision, requestID(w), time.Now().UTC()); err != nil {
		if errors.Is(err, store.ErrDataSourceNotFound) {
			notFound(w, r)
			return
		}
		if errors.Is(err, store.ErrRevisionConflict) {
			writeError(w, http.StatusPreconditionFailed, "REVISION_CONFLICT", "模板已发生变化，请刷新后重试", false)
			return
		}
		writeDependencyError(w, http.StatusServiceUnavailable, "TEMPLATE_DELETE_FAILED", "模板删除失败", true, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "deleted": true})
}

// createDraftFromTemplate 由模板创建可编辑 v6 草稿（EX-I8 模板复用）：
// 数据源与执行节点由用户此时重新选择；模板不复制凭据（存储凭据引用已剥离）、预检查或风险确认。
func (s *Server) createDraftFromTemplate(w http.ResponseWriter, r *http.Request, principal identity.Principal, templateID string) {
	if s.templates == nil || s.drafts == nil || s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置模板依赖", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeTemplateUse, templateID) != nil {
		notFound(w, r)
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(key) < 16 || len(key) > 200 {
		writeError(w, http.StatusBadRequest, "IDEMPOTENCY_KEY_INVALID", "幂等键格式无效", false)
		return
	}
	var request templateCreateDraftRequest
	if !decodeBrowserJSON(w, r, &request) {
		return
	}
	if request.DataSourceID == "" || request.NodeID == "" {
		writeError(w, http.StatusBadRequest, "REQUEST_INVALID", "数据源与执行节点不能为空", false)
		return
	}
	template, err := s.templates.GetAuthorizedExportConfigTemplate(r.Context(), templateID, principal.ID)
	if err != nil {
		if errors.Is(err, store.ErrDataSourceNotFound) {
			notFound(w, r)
			return
		}
		writeDependencyError(w, http.StatusServiceUnavailable, "TEMPLATE_QUERY_FAILED", "模板查询失败", true, err)
		return
	}
	if !templateTypeMatchesRoute(r, template.TaskType) {
		notFound(w, r)
		return
	}
	if template.TaskType == "OBLOADER_NORMAL_IMPORT" {
		s.createNormalImportDraftFromTemplate(w, r, principal, template, request, key)
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeDataSourceUse, request.DataSourceID) != nil || identity.Can(r.Context(), s.authorizer, principal, identity.ScopeNodeUse, request.NodeID) != nil {
		notFound(w, r)
		return
	}
	var config store.ExportConfig
	if err := json.Unmarshal([]byte(template.ConfigJSON), &config); err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "TEMPLATE_CONFIG_UNAVAILABLE", "模板配置暂时不可用", true, err)
		return
	}
	writeRequest := exportDraftWriteRequest{ConfigVersion: "v6", DataSourceID: request.DataSourceID, NodeID: request.NodeID, Config: &config}
	normalized, err := normalizeExportDraftRequest(writeRequest)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "EXPORT_DRAFT_REJECTED", "模板配置不符合当前可派生边界", false)
		return
	}
	preview, _, _, err := s.generateNewExportDraft(r.Context(), normalized)
	if errors.Is(err, errGeneralizedGeneratorUnavailable) {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置泛化导出能力", false)
		return
	}
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "EXPORT_DRAFT_REJECTED", "模板配置不符合当前可派生边界", false)
		return
	}
	configVersion, configJSON, structured, err := buildDraftPersistence(writeRequest, normalized)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "EXPORT_DRAFT_REJECTED", "模板配置不符合当前可派生边界", false)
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
			DraftID: draftID, OwnerSubjectID: principal.ID, DataSourceID: request.DataSourceID, NodeID: request.NodeID,
			ToolVersion: preview.ToolVersion, MetadataVersion: preview.MetadataVersion, CapabilityVersion: preview.CapabilityVersion,
			ConfigVersion: configVersion, ConfigJSON: configJSON, ConfigFingerprint: preview.ConfigFingerprint, InvalidationJSON: `{}`,
			ObjectScopeJSON: structured.ObjectScopeJSON, ContentSelectionJSON: structured.ContentSelectionJSON, DataFormatJSON: structured.DataFormatJSON,
			OutputConfigJSON: structured.OutputConfigJSON, PerformanceConfigJSON: structured.PerformanceConfigJSON,
			FilterConfigJSON: structured.FilterConfigJSON, DDLBehaviorJSON: structured.DDLBehaviorJSON,
			CreatedAt: now, UpdatedAt: now,
		},
		RequestID: requestID(w), IdempotencyKey: key, RequestDigest: templateWriteDigest("CREATE_DRAFT", templateID, request.DataSourceID, request.NodeID),
	})
	if err != nil {
		if errors.Is(err, store.ErrIdempotencyConflict) {
			writeError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "幂等键已用于不同请求", false)
			return
		}
		if errors.Is(err, store.ErrDataSourceNotFound) {
			writeError(w, http.StatusUnprocessableEntity, "TEMPLATE_DRAFT_SOURCE_UNAVAILABLE", "数据源或执行节点当前不可用，请先恢复其可用性", false)
			return
		}
		writeDependencyError(w, http.StatusServiceUnavailable, "TEMPLATE_DRAFT_CREATE_FAILED", "由模板创建草稿失败", true, err)
		return
	}
	status := http.StatusCreated
	if created.Replayed {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]any{"requestId": requestID(w), "draftId": created.DraftID, "templateId": templateID, "taskType": "OBDUMPER_EXPORT", "replayed": created.Replayed})
}
