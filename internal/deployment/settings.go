// Package deployment 提供统一安装配置、浏览器登录、静态页面和 Agent 包分发。
package deployment

import (
	"bufio"
	"bytes"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"ob-data-orch/internal/credential"
	"ob-data-orch/internal/logstream"
	"ob-data-orch/internal/servicelog"
)

// SubjectID 保留既有管理员对象归属，登录机制改变不迁移业务对象。
const SubjectID = "local-mvp-owner"

var (
	// ErrSettingsInvalid 表示已保存的安装配置无法解析或未通过约束校验。
	ErrSettingsInvalid = errors.New("安装配置无效，请恢复 settings.json，不要删除身份目录")
	// ErrSettingsSetupRequired 表示配置文件缺失且本次入口没有完成交互初始化。
	ErrSettingsSetupRequired = errors.New("请先运行启动入口完成首次配置，再安装后台服务")
)

// Settings 是安装后持久保留的部署配置，密码只保存带盐的派生校验值。
type Settings struct {
	// settingsPath 只绑定本次启动读取的配置，不接受浏览器指定持久化位置。
	settingsPath         string
	PublicURL            string `json:"publicUrl"`
	ListenAddress        string `json:"listenAddress"`
	PasswordSalt         []byte `json:"passwordSalt"`
	PasswordHash         []byte `json:"passwordHash"`
	RealExecutionEnabled bool   `json:"realExecutionEnabled"`
	// NormalImportExecutionEnabled 只有显式配置才允许冻结并领取普通导入任务。
	NormalImportExecutionEnabled bool `json:"normalImportExecutionEnabled,omitempty"`
	// DirectLoadProbeEnabled 独立许可旁路固定只读探针，升级旧配置默认保持关闭。
	DirectLoadProbeEnabled bool `json:"directLoadProbeEnabled,omitempty"`
	// DirectLoadExecutionEnabled 只有总开关及旁路探针同时开启才允许旁路写入。
	DirectLoadExecutionEnabled bool `json:"directLoadExecutionEnabled,omitempty"`
	// LogRetentionDays 仅控制普通任务日志；零值继承 30 天，审计与任务历史不随之清理。
	LogRetentionDays int `json:"logRetentionDays,omitempty"`
}

// OpenSettings 仅在首次交互启动时初始化；配置损坏或服务无输入时拒绝重置已有身份。
func OpenSettings(directory string, input io.Reader, output io.Writer) (Settings, error) {
	path := filepath.Join(directory, "settings.json")
	if err := credential.PreparePrivateDirectory(directory); err != nil {
		return Settings{}, err
	}
	content, err := os.ReadFile(path)
	if err == nil {
		var settings Settings
		if json.Unmarshal(content, &settings) != nil {
			return Settings{}, servicelog.WithCause(ErrSettingsInvalid, "SETTINGS_INVALID", "settings.json 无法解析为安装配置，请恢复原配置")
		}
		if err := validateSettings(settings); err != nil {
			cause := servicelog.Diagnose(err, servicelog.Cause{Code: "SETTINGS_INVALID", Message: "settings.json 未通过配置校验"})
			return Settings{}, cause.Wrap(ErrSettingsInvalid)
		}
		settings.settingsPath = path
		return settings, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return Settings{}, err
	}
	// 有业务库但无密钥时禁止自动补根，避免旧密文被新根静默隔离。
	reader := bufio.NewReader(io.LimitReader(input, 8192))
	fmt.Fprintln(output, "首次配置：请输入访问地址（例如 https://orch.example.internal:8080）：")
	address, err := reader.ReadString('\n')
	if err != nil {
		return Settings{}, ErrSettingsSetupRequired
	}
	address = strings.TrimSpace(address)
	parsed, err := validatePublicURL(address)
	if err != nil {
		return Settings{}, err
	}
	fmt.Fprintln(output, "请设置管理员密码（至少 8 个字符；账户名为 admin）：")
	password, err := reader.ReadBytes('\n')
	if err != nil {
		credential.Zero(password)
		return Settings{}, servicelog.WithCause(errors.New("未取得管理员密码"), "ADMIN_PASSWORD_INPUT_INCOMPLETE", "标准输入未提供完整的管理员密码，首次配置未保存")
	}
	defer credential.Zero(password)
	password = bytes.TrimRight(password, "\r\n")
	if len(password) < 8 || len(password) > 256 {
		return Settings{}, servicelog.WithCause(errors.New("管理员密码长度须为 8 至 256 字节"), "ADMIN_PASSWORD_LENGTH_INVALID", "管理员密码长度须为 8 至 256 字节，首次配置未保存")
	}
	salt := make([]byte, 32)
	if _, err := rand.Read(salt); err != nil {
		return Settings{}, err
	}
	hash, err := passwordKey(password, salt)
	if err != nil {
		return Settings{}, err
	}
	port := parsed.Port()
	if port == "" {
		port = "443"
	}
	// 新安装按正式任务模式启用三类能力；已有配置按原值读取，升级不覆盖停用选择。
	settings := Settings{PublicURL: address, ListenAddress: net.JoinHostPort("", port), PasswordSalt: salt, PasswordHash: hash,
		RealExecutionEnabled: true, NormalImportExecutionEnabled: true, DirectLoadProbeEnabled: true, DirectLoadExecutionEnabled: true}
	content, err = json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return Settings{}, err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return Settings{}, err
	}
	_, writeErr := file.Write(content)
	closeErr := file.Close()
	if writeErr != nil {
		return Settings{}, writeErr
	}
	if closeErr != nil {
		return Settings{}, closeErr
	}
	settings.settingsPath = path
	return settings, nil
}

func validatePublicURL(value string) (*url.URL, error) {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
		return nil, servicelog.WithCause(errors.New("访问地址须为不带路径的 HTTPS 地址"), "SETTINGS_PUBLIC_URL_INVALID", "访问地址须为不含用户信息、查询参数或路径的 HTTPS 地址")
	}
	if ip := net.ParseIP(parsed.Hostname()); ip != nil && ip.IsUnspecified() {
		return nil, servicelog.WithCause(errors.New("访问地址须使用 Agent 可连接的固定地址"), "SETTINGS_PUBLIC_URL_UNSPECIFIED", "访问地址使用了通配 IP，请配置 Agent 可连接的地址")
	}
	if port := parsed.Port(); port != "" {
		number, err := strconv.Atoi(port)
		if err != nil || number < 1 || number > 65535 {
			return nil, servicelog.WithCause(errors.New("访问端口无效"), "SETTINGS_PUBLIC_PORT_INVALID", "HTTPS 访问端口须在 1 至 65535 之间")
		}
	}
	return parsed, nil
}

func validateSettings(settings Settings) error {
	if settings.DirectLoadProbeEnabled && !settings.RealExecutionEnabled || settings.DirectLoadExecutionEnabled && (!settings.RealExecutionEnabled || !settings.DirectLoadProbeEnabled) {
		return servicelog.WithCause(errors.New("旁路检查要求真实能力总开关，旁路执行还要求独立检查开关"), "SETTINGS_EXECUTION_FLAGS_CONFLICT", "旁路检查要求真实能力总开关，旁路执行还要求独立检查开关")
	}
	if _, err := logstream.RetentionDays(settings.LogRetentionDays); err != nil {
		return servicelog.WithCause(err, "SETTINGS_LOG_RETENTION_INVALID", "普通日志保留天数须为 7 至 365 天")
	}
	if _, err := validatePublicURL(settings.PublicURL); err != nil {
		return err
	}
	if _, _, err := net.SplitHostPort(settings.ListenAddress); err != nil {
		return servicelog.WithCause(err, "SETTINGS_LISTEN_ADDRESS_INVALID", "listenAddress 须同时包含监听主机和端口")
	}
	if len(settings.PasswordSalt) != 32 || len(settings.PasswordHash) != 32 {
		return servicelog.WithCause(errors.New("登录配置无效"), "SETTINGS_LOGIN_VERIFIER_INVALID", "管理员登录校验材料格式无效，请恢复原配置")
	}
	return nil
}

func passwordKey(password, salt []byte) ([]byte, error) {
	return pbkdf2.Key(sha256.New, string(password), salt, 600000, 32)
}
