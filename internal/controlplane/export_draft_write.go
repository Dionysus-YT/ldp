package controlplane

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"ob-data-orch/internal/commandgen"
	"ob-data-orch/internal/identity"
	"ob-data-orch/internal/store"
)

// parseExportDraftAction 仅识别固定草稿资源和已登记的命令预览动作。
func parseExportDraftAction(path string) (string, string, bool) {
	const prefix = "/api/v1/export-drafts/"
	if !strings.HasPrefix(path, prefix) {
		return "", "", false
	}
	value := strings.TrimPrefix(path, prefix)
	for suffix, action := range map[string]string{":preview-command": "preview-command", ":precheck": "precheck", ":submit": "submit"} {
		if strings.HasSuffix(value, suffix) {
			id := strings.TrimSuffix(value, suffix)
			return id, action, id != "" && !strings.Contains(id, "/")
		}
	}
	return value, "", value != "" && !strings.Contains(value, "/")
}

// createExportDraft 按阶段路由保存；完整配置必须经唯一命令生成器，编辑输入不获取执行资格。
func (s *Server) createExportDraft(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if s.drafts == nil || s.dataSource == nil || s.authorizer == nil || s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置导出草稿依赖", false)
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
	request, ok := decodeExportDraftRequest(w, r)
	if !ok {
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeDataSourceUse, request.DataSourceID) != nil || (request.NodeID != "" || request.DraftState != "EDITING") && identity.Can(r.Context(), s.authorizer, principal, identity.ScopeNodeUse, request.NodeID) != nil {
		notFound(w, r)
		return
	}
	if err := validateDraftVersionRouting(request); err != nil {
		writeError(w, http.StatusBadRequest, "REQUEST_INVALID", "请求字段无效", false)
		return
	}
	if request.DraftState == "EDITING" {
		s.saveEditingExportDraft(w, r, principal, request, nil, 0)
		return
	}
	if s.nodes == nil || s.credentials == nil || s.generator == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置导出执行依赖", false)
		return
	}
	normalized, err := normalizeExportDraftRequest(request)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "EXPORT_DRAFT_REJECTED", "导出草稿不符合首条切片要求", false)
		return
	}
	preview, source, node, err := s.generateNewExportDraft(r.Context(), normalized)
	if errors.Is(err, store.ErrDataSourceNotFound) {
		notFound(w, r)
		return
	}
	if errors.Is(err, errGeneralizedGeneratorUnavailable) {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置泛化导出能力", false)
		return
	}
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "EXPORT_DRAFT_REJECTED", "导出草稿不符合首条切片要求", false)
		return
	}
	configVersion, configJSON, structured, err := buildDraftPersistence(request, normalized)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "EXPORT_DRAFT_REJECTED", "导出草稿不符合首条切片要求", false)
		return
	}
	draftID := newOpaqueID()
	if draftID == "" {
		writeError(w, http.StatusServiceUnavailable, "IDENTIFIER_UNAVAILABLE", "服务暂时不可用", true)
		return
	}
	now := time.Now().UTC()
	result, err := s.drafts.CreateExportDraft(r.Context(), store.ExportDraftCreate{ExportDraft: store.ExportDraft{
		DraftID: draftID, OwnerSubjectID: principal.ID, DataSourceID: source.DataSourceID, NodeID: node.NodeID, ToolVersion: preview.ToolVersion,
		MetadataVersion: preview.MetadataVersion, CapabilityVersion: preview.CapabilityVersion,
		ConfigVersion: configVersion, ConfigJSON: configJSON, ConfigFingerprint: preview.ConfigFingerprint,
		ObjectScopeJSON: structured.ObjectScopeJSON, ContentSelectionJSON: structured.ContentSelectionJSON,
		DataFormatJSON: structured.DataFormatJSON, OutputConfigJSON: structured.OutputConfigJSON,
		PerformanceConfigJSON: structured.PerformanceConfigJSON, FilterConfigJSON: structured.FilterConfigJSON,
		DDLBehaviorJSON:  structured.DDLBehaviorJSON,
		InvalidationJSON: `{}`, CreatedAt: now, UpdatedAt: now,
	}, RequestID: requestID(w), IdempotencyKey: key, RequestDigest: exportDraftDigest(configJSON)})
	if errors.Is(err, store.ErrIdempotencyConflict) {
		writeError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "幂等键已用于不同请求", false)
		return
	}
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "EXPORT_DRAFT_REJECTED", "导出草稿不符合首条切片要求", false)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"requestId": requestID(w), "id": result.DraftID, "replayed": result.Replayed})
}

// getExportDraft 仅允许草稿所有者读取，避免新增未确认的草稿共享规则。
func (s *Server) getExportDraft(w http.ResponseWriter, r *http.Request, principal identity.Principal, draftID string) {
	draft, ok := s.loadOwnedDraft(w, r, principal, draftID)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "item": draftResponse(draft)})
}

// updateExportDraft 用乐观锁替换配置；编辑草稿补齐后重新生成执行指纹，已完成绑定仍不可更改。
func (s *Server) updateExportDraft(w http.ResponseWriter, r *http.Request, principal identity.Principal, draftID string) {
	if s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置草稿更新依赖", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	expected, ok := parseIfMatchRevision(r.Header.Get("If-Match"))
	if !ok {
		writeError(w, http.StatusBadRequest, "REVISION_REQUIRED", "需要有效的草稿版本号", false)
		return
	}
	draft, ok := s.loadOwnedDraft(w, r, principal, draftID)
	if !ok {
		return
	}
	request, ok := decodeExportDraftRequest(w, r)
	if !ok {
		return
	}
	rebindEditing := draft.CapabilityVersion == store.ExportEditingCapabilityVersion && draft.SourceTaskID == ""
	if !rebindEditing && (request.DataSourceID != draft.DataSourceID || request.NodeID != draft.NodeID) {
		writeError(w, http.StatusUnprocessableEntity, "DRAFT_BINDING_IMMUTABLE", "首条切片草稿不能通过更新更换数据源或执行节点", false)
		return
	}
	if err := validateDraftVersionRouting(request); err != nil {
		writeError(w, http.StatusBadRequest, "REQUEST_INVALID", "请求字段无效", false)
		return
	}
	if s.authorizer == nil || identity.Can(r.Context(), s.authorizer, principal, identity.ScopeDataSourceUse, request.DataSourceID) != nil ||
		(request.NodeID != "" || request.DraftState != "EDITING") && identity.Can(r.Context(), s.authorizer, principal, identity.ScopeNodeUse, request.NodeID) != nil {
		notFound(w, r)
		return
	}
	if request.DraftState == "EDITING" {
		s.saveEditingExportDraft(w, r, principal, request, &draft, expected)
		return
	}
	if s.dataSource == nil || s.nodes == nil || s.credentials == nil || s.generator == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置完整导出依赖", false)
		return
	}
	normalized, err := normalizeExportDraftRequest(request)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "EXPORT_DRAFT_REJECTED", "导出草稿不符合首条切片要求", false)
		return
	}
	// 新修订可按新规则选取版本；预览、预检查和提交调用冻结复算入口。
	metadataVersion := draft.MetadataVersion
	selectCurrent := rebindEditing || normalized.CompactSchemaValue != nil || normalized.RetainSchema
	if normalized.NeedsExpertMetadata() {
		if normalized.CompactSchemaValue == nil && !normalized.RetainSchema {
			metadataVersion, selectCurrent = exportMetadataExpertParameters, false
		}
	} else if normalized.TimestampFormats != (store.TimestampFormatConfig{}) {
		if source, sourceErr := s.dataSource.GetDataSourceSummary(r.Context(), normalized.DataSourceID); sourceErr == nil && source.CompatibilityMode == "ORACLE" {
			metadataVersion, selectCurrent = exportMetadataExpertParameters, false
		}
	}
	if normalized.NeedsOracleObjectMetadata() {
		metadataVersion, selectCurrent = exportMetadataOracleObjects, false
	}
	var preview commandgen.Result
	if selectCurrent {
		preview, _, _, err = s.generateNewExportDraft(r.Context(), normalized)
	} else {
		preview, _, _, err = s.replayFrozenExportDraft(r.Context(), normalized, metadataVersion)
	}
	if errors.Is(err, errGeneralizedGeneratorUnavailable) {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置泛化导出能力", false)
		return
	}
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "EXPORT_DRAFT_REJECTED", "导出草稿不符合首条切片要求", false)
		return
	}
	configVersion, configJSON, structured, err := buildDraftPersistence(request, normalized)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "EXPORT_DRAFT_REJECTED", "导出草稿不符合首条切片要求", false)
		return
	}
	newRevision, err := s.drafts.UpdateDraft(r.Context(), store.DraftUpdate{
		DraftID: draftID, ExpectedRevision: expected, ConfigJSON: configJSON, ConfigFingerprint: preview.ConfigFingerprint, InvalidationJSON: `{}`, UpdatedAt: time.Now().UTC(),
		RebindEditing: rebindEditing, DataSourceID: request.DataSourceID, NodeID: request.NodeID,
		ActorSubjectID: principal.ID, RequestID: requestID(w),
		ConfigVersion:   configVersion,
		MetadataVersion: preview.MetadataVersion, CapabilityVersion: preview.CapabilityVersion,
		ObjectScopeJSON: structured.ObjectScopeJSON, ContentSelectionJSON: structured.ContentSelectionJSON,
		DataFormatJSON: structured.DataFormatJSON, OutputConfigJSON: structured.OutputConfigJSON,
		PerformanceConfigJSON: structured.PerformanceConfigJSON, FilterConfigJSON: structured.FilterConfigJSON,
		DDLBehaviorJSON: structured.DDLBehaviorJSON,
	})
	if errors.Is(err, store.ErrRevisionConflict) {
		writeError(w, http.StatusPreconditionFailed, "DRAFT_REVISION_CONFLICT", "草稿已发生变化，请刷新后重试", false)
		return
	}
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "EXPORT_DRAFT_REJECTED", "导出草稿不符合首条切片要求", false)
		return
	}
	draft.Revision, draft.ConfigJSON, draft.ConfigFingerprint, draft.ConfigVersion = newRevision, configJSON, preview.ConfigFingerprint, configVersion
	draft.DataSourceID, draft.NodeID = request.DataSourceID, request.NodeID
	draft.MetadataVersion, draft.CapabilityVersion = preview.MetadataVersion, preview.CapabilityVersion
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "item": draftResponse(draft)})
}

// previewExportDraft 只重算脱敏命令，不解析凭据或创建任何执行任务。
func (s *Server) previewExportDraft(w http.ResponseWriter, r *http.Request, principal identity.Principal, draftID string) {
	if s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置命令预览依赖", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	expected, ok := parseIfMatchRevision(r.Header.Get("If-Match"))
	if !ok {
		writeError(w, http.StatusBadRequest, "REVISION_REQUIRED", "需要有效的草稿版本号", false)
		return
	}
	draft, ok := s.loadOwnedDraft(w, r, principal, draftID)
	if !ok {
		return
	}
	if draft.Revision != expected {
		writeError(w, http.StatusPreconditionFailed, "DRAFT_REVISION_CONFLICT", "草稿已发生变化，请刷新后重试", false)
		return
	}
	if rejectEditingExportDraft(w, draft) {
		return
	}
	normalized, err := draftNormalized(draft)
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "DRAFT_CONFIGURATION_UNAVAILABLE", "草稿配置暂时不可用", true, err)
		return
	}
	preview, _, _, err := s.replayFrozenExportDraft(r.Context(), normalized, draft.MetadataVersion)
	if errors.Is(err, errGeneralizedGeneratorUnavailable) {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置泛化导出能力", false)
		return
	}
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "EXPORT_DRAFT_REJECTED", "导出草稿不符合首条切片要求", false)
		return
	}
	response := map[string]any{"requestId": requestID(w), "command": preview.RedactedCommand, "argvTemplate": browserPreviewArgv(preview.ArgvTemplate), "configFingerprint": preview.ConfigFingerprint, "tokenEvidence": preview.TokenEvidence, "secretSourceSummary": preview.SecretSourceSummary}
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) loadOwnedDraft(w http.ResponseWriter, r *http.Request, principal identity.Principal, draftID string) (store.ExportDraft, bool) {
	if s.drafts == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置导出草稿依赖", false)
		return store.ExportDraft{}, false
	}
	draft, err := s.drafts.GetExportDraft(r.Context(), draftID)
	if errors.Is(err, store.ErrDataSourceNotFound) || (err == nil && draft.OwnerSubjectID != principal.ID) {
		notFound(w, r)
		return store.ExportDraft{}, false
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "EXPORT_DRAFT_QUERY_UNAVAILABLE", "导出草稿暂时不可用", true, err)
		return store.ExportDraft{}, false
	}
	return draft, true
}

func decodeExportDraftRequest(w http.ResponseWriter, r *http.Request) (exportDraftWriteRequest, bool) {
	var request exportDraftWriteRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || decoder.Decode(&struct{}{}) != io.EOF {
		writeError(w, http.StatusBadRequest, "REQUEST_INVALID", "请求字段无效", false)
		return exportDraftWriteRequest{}, false
	}
	return request, true
}
