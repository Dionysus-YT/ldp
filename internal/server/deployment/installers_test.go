package deployment

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallerDistribution(t *testing.T) {
	fixture := newAgentPackageFixture(t)
	dir := filepath.Join(fixture.root, "installers")
	const oracle = "jdk-8u511-linux-x64.tar.gz"
	const tool = "ob-loader-dumper-4.3.5-RELEASE.zip"
	const payload = "synthetic-package"
	// 仅为本用例缩小包体，保留生产清单的文件名和严格大小校验。
	spec := installerFiles[oracle]
	if spec.Size <= 0 {
		t.Fatal("Oracle JDK 未配置文件大小")
	}
	t.Cleanup(func() { installerFiles[oracle] = spec })
	installerFiles[oracle] = struct{ Size int64 }{Size: int64(len(payload))}
	request := func(method, name string, login bool, part string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, fixture.settings.PublicURL+"/downloads/"+name, nil)
		if login {
			r.AddCookie(fixture.cookie)
		}
		if part != "" {
			r.Header.Set("Range", part)
		}
		w := httptest.NewRecorder()
		fixture.handler.ServeHTTP(w, r)
		return w
	}
	if w := request("GET", "index.json", true, ""); w.Code != 200 || strings.TrimSpace(w.Body.String()) != "[]" {
		t.Fatal("缺包时清单应为空")
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{oracle: payload, tool: "truncated", "private.txt": "not-downloadable", "jdk-8u511-windows-x64.zip": ""} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if w := request("GET", "index.json", true, ""); w.Code != 200 || strings.TrimSpace(w.Body.String()) != `["`+oracle+`"]` {
		t.Fatalf("清单包含未准入或不完整文件：%s", w.Body.String())
	}
	for _, name := range []string{"index.json", oracle} {
		if w := request("GET", name, false, ""); w.Code != 303 || w.Header().Get("Location") != "/login" {
			t.Fatal("未登录不得读取下载资源")
		}
		if w := request("POST", name, true, ""); w.Code != 405 {
			t.Fatal("不得接受写操作")
		}
	}
	for _, name := range []string{"", "private.txt", "../web/index.html", "nested/" + oracle, tool, "jdk-8u511-windows-x64.zip", "jdk-8u511-linux-aarch64.tar.gz"} {
		if w := request("GET", name, true, ""); w.Code != 404 {
			t.Fatalf("不应提供 %s: %d", name, w.Code)
		}
	}
	if w := request("GET", oracle, true, ""); w.Code != 200 || w.Body.String() != payload || w.Header().Get("Content-Disposition") != `attachment; filename="`+oracle+`"` {
		t.Fatal("未按原文件名交付完整安装包")
	}
	if w := request("HEAD", oracle, true, ""); w.Code != 200 || w.Body.Len() != 0 || w.Header().Get("Content-Length") != "17" {
		t.Fatal("安装包 HEAD 响应错误")
	}
	if w := request("GET", oracle, true, "bytes=0-3"); w.Code != 206 || w.Body.String() != "synt" {
		t.Fatal("分段下载失败")
	}
}
