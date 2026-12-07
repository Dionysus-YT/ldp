package controlplane

import (
	"context"
	"net/http"
	"strings"

	"ob-data-orch/internal/identity"
)

func (s *Server) browserAuthenticated(w http.ResponseWriter, r *http.Request) {
	principal, err := s.provider.AuthenticateBrowser(r)
	if err != nil || identity.Validate(principal, identity.BrowserPrincipal) != nil {
		writeError(w, http.StatusUnauthorized, "AUTHENTICATION_FAILED", "身份认证失败", false)
		return
	}
	r = r.WithContext(context.WithValue(r.Context(), browserActorContextKey{}, principal))
	if s.auditQueryEntry(w, r, principal) || s.logQueryEntry(w, r, principal) {
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/api/v1/overview" {
		s.getOverview(w, r, principal)
		return
	}
	if s.logRetentionEntry(w, r, principal) {
		return
	}
	if s.schedulingPolicyEntry(w, r, principal) {
		return
	}
	if s.schedulingTimingEntry(w, r, principal) {
		return
	}
	if s.schedulingCandidateEntry(w, r, principal) {
		return
	}
	if s.securityPolicyEntry(w, r, principal) {
		return
	}
	if s.toolCompatibilityEntry(w, r, principal) {
		return
	}
	if s.permissionEntry(w, r, principal) {
		return
	}
	if s.directLoadEntry(w, r, principal) {
		return
	}
	if s.normalImportEntry(w, r, principal) {
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/api/v1/data-sources" {
		s.listDataSources(w, r, principal)
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/api/v1/execution-nodes" {
		if r.URL.Query().Get("eligibleFor") != "" {
			s.listExecutionNodeCandidates(w, r, principal)
		} else {
			s.listExecutionNodes(w, r, principal)
		}
		return
	}
	if r.Method == http.MethodPost && r.URL.Path == "/api/v1/execution-nodes" {
		s.createExecutionNode(w, r, principal)
		return
	}
	if r.Method == http.MethodPost {
		if nodeID, ok := parseExecutionNodeEnrollmentAction(r.URL.Path); ok {
			s.issueAgentEnrollment(w, r, principal, nodeID)
			return
		}
		if nodeID, action, ok := parseExecutionNodeEnvironmentAction(r.URL.Path); ok {
			switch action {
			case "environment-check":
				s.requestExecutionNodeEnvironmentCheck(w, r, principal, nodeID)
				return
			case "enable":
				s.enableExecutionNode(w, r, principal, nodeID)
				return
			}
		}
	}
	if r.Method == http.MethodPost && r.URL.Path == "/api/v1/data-sources" {
		s.createDataSource(w, r, principal)
		return
	}
	// 对象存储凭据（EX-I6 存储凭据槽位）：access-key/secret-key 只接受加密信封输入，绝不进响应或日志。
	if r.URL.Path == "/api/v1/storage-credentials" {
		switch r.Method {
		case http.MethodGet:
			s.listStorageCredentials(w, r, principal)
			return
		case http.MethodPost:
			s.createStorageCredential(w, r, principal)
			return
		}
	}
	if strings.HasPrefix(r.URL.Path, "/api/v1/storage-credentials/") {
		suffix := strings.TrimPrefix(r.URL.Path, "/api/v1/storage-credentials/")
		if credentialID, action, ok := parseStorageCredentialAction(suffix); ok {
			switch {
			case r.Method == http.MethodPost && action == "rotate":
				s.rotateStorageCredential(w, r, principal, credentialID)
				return
			case r.Method == http.MethodDelete && action == "":
				s.deleteStorageCredential(w, r, principal, credentialID)
				return
			}
		}
	}
	// 导出配置模板（EX-I8 模板复用）：列表/改名/删除、由模板创建草稿与从成功任务保存模板。
	// 手工新建模板（POST）保持契约声明但未实现（404），模板只从成功任务保存。
	if (r.URL.Path == "/api/v1/export-config-templates" || r.URL.Path == "/api/v1/config-templates") && r.Method == http.MethodGet {
		s.listExportConfigTemplates(w, r, principal)
		return
	}
	templateBase := "/api/v1/export-config-templates/"
	if strings.HasPrefix(r.URL.Path, "/api/v1/config-templates/") {
		templateBase = "/api/v1/config-templates/"
	}
	if strings.HasPrefix(r.URL.Path, templateBase) {
		suffix := strings.TrimPrefix(r.URL.Path, templateBase)
		if strings.HasSuffix(suffix, ":create-draft") {
			templateID := strings.TrimSuffix(suffix, ":create-draft")
			if r.Method == http.MethodPost && validTaskPathID(templateID) {
				s.createDraftFromTemplate(w, r, principal, templateID)
				return
			}
		} else if validTaskPathID(suffix) {
			switch r.Method {
			case http.MethodPatch:
				s.updateExportConfigTemplate(w, r, principal, suffix)
				return
			case http.MethodDelete:
				s.deleteExportConfigTemplate(w, r, principal, suffix)
				return
			}
		}
	}
	if r.Method == http.MethodPost && r.URL.Path == "/api/v1/export-drafts" {
		s.createExportDraft(w, r, principal)
		return
	}
	if r.Method == http.MethodGet && (r.URL.Path == "/api/v1/export-drafts" || r.URL.Path == "/api/v1/task-drafts") {
		s.listExportDrafts(w, r, principal)
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/api/v1/tasks/filter-options" {
		s.listTaskFilterOptions(w, r, principal)
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/api/v1/tasks" {
		s.listTasks(w, r, principal)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/v1/execution-nodes/") {
		nodeID := strings.TrimPrefix(r.URL.Path, "/api/v1/execution-nodes/")
		// 独立动作避免新前端误调用旧控制面的自动归档语义；旧版本对此路径返回 404。
		if r.Method == http.MethodPost && strings.HasSuffix(nodeID, ":delete") {
			id := strings.TrimSuffix(nodeID, ":delete")
			if id != "" && !strings.ContainsAny(id, "/:") {
				s.deleteExecutionNode(w, r, principal, id)
				return
			}
		}
		if nodeID != "" && !strings.Contains(nodeID, "/") && !strings.Contains(nodeID, ":") {
			switch r.Method {
			case http.MethodGet:
				s.getExecutionNode(w, r, principal, nodeID)
				return
			case http.MethodPatch:
				s.updateExecutionNode(w, r, principal, nodeID)
				return
			case http.MethodDelete:
				s.deleteExecutionNode(w, r, principal, nodeID)
				return
			}
		}
	}
	if strings.HasPrefix(r.URL.Path, "/api/v1/export-drafts/") {
		if draftID, action, ok := parseExportDraftAction(r.URL.Path); ok {
			switch {
			case r.Method == http.MethodPost && action == "precheck":
				s.createExportPrecheck(w, r, principal, draftID)
				return
			case r.Method == http.MethodPost && action == "preview-command":
				s.previewExportDraft(w, r, principal, draftID)
				return
			case r.Method == http.MethodPost && action == "submit":
				s.submitExportDraft(w, r, principal, draftID)
				return
			case r.Method == http.MethodPatch && action == "":
				s.updateExportDraft(w, r, principal, draftID)
				return
			case r.Method == http.MethodGet && action == "":
				s.getExportDraft(w, r, principal, draftID)
				return
			case r.Method == http.MethodDelete && action == "":
				s.deleteExportDraft(w, r, principal, draftID)
				return
			}
		}
	}
	if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/tasks/") {
		if taskID, projection, ok := parseTaskReadPath(r.URL.Path); ok {
			switch projection {
			case "overview":
				s.getTask(w, r, principal, taskID)
				return
			case "snapshot":
				s.getTaskSnapshot(w, r, principal, taskID)
				return
			case "command-evidence":
				s.getTaskCommandEvidence(w, r, principal, taskID)
				return
			case "execution":
				s.getTaskExecution(w, r, principal, taskID)
				return
			case "logs":
				s.listTaskLogs(w, r, principal, taskID)
				return
			case "operations":
				s.listTaskOperations(w, r, principal, taskID)
				return
			case "logs-stream":
				s.streamTaskLogs(w, r, principal, taskID)
				return
			}
		}
	}
	if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/tasks/") {
		suffix := strings.TrimPrefix(r.URL.Path, "/api/v1/tasks/")
		if strings.HasSuffix(suffix, ":cancel") {
			taskID := strings.TrimSuffix(suffix, ":cancel")
			if validTaskPathID(taskID) {
				s.cancelTask(w, r, principal, taskID)
				return
			}
		}
		if strings.HasSuffix(suffix, ":rebuild-draft") {
			taskID := strings.TrimSuffix(suffix, ":rebuild-draft")
			if validTaskPathID(taskID) {
				s.rebuildTaskDraft(w, r, principal, taskID)
				return
			}
		}
		if strings.HasSuffix(suffix, ":resume-checkpoint") {
			taskID := strings.TrimSuffix(suffix, ":resume-checkpoint")
			if validTaskPathID(taskID) {
				s.resumeTaskFromCheckpoint(w, r, principal, taskID)
				return
			}
		}
		if strings.HasSuffix(suffix, ":save-template") {
			taskID := strings.TrimSuffix(suffix, ":save-template")
			if validTaskPathID(taskID) {
				s.saveTaskTemplate(w, r, principal, taskID)
				return
			}
		}
	}
	if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/prechecks/") {
		precheckID := strings.TrimPrefix(r.URL.Path, "/api/v1/prechecks/")
		if precheckID != "" && !strings.Contains(precheckID, "/") {
			s.getExportPrecheck(w, r, principal, precheckID)
			return
		}
	}
	if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/data-source-connection-tests/") {
		connectionTestID := strings.TrimPrefix(r.URL.Path, "/api/v1/data-source-connection-tests/")
		if validDataSourceConnectionTestPathID(connectionTestID) {
			s.getDataSourceConnectionTest(w, r, principal, connectionTestID)
			return
		}
	}
	if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/export-object-catalog-queries/") {
		queryID := strings.TrimPrefix(r.URL.Path, "/api/v1/export-object-catalog-queries/")
		if validDataSourceConnectionTestPathID(queryID) {
			s.getExportObjectCatalogQuery(w, r, principal, queryID)
			return
		}
	}
	if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/data-sources/") {
		if dataSourceID, ok := parseExportObjectCatalogAction(r.URL.Path); ok {
			s.startExportObjectCatalogQuery(w, r, principal, dataSourceID)
			return
		}
		if dataSourceID, ok := parseDataSourceConnectionTestAction(r.URL.Path); ok {
			s.testDataSourceConnection(w, r, principal, dataSourceID)
			return
		}
		if dataSourceID, targetState, ok := parseDataSourceStateAction(r.URL.Path); ok {
			s.changeDataSourceState(w, r, principal, dataSourceID, targetState)
			return
		}
		if dataSourceID, ok := parseDataSourceArchiveAction(r.URL.Path); ok {
			s.archiveDataSource(w, r, principal, dataSourceID)
			return
		}
	}
	if r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/data-sources/") {
		dataSourceID := strings.TrimPrefix(r.URL.Path, "/api/v1/data-sources/")
		if dataSourceID != "" && !strings.Contains(dataSourceID, "/") {
			s.deleteDataSource(w, r, principal, dataSourceID)
			return
		}
	}
	if r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/api/v1/data-sources/") {
		dataSourceID := strings.TrimPrefix(r.URL.Path, "/api/v1/data-sources/")
		if dataSourceID != "" && !strings.Contains(dataSourceID, "/") {
			s.updateDataSource(w, r, principal, dataSourceID)
			return
		}
	}
	if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/data-sources/") {
		dataSourceID := strings.TrimPrefix(r.URL.Path, "/api/v1/data-sources/")
		if dataSourceID != "" && !strings.Contains(dataSourceID, "/") {
			s.getDataSource(w, r, principal, dataSourceID)
			return
		}
	}
	notFound(w, r)
}
