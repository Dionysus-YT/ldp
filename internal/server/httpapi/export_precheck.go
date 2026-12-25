package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"ldp/internal/agentpreflight"
	"ldp/internal/server/identity"
	"ldp/internal/server/store"
)

// createExportPrecheck 固定当前草稿与凭据版本，之后的 Agent 只能领取该绑定。
// 有效期来自部署依赖，而不是由浏览器、Agent 或请求体提供。
func (s *Server) createExportPrecheck(w http.ResponseWriter, r *http.Request, principal identity.Principal, draftID string) {
	if s.prechecks == nil || s.csrf == nil || s.precheckTTL <= 0 || s.agentPrechecks == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置预检查依赖", false)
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
	// EX-V1：对象存储草稿在预检查创建时冻结已验证的存储凭据引用。
	// 未绑定凭据的对象存储输出仍可走受控连通性检查，但 STORAGE_AUTH 保持失败关闭。
	var storageCredentialID string
	var storageCredentialRevision int64
	if normalized.StorageCredential != nil {
		if s.storageCredentials == nil {
			writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置对象存储凭据", false)
			return
		}
		reference, err := s.storageCredentials.GetStorageCredentialReference(r.Context(), normalized.StorageCredential.StorageCredentialID)
		if err != nil {
			if errors.Is(err, store.ErrStorageCredentialNotFound) {
				notFound(w, r)
				return
			}
			writeDependencyError(w, http.StatusServiceUnavailable, "STORAGE_CREDENTIAL_QUERY_FAILED", "对象存储凭据查询失败", true, err)
			return
		}
		if reference.OwnerSubjectID != principal.ID {
			notFound(w, r)
			return
		}
		if reference.Provider != normalized.OutputKind {
			writeError(w, http.StatusUnprocessableEntity, "STORAGE_CREDENTIAL_PROVIDER_MISMATCH", "存储凭据提供方与输出类型不一致", false)
			return
		}
		if reference.Revision != normalized.StorageCredential.Revision {
			writeError(w, http.StatusUnprocessableEntity, "STORAGE_CREDENTIAL_REVISION_STALE", "存储凭据已轮换，请重新保存草稿", false)
			return
		}
		storageCredentialID, storageCredentialRevision = reference.StorageCredentialID, reference.Revision
	}
	// EX-I6（2026-08-14）：对象存储草稿允许发起预检查。存储层检查（网络可达性/凭据有效性）
	// 由 Agent 按受控上下文执行；未授权探测默认 UNKNOWN，提交门禁按结果失败关闭。
	credentialReference, err := s.credentials.GetDataSourceCredentialReference(r.Context(), draft.DataSourceID)
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "CREDENTIAL_REFERENCE_UNAVAILABLE", "凭据引用暂时不可用", true, err)
		return
	}
	precheckID := newOpaqueID()
	if precheckID == "" {
		writeError(w, http.StatusServiceUnavailable, "IDENTIFIER_UNAVAILABLE", "服务暂时不可用", true)
		return
	}
	now := time.Now().UTC()
	result, err := s.prechecks.CreatePrecheck(r.Context(), store.PrecheckCreate{PrecheckRun: store.PrecheckRun{
		PrecheckID: precheckID, DraftID: draft.DraftID, DraftRevision: draft.Revision, ConfigFingerprint: preview.ConfigFingerprint,
		DataSourceID: draft.DataSourceID, CredentialID: credentialReference.CredentialID, CredentialRevision: credentialReference.Revision,
		NodeID: draft.NodeID, CreatedAt: now, ValidUntil: now.Add(s.precheckTTL),
		StorageCredentialID: storageCredentialID, StorageCredentialRevision: storageCredentialRevision,
		SysCredentialID: commandSysReference(preview).CredentialID, SysCredentialRevision: commandSysReference(preview).Revision,
	}, CreatorSubjectID: principal.ID, RequestID: requestID(w), IdempotencyKey: key, RequestDigest: precheckDigest(draft, preview.ConfigFingerprint)})
	if errors.Is(err, store.ErrIdempotencyConflict) {
		writeError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "幂等键已用于不同请求", false)
		return
	}
	if errors.Is(err, store.ErrPrecheckInvalid) {
		writeError(w, http.StatusUnprocessableEntity, "PRECHECK_BINDING_INVALID", "预检查绑定已失效，请刷新草稿后重试", false)
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "PRECHECK_CREATE_UNAVAILABLE", "预检查暂时不可用", true, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"requestId": requestID(w), "id": result.PrecheckID, "replayed": result.Replayed})
}

// getExportPrecheck 通过预检查关联的草稿所有者控制可见性。
func (s *Server) getExportPrecheck(w http.ResponseWriter, r *http.Request, principal identity.Principal, precheckID string) {
	if s.prechecks == nil || s.drafts == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置预检查依赖", false)
		return
	}
	run, err := s.prechecks.GetPrecheckRun(r.Context(), precheckID)
	if errors.Is(err, store.ErrDataSourceNotFound) {
		notFound(w, r)
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "PRECHECK_QUERY_UNAVAILABLE", "预检查暂时不可用", true, err)
		return
	}
	draft, err := s.drafts.GetExportDraft(r.Context(), run.DraftID)
	if errors.Is(err, store.ErrDataSourceNotFound) || (err == nil && draft.OwnerSubjectID != principal.ID) {
		notFound(w, r)
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "PRECHECK_QUERY_UNAVAILABLE", "预检查暂时不可用", true, err)
		return
	}
	results := browserPrecheckResults(run.Results)
	item := map[string]any{
		"id": run.PrecheckID, "draftId": run.DraftID, "draftRevision": run.DraftRevision, "configFingerprint": run.ConfigFingerprint,
		"nodeId": run.NodeID, "status": run.Status, "integrityStatus": run.IntegrityStatus, "results": results, "validUntil": run.ValidUntil.Format(time.RFC3339Nano),
	}
	// 旧检查不能携带后来草稿修订的任务标识；无唯一受理结果时省略可选字段。
	if draft.Revision == run.DraftRevision && s.showReceipt(r, principal.ID, run.PrecheckID, draft.SubmittedTaskID) {
		item["submittedTaskId"] = draft.SubmittedTaskID
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "item": item})
}

// browserPrecheckResults 为尚未完成的本地预检查提供固定七项未知投影。
// 浏览器据此只能展示“尚未得到 Agent 结论”，不能把空数组误判为检查通过。
func browserPrecheckResults(results []store.PrecheckCheckResult) []store.PrecheckCheckResult {
	if len(results) > 0 {
		return append([]store.PrecheckCheckResult{}, results...)
	}
	unknownCodes := map[agentpreflight.CheckID]string{
		agentpreflight.CheckDatabaseConnectivity: "DATABASE_CONNECTION_UNAVAILABLE",
		agentpreflight.CheckObjectAccess:         "OBJECT_ACCESS_UNAVAILABLE",
		agentpreflight.CheckToolEnvironment:      "TOOL_RUNTIME_UNAVAILABLE",
		agentpreflight.CheckNodeResource:         "NODE_RESOURCE_UNAVAILABLE",
		agentpreflight.CheckOutputPath:           "OUTPUT_PATH_UNAVAILABLE",
		agentpreflight.CheckOutputEmpty:          "OUTPUT_PATH_UNAVAILABLE",
		agentpreflight.CheckAvailableSpace:       "OUTPUT_SPACE_UNAVAILABLE",
	}
	projected := make([]store.PrecheckCheckResult, 0, len(agentpreflight.FixedChecks()))
	for _, check := range agentpreflight.FixedChecks() {
		projected = append(projected, store.PrecheckCheckResult{Check: string(check), Status: string(agentpreflight.StatusUnknown), EvidenceCode: unknownCodes[check]})
	}
	return projected
}

func precheckDigest(draft store.ExportDraft, fingerprint string) string {
	raw, _ := json.Marshal(struct {
		DraftID     string `json:"draftId"`
		Revision    int64  `json:"revision"`
		Fingerprint string `json:"fingerprint"`
	}{DraftID: draft.DraftID, Revision: draft.Revision, Fingerprint: fingerprint})
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

// precheckStorageChecksPassed 只接受预检查结果中两项存储层检查均 PASSED 的结论。
// UNKNOWN（探测未授权/不可用）与 FAILED 一样阻断提交，不能把未验证事实提升为可执行。
func precheckStorageChecksPassed(results []store.PrecheckCheckResult) bool {
	passed := map[string]bool{}
	for _, result := range results {
		if result.Check == "STORAGE_CONNECTIVITY" || result.Check == "STORAGE_AUTH" {
			passed[result.Check] = result.Status == "PASSED"
		}
	}
	return passed["STORAGE_CONNECTIVITY"] && passed["STORAGE_AUTH"]
}
