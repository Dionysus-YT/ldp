package deployment

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"

	"ob-data-orch/internal/servicelog"
)

// DevelopmentHandler 仅在回环代理本机 Vite；真实能力由持久配置控制，认证、API 与 Agent 通道沿用正式入口。
func (b *Browser) DevelopmentHandler(api http.Handler, webDirectory, packageDirectory, dataDirectory, target string) (http.Handler, error) {
	upstream, err := url.Parse(target)
	public, publicErr := url.Parse(b.settings.PublicURL)
	if err != nil || publicErr != nil || upstream.Scheme != "http" || !loopbackHost(upstream.Hostname()) || !loopbackHost(public.Hostname()) || upstream.Port() == "" || upstream.User != nil || upstream.Path != "" || upstream.RawQuery != "" || upstream.Fragment != "" {
		return nil, servicelog.WithCause(errors.New("开发代理仅允许回环地址"), "DEVELOPMENT_PROXY_TARGET_INVALID", "Vite 开发代理目标必须是带端口的回环 HTTP 地址")
	}
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	// 连接和响应转换错误由 ErrorHandler 分类，避免标准代理输出原始 URL 或正文错误。
	proxy.ErrorLog = log.New(io.Discard, "", 0)
	proxy.Transport = &http.Transport{Proxy: nil}
	director := proxy.Director
	proxy.Director = func(r *http.Request) {
		director(r)
		// Vite 只处理源码资源，不接收浏览器会话或业务认证材料。
		r.Header.Del("Cookie")
		r.Header.Del("Authorization")
		r.Header.Del("X-CSRF-Token")
		r.Header.Set("Accept-Encoding", "identity")
	}
	proxy.ModifyResponse = func(response *http.Response) error {
		response.Header.Set("Cache-Control", "no-store")
		if response.StatusCode != http.StatusOK || !strings.Contains(response.Header.Get("Content-Type"), "text/html") {
			return nil
		}
		defer response.Body.Close()
		content, err := io.ReadAll(io.LimitReader(response.Body, 4<<20))
		if err != nil || len(content) >= 4<<20 || !bytes.Contains(content, []byte("local-mvp-csrf-v1")) {
			return servicelog.WithCause(errors.New("开发页面安全令牌占位无效"), "DEVELOPMENT_WEB_PAGE_INVALID", "Vite 页面未完整读取、超过大小限制或缺少安全令牌占位")
		}
		// 会话只从代理前保存的上下文取值，不由 Vite 或客户端指定。
		csrf, _ := response.Request.Context().Value(developmentCSRFKey{}).(string)
		if csrf == "" {
			return servicelog.WithCause(errors.New("开发页面会话不可用"), "DEVELOPMENT_WEB_SESSION_MISSING", "代理缺少已确认的浏览器会话，拒绝返回开发页面")
		}
		content = browserPage(content, csrf)
		response.Body = io.NopCloser(bytes.NewReader(content))
		response.ContentLength = int64(len(content))
		response.Header.Set("Content-Length", strconv.Itoa(len(content)))
		response.Header.Del("ETag")
		return nil
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		if r.Context().Err() == nil {
			cause := servicelog.Diagnose(err, servicelog.Cause{Code: "DEVELOPMENT_PROXY_RESPONSE_FAILED", Message: "未收到 Vite 可用响应"})
			servicelog.Event(r.Context(), slog.LevelError, "development_proxy", "web.proxy_failed", "开发前端代理未完成，"+cause.Message,
				append(cause.Fields(err), slog.Int("status_code", http.StatusBadGateway))...)
		}
		http.Error(w, "开发前端暂不可用，请检查 Vite 终端", http.StatusBadGateway)
	}
	development := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		session, ok := b.session(r)
		if !ok {
			http.Error(w, "请登录", http.StatusUnauthorized)
			return
		}
		proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), developmentCSRFKey{}, session.csrf)))
	})
	return b.handler(api, webDirectory, packageDirectory, dataDirectory, development)
}

type developmentCSRFKey struct{}

func loopbackHost(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
