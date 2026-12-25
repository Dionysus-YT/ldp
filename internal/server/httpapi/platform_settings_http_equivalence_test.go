package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"ldp/internal/buildinfo"
	"ldp/internal/logretention"
	"ldp/internal/server/identity"
	"ldp/internal/server/schedulingpolicy"
)

const settingsMatrixRequestID = "00000000-0000-4000-8000-000000000008"

func TestPlatformSettingsHTTPMatrix(t *testing.T) {
	for _, setting := range []struct {
		name, path, body, invalid, unavailable string
		read, write                            identity.Scope
	}{
		{"concurrency", "/api/v2/settings/scheduling", `{"maxConcurrentExecutions":8,"reason":"合成原因","confirmed":true}`, "SCHEDULING_POLICY_FIELDS_INVALID", "SCHEDULING_POLICY_UNAVAILABLE", identity.ScopeSchedulingPolicyRead, identity.ScopeSchedulingPolicyWrite},
		{"timing", "/api/v2/settings/scheduling/timing", `{"heartbeatTimeoutSeconds":150,"startupTimeoutSeconds":null,"pollingIntervalSeconds":null,"reason":"合成原因","confirmed":false}`, "SCHEDULING_TIMING_FIELDS_INVALID", "SCHEDULING_TIMING_UNAVAILABLE", identity.ScopeSchedulingPolicyRead, identity.ScopeSchedulingPolicyWrite},
		{"candidate", "/api/v2/settings/scheduling/candidates", `{"order":"ONLINE_FIRST","reason":"合成原因","confirmed":true}`, "CANDIDATE_ORDER_FIELDS_INVALID", "CANDIDATE_ORDER_UNAVAILABLE", identity.ScopeSchedulingPolicyRead, identity.ScopeSchedulingPolicyWrite},
		{"retention", "/api/v2/settings/log-retention", `{"retentionDays":45,"reason":"合成原因","confirmed":true}`, "LOG_RETENTION_FIELDS_INVALID", "LOG_RETENTION_UNAVAILABLE", identity.ScopeLogRetentionRead, identity.ScopeLogRetentionWrite},
	} {
		t.Run(setting.name, func(t *testing.T) {
			readAuth, writeAuth := string(setting.read)+":platform", string(setting.write)+":platform"
			read, change := "read:"+setting.name, "change:"+setting.name
			readEvents := []string{readAuth, read, readAuth}
			if setting.name == "concurrency" {
				readEvents = append(readEvents, string(identity.ScopeTaskReadAll)+":*")
			}
			type requestCase struct {
				name, method, suffix, revision, body string
				status                               int
				code, etag                           string
				calls                                []string
			}
			cases := []requestCase{
				{"get", "GET", "", "", "", 200, "", `"rev-1"`, readEvents},
				{"patch", "PATCH", "", `"rev-1"`, setting.body, 200, "", "", []string{writeAuth, "csrf", "body", change}},
				{"path-fallback", "GET", "/", "", "", 404, "NOT_FOUND", "", nil},
				{"missing-repository", "PATCH", "?unexpected=1", "", "{", 503, setting.unavailable, "", nil},
				{"missing-authorizer", "GET", "?unexpected=1", "", "", 503, setting.unavailable, "", nil},
				{"denied-first", "PATCH", "?unexpected=1", "", "{", 404, "NOT_FOUND", "", []string{writeAuth}},
				{"revoked-after-read", "GET", "", "", "", 404, "NOT_FOUND", "", []string{readAuth, read, readAuth}},
				{"canceled-after-read", "GET", "", "", "", 503, setting.unavailable, "", []string{readAuth, read}},
				{"method", "POST", "", "", "{", 404, "NOT_FOUND", "", []string{readAuth}},
				{"query-before-method", "POST", "?unexpected=1", "", "{", 400, setting.invalid, "", []string{readAuth}},
				{"missing-csrf", "PATCH", "", "", "{", 503, setting.unavailable, "", []string{writeAuth}},
				{"csrf-before-revision", "PATCH", "", "", "{", 401, "CSRF_VALIDATION_FAILED", "", []string{writeAuth, "csrf"}},
				{"revision-before-body", "PATCH", "", `W/"rev-1"`, "{", 412, "REVISION_REQUIRED", "", []string{writeAuth, "csrf"}},
				{"trailing-json", "PATCH", "", `"rev-1"`, setting.body + ` {}`, 400, setting.invalid, "", []string{writeAuth, "csrf", "body"}},
				{"unknown-field", "PATCH", "", `"rev-1"`, `{"unknown":1,` + setting.body[1:], 400, setting.invalid, "", []string{writeAuth, "csrf", "body"}},
				{"idempotency-conflict", "PATCH", "", `"rev-1"`, setting.body, 409, "IDEMPOTENCY_CONFLICT", "", []string{writeAuth, "csrf", "body", change}},
			}
			switch setting.name {
			case "concurrency":
				cases = append(cases, requestCase{"global-count-denied", "GET", "", "", "", 200, "", `"rev-1"`, readEvents})
			case "timing":
				cases = append(cases, requestCase{"missing-nullable-field", "PATCH", "", `"rev-1"`, strings.Replace(setting.body, `"startupTimeoutSeconds":null,`, "", 1), 400, setting.invalid, "", []string{writeAuth, "csrf", "body"}})
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					fixture := &settingsMatrixFixture{t: t, mode: tc.name, cancel: cancel}
					deps := Dependencies{
						Identity: permissionProvider{"subject-1"}, Authorizer: fixture, CSRF: fixture,
						HeartbeatTTL:       150 * time.Second,
						RequestIDGenerator: func() (string, error) { return settingsMatrixRequestID, nil },
					}
					if tc.name != "missing-repository" {
						deps.SchedulingPolicy, deps.SchedulingTiming, deps.SchedulingCandidates = fixture, fixture, fixture
						retention, err := logretention.New(fixture, 0)
						if err != nil {
							t.Fatal(err)
						}
						deps.LogRetention = retention
					}
					if tc.name == "missing-authorizer" {
						deps.Authorizer = nil
					}
					if tc.name == "missing-csrf" {
						deps.CSRF = nil
					}
					body := &settingsMatrixBody{Reader: strings.NewReader(tc.body), fixture: fixture}
					req := httptest.NewRequestWithContext(ctx, tc.method, setting.path+tc.suffix, body)
					req.Header.Set("If-Match", tc.revision)
					req.Header.Set("Idempotency-Key", "  synthetic-matrix  ")
					response := httptest.NewRecorder()
					NewHandlerWithDependencies(buildinfo.Info{}, deps).ServeHTTP(response, req)
					if response.Code != tc.status || response.Header().Get("ETag") != tc.etag || !reflect.DeepEqual(fixture.calls, tc.calls) {
						t.Fatalf("status=%d headers=%v calls=%v want calls=%v body=%s", response.Code, response.Header(), fixture.calls, tc.calls, response.Body)
					}
					if tc.name != "path-fallback" && response.Header().Get("Cache-Control") != "no-store" {
						t.Fatalf("Cache-Control=%q", response.Header().Get("Cache-Control"))
					}
					if tc.code != "" && !strings.Contains(response.Body.String(), `"code":"`+tc.code+`"`) {
						t.Fatalf("body=%s want code=%s", response.Body, tc.code)
					}
					if tc.name == "global-count-denied" {
						for _, field := range []string{`"heldExecutions":null`, `"runningExecutions":null`, `"visibility":"RESTRICTED"`} {
							if !strings.Contains(response.Body.String(), field) {
								t.Fatalf("body=%s missing %s", response.Body, field)
							}
						}
					}
					if tc.name == "patch" && !strings.Contains(response.Body.String(), `"revision":2`) {
						t.Fatalf("body=%s", response.Body)
					}
					if setting.name == "timing" && tc.name == "patch" {
						change := fixture.change.(schedulingpolicy.TimingChange)
						if change.StartupTimeoutSeconds != nil || change.PollingIntervalSeconds != nil || change.BaselineHeartbeatTimeout != 150*time.Second {
							t.Fatalf("timing change=%+v", change)
						}
					}
					observation, err := json.Marshal(struct {
						Status int
						Header http.Header
						Body   string
						Calls  []string
						Change any
					}{response.Code, response.Header(), response.Body.String(), fixture.calls, fixture.change})
					if err != nil {
						t.Fatal(err)
					}
					t.Logf("HTTP_MATRIX %s", observation)
				})
			}
		})
	}
}

type settingsMatrixFixture struct {
	t      *testing.T
	mode   string
	cancel context.CancelFunc
	calls  []string
	read   bool
	change any
}

func (f *settingsMatrixFixture) Authorize(ctx context.Context, p identity.Principal, scope identity.Scope, object string) error {
	f.calls = append(f.calls, string(scope)+":"+object)
	if p.ID != "subject-1" || p.Type != identity.BrowserPrincipal {
		f.t.Fatalf("principal=%+v", p)
	}
	if f.read {
		f.checkDeadline(ctx)
	} else if _, ok := ctx.Deadline(); ok {
		f.t.Fatal("首次授权已受设置请求超时限制")
	}
	if f.mode == "denied-first" || f.mode == "revoked-after-read" && f.read || f.mode == "global-count-denied" && scope == identity.ScopeTaskReadAll {
		return identity.ErrDenied
	}
	return nil
}

func (f *settingsMatrixFixture) ValidateCSRF(r *http.Request) error {
	f.calls = append(f.calls, "csrf")
	f.checkDeadline(r.Context())
	if f.mode == "csrf-before-revision" {
		return identity.ErrDenied
	}
	return nil
}

func (f *settingsMatrixFixture) checkDeadline(ctx context.Context) {
	f.t.Helper()
	deadline, ok := ctx.Deadline()
	if remaining := time.Until(deadline); !ok || remaining <= 0 || remaining > 10*time.Second {
		f.t.Fatalf("设置请求期限=%v 有期限=%t", remaining, ok)
	}
}

func (f *settingsMatrixFixture) recordRead(ctx context.Context, setting, actor string) {
	f.t.Helper()
	f.checkDeadline(ctx)
	if actor != "subject-1" {
		f.t.Fatalf("读取者=%q", actor)
	}
	f.calls = append(f.calls, "read:"+setting)
	f.read = true
	if f.mode == "canceled-after-read" {
		f.cancel()
	}
}

func (f *settingsMatrixFixture) recordChange(ctx context.Context, setting, actor, key, requestID string, revision int64, at time.Time, change any) {
	f.t.Helper()
	f.checkDeadline(ctx)
	if actor != "subject-1" || key != "  synthetic-matrix  " || requestID != settingsMatrixRequestID || revision != 1 || at.IsZero() || at.Location() != time.UTC {
		f.t.Fatalf("写入元数据=%q %q %q %d %s", actor, key, requestID, revision, at)
	}
	f.calls = append(f.calls, "change:"+setting)
	f.change = change
}

func (f *settingsMatrixFixture) ReadAuthorizedSchedulingPolicy(ctx context.Context, actor string) (schedulingpolicy.Policy, error) {
	f.recordRead(ctx, "concurrency", actor)
	held, running := 3, 2
	return schedulingpolicy.Policy{Revision: 1, Source: "UNCONFIGURED", ApplicationMode: "NEXT_CLAIM", Usage: schedulingpolicy.Usage{
		Visibility: "AVAILABLE", HeldExecutions: &held, RunningExecutions: &running, ObservedAt: time.Unix(100, 0).UTC(),
	}}, nil
}

func (f *settingsMatrixFixture) ReadAuthorizedSchedulingTiming(ctx context.Context, actor string, baseline time.Duration) (schedulingpolicy.TimingPolicy, error) {
	f.recordRead(ctx, "timing", actor)
	return schedulingpolicy.ResolveTiming(schedulingpolicy.TimingOverrides{Revision: 1}, baseline)
}

func (*settingsMatrixFixture) ReadCurrentSchedulingTiming(context.Context, time.Duration) (schedulingpolicy.TimingPolicy, error) {
	panic("设置入口应使用授权读取")
}

func (f *settingsMatrixFixture) ReadAuthorizedCandidatePolicy(ctx context.Context, actor string) (schedulingpolicy.CandidatePolicy, error) {
	f.recordRead(ctx, "candidate", actor)
	return candidateHTTPPolicy(), nil
}

func (*settingsMatrixFixture) ReadCurrentCandidatePolicy(context.Context) (schedulingpolicy.CandidatePolicy, error) {
	panic("设置入口应使用授权读取")
}

func (f *settingsMatrixFixture) ReadAuthorizedLogRetention(ctx context.Context, actor string) (logretention.Record, error) {
	f.recordRead(ctx, "retention", actor)
	return logretention.Record{Revision: 1}, nil
}

func (*settingsMatrixFixture) ReadCurrentLogRetention(context.Context) (logretention.Record, error) {
	panic("设置入口应使用授权读取")
}

func (f *settingsMatrixFixture) ChangeSchedulingPolicy(ctx context.Context, change schedulingpolicy.Change) (schedulingpolicy.Receipt, error) {
	at := change.At
	change.At = time.Time{}
	f.recordChange(ctx, "concurrency", change.ActorID, change.IdempotencyKey, change.RequestID, change.ExpectedRevision, at, change)
	return f.schedulingReceipt()
}

func (f *settingsMatrixFixture) ChangeSchedulingTiming(ctx context.Context, change schedulingpolicy.TimingChange) (schedulingpolicy.Receipt, error) {
	at := change.At
	change.At = time.Time{}
	f.recordChange(ctx, "timing", change.ActorID, change.IdempotencyKey, change.RequestID, change.ExpectedRevision, at, change)
	return f.schedulingReceipt()
}

func (f *settingsMatrixFixture) ChangeCandidatePolicy(ctx context.Context, change schedulingpolicy.CandidateChange) (schedulingpolicy.Receipt, error) {
	at := change.At
	change.At = time.Time{}
	f.recordChange(ctx, "candidate", change.ActorID, change.IdempotencyKey, change.RequestID, change.ExpectedRevision, at, change)
	return f.schedulingReceipt()
}

func (f *settingsMatrixFixture) schedulingReceipt() (schedulingpolicy.Receipt, error) {
	if f.mode == "idempotency-conflict" {
		return schedulingpolicy.Receipt{}, schedulingpolicy.ErrIdempotency
	}
	return schedulingpolicy.Receipt{Revision: 2, Changed: true}, nil
}

func (f *settingsMatrixFixture) ChangeLogRetention(ctx context.Context, change logretention.Change, deploymentDays int) (logretention.Receipt, error) {
	if deploymentDays != 0 {
		f.t.Fatalf("非预期部署期限=%d", deploymentDays)
	}
	at := change.At
	change.At = time.Time{}
	f.recordChange(ctx, "retention", change.ActorID, change.IdempotencyKey, change.RequestID, change.ExpectedRevision, at, change)
	if f.mode == "idempotency-conflict" {
		return logretention.Receipt{}, logretention.ErrIdempotency
	}
	return logretention.Receipt{Revision: 2, Changed: true}, nil
}

type settingsMatrixBody struct {
	*strings.Reader
	fixture *settingsMatrixFixture
	read    bool
}

func (b *settingsMatrixBody) Read(p []byte) (int, error) {
	if !b.read {
		b.fixture.calls = append(b.fixture.calls, "body")
		b.read = true
	}
	return b.Reader.Read(p)
}
