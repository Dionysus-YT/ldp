package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"ldp/internal/server/identity"
	"ldp/internal/server/schedulingpolicy"
)

// SchedulingTimingStore 分离时间策略授权事务与服务端内部实际阈值读取。
type SchedulingTimingStore interface {
	ReadAuthorizedSchedulingTiming(context.Context, string, time.Duration) (schedulingpolicy.TimingPolicy, error)
	ChangeSchedulingTiming(context.Context, schedulingpolicy.TimingChange) (schedulingpolicy.Receipt, error)
	ReadCurrentSchedulingTiming(context.Context, time.Duration) (schedulingpolicy.TimingPolicy, error)
}

func (s *Server) schedulingTimingEntry(w http.ResponseWriter, r *http.Request, principal identity.Principal) bool {
	if r.URL.Path != "/api/v2/settings/scheduling/timing" {
		return false
	}
	return s.servePlatformSetting(w, r, principal, platformSettingHTTP{
		available:              s.schedulingTiming != nil,
		readScope:              identity.ScopeSchedulingPolicyRead,
		writeScope:             identity.ScopeSchedulingPolicyWrite,
		unavailable:            schedulingpolicy.ErrUnavailable,
		invalid:                schedulingpolicy.ErrInvalid,
		mapError:               schedulingTimingHTTPError,
		missingRevisionMessage: "需要当前调度时间策略版本。",
	},
		func(r *http.Request, scope identity.Scope) {
			ctx := r.Context()
			policy, err := s.schedulingTiming.ReadAuthorizedSchedulingTiming(ctx, principal.ID, s.heartbeatTTL)
			if !s.allowPlatformSettingRead(w, r, principal, scope, err, schedulingTimingHTTPError) {
				return
			}
			writePlatformSettingRead(w, policy.Revision, policy)
		},
		func(r *http.Request, revision int64) (any, error) {
			// RawMessage 区分缺失字段与明确 null；空覆盖必须是用户看到的真实未配置状态。
			var body struct {
				Reconciliation json.RawMessage `json:"reconciliationTimeoutSeconds"`
				Heartbeat      *int            `json:"heartbeatTimeoutSeconds"`
				Startup        json.RawMessage `json:"startupTimeoutSeconds"`
				Polling        json.RawMessage `json:"pollingIntervalSeconds"`
				Reason         *string         `json:"reason"`
				Confirmed      *bool           `json:"confirmed"`
			}
			decoder := platformSettingDecoder(w, r)
			if decoder.Decode(&body) != nil || body.Heartbeat == nil || len(body.Startup) == 0 || len(body.Polling) == 0 || body.Reason == nil || body.Confirmed == nil {
				return nil, schedulingpolicy.ErrInvalid
			}
			var extra any
			var startup, polling, reconciliation *int
			if len(body.Reconciliation) > 0 && (json.Unmarshal(body.Reconciliation, &reconciliation) != nil || reconciliation == nil || *reconciliation < 1 || *reconciliation > 31536000) {
				return nil, schedulingpolicy.ErrInvalid
			}
			if decoder.Decode(&extra) != io.EOF || json.Unmarshal(body.Startup, &startup) != nil || json.Unmarshal(body.Polling, &polling) != nil {
				return nil, schedulingpolicy.ErrInvalid
			}
			return s.schedulingTiming.ChangeSchedulingTiming(r.Context(), schedulingpolicy.TimingChange{ReconciliationTimeoutSeconds: reconciliation, ActorID: principal.ID, ExpectedRevision: revision, BaselineHeartbeatTimeout: s.heartbeatTTL, HeartbeatTimeoutSeconds: *body.Heartbeat, StartupTimeoutSeconds: startup, PollingIntervalSeconds: polling, Reason: *body.Reason, Confirmed: *body.Confirmed, IdempotencyKey: r.Header.Get("Idempotency-Key"), RequestID: requestID(w), At: time.Now().UTC()})
		},
	)
}

func schedulingTimingHTTPError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, schedulingpolicy.ErrDenied):
		notFound(w, r)
	case errors.Is(err, schedulingpolicy.ErrInvalid):
		writeError(w, 400, "SCHEDULING_TIMING_FIELDS_INVALID", "请核对时间范围及原因；不允许清空已配置的启动或检查间隔。", false)
	case errors.Is(err, schedulingpolicy.ErrConfirmation):
		writeError(w, 422, "SCHEDULING_TIMING_CONFIRMATION_REQUIRED", "请确认缩短超时或改变检查间隔的影响。", false)
	case errors.Is(err, schedulingpolicy.ErrRevision):
		writeError(w, 412, "REVISION_CONFLICT", "调度时间策略已变化，请重新读取后核对。", false)
	case errors.Is(err, schedulingpolicy.ErrIdempotency):
		writeError(w, 409, "IDEMPOTENCY_CONFLICT", "请求标识已用于不同变更。", false)
	default:
		writeDependencyError(w, 503, "SCHEDULING_TIMING_UNAVAILABLE", "调度时间策略暂不可用，未确认变更成功。", true, err)
	}
}

// currentHeartbeatTimeout 对现役存储读取失败关闭；未装配时间设置的隔离依赖保留原启动阈值。
func (s *Server) currentHeartbeatTimeout(ctx context.Context) (time.Duration, error) {
	if s.schedulingTiming == nil {
		return s.heartbeatTTL, nil
	}
	policy, err := s.schedulingTiming.ReadCurrentSchedulingTiming(ctx, s.heartbeatTTL)
	if err != nil {
		return 0, err
	}
	return time.Duration(policy.HeartbeatTimeoutSeconds) * time.Second, nil
}

func (s *Server) heartbeatTimeoutForRequest(w http.ResponseWriter, r *http.Request) (time.Duration, bool) {
	ttl, err := s.currentHeartbeatTimeout(r.Context())
	if err != nil {
		schedulingTimingHTTPError(w, r, err)
		return 0, false
	}
	return ttl, true
}
