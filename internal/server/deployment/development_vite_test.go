package deployment

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// TestDevelopmentViteHMR 使用真实 Vite 和临时 HTTP 服务验证源码响应及 WebSocket 转发；不启动业务工具。
func TestDevelopmentViteHMR(t *testing.T) {
	if os.Getenv("OBDO_TEST_VITE") != "1" {
		t.Skip("通过 OBDO_TEST_VITE=1 显式运行已安装前端依赖的隔离联调")
	}
	web, _ := filepath.Abs("../../../web")
	fixture, err := os.CreateTemp(web, "dev-hmr-*.js")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(fixture.Name()) })
	if err := fixture.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fixture.Name(), []byte("export const value = 'before'; if (import.meta.hot) import.meta.hot.accept();"), 0600); err != nil {
		t.Fatal(err)
	}
	upstream := startTestVite(t, web)
	server := httptest.NewUnstartedServer(nil)
	t.Cleanup(server.Close)
	settings := testSettings(t)
	settings.PublicURL = "http://" + server.Listener.Addr().String()
	b, err := NewBrowser(settings)
	if err != nil {
		t.Fatal(err)
	}
	b.sessions["synthetic-session"] = browserSession{csrf: "synthetic-csrf", expires: time.Now().Add(time.Hour)}
	handler, err := b.DevelopmentHandler(http.NotFoundHandler(), web, t.TempDir(), upstream)
	if err != nil {
		t.Fatal(err)
	}
	server.Config.Handler = handler
	server.Start()
	server.Client().Timeout = 10 * time.Second
	fetch := func(route string) string {
		r, _ := http.NewRequest("GET", server.URL+route, nil)
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "synthetic-session"})
		response, err := server.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		if response.StatusCode != 200 {
			t.Fatalf("%s: %d", route, response.StatusCode)
		}
		return string(body)
	}
	index := fetch("/")
	if !strings.Contains(index, "/@vite/client") || !strings.Contains(index, "synthetic-csrf") {
		t.Fatal("未取得 Vite 页面和会话令牌")
	}
	if !strings.Contains(fetch("/src/main.ts"), "createApp") {
		t.Fatal("未取得转换后的源码")
	}
	clientCode := fetch("/@vite/client")
	fetch("/" + filepath.Base(fixture.Name()))
	token := regexp.MustCompile(`const wsToken = "([^"]+)"`).FindStringSubmatch(clientCode)
	if len(token) != 2 {
		t.Fatal("未取得 HMR 握手令牌")
	}
	connection, err := net.DialTimeout("tcp", server.Listener.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	connection.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(connection, "GET /?token=%s HTTP/1.1\r\nHost: %s\r\nOrigin: %s\r\nCookie: %s=synthetic-session\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: c3ludGhldGljLWhhbmRzaA==\r\nSec-WebSocket-Protocol: vite-hmr\r\n\r\n", token[1], strings.TrimPrefix(server.URL, "http://"), settings.PublicURL, sessionCookie)
	reader := bufio.NewReader(connection)
	response, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != 101 {
		t.Fatalf("HMR 升级失败: %d", response.StatusCode)
	}
	// Vite 首帧必须确认为 connected，不能仅凭 HTTP 101 声称通道可用。
	frame := make([]byte, 2)
	if _, err := io.ReadFull(reader, frame); err != nil {
		t.Fatal(err)
	}
	payload := make([]byte, int(frame[1]&127))
	if _, err := io.ReadFull(reader, payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(payload), "connected") {
		t.Fatal("HMR 未确认连接")
	}
	if err := os.WriteFile(fixture.Name(), []byte("export const value = 'after'; if (import.meta.hot) import.meta.hot.accept();"), 0600); err != nil {
		t.Fatal(err)
	}
	updated := false
	for attempt := 0; attempt < 10; attempt++ {
		if _, err := io.ReadFull(reader, frame); err != nil {
			t.Fatal(err)
		}
		length := int(frame[1] & 127)
		if length == 126 {
			size := make([]byte, 2)
			io.ReadFull(reader, size)
			length = int(size[0])*256 + int(size[1])
		}
		if length >= 65536 {
			t.Fatal("更新帧过大")
		}
		payload = make([]byte, length)
		if _, err := io.ReadFull(reader, payload); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(payload), `"type":"update"`) && strings.Contains(string(payload), filepath.Base(fixture.Name())) {
			updated = true
			break
		}
	}
	if !updated {
		t.Fatal("未收到夹具 HMR 更新通知")
	}
	if !strings.Contains(fetch("/"+filepath.Base(fixture.Name())), "after") {
		t.Fatal("源码更新未生效")
	}
}

func startTestVite(t *testing.T, web string) string {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), "vite.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logFile.Close() })
	process := exec.Command("node", filepath.Join(web, "tests", "fixtures", "local-vite.mjs"))
	process.Dir, process.Stderr = web, logFile
	input, err := process.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = input.Close() })
	output, err := process.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = output.Close() })
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	ready, done := make(chan string, 1), make(chan error, 1)
	go func() {
		reader := bufio.NewReader(output)
		address, err := reader.ReadString('\n')
		if err == nil {
			ready <- strings.TrimSpace(address)
		}
		close(ready)
		_, _ = io.Copy(io.Discard, reader)
		done <- process.Wait()
	}()
	t.Cleanup(func() {
		_ = input.Close()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Vite 测试子进程退出失败: %v", err)
			}
		case <-time.After(30 * time.Second):
			_ = process.Process.Kill()
			_ = output.Close()
			<-done
			t.Error("Vite 测试子进程超时，已强制停止")
		}
	})
	select {
	case address := <-ready:
		parsed, err := url.Parse(address)
		if err == nil && parsed.Scheme == "http" && parsed.Hostname() == "127.0.0.1" && parsed.Port() != "" {
			return address
		}
	case <-time.After(40 * time.Second):
	}
	content, _ := os.ReadFile(logPath)
	t.Fatalf("Vite 未报告动态回环地址: %s", content)
	return ""
}
