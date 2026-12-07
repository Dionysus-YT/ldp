package deployment

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func Test生产资源只缓存内容哈希文件并按请求压缩(t *testing.T) {
	directory := t.TempDir()
	if err := os.Mkdir(filepath.Join(directory, "assets"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "index.html"), []byte("local-mvp-csrf-v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	body := strings.Repeat("/* synthetic */\n", 1024)
	for _, name := range []string{"app-ABCd1234.js", "plain.js"} {
		if err := os.WriteFile(filepath.Join(directory, "assets", name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	browser, err := NewBrowser(testSettings(t))
	if err != nil {
		t.Fatal(err)
	}
	handler, err := browser.Handler(http.NotFoundHandler(), directory, directory, directory)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, accepts string
		cached, gzip  bool
	}{
		{"app-ABCd1234.js", "gzip, br", true, true},
		{"app-ABCd1234.js", "*;q=1, gzip;q=0", true, false},
		{"plain.js", "gzip", false, false},
	} {
		request := httptest.NewRequest(http.MethodGet, "/assets/"+tc.name, nil)
		request.Header.Set("Accept-Encoding", tc.accepts)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		cached := strings.Contains(response.Header().Get("Cache-Control"), "immutable")
		compressed := response.Header().Get("Content-Encoding") == "gzip"
		if response.Code != 200 || cached != tc.cached || compressed != tc.gzip ||
			(tc.cached && response.Header().Get("Vary") != "Accept-Encoding") ||
			(!tc.cached && response.Header().Get("Cache-Control") != "no-store") {
			t.Fatalf("资源响应头错误：%s %s %d %v", tc.name, tc.accepts, response.Code, response.Header())
		}
		var reader io.Reader = response.Body
		if compressed {
			gz, err := gzip.NewReader(reader)
			if err != nil {
				t.Fatal(err)
			}
			defer gz.Close()
			reader = gz
		}
		content, err := io.ReadAll(reader)
		if err != nil || string(content) != body {
			t.Fatalf("传输改变了资源字节，长度=%d err=%v", len(content), err)
		}
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/login", nil))
	if response.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("登录页面进入静态资源缓存")
	}
}
