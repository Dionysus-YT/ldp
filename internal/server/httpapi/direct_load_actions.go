package httpapi

import (
	"encoding/hex"

	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"

	"ldp/internal/directload"

	"ldp/internal/precheckcontract"
	"ldp/internal/server/identity"
	"ldp/internal/server/store"
	"ldp/internal/server/task"
)

func validDirectLoadProjectionFingerprint(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == 32 && value == strings.ToLower(value)
}

func (s *Server) createDirectLoadCheck(w http.ResponseWriter, r *http.Request, p identity.Principal, id string, filesOnly bool) {
	revision, key, ok := s.importDraftWriteGuard(w, r, true)
	if !ok {
		return
	}
	var body struct{}
	if !decodeBrowserJSON(w, r, &body) {
		return
	}
	draft, ok := s.loadDirectLoad(w, r, p, id)
	if !ok {
		return
	}
	if draft.Revision != revision {
		writeError(w, 412, "DRAFT_REVISION_CONFLICT", "草稿已变更，请重新读取", false)
		return
	}
	if s.prechecks == nil || s.agentPrechecks == nil || s.credentials == nil || s.nodes == nil || s.precheckTTL <= 0 {
		writeError(w, 503, "DIRECT_LOAD_PRECHECK_UNAVAILABLE", "旁路导入检查暂时不可用", false)
		return
	}
	config, err := directload.Decode(draft.ConfigJSON)
	if err != nil {
		writeError(w, 422, "DIRECT_LOAD_CONFIG_INVALID", "旁路导入配置无效", false)
		return
	}
	source, err := s.dataSource.GetDataSourceSummary(r.Context(), draft.DataSourceID)
	if err != nil {
		notFound(w, r)
		return
	}
	node, err := s.nodes.GetExecutionNodeFact(r.Context(), draft.NodeID)
	if err != nil {
		notFound(w, r)
		return
	}
	config, issues := directload.Normalize(config, source.CompatibilityMode, string(node.Platform), !filesOnly)
	if len(issues) != 0 {
		s.writeDirectLoadIssues(w, issues)
		return
	}
	if config.DataSourceID == "" || config.NodeID == "" || config.Database == "" || config.Scenario == "" || config.FilePath == "" || config.Table == "" || config.Format == "" {
		writeError(w, 422, "DIRECT_LOAD_INPUT_REQUIRED", "请先配置数据源、节点、数据库、场景、路径、目标表与数据格式", false)
		return
	}
	kind := "DIRECT_LOAD_FILES"
	if !filesOnly {
		kind = "DIRECT_LOAD_PREFLIGHT"
		preview, _, _, err := s.generateDirectLoad(r.Context(), config)
		if err != nil || preview.ConfigFingerprint != draft.ConfigFingerprint {
			writeError(w, 412, "DRAFT_BINDING_CHANGED", "配置或引用事实已变更，请重新保存", false)
			return
		}
	}
	ref, err := s.credentials.GetDataSourceCredentialReference(r.Context(), draft.DataSourceID)
	if err != nil {
		writeDependencyError(w, 503, "CREDENTIAL_REFERENCE_UNAVAILABLE", "凭据引用暂时不可用", true, err)
		return
	}
	checkID := newOpaqueID()
	if checkID == "" {
		writeError(w, 503, "IDENTIFIER_UNAVAILABLE", "标识暂时不可用", true)
		return
	}
	now := time.Now().UTC()
	result, err := s.directLoads.CreateDirectLoadPrecheck(r.Context(), store.PrecheckCreate{CheckKind: kind, PrecheckRun: store.PrecheckRun{PrecheckID: checkID, DraftID: draft.ID, DraftRevision: draft.Revision, ConfigFingerprint: draft.ConfigFingerprint, DataSourceID: draft.DataSourceID, CredentialID: ref.CredentialID, CredentialRevision: ref.Revision, NodeID: draft.NodeID, CreatedAt: now, ValidUntil: now.Add(s.precheckTTL)}, CreatorSubjectID: p.ID, RequestID: requestID(w), IdempotencyKey: key, RequestDigest: directLoadDigest(fmt.Sprintf("%s/%s/%d/%s", kind, draft.ID, draft.Revision, draft.ConfigFingerprint))})
	if err != nil {
		writeError(w, 422, "DIRECT_LOAD_PRECHECK_REJECTED", "检查绑定已失效或幂等请求冲突，请重新读取后重试", false)
		return
	}
	writeJSON(w, 202, map[string]any{"id": result.PrecheckID, "replayed": result.Replayed, "checkKind": kind})
}

func (s *Server) getDirectLoadCheck(w http.ResponseWriter, r *http.Request, p identity.Principal, id string) {
	item, err := s.directLoads.GetDirectLoadCheck(r.Context(), id, p.ID)
	if err != nil || !s.authorizedDirectLoad(r.Context(), p, item.Run.DataSourceID, item.Run.NodeID) {
		notFound(w, r)
		return
	}
	results := item.Run.Results
	if len(results) == 0 {
		for _, check := range precheckcontract.DirectLoadChecks(item.CheckKind) {
			code := "DIRECT_LOAD_UNAVAILABLE"
			results = append(results, store.PrecheckCheckResult{Check: check, Status: "UNKNOWN", EvidenceCode: code})
		}
	}
	response := map[string]any{"id": item.Run.PrecheckID, "draftId": item.Run.DraftID, "draftRevision": item.Run.DraftRevision, "configFingerprint": item.Run.ConfigFingerprint, "status": item.Run.Status, "integrityStatus": item.Run.IntegrityStatus, "validUntil": item.Run.ValidUntil, "checkKind": item.CheckKind, "results": results, "inputManifest": item.InputManifest}
	if item.Run.DirectLoadConfigFingerprint != "" {
		response["directLoadConfigFingerprint"] = item.Run.DirectLoadConfigFingerprint
	}
	if s.showReceipt(r, p.ID, item.Run.PrecheckID, item.SubmittedTaskID) {
		response["submittedTaskId"] = item.SubmittedTaskID
	}
	writeJSON(w, 200, response)
}

// submitDirectLoad 只在独立旁路执行准入、当前完整证明及高风险确认同时满足时冻结任务。
func (s *Server) submitDirectLoad(w http.ResponseWriter, r *http.Request, p identity.Principal, id string) {
	revision, key, ok := s.importDraftWriteGuard(w, r, true)
	if !ok {
		return
	}
	draft, ok := s.loadDirectLoad(w, r, p, id)
	if !ok {
		return
	}
	if revision != draft.Revision {
		writeError(w, 412, "DRAFT_REVISION_CONFLICT", "草稿已变更，请重新读取", false)
		return
	}
	var request directLoadSubmitRequest
	if !decodeBrowserJSON(w, r, &request) {
		return
	}
	if identity.Can(r.Context(), s.authorizer, p, identity.ScopeDataSourceWrite, draft.DataSourceID) != nil {
		writeError(w, 403, "DIRECT_LOAD_OPERATION_FORBIDDEN", "当前身份没有目标数据源的写入权限", false)
		return
	}
	if strings.TrimSpace(request.TaskName) == "" || len([]rune(strings.TrimSpace(request.TaskName))) > 200 || strings.ContainsFunc(request.TaskName, unicode.IsControl) {
		writeError(w, 422, "TASK_NAME_INVALID", "请输入不超过 200 个字符且不含控制字符的任务名称", false)
		return
	}
	if s.tasks == nil {
		writeError(w, 503, "DIRECT_LOAD_SUBMISSION_UNAVAILABLE", "任务提交服务不可用", true)
		return
	}
	if identity.HasRole(r.Context(), s.roles, p, identity.RoleGlobalAdmin) != nil {
		writeError(w, 403, "DIRECT_LOAD_OPERATION_FORBIDDEN", "当前身份不能提交旁路导入操作", false)
		return
	}
	check, err := s.directLoads.GetDirectLoadCheck(r.Context(), request.PrecheckID, p.ID)
	if err != nil || check.CheckKind != "DIRECT_LOAD_PREFLIGHT" || check.Run.DraftID != id || check.Run.DraftRevision != revision || check.Run.PrecheckID != request.PrecheckID {
		writeError(w, 422, "PRECHECK_REQUIRED", "需要当前配置的完整九项旁路预检查", false)
		return
	}
	if request.ConfirmedConfigFingerprint != check.Run.ConfigFingerprint {
		writeError(w, 422, "DIRECT_LOAD_CONFIRMATION_REQUIRED", "需确认当前冻结旁路配置的整表提交与写入影响", false)
		return
	}
	intent := task.NewIntent(p.ID, directload.TaskType, key, check.Run, request.TaskName)
	if s.replayTaskSubmission(w, r, intent, check.Run) {
		return
	}
	if check.InputManifest == nil || !validDirectLoadProjectionFingerprint(check.Run.DirectLoadConfigFingerprint) {
		writeError(w, 422, "PRECHECK_REQUIRED", "需要当前配置的完整九项旁路预检查", false)
		return
	}
	config, err := directload.Decode(draft.ConfigJSON)
	if err != nil {
		writeError(w, 422, "DIRECT_LOAD_CONFIG_INVALID", "旁路导入配置无效", false)
		return
	}
	preview, _, _, err := s.generateDirectLoad(r.Context(), config)
	if err != nil || preview.ConfigFingerprint != draft.ConfigFingerprint || preview.ConfigFingerprint != check.Run.ConfigFingerprint {
		writeError(w, 422, "PRECHECK_REQUIRED", "配置或单表文件证明已失效，请重新检查", false)
		return
	}
	taskID := newOpaqueID()
	if taskID == "" {
		writeError(w, 503, "IDENTIFIER_UNAVAILABLE", "标识暂时不可用", true)
		return
	}
	snapshot, err := task.FreezeDirectLoad(config, *check.InputManifest, request.TaskName, check.Run)
	if err != nil {
		writeError(w, 422, "DIRECT_LOAD_SUBMIT_REJECTED", "旁路冻结证明无效", false)
		return
	}

	result, err := task.Submit(r.Context(), s.tasks, requestID(w), time.Now().UTC(), intent, check.Run, preview, task.TaskSubmission{
		TaskID:          taskID,
		DataSourceID:    draft.DataSourceID,
		NodeID:          draft.NodeID,
		SnapshotVersion: directload.ConfigVersion,
		SnapshotJSON:    snapshot,
		ParentTaskID:    draft.SourceTaskID,
		DerivationKind:  draft.SourceDerivation,
	})
	if err != nil {
		writeError(w, 422, "DIRECT_LOAD_SUBMIT_REJECTED", "提交失败，配置、权限、预检查或幂等绑定已变化", false)
		return
	}
	writeJSON(w, 201, map[string]any{"id": result.TaskID, "replayed": result.Replayed, "state": "WAITING_SCHEDULE", "type": directload.TaskType})
}
