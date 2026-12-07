package controlplane

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"ob-data-orch/internal/identity"
	"ob-data-orch/internal/store"
)

func taskSubmitDigest(draft store.ExportDraft, precheckID, fingerprint string) string {
	raw, _ := json.Marshal(struct {
		DraftID     string `json:"draftId"`
		Revision    int64  `json:"revision"`
		PrecheckID  string `json:"precheckId"`
		Fingerprint string `json:"fingerprint"`
	}{DraftID: draft.DraftID, Revision: draft.Revision, PrecheckID: precheckID, Fingerprint: fingerprint})
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

// exportTaskSubmitRequest 只接收已创建预检查的标识；历史确认字段仅为旧客户端兼容。
type exportTaskSubmitRequest struct {
	PrecheckID                   string                              `json:"precheckId"`
	SensitiveCommandConfirmation *legacySensitiveCommandConfirmation `json:"sensitiveCommandConfirmation,omitempty"`
}

// legacySensitiveCommandConfirmation 只承接已弃用字段，绝不影响 query-sql 的普通任务授权与提交。
type legacySensitiveCommandConfirmation struct {
	Capability      string `json:"capability"`
	RiskFingerprint string `json:"riskFingerprint"`
	Confirmed       bool   `json:"confirmed"`
}

// submitExportDraft 将已通过的预检查与当前草稿重新核对后冻结为任务。
// 提交只写入 SQLite；受认证 Agent 再按节点与租约领取冻结任务。
func (s *Server) submitExportDraft(w http.ResponseWriter, r *http.Request, principal identity.Principal, draftID string) {
	if s.tasks == nil || s.csrf == nil || !s.realExecutionEnabled {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置任务提交依赖", false)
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
	var request exportTaskSubmitRequest
	if !decodeBrowserJSON(w, r, &request) {
		return
	}
	run, err := s.tasks.GetPrecheckRun(r.Context(), request.PrecheckID)
	if err != nil || run.DraftID != draft.DraftID || run.DraftRevision != draft.Revision {
		writeError(w, http.StatusUnprocessableEntity, "PRECHECK_REQUIRED", "需要当前草稿的有效成功预检查", false)
		return
	}
	normalized, err := draftNormalized(draft)
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "DRAFT_CONFIGURATION_UNAVAILABLE", "草稿配置暂时不可用", true, err)
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeDataSourceUse, draft.DataSourceID) != nil || identity.Can(r.Context(), s.authorizer, principal, identity.ScopeNodeUse, draft.NodeID) != nil || s.authorizeExpertConfiguration(r.Context(), normalized.NeedsExpertMetadata()) != nil {
		notFound(w, r)
		return
	}
	if s.replayTaskSubmission(w, r, store.TaskSubmissionLookup{SubjectID: principal.ID, TaskType: "OBDUMPER_EXPORT", DraftID: draft.DraftID, DraftRevision: draft.Revision, PrecheckID: run.PrecheckID, IdempotencyKey: key, RequestDigest: taskSubmitDigest(draft, run.PrecheckID, run.ConfigFingerprint)}) {
		return
	}
	if run.Status != "SUCCEEDED" || run.IntegrityStatus != "COMPLETE" || !run.ValidUntil.After(time.Now().UTC()) {
		writeError(w, http.StatusUnprocessableEntity, "PRECHECK_REQUIRED", "需要当前草稿的有效成功预检查", false)
		return
	}
	preview, _, _, err := s.replayFrozenExportDraft(r.Context(), normalized, draft.MetadataVersion)
	if errors.Is(err, errGeneralizedGeneratorUnavailable) {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置泛化导出能力", false)
		return
	}
	if err != nil || preview.ConfigFingerprint != run.ConfigFingerprint {
		writeError(w, http.StatusUnprocessableEntity, "PRECHECK_REQUIRED", "草稿或预检查已失效，请重新预检查", false)
		return
	}
	// EX-I6 存储凭据槽位（2026-08-14）：对象存储输出携带凭据引用时，
	// 在冻结前校验引用存在、provider 与输出类型一致、属于当前主体且修订未过期。
	// 无权或不存在的凭据一律 404，不泄露凭据存在性。
	var storageCredentialID string
	var storageCredentialRevision int64
	if normalized.StorageCredential != nil {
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
	// EX-I6 提交门禁（2026-08-14）：对象存储输出不再由功能门禁硬阻断，
	// 而要求同一预检查结果中 STORAGE_CONNECTIVITY 与 STORAGE_AUTH 均 PASSED。
	// 真实网络/凭据探测未授权时这两项为 UNKNOWN，提交保持失败关闭（真实取证归 EX-V1）。
	if normalized.OutputKind != "" && normalized.OutputKind != "LOCAL" {
		if !precheckStorageChecksPassed(run.Results) {
			writeError(w, http.StatusUnprocessableEntity, "STORAGE_PRECHECK_REQUIRED", "对象存储输出要求存储专用预检查（端点连通性与凭据有效性）通过后才能提交", false)
			return
		}
	}
	// EX-I8 派生关系（2026-08-14）：派生草稿提交时把来源任务与派生方式写入新任务。
	// 从头重新执行不允许修改参数：配置指纹必须与来源任务冻结快照一致，否则引导使用基于原配置新建。
	var parentTaskID, derivationKind string
	if draft.SourceTaskID != "" {
		source, err := s.tasks.GetAuthorizedTaskDerivationSource(r.Context(), draft.SourceTaskID, principal.ID)
		if err != nil {
			if errors.Is(err, store.ErrDataSourceNotFound) {
				writeError(w, http.StatusUnprocessableEntity, "TASK_DERIVATION_SOURCE_UNAVAILABLE", "来源任务不存在或当前身份无权访问", false)
				return
			}
			writeDependencyError(w, http.StatusServiceUnavailable, "TASK_QUERY_UNAVAILABLE", "任务暂时不可用", true, err)
			return
		}
		switch draft.SourceDerivation {
		case "REBUILD_FROM_CONFIG", "RERUN_FROM_SCRATCH":
		default:
			writeError(w, http.StatusUnprocessableEntity, "TASK_DERIVATION_INVALID", "草稿来源派生方式无效", false)
			return
		}
		if draft.SourceDerivation == "RERUN_FROM_SCRATCH" && preview.ConfigFingerprint != source.ConfigFingerprint {
			writeError(w, http.StatusUnprocessableEntity, "RERUN_CONFIGURATION_CHANGED", "从头重新执行不允许修改参数；如需修改请使用“基于原配置新建”", false)
			return
		}
		parentTaskID, derivationKind = source.TaskID, draft.SourceDerivation
	}
	argv, err := json.Marshal(preview.ArgvTemplate)
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "TASK_SUBMISSION_UNAVAILABLE", "任务暂时无法提交", true, err)
		return
	}
	taskID := newOpaqueID()
	if taskID == "" {
		writeError(w, http.StatusServiceUnavailable, "IDENTIFIER_UNAVAILABLE", "服务暂时不可用", true)
		return
	}
	now := time.Now().UTC()
	expertConfigRequired := normalized.NeedsExpertMetadata()
	result, err := s.tasks.SubmitTaskIdempotent(r.Context(), store.TaskSubmission{
		ExpertConfigRequired: &expertConfigRequired,
		TaskID:               taskID, CreatorSubjectID: principal.ID, AuditActorID: principal.ID, DataSourceID: draft.DataSourceID, NodeID: draft.NodeID,
		PrecheckID: run.PrecheckID, CredentialID: run.CredentialID, CredentialRevision: run.CredentialRevision,
		StorageCredentialID: storageCredentialID, StorageCredentialRevision: storageCredentialRevision,
		ParentTaskID: parentTaskID, DerivationKind: derivationKind,
		ConfigFingerprint: preview.ConfigFingerprint, ToolVersion: preview.ToolVersion, MetadataVersion: preview.MetadataVersion,
		CapabilityVersion: preview.CapabilityVersion, SnapshotVersion: draftSnapshotVersion(draft.ConfigVersion), SnapshotJSON: taskSysSnapshot(draft.ConfigJSON, preview), PlannedArgvJSON: string(argv),
		PlannedCommandRedacted: preview.RedactedCommand, RequestID: requestID(w), SubmittedAt: now,
	}, key, taskSubmitDigest(draft, run.PrecheckID, preview.ConfigFingerprint))
	if errors.Is(err, store.ErrIdempotencyConflict) {
		writeError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "幂等键已用于不同请求", false)
		return
	}
	if errors.Is(err, store.ErrTaskSubmissionConflict) {
		writeError(w, http.StatusConflict, "SUBMISSION_CONFLICT", "当前草稿版本已提交，请查看已提交任务", false)
		return
	}
	if errors.Is(err, store.ErrPrecheckInvalid) {
		writeError(w, http.StatusUnprocessableEntity, "PRECHECK_REQUIRED", "预检查已失效，请重新执行", false)
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "TASK_SUBMISSION_UNAVAILABLE", "任务暂时无法提交", true, err)
		return
	}
	status := http.StatusCreated
	if result.Replayed {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]any{"requestId": requestID(w), "id": result.TaskID, "replayed": result.Replayed, "state": "WAITING_SCHEDULE", "realExecutionEnabled": s.realExecutionEnabled})
}

// draftSnapshotVersion 把草稿配置版本映射为任务快照版本。
// v5 草稿冻结 v1 扁平快照；v6 草稿冻结 v2 泛化快照；未知版本失败关闭。
func draftSnapshotVersion(configVersion string) string {
	if configVersion == "v6" {
		return "v2"
	}
	return "v1"
}
