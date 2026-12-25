package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"ldp/internal/executionbudget"
	"ldp/internal/identifier"
	"ldp/internal/server/identity"
	"ldp/internal/server/store"
)

// listExecutionNodes 返回节点管理员范围内的配置与明确的失败关闭状态。
// 当前组件不投影 Agent 环境事实，因此不会把节点声明配置渲染为可接收新任务。
func (s *Server) listExecutionNodes(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	forTaskSelection := r.URL.Query().Get("candidateOrder") == "platform"
	if r.URL.Query().Has("candidateOrder") && (!forTaskSelection || len(r.URL.Query()["candidateOrder"]) != 1 || len(r.URL.Query()) != 1) {
		writeError(w, 400, "EXECUTION_NODE_FILTER_INVALID", "执行节点筛选条件无效", false)
		return
	}
	if forTaskSelection {
		s.listTaskNodeSelection(w, r, principal)
		return
	}
	if s.nodeManagement == nil || s.authorizer == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置执行节点管理", false)
		return
	}
	nodes, err := s.nodeManagement.ListExecutionNodes(r.Context())
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "EXECUTION_NODE_QUERY_UNAVAILABLE", "执行节点暂时不可用", true, err)
		return
	}
	items := make([]executionNodeListResponse, 0, len(nodes))
	var usages map[string]store.NodeBudgetUsage
	if budgetStore, ok := s.nodeManagement.(nodeBudgetReader); ok {
		usages, err = budgetStore.ListNodeBudgetUsages(r.Context())
		if err != nil {
			writeDependencyError(w, http.StatusServiceUnavailable, "EXECUTION_NODE_QUERY_UNAVAILABLE", "执行额度暂时不可用", true, err)
			return
		}
	}
	var summaries map[string]store.NodeTaskSummary
	globalTaskRead := s.hasGlobalTaskRead(r.Context(), principal)
	if taskStore, available := s.tasks.(interface {
		ListNodeTaskSummaries(context.Context, string, bool) (map[string]store.NodeTaskSummary, error)
	}); available {
		summaries, err = taskStore.ListNodeTaskSummaries(r.Context(), principal.ID, globalTaskRead)
		if err != nil {
			writeDependencyError(w, http.StatusServiceUnavailable, "EXECUTION_NODE_QUERY_UNAVAILABLE", "执行节点任务统计暂时不可用", true, err)
			return
		}
	}
	heartbeatTTL, policyAvailable := s.heartbeatTimeoutForRequest(w, r)
	if !policyAvailable {
		return
	}
	for _, node := range nodes {
		if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeNodeManage, node.NodeID) != nil {
			continue
		}
		item := s.newExecutionNodeListResponse(node, heartbeatTTL)
		if item.AgentFacts != nil {
			item.DiskUsage = executionNodeDiskUsage(node)
		}
		if usages != nil {
			attachNodeBudget(&item, node, usages[node.NodeID])
		}
		if summaries != nil {
			summary := summaries[node.NodeID]
			summary.Scope = "MINE"
			if globalTaskRead {
				summary.Scope = "ALL"
			}
			item.TaskSummary = &summary
		}
		items = append(items, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "items": items})
}

func (s *Server) admissions(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if s.nodeManagement == nil || s.agentProtocol == nil || s.csrf == nil || s.roles == nil {
		writeError(w, 503, "API_DEPENDENCY_NOT_CONFIGURED", "节点接入暂不可用", true)
		return
	}
	if identity.HasRole(r.Context(), s.roles, principal, identity.RoleNodeAdmin) != nil {
		writeError(w, 403, "ROLE_REQUIRED", "需要节点管理权限", false)
		return
	}
	now := time.Now().UTC()
	if r.Method == http.MethodGet && r.URL.Path == "/api/v2/agent-admissions" {
		items, err := s.agentProtocol.PendingAdmissions(r.Context(), now)
		if err != nil {
			writeDependencyError(w, 503, "ADMISSIONS_UNAVAILABLE", "无法读取待接入机器", true, err)
			return
		}
		writeJSON(w, 200, map[string]any{"requestId": requestID(w), "items": items})
		return
	}
	id, action, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/api/v2/agent-admissions/"), ":")
	if r.Method != http.MethodPost || !identifier.IsCanonicalUUIDV4(id) || (action != "approve" && action != "reject") {
		notFound(w, r)
		return
	}
	if s.csrf.ValidateCSRF(r) != nil {
		writeError(w, 401, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	if action == "reject" {
		if r.ContentLength != 0 {
			writeError(w, 400, "REQUEST_INVALID", "请勿附带参数", false)
			return
		}
		err := s.agentProtocol.RejectAdmission(r.Context(), id, principal.ID, requestID(w), now)
		if errors.Is(err, store.ErrEnrollmentRejected) {
			writeError(w, 409, "ADMISSION_CHANGED", "申请已处理，请刷新", false)
			return
		}
		if err != nil {
			writeDependencyError(w, 503, "ADMISSION_UNAVAILABLE", "拒绝失败", true, err)
			return
		}
		writeJSON(w, 200, map[string]any{"requestId": requestID(w)})
		return
	}
	idempotencyKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(idempotencyKey) < 16 || len(idempotencyKey) > 200 {
		writeError(w, http.StatusBadRequest, "IDEMPOTENCY_KEY_INVALID", "幂等键格式无效", false)
		return
	}
	var request struct {
		DisplayName string `json:"displayName"`
		Platform    string `json:"platform"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&request) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		writeError(w, 400, "REQUEST_INVALID", "请求字段无效", false)
		return
	}
	request.DisplayName = strings.TrimSpace(request.DisplayName)
	if request.DisplayName == "" || len(request.DisplayName) > 200 || (request.Platform != "WINDOWS_AMD64" && request.Platform != "LINUX_AMD64" && request.Platform != "LINUX_ARM64") {
		writeError(w, 422, "ADMISSION_INVALID", "名称或平台无效", false)
		return
	}
	payload, _ := json.Marshal([]string{id, request.DisplayName, request.Platform})
	digest := sha256.Sum256(payload)
	nodeID := newOpaqueID()
	if nodeID == "" {
		writeError(w, http.StatusServiceUnavailable, "IDENTIFIER_UNAVAILABLE", "服务暂时不可用", true)
		return
	}
	result, err := s.nodeManagement.CreateExecutionNode(r.Context(), store.ExecutionNodeCreate{AdmissionID: id, NodeID: nodeID, CreatorSubjectID: principal.ID, DisplayName: request.DisplayName, NormalizedName: normalizeName(request.DisplayName), Platform: request.Platform, AllowedRoots: []string{}, RequestID: requestID(w), IdempotencyKey: idempotencyKey, RequestDigest: hex.EncodeToString(digest[:]), CreatedAt: now})
	if errors.Is(err, store.ErrEnrollmentRejected) {
		writeError(w, 409, "ADMISSION_CHANGED", "申请已处理或机器已离线，请刷新", false)
		return
	}
	if errors.Is(err, store.ErrExecutionNodeNameUnavailable) {
		writeExecutionNodeNameUnavailable(w)
		return
	}
	if errors.Is(err, store.ErrIdempotencyConflict) {
		writeError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "幂等键已用于不同请求", false)
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "EXECUTION_NODE_CREATE_UNAVAILABLE", "执行节点暂时无法创建", true, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"requestId": requestID(w), "id": result.NodeID, "revision": 1, "managementState": "DISABLED", "replayed": result.Replayed})
}

func (s *Server) getExecutionNode(w http.ResponseWriter, r *http.Request, principal identity.Principal, nodeID string) {
	if s.nodeManagement == nil || s.authorizer == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置执行节点管理", false)
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeNodeManage, nodeID) != nil {
		notFound(w, r)
		return
	}
	node, err := s.nodeManagement.GetExecutionNode(r.Context(), nodeID)
	if errors.Is(err, store.ErrExecutionNodeNotFound) {
		notFound(w, r)
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "EXECUTION_NODE_QUERY_UNAVAILABLE", "执行节点暂时不可用", true, err)
		return
	}
	heartbeatTTL, policyAvailable := s.heartbeatTimeoutForRequest(w, r)
	if !policyAvailable {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "item": s.newAuthorizedExecutionNodeDetailResponse(r.Context(), principal, node, heartbeatTTL)})
}

// updateExecutionNode 只修改浏览器可管理的声明配置，并要求强版本前置条件。
// 更新后不会生成环境检查成功或允许任务选择的事实。
func (s *Server) updateExecutionNode(w http.ResponseWriter, r *http.Request, principal identity.Principal, nodeID string) {
	if s.nodeManagement == nil || s.authorizer == nil || s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置执行节点更新依赖", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	expectedRevision, ok := parseIfMatchRevision(r.Header.Get("If-Match"))
	if !ok {
		writeError(w, http.StatusBadRequest, "REVISION_REQUIRED", "需要有效的节点版本号", false)
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeNodeManage, nodeID) != nil {
		notFound(w, r)
		return
	}
	request, ok := decodeExecutionNodeWriteRequest(w, r)
	if !ok {
		return
	}
	if fieldErrors := validateExecutionNodeWrite(request); len(fieldErrors) > 0 {
		writeErrorWithFields(w, http.StatusUnprocessableEntity, "EXECUTION_NODE_FIELDS_INVALID", "执行节点字段不符合要求", false, fieldErrors)
		return
	}
	revision, err := s.nodeManagement.UpdateExecutionNode(r.Context(), store.ExecutionNodeUpdate{
		NodeID: nodeID, ActorSubjectID: principal.ID, ExpectedRevision: expectedRevision,
		DisplayName: request.DisplayName, NormalizedName: normalizeName(request.DisplayName), Platform: request.Platform,
		AllowedRoots: request.AllowedRoots, ToolHome: request.ToolHome, JavaPath: request.JavaPath, BudgetPolicy: request.BudgetPolicy,
		RequestID: requestID(w), UpdatedAt: time.Now().UTC(),
	})
	if errors.Is(err, store.ErrExecutionNodeNotFound) {
		notFound(w, r)
		return
	}
	if errors.Is(err, store.ErrRevisionConflict) {
		writeError(w, http.StatusPreconditionFailed, "REVISION_CONFLICT", "执行节点已发生变化，请刷新后重试", false)
		return
	}
	if errors.Is(err, store.ErrExecutionNodeNameUnavailable) {
		writeExecutionNodeNameUnavailable(w)
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "EXECUTION_NODE_UPDATE_UNAVAILABLE", "执行节点暂时无法更新", true, err)
		return
	}
	node, err := s.nodeManagement.GetExecutionNode(r.Context(), nodeID)
	if errors.Is(err, store.ErrExecutionNodeNotFound) {
		notFound(w, r)
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "EXECUTION_NODE_QUERY_UNAVAILABLE", "执行节点暂时不可用", true, err)
		return
	}
	if node.Revision != revision {
		writeError(w, http.StatusServiceUnavailable, "EXECUTION_NODE_UPDATE_UNAVAILABLE", "执行节点更新结果无法核对", true)
		return
	}
	heartbeatTTL, policyAvailable := s.heartbeatTimeoutForRequest(w, r)
	if !policyAvailable {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "item": s.newAuthorizedExecutionNodeDetailResponse(r.Context(), principal, node, heartbeatTTL)})
}

// requestExecutionNodeEnvironmentCheck 仅由节点管理员请求当前 Agent 执行固定本机运行时核验。
// 服务端不主动连接节点，浏览器也不能指定检查内容、路径、命令或工具配置。
func (s *Server) requestExecutionNodeEnvironmentCheck(w http.ResponseWriter, r *http.Request, principal identity.Principal, nodeID string) {
	if s.nodeEnvironment == nil || s.nodeManagement == nil || s.authorizer == nil || s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置节点环境检查", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	if r.ContentLength > 0 {
		writeError(w, http.StatusBadRequest, "REQUEST_INVALID", "请求字段无效", false)
		return
	}
	expectedRevision, ok := parseIfMatchRevision(r.Header.Get("If-Match"))
	if !ok {
		writeError(w, http.StatusBadRequest, "REVISION_REQUIRED", "需要有效的节点版本号", false)
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeNodeManage, nodeID) != nil {
		notFound(w, r)
		return
	}
	checkID := newOpaqueID()
	if checkID == "" {
		writeError(w, http.StatusServiceUnavailable, "IDENTIFIER_UNAVAILABLE", "服务暂时不可用", true)
		return
	}
	now := time.Now().UTC()
	result, err := s.nodeEnvironment.RequestExecutionNodeEnvironmentCheck(r.Context(), store.ExecutionNodeEnvironmentCheckRequest{
		VersionProbeAllowed: true,
		NodeID:              nodeID, ActorSubjectID: principal.ID, ExpectedRevision: expectedRevision, CheckID: checkID, RequestID: requestID(w), RequestedAt: now,
	})
	if errors.Is(err, store.ErrExecutionNodeNotFound) {
		notFound(w, r)
		return
	}
	if errors.Is(err, store.ErrRevisionConflict) {
		writeError(w, http.StatusPreconditionFailed, "REVISION_CONFLICT", "执行节点已发生变化，请刷新后重试", false)
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "ENVIRONMENT_CHECK_REQUEST_UNAVAILABLE", "节点环境检查暂时无法请求", true, err)
		return
	}
	node, err := s.nodeManagement.GetExecutionNode(r.Context(), nodeID)
	if errors.Is(err, store.ErrExecutionNodeNotFound) {
		notFound(w, r)
		return
	}
	if err != nil || node.Revision != result.Revision {
		writeDependencyError(w, http.StatusServiceUnavailable, "ENVIRONMENT_CHECK_REQUEST_UNAVAILABLE", "节点环境检查结果暂时无法核对", true, err)
		return
	}
	heartbeatTTL, policyAvailable := s.heartbeatTimeoutForRequest(w, r)
	if !policyAvailable {
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"requestId": requestID(w), "checkId": result.CheckID, "item": s.newAuthorizedExecutionNodeDetailResponse(r.Context(), principal, node, heartbeatTTL)})
}

// deleteExecutionNode 先完成 CSRF、对象范围和版本校验，再原子删除配置并保留历史证据。
// 运行和待核对执行阻断删除；响应不披露引用的类型、数量或 Agent 身份。
func (s *Server) deleteExecutionNode(w http.ResponseWriter, r *http.Request, principal identity.Principal, nodeID string) {
	if s.nodeDeleter == nil || s.authorizer == nil || s.csrf == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置执行节点删除依赖", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	expectedRevision, ok := parseIfMatchRevision(r.Header.Get("If-Match"))
	if !ok {
		writeError(w, http.StatusBadRequest, "REVISION_REQUIRED", "需要有效的节点版本号", false)
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeNodeManage, nodeID) != nil {
		notFound(w, r)
		return
	}
	// 独立删除动作只接收空请求体，未知长度也失败关闭；兼容 DELETE 保持既有行为。
	if r.Method == http.MethodPost && r.ContentLength != 0 {
		writeError(w, http.StatusBadRequest, "REQUEST_INVALID", "永久删除请求不能包含参数", false)
		return
	}
	result, err := s.nodeDeleter.DeleteExecutionNode(r.Context(), store.ExecutionNodeDeletion{
		NodeID: nodeID, ActorSubjectID: principal.ID, ExpectedRevision: expectedRevision,
		RequestID: requestID(w), DeletedAt: time.Now().UTC(),
	})
	if errors.Is(err, store.ErrExecutionNodeNotFound) {
		notFound(w, r)
		return
	}
	if errors.Is(err, store.ErrRevisionConflict) {
		writeError(w, http.StatusPreconditionFailed, "EXECUTION_NODE_REVISION_CONFLICT", "执行节点已发生变化，请刷新后重试", false)
		return
	}
	if errors.Is(err, store.ErrExecutionNodeHasRunningTask) {
		writeError(w, http.StatusConflict, "EXECUTION_NODE_RUNNING_TASK", "节点仍有运行或待核对执行，暂不能永久删除", false)
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "EXECUTION_NODE_DELETE_UNAVAILABLE", "执行节点删除暂时不可用", true, err)
		return
	}
	if result.Outcome != "DELETED" || result.Revision != 0 {
		writeError(w, http.StatusServiceUnavailable, "EXECUTION_NODE_DELETE_UNAVAILABLE", "执行节点永久删除结果无效", false)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"requestId": requestID(w), "id": nodeID, "outcome": result.Outcome, "revision": result.Revision,
		"agentAccessRevoked": result.AgentAccessRevoked,
	})
}

// enableExecutionNode 在当前 Agent 在线、平台匹配、容量可用且固定环境检查通过后启用节点。
// 它不连接数据库、不启动 OBDUMPER，也不能取代任务提交时的路径和数据源预检查。
func (s *Server) enableExecutionNode(w http.ResponseWriter, r *http.Request, principal identity.Principal, nodeID string) {
	if s.nodeEnvironment == nil || s.nodeManagement == nil || s.authorizer == nil || s.csrf == nil || s.heartbeatTTL <= 0 {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置节点启用", false)
		return
	}
	if err := s.csrf.ValidateCSRF(r); err != nil {
		writeError(w, http.StatusUnauthorized, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return
	}
	if r.ContentLength > 0 {
		writeError(w, http.StatusBadRequest, "REQUEST_INVALID", "请求字段无效", false)
		return
	}
	expectedRevision, ok := parseIfMatchRevision(r.Header.Get("If-Match"))
	if !ok {
		writeError(w, http.StatusBadRequest, "REVISION_REQUIRED", "需要有效的节点版本号", false)
		return
	}
	if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeNodeManage, nodeID) != nil {
		notFound(w, r)
		return
	}
	node, err := s.nodeManagement.GetExecutionNode(r.Context(), nodeID)
	if errors.Is(err, store.ErrExecutionNodeNotFound) {
		notFound(w, r)
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "EXECUTION_NODE_QUERY_UNAVAILABLE", "执行节点暂时不可用", true, err)
		return
	}
	heartbeatTTL, policyAvailable := s.heartbeatTimeoutForRequest(w, r)
	if !policyAvailable {
		return
	}
	response := s.newExecutionNodeListResponse(node, heartbeatTTL)
	if node.Revision != expectedRevision || response.ManagementState != "DISABLED" || response.AgentAssociationStatus != "ASSOCIATED" ||
		response.HeartbeatStatus != "ONLINE" || response.EnvironmentStatus != "NORMAL" || response.CapacityStatus != "AVAILABLE" {
		writeError(w, http.StatusUnprocessableEntity, "NODE_ENABLE_PRECONDITION_FAILED", "节点尚未满足启用条件，请先完成环境检查并保持 Agent 在线", false)
		return
	}
	now := time.Now().UTC()
	revision, err := s.nodeEnvironment.EnableExecutionNode(r.Context(), store.ExecutionNodeEnable{
		NodeID: nodeID, ActorSubjectID: principal.ID, ExpectedRevision: expectedRevision, RequestID: requestID(w),
		EnabledAt: now, OnlineAfter: now.Add(-heartbeatTTL),
	})
	if errors.Is(err, store.ErrExecutionNodeNotFound) {
		notFound(w, r)
		return
	}
	if errors.Is(err, store.ErrRevisionConflict) {
		writeError(w, http.StatusPreconditionFailed, "REVISION_CONFLICT", "执行节点已发生变化，请刷新后重试", false)
		return
	}
	if errors.Is(err, store.ErrExecutionNodeEnableRejected) {
		writeError(w, http.StatusUnprocessableEntity, "NODE_ENABLE_PRECONDITION_FAILED", "节点尚未满足启用条件，请先完成环境检查并保持 Agent 在线", false)
		return
	}
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "EXECUTION_NODE_ENABLE_UNAVAILABLE", "执行节点暂时无法启用", true, err)
		return
	}
	node, err = s.nodeManagement.GetExecutionNode(r.Context(), nodeID)
	if errors.Is(err, store.ErrExecutionNodeNotFound) {
		notFound(w, r)
		return
	}
	if err != nil || node.Revision != revision {
		writeDependencyError(w, http.StatusServiceUnavailable, "EXECUTION_NODE_ENABLE_UNAVAILABLE", "执行节点启用结果暂时无法核对", true, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "item": s.newAuthorizedExecutionNodeDetailResponse(r.Context(), principal, node, heartbeatTTL)})
}

// decodeExecutionNodeWriteRequest 对节点管理写入施加浏览器 JSON 大小和未知字段限制。
func decodeExecutionNodeWriteRequest(w http.ResponseWriter, r *http.Request) (executionNodeWriteRequest, bool) {
	var request executionNodeWriteRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || decoder.Decode(&struct{}{}) != io.EOF {
		writeError(w, http.StatusBadRequest, "REQUEST_INVALID", "请求字段无效", false)
		return executionNodeWriteRequest{}, false
	}
	request.DisplayName = strings.TrimSpace(request.DisplayName)
	request.ToolHome = strings.TrimSpace(request.ToolHome)
	request.JavaPath = strings.TrimSpace(request.JavaPath)
	for index, root := range request.AllowedRoots {
		request.AllowedRoots[index] = strings.TrimSpace(root)
	}
	return request, true
}

// validateExecutionNodeWrite 将可修正的表单错误绑定到对应字段，同时复用仓储的绝对路径与平台规则。
func validateExecutionNodeWrite(request executionNodeWriteRequest) []fieldErrorResponse {
	fieldErrors := make([]fieldErrorResponse, 0, 4)
	if request.BudgetPolicy != nil && (request.BudgetPolicy.SystemReservedBytes > 1<<53-1 || request.BudgetPolicy.TaskOverheadBytes > 1<<53-1) {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "budgetPolicy", Code: "EXECUTION_NODE_BUDGET_INVALID", Message: "内存预算必须使用有效字节数"})
	}
	if request.DisplayName == "" || len(request.DisplayName) > 200 {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "displayName", Code: "EXECUTION_NODE_NAME_INVALID", Message: "请输入不超过 200 个字符的节点名称"})
	}
	validPlatform := request.Platform == "WINDOWS_AMD64" || request.Platform == "LINUX_AMD64" || request.Platform == "LINUX_ARM64"
	if !validPlatform {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "platform", Code: "EXECUTION_NODE_PLATFORM_INVALID", Message: "请选择受支持的目标平台"})
	}
	if validPlatform && !store.ValidateExecutionNodeConfiguration(request.Platform, request.AllowedRoots) {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "allowedRoots", Code: "EXECUTION_NODE_ROOTS_INVALID", Message: "请为目标平台填写至少一个不重复的绝对允许根目录"})
	}
	if !validPlatform && len(request.AllowedRoots) == 0 {
		fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "allowedRoots", Code: "EXECUTION_NODE_ROOTS_REQUIRED", Message: "请填写至少一个允许根目录"})
	}
	if validPlatform && !store.ValidateExecutionNodeRuntimeConfiguration(request.Platform, request.AllowedRoots, request.ToolHome, request.JavaPath) {
		if request.ToolHome == "" {
			fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "toolHome", Code: "EXECUTION_NODE_TOOL_HOME_REQUIRED", Message: "请填写 OB Loader/Dumper 安装目录"})
		} else {
			fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "toolHome", Code: "EXECUTION_NODE_TOOL_HOME_INVALID", Message: "工具目录必须是与目标平台匹配的绝对路径"})
		}
		if request.JavaPath == "" {
			fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "javaPath", Code: "EXECUTION_NODE_JAVA_PATH_REQUIRED", Message: "请填写工具专用 Java 8 可执行文件路径"})
		} else {
			fieldErrors = append(fieldErrors, fieldErrorResponse{Field: "javaPath", Code: "EXECUTION_NODE_JAVA_PATH_INVALID", Message: "Java 路径必须是与目标平台匹配的绝对路径"})
		}
	}
	return fieldErrors
}

// listExecutionNodeCandidates 只返回调用者可使用的已启用节点。
// 它可服务草稿节点选择和基础连接测试节点选择，但候选不等于在线、空闲或可执行；创建测试时仍由 Store 重新核验 Agent 与事实绑定。
func (s *Server) listExecutionNodeCandidates(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if s.authorizer == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置执行节点候选", false)
		return
	}
	eligibleFor := r.URL.Query().Get("eligibleFor")
	if eligibleFor != "" && eligibleFor != "OBDUMPER_EXPORT" && eligibleFor != "DATA_SOURCE_CONNECTION_TEST" {
		writeError(w, http.StatusBadRequest, "EXECUTION_NODE_FILTER_INVALID", "执行节点筛选条件无效", false)
		return
	}
	if eligibleFor == "DATA_SOURCE_CONNECTION_TEST" {
		s.listDataSourceConnectionTestNodeCandidates(w, r, principal)
		return
	}
	if s.nodeCandidates == nil {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置执行节点候选", false)
		return
	}
	summaries, err := s.nodeCandidates.ListExecutionNodeSummaries(r.Context())
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "EXECUTION_NODE_QUERY_UNAVAILABLE", "执行节点暂时不可用", true, err)
		return
	}
	items := make([]executionNodeCandidateResponse, 0, len(summaries))
	for _, summary := range summaries {
		if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeNodeUse, summary.NodeID) != nil {
			continue
		}
		items = append(items, executionNodeCandidateResponse{ID: summary.NodeID, DisplayName: summary.DisplayName, Platform: summary.Platform})
	}
	ids := make([]string, len(items))
	for index, item := range items {
		ids[index] = item.ID
	}
	indices, err := s.candidatePermutation(r.Context(), principal, ids, identity.ScopeNodeUse)
	if err != nil {
		candidatePolicyHTTPError(w, r, err)
		return
	}
	ordered := make([]executionNodeCandidateResponse, 0, len(items))
	for _, index := range indices {
		if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeNodeUse, items[index].ID) == nil {
			ordered = append(ordered, items[index])
		}
	}
	items = ordered
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "items": items})
}

// listDataSourceConnectionTestNodeCandidates 只公开当前可安全尝试领取基础连接测试的节点。
// 它不会把节点候选解释为数据库可达或任务可执行；Store 在创建、领取、槽位解析和完成时仍会重新核验事实与资源占用。
func (s *Server) listDataSourceConnectionTestNodeCandidates(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if s.nodeManagement == nil || s.heartbeatTTL <= 0 {
		writeError(w, http.StatusServiceUnavailable, "API_DEPENDENCY_NOT_CONFIGURED", "当前环境尚未配置连接测试节点候选", false)
		return
	}
	heartbeatTTL, policyAvailable := s.heartbeatTimeoutForRequest(w, r)
	if !policyAvailable {
		return
	}
	nodes, err := s.nodeManagement.ListExecutionNodes(r.Context())
	if err != nil {
		writeDependencyError(w, http.StatusServiceUnavailable, "EXECUTION_NODE_QUERY_UNAVAILABLE", "执行节点暂时不可用", true, err)
		return
	}
	items := make([]executionNodeCandidateResponse, 0, len(nodes))
	now := time.Now().UTC()
	for _, node := range nodes {
		if identity.Can(r.Context(), s.authorizer, principal, identity.ScopeNodeUse, node.NodeID) != nil || !dataSourceConnectionTestNodeCandidateEligible(node, now, heartbeatTTL) {
			continue
		}
		items = append(items, executionNodeCandidateResponse{ID: node.NodeID, DisplayName: node.DisplayName, Platform: node.Platform})
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": requestID(w), "items": items})
}

// dataSourceConnectionTestNodeCandidateEligible 仅使用已认证 Agent 的当前安全投影筛选候选。
// 它不读取工具、目录、数据库或任务内容，也不能替代后续租约事务中的并发占用复验。
func dataSourceConnectionTestNodeCandidateEligible(node store.ExecutionNode, now time.Time, heartbeatTTL time.Duration) bool {
	if node.ManagementState != "ENABLED" && node.ManagementState != "DISABLED" {
		return false
	}
	if node.Agent == nil || node.Agent.FactsRevision < 1 || node.Agent.LastHeartbeatAt == nil ||
		!now.Before(node.Agent.LastHeartbeatAt.Add(heartbeatTTL)) || node.Agent.CapacityTotal < 1 ||
		node.Agent.CapacityUsed >= node.Agent.CapacityTotal {
		return false
	}
	return executionNodePlatformMatchesAgentFacts(node.Platform, node.Agent.EnvironmentFacts)
}

// dataSourceResponse 承载数据源列表与详情共用的最小脱敏字段。
// 它不包含任何用户名身份字段、sys 账号、组合用户名或凭据材料。
type dataSourceResponse struct {
	ID                 string `json:"id"`
	DisplayName        string `json:"displayName"`
	Environment        string `json:"environment"`
	ConnectionKind     string `json:"connectionKind"`
	CompatibilityMode  string `json:"compatibilityMode"`
	Host               string `json:"host"`
	Port               int    `json:"port"`
	ClusterName        string `json:"clusterName"`
	TenantName         string `json:"tenantName"`
	DefaultDatabase    string `json:"defaultDatabase,omitempty"`
	State              string `json:"state"`
	Revision           int64  `json:"revision"`
	CredentialRevision int64  `json:"credentialRevision"`
	// SysCredentialState 只表达 sys 凭据是否可用（AVAILABLE/UNAVAILABLE），不下发账号或任何秘密。
	SysCredentialState string `json:"sysCredentialState"`
	LastTestStatus     string `json:"lastTestStatus,omitempty"`
	LastTestedAt       string `json:"lastTestedAt,omitempty"`
	// LifecycleEligibility 只在同一对象管理范围通过后返回，避免读取范围泄露历史引用事实。
	LifecycleEligibility *dataSourceLifecycleEligibilityResponse `json:"lifecycleEligibility,omitempty"`
}

// dataSourceLifecycleActionEligibilityResponse 是浏览器可消费的固定动作资格。
// ReferenceCount 只在大于零时出现，且从不返回任何历史对象标识。
type dataSourceLifecycleActionEligibilityResponse struct {
	Allowed        bool   `json:"allowed"`
	ReasonCode     string `json:"reasonCode,omitempty"`
	Reason         string `json:"reason,omitempty"`
	ReferenceCount int    `json:"referenceCount,omitempty"`
}

// dataSourceLifecycleEligibilityResponse 将四种不互换的生命周期动作投影给管理界面。
type dataSourceLifecycleEligibilityResponse struct {
	Enable  dataSourceLifecycleActionEligibilityResponse `json:"enable"`
	Disable dataSourceLifecycleActionEligibilityResponse `json:"disable"`
	Delete  dataSourceLifecycleActionEligibilityResponse `json:"delete"`
	Archive dataSourceLifecycleActionEligibilityResponse `json:"archive"`
}

// dataSourceListResponse 只用于已通过读取范围校验的数据源列表。
// Username 是拆分保存的普通业务用户名，不是 username@tenant#cluster 组合身份。
type dataSourceListResponse struct {
	dataSourceResponse
	Username string `json:"username"`
}

// dataSourceDetailResponse 只用于单个数据源详情。
// Username 是否出现由详情处理器的同一对象管理范围校验决定，不能由读取范围推定。
type dataSourceDetailResponse struct {
	dataSourceResponse
	Username string `json:"username,omitempty"`
}

// dataSourceConnectionTestResponse 是浏览器轮询连接测试的节点特定安全投影。
// 它不返回 JDBC 元信息、异常文本、连接身份、秘密或安全摘要原文。
// Sys 字段只表达可选的 sys 凭据验证事实（参考 ODC 的 sys 账号验证），与数据库结果相互独立。
type dataSourceConnectionTestResponse struct {
	ID                      string `json:"id"`
	DataSourceID            string `json:"dataSourceId"`
	NodeID                  string `json:"nodeId"`
	NodeFactsRevision       int64  `json:"nodeFactsRevision"`
	Status                  string `json:"status"`
	Code                    string `json:"code,omitempty"`
	VerificationSource      string `json:"verificationSource"`
	RealConnectionVerified  bool   `json:"realConnectionVerified"`
	SysCredentialConfigured bool   `json:"sysCredentialConfigured"`
	SysVerificationStatus   string `json:"sysVerificationStatus,omitempty"`
	SysResultCode           string `json:"sysResultCode,omitempty"`
	CreatedAt               string `json:"createdAt"`
	CompletedAt             string `json:"completedAt,omitempty"`
}

// executionNodeCandidateResponse 只向草稿页面返回节点定位和路径校验所需字段。
type executionNodeCandidateResponse struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName"`
	Platform    string `json:"platform"`
}

// executionNodeListResponse 保持列表紧凑，只返回管理定位和失败关闭状态。
// 完整允许根目录仅在单节点详情中返回，避免列表泄露不必要的机器路径。
type executionNodeListResponse struct {
	DiskUsage              *executionNodeDiskUsageResponse  `json:"diskUsage,omitempty"`
	ExecutionQuota         *nodeExecutionQuotaResponse      `json:"executionQuota,omitempty"`
	BudgetPolicy           executionbudget.Policy           `json:"budgetPolicy"`
	DefaultJvmMemory       string                           `json:"defaultJvmMemory"`
	TaskSummary            *store.NodeTaskSummary           `json:"taskSummary,omitempty"`
	ID                     string                           `json:"id"`
	DisplayName            string                           `json:"displayName"`
	Platform               string                           `json:"platform"`
	ManagementState        string                           `json:"managementState"`
	AgentAssociationStatus string                           `json:"agentAssociationStatus"`
	HeartbeatStatus        string                           `json:"heartbeatStatus"`
	LastHeartbeatAt        *string                          `json:"lastHeartbeatAt"`
	EnvironmentStatus      string                           `json:"environmentStatus"`
	CapacityStatus         string                           `json:"capacityStatus"`
	AcceptsNewTasks        bool                             `json:"acceptsNewTasks"`
	UnavailableReasons     []string                         `json:"unavailableReasons"`
	AgentFacts             *executionNodeAgentFactsResponse `json:"agentFacts,omitempty"`
	Revision               int64                            `json:"revision"`
	UpdatedAt              string                           `json:"updatedAt"`
}

// executionNodeDiskUsageResponse 只返回同一磁盘采样的容量对，不包含路径或目录摘要。
type executionNodeDiskUsageResponse struct {
	TotalBytes     uint64 `json:"totalBytes"`
	AvailableBytes uint64 `json:"availableBytes"`
}

// executionNodeAgentFactsResponse 只投影节点管理员可读取的当前机器摘要。
// 它不包含凭据、关联材料、主机地址、磁盘路径、工具命令或 Agent 原始报文。
type executionNodeAgentFactsResponse struct {
	OS                 string `json:"os"`
	Arch               string `json:"arch"`
	AgentVersion       string `json:"agentVersion"`
	BootID             string `json:"bootId"`
	ObservedAt         string `json:"observedAt"`
	CapacityTotal      int    `json:"capacityTotal"`
	CapacityUsed       int    `json:"capacityUsed"`
	CPUUsagePercent    *int   `json:"cpuUsagePercent,omitempty"`
	MemoryUsagePercent *int   `json:"memoryUsagePercent,omitempty"`
	// 内存容量成对投影；指针保留可用量为零的真实采样，旧 Agent 缺总量时整对省略。
	MemoryTotalBytes     *uint64 `json:"memoryTotalBytes,omitempty"`
	MemoryAvailableBytes *uint64 `json:"memoryAvailableBytes,omitempty"`
}

// executionNodeDataRootUsageResponse 只在 Agent 上报配置摘要与当前节点声明一致时显示目录空间。
// 目录名称来自浏览器登记配置，而非 Agent 心跳，避免 Agent 将任意本机路径带回服务端。
type executionNodeDataRootUsageResponse struct {
	Root           string `json:"root"`
	TotalBytes     uint64 `json:"totalBytes"`
	AvailableBytes uint64 `json:"availableBytes"`
}

// executionNodeDetailResponse 在节点管理员对象范围内补充注册时声明的工具与数据目录。
// 诊断只包含安全机器摘要与已有检查记录，不包含凭据、日志正文或伪造检查结论。
type executionNodeDetailResponse struct {
	executionNodeListResponse
	RecentTasks      *nodeRecentTasksResponse             `json:"recentTasks,omitempty"`
	Activity         *store.NodeActivitySummary           `json:"activity,omitempty"`
	EnvironmentCheck nodeEnvironmentCheckResponse         `json:"environmentCheck"`
	AgentDiagnostics *nodeAgentDiagnosticsResponse        `json:"agentDiagnostics,omitempty"`
	ActiveExecutions *nodeActiveExecutionsResponse        `json:"activeExecutions,omitempty"`
	AllowedRoots     []string                             `json:"allowedRoots"`
	ToolHome         string                               `json:"toolHome"`
	JavaPath         string                               `json:"javaPath"`
	DataRootUsages   []executionNodeDataRootUsageResponse `json:"dataRootUsages,omitempty"`
	CreatedAt        string                               `json:"createdAt"`
}

func (s *Server) newExecutionNodeListResponse(node store.ExecutionNode, heartbeatTTL time.Duration) executionNodeListResponse {
	return s.newExecutionNodeListResponseAt(node, time.Now().UTC(), heartbeatTTL)
}

// newExecutionNodeListResponseAt 复用唯一节点资格规则，首页以快照时间判断心跳新鲜度。
func (s *Server) newExecutionNodeListResponseAt(node store.ExecutionNode, now time.Time, heartbeatTTL time.Duration) executionNodeListResponse {
	response := executionNodeListResponse{
		BudgetPolicy: node.BudgetPolicy, DefaultJvmMemory: executionbudget.DefaultHeap,
		ID: node.NodeID, DisplayName: node.DisplayName, Platform: node.Platform, ManagementState: node.ManagementState,
		AgentAssociationStatus: "PENDING", HeartbeatStatus: "NEVER_CONNECTED", LastHeartbeatAt: nil,
		EnvironmentStatus: "NOT_CHECKED", CapacityStatus: "UNKNOWN", AcceptsNewTasks: false,
		Revision: node.Revision, UpdatedAt: node.UpdatedAt.UTC().Format(time.RFC3339Nano),
	}
	reasons := make([]string, 0, 4)
	switch node.ManagementState {
	case "DISABLED":
		reasons = append(reasons, "NODE_DISABLED")
	case "MAINTENANCE":
		reasons = append(reasons, "NODE_MAINTENANCE")
	}
	if node.Agent == nil {
		response.UnavailableReasons = append(reasons, "AGENT_ASSOCIATION_REQUIRED", "ENVIRONMENT_CHECK_REQUIRED")
		return response
	}
	response.AgentAssociationStatus = "ASSOCIATED"
	agent := node.Agent
	if agent.LastHeartbeatAt == nil {
		response.UnavailableReasons = append(reasons, "HEARTBEAT_REQUIRED", "ENVIRONMENT_CHECK_REQUIRED", "CAPACITY_UNKNOWN")
		return response
	}
	lastHeartbeatAt := agent.LastHeartbeatAt.UTC().Format(time.RFC3339Nano)
	response.LastHeartbeatAt = &lastHeartbeatAt
	if heartbeatTTL > 0 && !now.After(agent.LastHeartbeatAt.Add(heartbeatTTL)) {
		response.HeartbeatStatus = "ONLINE"
	} else {
		response.HeartbeatStatus = "OFFLINE"
		reasons = append(reasons, "HEARTBEAT_OFFLINE")
	}
	if agent.CapacityTotal > 0 {
		if agent.CapacityUsed >= agent.CapacityTotal {
			response.CapacityStatus = "BUSY"
			reasons = append(reasons, "CAPACITY_BUSY")
		} else {
			response.CapacityStatus = "AVAILABLE"
		}
	} else {
		reasons = append(reasons, "CAPACITY_UNKNOWN")
	}
	if !agent.EnvironmentFacts.ObservedAt.IsZero() {
		response.AgentFacts = &executionNodeAgentFactsResponse{
			OS: agent.EnvironmentFacts.OperatingSystem, Arch: agent.EnvironmentFacts.Architecture, AgentVersion: agent.EnvironmentFacts.AgentVersion,
			BootID: agent.BootID, ObservedAt: agent.EnvironmentFacts.ObservedAt.UTC().Format(time.RFC3339Nano),
			CapacityTotal: agent.CapacityTotal, CapacityUsed: agent.CapacityUsed,
			CPUUsagePercent: agent.EnvironmentFacts.CPUUsagePercent, MemoryUsagePercent: agent.EnvironmentFacts.MemoryUsagePercent,
		}
		total, available := agent.EnvironmentFacts.MemoryTotalBytes, agent.EnvironmentFacts.MemoryAvailableBytes
		// 只返回浏览器可无损表示的完整容量事实，不用利用率或执行预算补造物理内存。
		if total > 0 && total <= 9007199254740991 && available <= total {
			response.AgentFacts.MemoryTotalBytes = &total
			response.AgentFacts.MemoryAvailableBytes = &available
		}
	}
	if !executionNodePlatformMatchesAgentFacts(node.Platform, agent.EnvironmentFacts) {
		response.EnvironmentStatus = "ABNORMAL"
		reasons = append(reasons, "ENVIRONMENT_CHECK_ABNORMAL")
	} else if node.ToolHome != "" && node.JavaPath != "" && agent.EnvironmentFacts.RuntimeConfigurationDigest != store.ExecutionNodeRuntimeConfigurationDigest(node) {
		response.EnvironmentStatus = "ABNORMAL"
		reasons = append(reasons, "RUNTIME_CONFIGURATION_MISMATCH")
	} else if !agent.EnvironmentInspectionAuthorized {
		response.EnvironmentStatus = "UNCONFIRMED"
		reasons = append(reasons, "ENVIRONMENT_CHECK_AUTHORIZATION_REQUIRED")
	} else {
		switch node.EnvironmentCheck.Status {
		case "PASSED":
			if node.EnvironmentCheck.Code == "TOOL_RUNTIME_READY" && node.EnvironmentCheck.FactsRevision == agent.FactsRevision && node.EnvironmentCheck.FactsRevision > 0 && node.EnvironmentCheck.CompletedAt != nil {
				response.EnvironmentStatus = "NORMAL"
			} else {
				response.EnvironmentStatus = "EXPIRED"
				reasons = append(reasons, "ENVIRONMENT_CHECK_EXPIRED")
			}
		case "FAILED":
			response.EnvironmentStatus = "ABNORMAL"
			// 采集未知仍阻断新任务，但不能被投影为已证实的安装或环境异常。
			if node.EnvironmentCheck.Code == "TOOL_RUNTIME_UNAVAILABLE" {
				response.EnvironmentStatus = "UNCONFIRMED"
			}
			if node.EnvironmentCheck.Code != "" {
				reasons = append(reasons, node.EnvironmentCheck.Code)
			} else {
				reasons = append(reasons, "ENVIRONMENT_CHECK_ABNORMAL")
			}
		case "PENDING":
			reasons = append(reasons, "ENVIRONMENT_CHECK_IN_PROGRESS")
		default:
			reasons = append(reasons, "ENVIRONMENT_CHECK_REQUIRED")
		}
	}
	if response.ManagementState == "ENABLED" && response.AgentAssociationStatus == "ASSOCIATED" && response.HeartbeatStatus == "ONLINE" &&
		response.EnvironmentStatus == "NORMAL" && response.CapacityStatus == "AVAILABLE" && len(reasons) == 0 {
		response.AcceptsNewTasks = true
	}
	response.UnavailableReasons = reasons
	return response
}

func executionNodePlatformMatchesAgentFacts(platform string, facts store.AgentEnvironmentFacts) bool {
	switch platform {
	case "WINDOWS_AMD64":
		return facts.OperatingSystem == "WINDOWS" && facts.Architecture == "AMD64"
	case "LINUX_AMD64":
		return facts.OperatingSystem == "LINUX" && facts.Architecture == "AMD64"
	case "LINUX_ARM64":
		return facts.OperatingSystem == "LINUX" && facts.Architecture == "ARM64"
	default:
		return false
	}
}

func (s *Server) newExecutionNodeDetailResponse(node store.ExecutionNode, heartbeatTTL time.Duration) executionNodeDetailResponse {
	status := node.EnvironmentCheck.Status
	if status == "" {
		status = "NOT_CHECKED"
	}
	return executionNodeDetailResponse{
		executionNodeListResponse: s.newExecutionNodeListResponse(node, heartbeatTTL),
		EnvironmentCheck:          nodeEnvironmentCheckResponse{CheckID: node.EnvironmentCheck.CheckID, Status: status, Code: node.EnvironmentCheck.Code, FactsRevision: node.EnvironmentCheck.FactsRevision, RequestedAt: node.EnvironmentCheck.RequestedAt, CompletedAt: node.EnvironmentCheck.CompletedAt},
		AgentDiagnostics:          nodeAgentDiagnostics(node),
		AllowedRoots:              append([]string{}, node.AllowedRoots...),
		ToolHome:                  node.ToolHome,
		JavaPath:                  node.JavaPath,
		DataRootUsages:            executionNodeDataRootUsages(node),
		CreatedAt:                 node.CreatedAt.UTC().Format(time.RFC3339Nano),
	}
}

func executionNodeDataRootUsages(node store.ExecutionNode) []executionNodeDataRootUsageResponse {
	if node.Agent == nil || node.ToolHome == "" || node.JavaPath == "" || node.Agent.EnvironmentFacts.RuntimeConfigurationDigest != store.ExecutionNodeRuntimeConfigurationDigest(node) {
		return nil
	}
	usages := make(map[string]store.AgentDataRootUsage, len(node.Agent.EnvironmentFacts.DataRootUsages))
	for _, usage := range node.Agent.EnvironmentFacts.DataRootUsages {
		usages[usage.RootDigest] = usage
	}
	result := make([]executionNodeDataRootUsageResponse, 0, len(node.AllowedRoots))
	for _, root := range node.AllowedRoots {
		digest := sha256.Sum256([]byte(root))
		usage, found := usages[hex.EncodeToString(digest[:])]
		if !found {
			return nil
		}
		result = append(result, executionNodeDataRootUsageResponse{Root: root, TotalBytes: usage.TotalBytes, AvailableBytes: usage.AvailableBytes})
	}
	return result
}

// executionNodeDiskUsage 复用目录与当前配置的匹配校验，从同一份事实取最高使用率的容量对。
func executionNodeDiskUsage(node store.ExecutionNode) *executionNodeDiskUsageResponse {
	var highest *executionNodeDiskUsageResponse
	var highestUsed float64
	for _, usage := range executionNodeDataRootUsages(node) {
		if usage.TotalBytes == 0 || usage.TotalBytes > 1<<53-1 || usage.AvailableBytes > usage.TotalBytes {
			return nil
		}
		used := float64(usage.TotalBytes-usage.AvailableBytes) / float64(usage.TotalBytes)
		if highest == nil || used > highestUsed {
			highest = &executionNodeDiskUsageResponse{TotalBytes: usage.TotalBytes, AvailableBytes: usage.AvailableBytes}
			highestUsed = used
		}
	}
	return highest
}

func newDataSourceResponse(summary store.DataSourceSummary, includeLifecycleEligibility bool) dataSourceResponse {
	response := dataSourceResponse{
		ID: summary.DataSourceID, DisplayName: summary.DisplayName, Environment: summary.Environment,
		ConnectionKind: summary.ConnectionKind, CompatibilityMode: summary.CompatibilityMode,
		Host: summary.Host, Port: summary.Port, ClusterName: summary.ClusterName, TenantName: summary.TenantName,
		DefaultDatabase: summary.DefaultDatabase, State: summary.State, Revision: summary.Revision,
		CredentialRevision: summary.CredentialRevision, LastTestStatus: summary.LastTestStatus,
	}
	// sys 凭据状态派生（参考 ODC 数据源高级设置）：已配置修订视为可用，否则不可用；账号本身不下发。
	if summary.SysCredentialRevision > 0 {
		response.SysCredentialState = "AVAILABLE"
	} else {
		response.SysCredentialState = "UNAVAILABLE"
	}
	if summary.LastTestedAt != nil {
		response.LastTestedAt = summary.LastTestedAt.UTC().Format(time.RFC3339Nano)
	}
	if includeLifecycleEligibility {
		eligibility := newDataSourceLifecycleEligibilityResponse(summary.LifecycleEligibility)
		response.LifecycleEligibility = &eligibility
	}
	return response
}

func newDataSourceLifecycleEligibilityResponse(eligibility store.DataSourceLifecycleEligibility) dataSourceLifecycleEligibilityResponse {
	return dataSourceLifecycleEligibilityResponse{
		Enable:  newDataSourceLifecycleActionEligibilityResponse(eligibility.Enable),
		Disable: newDataSourceLifecycleActionEligibilityResponse(eligibility.Disable),
		Delete:  newDataSourceLifecycleActionEligibilityResponse(eligibility.Delete),
		Archive: newDataSourceLifecycleActionEligibilityResponse(eligibility.Archive),
	}
}
