package controlplane

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ob-data-orch/internal/buildinfo"
	"ob-data-orch/internal/servicelog"
	"ob-data-orch/internal/store"
)

func Test请求日志只记录路由模板和安全字段(t *testing.T) {
	var log bytes.Buffer
	logger := servicelog.New(&log, buildinfo.ServerName, slog.LevelInfo)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/test/{id}", func(w http.ResponseWriter, _ *http.Request) {
		writeDependencyError(w, http.StatusServiceUnavailable, "FIXTURE_UNAVAILABLE", "固定依赖未能读取", true, errors.New("synthetic-dependency-detail"))
	})
	id := "70000000-0000-4000-8000-000000000001"
	handler := withRequestID(func() (string, error) { return id, nil }, logger, mux)
	request := httptest.NewRequest(http.MethodPost, "/api/v1/test/synthetic-resource?token=synthetic-query", strings.NewReader("synthetic-body"))
	request.Header.Set("Authorization", "Bearer synthetic-header")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), id) {
		t.Fatal("日志装饰改变了响应状态或请求标识")
	}
	for _, field := range []string{"ERROR [ldp_server/http]", "event=http.request_failed", "request_id=" + id,
		"route=/api/v1/test/{id}", "status_code=503", "error_code=FIXTURE_UNAVAILABLE", "cause_code=UNCLASSIFIED", "retryable=true", "固定依赖未能读取"} {
		if !strings.Contains(log.String(), field) {
			t.Fatalf("请求日志缺少字段 %s", field)
		}
	}
	if strings.Contains(log.String(), "synthetic-") {
		t.Fatal("请求日志包含原始地址、请求材料或内部错误原文")
	}
}

func TestHTTP拒绝和SQLite故障保留不同分类(t *testing.T) {
	path := filepath.Join(t.TempDir(), "synthetic-sqlite-file.db")
	if err := os.WriteFile(path, bytes.Repeat([]byte("synthetic-not-a-database"), 300), 0600); err != nil {
		t.Fatal(err)
	}
	_, sqliteErr := store.Open(context.Background(), path)
	if sqliteErr == nil {
		t.Fatal("损坏数据库夹具应无法打开")
	}
	database, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	_, unmappedSQLiteErr := database.Exec("SELECT * FROM synthetic_private_table")
	if unmappedSQLiteErr == nil {
		t.Fatal("读取夹具中不存在的表应失败")
	}
	for _, test := range []struct {
		name   string
		status int
		serve  http.HandlerFunc
		want   []string
	}{
		{"参数拒绝", http.StatusBadRequest, func(w http.ResponseWriter, _ *http.Request) {
			writeError(w, http.StatusBadRequest, "CURSOR_INVALID", "日志游标无效", false)
		}, []string{"DEBUG", "http.request_rejected", "日志游标无效", "error_code=CURSOR_INVALID"}},
		{"SQLite文件损坏", http.StatusServiceUnavailable, func(w http.ResponseWriter, _ *http.Request) {
			writeDependencyError(w, http.StatusServiceUnavailable, "LOG_QUERY_UNAVAILABLE", "任务日志未能读取", true, sqliteErr)
		}, []string{"ERROR", "http.request_failed", "数据文件不是有效的 SQLite 数据库", "cause_code=SQLITE_INVALID_FILE", "sqlite_result_code=26"}},
		{"SQLite未分类结果", http.StatusServiceUnavailable, func(w http.ResponseWriter, _ *http.Request) {
			writeDependencyError(w, http.StatusServiceUnavailable, "LOG_QUERY_UNAVAILABLE", "任务日志未能读取", true, unmappedSQLiteErr)
		}, []string{"error_code=LOG_QUERY_UNAVAILABLE", "cause_code=UNCLASSIFIED", "sqlite_result_code=1"}},
		{"处理器只返回状态", http.StatusInternalServerError, func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "synthetic-private-detail", http.StatusInternalServerError)
		}, []string{"error_code=HTTP_STATUS_500", "cause_code=UNCLASSIFIED", "status_code=500"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var log bytes.Buffer
			handler := withRequestID(func() (string, error) { return "70000000-0000-4000-8000-000000000001", nil },
				servicelog.New(&log, buildinfo.ServerName, slog.LevelDebug), test.serve)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/synthetic-hidden-path", nil))
			if response.Code != test.status || strings.Contains(response.Body.String(), "SQLite") {
				t.Fatal("日志诊断改变了既有公开响应")
			}
			for _, part := range test.want {
				if !strings.Contains(log.String(), part) {
					t.Fatalf("缺少诊断 %q\n%s", part, log.String())
				}
			}
			if strings.Contains(log.String(), "synthetic-") || strings.Contains(log.String(), "synthetic_private_table") {
				t.Fatal("日志泄漏了数据库或请求路径")
			}
			if !strings.Contains(strings.Join(test.want, " "), "cause_code=UNCLASSIFIED") && strings.Contains(log.String(), "cause_code=UNCLASSIFIED") {
				t.Fatal("已知原因被标为未分类")
			}
		})
	}
}

func TestHTTP处理器异常保留请求标识并关闭连接(t *testing.T) {
	var log bytes.Buffer
	id := "70000000-0000-4000-8000-000000000001"
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/tasks/{id}", func(http.ResponseWriter, *http.Request) {
		panic("synthetic-private-panic")
	})
	handler := withRequestID(func() (string, error) { return id, nil }, servicelog.New(&log, buildinfo.ServerName, slog.LevelInfo), mux)
	defer func() {
		if recover() != http.ErrAbortHandler {
			t.Fatal("处理器异常应交给 net/http 中止连接")
		}
		if line := log.String(); !strings.Contains(line, "error_code=HTTP_HANDLER_PANIC") ||
			!strings.Contains(line, "request_id="+id) || !strings.Contains(line, "route=/api/v1/tasks/{id}") ||
			strings.Contains(line, "synthetic-") {
			t.Fatal("HTTP 异常缺少可关联的安全诊断")
		}
	}()
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/v1/tasks/synthetic-private-id", nil))
}

func Test机器请求解析区分超限缺失与字段类型错误(t *testing.T) {
	for _, test := range []struct{ name, body, code string }{
		{"空正文", "", "HTTP_JSON_BODY_EMPTY"},
		{"字段类型", "{\"number\":\"synthetic-value\"}", "HTTP_JSON_FIELD_TYPE_INVALID"},
		{"超限", strings.Repeat(" ", 129), "HTTP_JSON_BODY_TOO_LARGE"},
		{"附加对象", "{} {}", "HTTP_JSON_TRAILING_CONTENT"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var output bytes.Buffer
			handler := withRequestID(func() (string, error) { return "70000000-0000-4000-8000-000000000001", nil },
				servicelog.New(&output, buildinfo.ServerName, slog.LevelDebug), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var payload struct{ Number int }
					if decodeAgentJSONLimited(w, r, &payload, 128) {
						t.Error("无效请求通过")
					}
				}))
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/agent/v1/fixture", strings.NewReader(test.body)))
			if response.Code != http.StatusBadRequest || !strings.Contains(output.String(), "cause_code="+test.code) ||
				strings.Contains(output.String(), "synthetic-value") || strings.Contains(response.Body.String(), test.code) {
				t.Fatalf("JSON 诊断或公开响应不符\n%s", output.String())
			}
		})
	}
}
