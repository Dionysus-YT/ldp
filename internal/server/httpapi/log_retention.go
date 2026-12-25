package httpapi

import (
	"errors"
	"io"
	"net/http"
	"time"

	"ldp/internal/logretention"
	"ldp/internal/server/identity"
)

// logRetentionEntry 在读取正文或配置之前检查浏览器当前权限，机器身份没有此入口。
func (s *Server) logRetentionEntry(w http.ResponseWriter, r *http.Request, principal identity.Principal) bool {
	if r.URL.Path != "/api/v2/settings/log-retention" {
		return false
	}
	return s.servePlatformSetting(w, r, principal, platformSettingHTTP{
		available:              s.logRetention != nil,
		readScope:              identity.ScopeLogRetentionRead,
		writeScope:             identity.ScopeLogRetentionWrite,
		unavailable:            logretention.ErrUnavailable,
		invalid:                logretention.ErrInvalid,
		mapError:               retentionHTTPError,
		missingRevisionMessage: "需要当前普通日志策略版本。",
	},
		func(r *http.Request, scope identity.Scope) {
			ctx := r.Context()
			policy, err := s.logRetention.Read(ctx, principal.ID)
			if !s.allowPlatformSettingRead(w, r, principal, scope, err, retentionHTTPError) {
				return
			}
			writePlatformSettingRead(w, policy.Revision, policy)
		},
		func(r *http.Request, revision int64) (any, error) {
			var body struct {
				Days      *int    `json:"retentionDays"`
				Reason    *string `json:"reason"`
				Confirmed *bool   `json:"confirmed"`
			}
			decoder := platformSettingDecoder(w, r)
			if decoder.Decode(&body) != nil || body.Days == nil || body.Reason == nil || body.Confirmed == nil {
				return nil, logretention.ErrInvalid
			}
			var extra any
			if decoder.Decode(&extra) != io.EOF {
				return nil, logretention.ErrInvalid
			}
			return s.logRetention.Change(r.Context(), logretention.Change{ActorID: principal.ID, ExpectedRevision: revision, RetentionDays: *body.Days, Reason: *body.Reason, Confirmed: *body.Confirmed, IdempotencyKey: r.Header.Get("Idempotency-Key"), RequestID: requestID(w), At: time.Now().UTC()})
		},
	)
}

func retentionHTTPError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, logretention.ErrDenied):
		notFound(w, r)
	case errors.Is(err, logretention.ErrRevision):
		writeError(w, 412, "REVISION_CONFLICT", "普通日志策略已变化，请重新读取后核对。", false)
	case errors.Is(err, logretention.ErrIdempotency):
		writeError(w, 409, "IDEMPOTENCY_CONFLICT", "请求标识已用于不同变更。", false)
	case errors.Is(err, logretention.ErrConfirmation):
		writeError(w, 422, "LOG_RETENTION_CONFIRMATION_REQUIRED", "缩短期限会使更多已结束任务的普通日志进入清理范围，请核对并确认。", false)
	case errors.Is(err, logretention.ErrInvalid):
		writeError(w, 400, "LOG_RETENTION_FIELDS_INVALID", "期限须为 7–365 的整数，原因须为 1–200 字且不含秘密。", false)
	default:
		writeDependencyError(w, 503, "LOG_RETENTION_UNAVAILABLE", "普通日志策略暂不可用，未确认变更成功。", true, err)
	}
}
