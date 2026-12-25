package deployment

import (
	"context"
	"encoding/json"
	"errors"
	"ldp/internal/servicelog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// ListenerCheckError 保留停服核验时的绑定原因和待核验地址。
type ListenerCheckError struct {
	Address string
	err     error
}

// Error 返回安全的核验结论。
func (e *ListenerCheckError) Error() string {
	return "无法重新绑定服务端监听地址，未允许替换程序"
}

// Unwrap 供诊断层按系统错误类型区分绑定失败原因。
func (e *ListenerCheckError) Unwrap() error { return e.err }

// CheckStopped 验证原监听地址已可重新绑定；只短时占用本机端口，不探测外部端点。
// 停服状态或旧进程退出本身不足以允许替换程序，配置损坏和端口冲突均失败关闭。
func CheckStopped(directory string) error {
	content, err := os.ReadFile(filepath.Join(directory, "settings.json"))
	if err != nil {
		cause := servicelog.Diagnose(err, servicelog.Cause{Code: "STOP_CHECK_SETTINGS_READ_FAILED", Message: "无法读取 settings.json"})
		cause.Message = "停服核验无法读取 settings.json，" + cause.Message + "，已阻止替换程序"
		return cause.Wrap(err)
	}
	var settings Settings
	if json.Unmarshal(content, &settings) != nil || validateSettings(settings) != nil {
		return servicelog.WithCause(ErrSettingsInvalid, "STOP_CHECK_SETTINGS_INVALID", "settings.json 无效，无法核验监听端口，已阻止替换程序")
	}
	// 监听地址只接受数值 IP 或通配地址，防止停服核验触发 DNS 或外部访问。
	host, _, _ := net.SplitHostPort(settings.ListenAddress)
	if host != "" && net.ParseIP(host) == nil {
		return servicelog.WithCause(errors.New("监听地址不是可核验的本机数值地址"), "STOP_CHECK_ADDRESS_NOT_NUMERIC", "停服核验只接受数值 IP 或通配地址，已阻止替换程序")
	}
	listener, err := net.Listen("tcp", settings.ListenAddress)
	if err != nil {
		return &ListenerCheckError{Address: settings.ListenAddress, err: err}
	}
	return servicelog.WithCause(listener.Close(), "STOP_CHECK_LISTENER_CLOSE_FAILED", "停服核验已绑定端口，但测试监听未能关闭，已阻止替换程序")
}

// CheckHealth 通过回环连接校验当前服务端的 HTTP 健康响应，不访问外部业务端点。
func CheckHealth(directory string) error {
	content, err := os.ReadFile(filepath.Join(directory, "settings.json"))
	if err != nil {
		cause := servicelog.Diagnose(err, servicelog.Cause{Code: "HEALTH_SETTINGS_READ_FAILED", Message: "配置读取未完成"})
		cause.Message = "健康检查无法读取 settings.json，" + cause.Message
		return cause.Wrap(err)
	}
	var settings Settings
	if json.Unmarshal(content, &settings) != nil || validateSettings(settings) != nil {
		return servicelog.WithCause(ErrSettingsInvalid, "HEALTH_SETTINGS_INVALID", "settings.json 无效，未发起 HTTP 健康检查")
	}
	address, _ := validatePublicURL(settings.PublicURL)
	port := address.Port()
	if port == "" {
		port = "80"
	}
	transport := &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, net.JoinHostPort("127.0.0.1", port))
	}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Get(settings.PublicURL + "/healthz")
	if err != nil {
		cause := servicelog.Diagnose(err, servicelog.Cause{Code: "HEALTH_HTTP_EXCHANGE_FAILED", Message: "未收到有效的 HTTP 响应"})
		cause.Message = "回环健康检查失败，" + cause.Message
		return cause.Wrap(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return servicelog.WithCause(errors.New("服务端健康响应无效"), "HEALTH_HTTP_STATUS_UNEXPECTED",
			"服务端 /healthz 返回 HTTP "+strconv.Itoa(response.StatusCode)+"，预期 HTTP 200")
	}
	return nil
}
