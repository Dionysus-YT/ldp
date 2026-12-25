package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"ldp/internal/server/identity"
)

type platformSettingHTTP struct {
	available              bool
	readScope, writeScope  identity.Scope
	unavailable, invalid   error
	mapError               func(http.ResponseWriter, *http.Request, error)
	missingRevisionMessage safeErrorMessage
}

// servePlatformSetting 保留设置入口的失败优先级，在确认权限和版本前不读取 PATCH 正文。
func (s *Server) servePlatformSetting(w http.ResponseWriter, r *http.Request, principal identity.Principal, setting platformSettingHTTP,
	read func(*http.Request, identity.Scope), change func(*http.Request, int64) (any, error),
) bool {
	w.Header().Set("Cache-Control", "no-store")
	if !setting.available || s.authorizer == nil {
		setting.mapError(w, r, setting.unavailable)
		return true
	}
	scope := setting.readScope
	if r.Method == http.MethodPatch {
		scope = setting.writeScope
	}
	if identity.Can(r.Context(), s.authorizer, principal, scope, "platform") != nil {
		notFound(w, r)
		return true
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	r = r.WithContext(ctx)
	if r.URL.RawQuery != "" {
		setting.mapError(w, r, setting.invalid)
		return true
	}
	switch r.Method {
	case http.MethodGet:
		read(r, scope)
	case http.MethodPatch:
		if s.csrf == nil {
			setting.mapError(w, r, setting.unavailable)
			return true
		}
		if s.csrf.ValidateCSRF(r) != nil {
			writeError(w, 401, "CSRF_VALIDATION_FAILED", "请求安全校验失败。", false)
			return true
		}
		revision, ok := parseIfMatchRevision(r.Header.Get("If-Match"))
		if !ok {
			writeError(w, 412, "REVISION_REQUIRED", setting.missingRevisionMessage, false)
			return true
		}
		result, err := change(r, revision)
		if err != nil {
			setting.mapError(w, r, err)
			return true
		}
		writeJSON(w, 200, map[string]any{"requestId": requestID(w), "item": result})
	default:
		notFound(w, r)
	}
	return true
}

// allowPlatformSettingRead 在写入响应前检查读取结果、请求期限和当前权限。
func (s *Server) allowPlatformSettingRead(w http.ResponseWriter, r *http.Request, principal identity.Principal, scope identity.Scope, err error,
	mapError func(http.ResponseWriter, *http.Request, error),
) bool {
	if err == nil {
		err = r.Context().Err()
	}
	if err != nil {
		mapError(w, r, err)
		return false
	}
	if identity.Can(r.Context(), s.authorizer, principal, scope, "platform") != nil {
		notFound(w, r)
		return false
	}
	return true
}

func writePlatformSettingRead(w http.ResponseWriter, revision int64, item any) {
	w.Header().Set("ETag", fmt.Sprintf(`"rev-%d"`, revision))
	writeJSON(w, 200, map[string]any{"requestId": requestID(w), "item": item})
}

func platformSettingDecoder(w http.ResponseWriter, r *http.Request) *json.Decoder {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	return decoder
}
