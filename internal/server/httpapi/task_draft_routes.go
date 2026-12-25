package httpapi

import (
	"context"
	"net/http"
	"strings"
	"time"

	"ldp/internal/server/identity"
)

type draftHandler func(http.ResponseWriter, *http.Request, identity.Principal, string)

type draftRoutes struct {
	kind               string
	storeAvailable     bool
	unavailableCode    string
	unavailableMessage safeErrorMessage
	list               func(http.ResponseWriter, *http.Request, identity.Principal)
	readOrDelete       draftHandler
	save               draftHandler
	preview            draftHandler
	readCheck          draftHandler
	createCheck        func(http.ResponseWriter, *http.Request, identity.Principal, string, bool)
	submit             draftHandler
}

// exportDraftEntry 只装配导出支持的动作，文件发现仅对导入开放。
func (s *Server) exportDraftEntry(w http.ResponseWriter, r *http.Request, p identity.Principal) bool {
	return s.serveDraftRoutes(w, r, p, draftRoutes{
		kind: "export", storeAvailable: true, list: s.listExportDrafts,
		save: func(w http.ResponseWriter, r *http.Request, p identity.Principal, id string) {
			if id == "" {
				s.createExportDraft(w, r, p)
			} else {
				s.updateExportDraft(w, r, p, id)
			}
		},
		readOrDelete: func(w http.ResponseWriter, r *http.Request, p identity.Principal, id string) {
			if r.Method == http.MethodDelete {
				s.deleteExportDraft(w, r, p, id)
			} else {
				s.getExportDraft(w, r, p, id)
			}
		},
		preview: s.previewExportDraft, submit: s.submitExportDraft,
		createCheck: func(w http.ResponseWriter, r *http.Request, p identity.Principal, id string, _ bool) {
			s.createExportPrecheck(w, r, p, id)
		},
	})
}

// serveDraftRoutes 统一草稿动作，类型和所有者由各自的持久化查询再次核验。
func (s *Server) serveDraftRoutes(w http.ResponseWriter, r *http.Request, p identity.Principal, routes draftRoutes) bool {
	base, checkPrefix := "/api/v2/task-drafts/"+routes.kind, "/api/v2/"+routes.kind+"-prechecks/"
	path := r.URL.Path
	checkID, isCheck := strings.CutPrefix(path, checkPrefix)
	isCheck = isCheck && routes.readCheck != nil
	if path != base && !strings.HasPrefix(path, base+"/") && !isCheck {
		return false
	}
	if routes.kind != "export" && (!routes.storeAvailable || s.authorizer == nil || s.dataSource == nil) {
		writeError(w, 503, routes.unavailableCode, routes.unavailableMessage, false)
		return true
	}
	if isCheck {
		if r.Method != http.MethodGet || !validTaskPathID(checkID) {
			notFound(w, r)
			return true
		}
		routes.readCheck(w, r, p, checkID)
		return true
	}
	if path == base {
		switch r.Method {
		case http.MethodGet:
			routes.list(w, r, p)
		case http.MethodPost:
			routes.save(w, r, p, "")
		default:
			notFound(w, r)
		}
		return true
	}
	id, action, hasAction := strings.Cut(strings.TrimPrefix(path, base+"/"), ":")
	if !validTaskPathID(id) || (routes.kind == "export" && hasAction && action == "") {
		notFound(w, r)
		return true
	}
	switch {
	case action == "" && (r.Method == http.MethodGet || r.Method == http.MethodDelete):
		routes.readOrDelete(w, r, p, id)
	case action == "" && r.Method == http.MethodPatch:
		routes.save(w, r, p, id)
	case action == "preview" && r.Method == http.MethodPost:
		routes.preview(w, r, p, id)
	case (action == "precheck" || (routes.kind != "export" && action == "discover-files")) && r.Method == http.MethodPost:
		routes.createCheck(w, r, p, id, action == "discover-files")
	case action == "submit" && r.Method == http.MethodPost:
		routes.submit(w, r, p, id)
	default:
		notFound(w, r)
	}
	return true
}

// deleteImportDraft 只在领域处理器已按所有者及对象权限读取草稿后校验删除请求。
func (s *Server) deleteImportDraft(w http.ResponseWriter, r *http.Request, p identity.Principal, id string, currentRevision int64,
	remove func(context.Context, string, string, int64, string, time.Time) error,
) {
	revision, _, ok := s.importDraftWriteGuard(w, r, true)
	if !ok {
		return
	}
	if revision != currentRevision {
		writeError(w, 412, "DRAFT_REVISION_CONFLICT", "草稿已变更，请重新读取", false)
		return
	}
	if err := remove(r.Context(), id, p.ID, revision, requestID(w), time.Now().UTC()); err != nil {
		writeError(w, 409, "DRAFT_DELETE_REJECTED", "草稿已有提交或活动检查，不能删除", false)
		return
	}
	writeJSON(w, 200, map[string]any{"deleted": true})
}

func (s *Server) importDraftWriteGuard(w http.ResponseWriter, r *http.Request, revisionRequired bool) (int64, string, bool) {
	if s.csrf == nil || s.csrf.ValidateCSRF(r) != nil {
		writeError(w, 401, "CSRF_VALIDATION_FAILED", "请求安全校验失败", false)
		return 0, "", false
	}
	revision := int64(0)
	if revisionRequired {
		var ok bool
		revision, ok = parseIfMatchRevision(r.Header.Get("If-Match"))
		if !ok {
			writeError(w, 428, "REVISION_REQUIRED", "需要有效的草稿版本", false)
			return 0, "", false
		}
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if r.Method == http.MethodPost && (len(key) < 16 || len(key) > 200) {
		writeError(w, 400, "IDEMPOTENCY_KEY_INVALID", "幂等键无效", false)
		return 0, "", false
	}
	return revision, key, true
}
