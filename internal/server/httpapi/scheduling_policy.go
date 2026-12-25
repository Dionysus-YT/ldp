package httpapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"ldp/internal/server/identity"
	"ldp/internal/server/schedulingpolicy"
)

// SchedulingPolicyStore 限定本批真实调度设置的授权读取与原子保存端口。
type SchedulingPolicyStore interface {
	ReadAuthorizedSchedulingPolicy(context.Context, string) (schedulingpolicy.Policy, error)
	ChangeSchedulingPolicy(context.Context, schedulingpolicy.Change) (schedulingpolicy.Receipt, error)
}

// schedulingPolicyEntry 在读取正文或配置之前检查浏览器当前权限，机器身份没有此入口。
func (s *Server) schedulingPolicyEntry(w http.ResponseWriter, r *http.Request, principal identity.Principal) bool {
	if r.URL.Path != "/api/v2/settings/scheduling" {
		return false
	}
	return s.servePlatformSetting(w, r, principal, platformSettingHTTP{
		available:              s.schedulingPolicy != nil,
		readScope:              identity.ScopeSchedulingPolicyRead,
		writeScope:             identity.ScopeSchedulingPolicyWrite,
		unavailable:            schedulingpolicy.ErrUnavailable,
		invalid:                schedulingpolicy.ErrInvalid,
		mapError:               schedulingHTTPError,
		missingRevisionMessage: "需要当前平台调度策略版本。",
	},
		func(r *http.Request, scope identity.Scope) {
			ctx := r.Context()
			policy, err := s.schedulingPolicy.ReadAuthorizedSchedulingPolicy(ctx, principal.ID)
			if !s.allowPlatformSettingRead(w, r, principal, scope, err, schedulingHTTPError) {
				return
			}
			// 全局任务权限与系统管理权限独立，读取期间撤权后不得继续返回全平台数量。
			if policy.Usage.Visibility == "AVAILABLE" && identity.Can(ctx, s.authorizer, principal, identity.ScopeTaskReadAll, "*") != nil {
				policy.Usage.Visibility = "RESTRICTED"
				policy.Usage.HeldExecutions = nil
				policy.Usage.RunningExecutions = nil
			}
			writePlatformSettingRead(w, policy.Revision, policy)
		},
		func(r *http.Request, revision int64) (any, error) {
			var body struct {
				Maximum   *int    `json:"maxConcurrentExecutions"`
				Reason    *string `json:"reason"`
				Confirmed *bool   `json:"confirmed"`
			}
			decoder := platformSettingDecoder(w, r)
			if decoder.Decode(&body) != nil || body.Maximum == nil || body.Reason == nil || body.Confirmed == nil {
				return nil, schedulingpolicy.ErrInvalid
			}
			var extra any
			if decoder.Decode(&extra) != io.EOF {
				return nil, schedulingpolicy.ErrInvalid
			}
			return s.schedulingPolicy.ChangeSchedulingPolicy(r.Context(), schedulingpolicy.Change{ActorID: principal.ID, ExpectedRevision: revision, MaxConcurrentExecutions: *body.Maximum, Reason: *body.Reason, Confirmed: *body.Confirmed, IdempotencyKey: r.Header.Get("Idempotency-Key"), RequestID: requestID(w), At: time.Now().UTC()})
		},
	)
}

func schedulingHTTPError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, schedulingpolicy.ErrDenied):
		notFound(w, r)
	case errors.Is(err, schedulingpolicy.ErrRevision):
		writeError(w, 412, "REVISION_CONFLICT", "平台调度策略已变化，请重新读取后核对。", false)
	case errors.Is(err, schedulingpolicy.ErrIdempotency):
		writeError(w, 409, "IDEMPOTENCY_CONFLICT", "请求标识已用于不同变更。", false)
	case errors.Is(err, schedulingpolicy.ErrConfirmation):
		writeError(w, 422, "SCHEDULING_POLICY_CONFIRMATION_REQUIRED", "首次设置或降低并发上限将约束后续领取，请核对并确认。", false)
	case errors.Is(err, schedulingpolicy.ErrInvalid):
		writeError(w, 400, "SCHEDULING_POLICY_FIELDS_INVALID", "并发上限须为 1–1024 的整数，原因须为 1–200 字且不含秘密。", false)
	default:
		writeDependencyError(w, 503, "SCHEDULING_POLICY_UNAVAILABLE", "平台调度策略暂不可用，未确认变更成功。", true, err)
	}
}
