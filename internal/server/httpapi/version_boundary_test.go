package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"ldp/internal/buildinfo"
)

func Test不匹配的接口版本在认证分派前拒绝(t *testing.T) {
	h := NewHandler(buildinfo.Info{})
	for _, path := range []string{"/api/v1/tasks", "/agent/v1/executions:claim-next", "/agent/v1/enrollments:exchange", "/agent/v3/prechecks:claim-next", "/api/v3/task-drafts"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, nil))
		if w.Code != http.StatusNotFound {
			t.Errorf("%s status=%d", path, w.Code)
		}
	}
}
