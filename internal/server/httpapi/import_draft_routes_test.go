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
	"ldp/internal/server/store"
)

type importRouteDeleteCall struct {
	id, owner, requestID string
	revision             int64
}

type normalImportRouteStore struct {
	normalImportMemoryStore
	deletions []importRouteDeleteCall
	deleteErr error
}

func (s *normalImportRouteStore) DeleteNormalImportDraft(_ context.Context, id, owner string, revision int64, requestID string, _ time.Time) error {
	s.deletions = append(s.deletions, importRouteDeleteCall{id, owner, requestID, revision})
	return s.deleteErr
}

type directLoadRouteStore struct {
	directLoadMemoryStore
	deletions []importRouteDeleteCall
	deleteErr error
}

func (s *directLoadRouteStore) DeleteDirectLoadDraft(_ context.Context, id, owner string, revision int64, requestID string, _ time.Time) error {
	s.deletions = append(s.deletions, importRouteDeleteCall{id, owner, requestID, revision})
	return s.deleteErr
}

func assertImportRouteError(t *testing.T, response *httptest.ResponseRecorder, status int, code, message string) {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("错误响应无法解码：%v", err)
	}
	id, _ := body["requestId"].(string)
	want := map[string]any{"requestId": id, "code": code, "message": message, "retryable": false, "fieldErrors": []any{}, "safeDetails": map[string]any{}}
	if response.Code != status || id == "" || !reflect.DeepEqual(body, want) {
		t.Fatalf("错误响应：got %d %s, want %d %v", response.Code, response.Body.String(), status, want)
	}
}

func Test导入草稿路由回归(t *testing.T) {
	normal := &normalImportRouteStore{deleteErr: store.ErrPrecheckInvalid}
	direct := &directLoadRouteStore{deleteErr: store.ErrPrecheckInvalid}
	normal.item = store.NormalImportDraft{ID: "normal", OwnerSubjectID: "synthetic-subject", DataSourceID: "source-allowed", NodeID: "node-1", Revision: 2, ConfigJSON: "{}"}
	direct.item = store.DirectLoadDraft{ID: "direct", OwnerSubjectID: "synthetic-subject", DataSourceID: "source-allowed", NodeID: "node-1", Revision: 2, ConfigJSON: "{}"}
	deps := Dependencies{
		Identity: browserOnlyIdentityProvider{}, Authorizer: connectionTestAuthorizer{}, DataSources: staticDataSourceReader{},
		NormalImportDrafts: normal, DirectLoadDrafts: direct, CSRF: allowedCSRF{},
	}
	handler := NewHandlerWithDependencies(buildinfo.Info{Version: "test"}, deps)
	deps.CSRF = deniedCSRF{}
	csrfDenied := NewHandlerWithDependencies(buildinfo.Info{Version: "test"}, deps)
	deps.NormalImportDrafts, deps.DirectLoadDrafts = nil, nil
	unavailable := NewHandlerWithDependencies(buildinfo.Info{Version: "test"}, deps)

	send := func(h http.Handler, method, path, revision, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader("{"))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("If-Match", revision)
		req.Header.Set("Idempotency-Key", key)
		res := httptest.NewRecorder()
		h.ServeHTTP(res, req)
		return res
	}
	const missing = "请求的资源不存在"
	for _, flow := range []struct {
		name, id, unavailableCode, unavailableMessage string
		deletions                                     *[]importRouteDeleteCall
		deleteErr                                     *error
	}{
		{"normal-import", "normal", "NORMAL_IMPORT_UNAVAILABLE", "普通导入服务暂时不可用", &normal.deletions, &normal.deleteErr},
		{"direct-load", "direct", "DIRECT_LOAD_UNAVAILABLE", "旁路导入服务暂时不可用", &direct.deletions, &direct.deleteErr},
	} {
		t.Run(flow.name, func(t *testing.T) {
			base := "/api/v2/task-drafts/" + flow.name
			prechecks := "/api/v2/" + flow.name + "-prechecks"
			item := base + "/" + flow.id
			t.Run("有效列表和详情", func(t *testing.T) {
				list := send(handler, "GET", base, "", "")
				var result struct {
					Items            []struct{ ID string }
					ExecutionEnabled bool
				}
				if list.Code != 200 || json.Unmarshal(list.Body.Bytes(), &result) != nil || len(result.Items) != 1 || result.Items[0].ID != flow.id || result.ExecutionEnabled {
					t.Fatalf("列表分派错误：%d %s", list.Code, list.Body.String())
				}
				// 原有路由允许无动作的尾随冒号。
				detail := send(handler, "GET", item+":", "", "")
				if detail.Code != 200 || detail.Header().Get("ETag") != `"rev-2"` {
					t.Fatalf("详情分派错误：%d %s", detail.Code, detail.Body.String())
				}
			})
			for _, tc := range []struct {
				name, method, path, revision, key string
				handler                           http.Handler
				status                            int
				code, message                     string
			}{
				{"相似前缀回退", "GET", base + "-other", "", "", unavailable, 404, "NOT_FOUND", missing},
				{"无斜杠预检查入口回退", "GET", prechecks, "", "", unavailable, 404, "NOT_FOUND", missing},
				{"依赖缺失先于方法和ID", "PUT", base + "/nested/id", "", "", unavailable, 503, flow.unavailableCode, flow.unavailableMessage},
				{"集合拒绝方法", "DELETE", base, "", "", handler, 404, "NOT_FOUND", missing},
				{"预检查拒绝方法", "POST", prechecks + "/synthetic", "", "", handler, 404, "NOT_FOUND", missing},
				{"预检查拒绝冒号", "GET", prechecks + "/synthetic:action", "", "", handler, 404, "NOT_FOUND", missing},
				{"草稿拒绝嵌套ID", "PATCH", base + "/nested/id", "", "", csrfDenied, 404, "NOT_FOUND", missing},
				{"草稿拒绝空ID", "GET", base + "/:submit", "", "", handler, 404, "NOT_FOUND", missing},
				{"动作拒绝方法", "GET", item + ":preview", "", "", handler, 404, "NOT_FOUND", missing},
				{"拒绝未知动作", "POST", item + ":unexpected", "", "", csrfDenied, 404, "NOT_FOUND", missing},
				{"创建幂等先于请求体", "POST", base, "", "", handler, 400, "IDEMPOTENCY_KEY_INVALID", "幂等键无效"},
				{"写入CSRF先于修订和幂等", "POST", item + ":precheck", "", "", csrfDenied, 401, "CSRF_VALIDATION_FAILED", "请求安全校验失败"},
				{"写入修订先于幂等", "POST", item + ":discover-files", `"bad"`, "", handler, 428, "REVISION_REQUIRED", "需要有效的草稿版本"},
				{"写入拒绝过长幂等键", "POST", item + ":submit", `"rev-2"`, strings.Repeat("k", 201), handler, 400, "IDEMPOTENCY_KEY_INVALID", "幂等键无效"},
				{"删除先查所属对象", "DELETE", base + "/other", "", "", csrfDenied, 404, "NOT_FOUND", missing},
				{"删除CSRF先于修订", "DELETE", item, "", "", csrfDenied, 401, "CSRF_VALIDATION_FAILED", "请求安全校验失败"},
				{"删除必须有修订", "DELETE", item, "", "", handler, 428, "REVISION_REQUIRED", "需要有效的草稿版本"},
				{"删除拒绝旧修订", "DELETE", item, `"rev-1"`, "", handler, 412, "DRAFT_REVISION_CONFLICT", "草稿已变更，请重新读取"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					response := send(tc.handler, tc.method, tc.path, tc.revision, tc.key)
					assertImportRouteError(t, response, tc.status, tc.code, tc.message)
					if len(*flow.deletions) != 0 {
						t.Fatal("失败请求调用了删除仓储")
					}
				})
			}
			t.Run("删除冲突与恢复", func(t *testing.T) {
				failed := send(handler, "DELETE", item, `"rev-2"`, "")
				assertImportRouteError(t, failed, 409, "DRAFT_DELETE_REJECTED", "草稿已有提交或活动检查，不能删除")
				*flow.deleteErr = nil
				deleted := send(handler, "DELETE", item, `"rev-2"`, "")
				if deleted.Code != 200 || strings.TrimSpace(deleted.Body.String()) != `{"deleted":true}` {
					t.Fatalf("删除恢复错误：%d %s", deleted.Code, deleted.Body.String())
				}
				calls := *flow.deletions
				if len(calls) != 2 || calls[0].requestID == calls[1].requestID {
					t.Fatalf("删除仓储请求记录错误：%v", calls)
				}
				for _, call := range calls {
					if call.id != flow.id || call.owner != "synthetic-subject" || call.revision != 2 || call.requestID == "" {
						t.Fatalf("删除仓储绑定错误：%v", call)
					}
				}
			})
		})
	}
	t.Run("旁路目录优先于导入仓储依赖", func(t *testing.T) {
		meta := "/api/v2/direct-load-parameter-metadata"
		if response := send(unavailable, "GET", meta, "", ""); response.Code != 200 || !strings.Contains(response.Body.String(), `"definitions":`) {
			t.Fatalf("目录依赖顺序错误：%d", response.Code)
		}
		assertImportRouteError(t, send(unavailable, "POST", meta, "", ""), 404, "NOT_FOUND", missing)
	})
	t.Run("无关请求继续到数据源路由", func(t *testing.T) {
		response := send(unavailable, "GET", "/api/v2/data-sources", "", "")
		if response.Code != 200 || !strings.Contains(response.Body.String(), "source-allowed") {
			t.Fatalf("后续路由被提前消费：%d %s", response.Code, response.Body.String())
		}
	})
}
