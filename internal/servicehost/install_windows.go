//go:build windows

package servicehost

import (
	"errors"
	"os"
	"strings"
	"time"
	"unsafe"

	"ob-data-orch/internal/servicelog"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc/mgr"
)

// Install 注册当前账户运行的自动服务，避免切换账户导致 DPAPI 身份无法解密。
// 密码由安装器标准输入短时传递，不进入进程参数、服务参数或配置文件。
func Install(name string, password []byte, args ...string) error {
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return windowsInstallFailure(err, "WINDOWS_SERVICE_ACCOUNT_TOKEN_FAILED", "无法读取当前运行账户的令牌")
	}
	account, domain, _, err := user.User.Sid.LookupAccount("")
	if err != nil {
		return windowsInstallFailure(err, "WINDOWS_SERVICE_ACCOUNT_LOOKUP_FAILED", "无法解析当前运行账户")
	}
	if err := grantServiceLogon(user.User.Sid); err != nil {
		return windowsInstallFailure(err, "WINDOWS_SERVICE_LOGON_RIGHT_FAILED", "未能给当前账户授予服务登录权限")
	}
	executable, err := os.Executable()
	if err != nil {
		return windowsInstallFailure(err, "WINDOWS_SERVICE_EXECUTABLE_PATH_FAILED", "无法定位待注册的服务程序")
	}
	manager, err := mgr.Connect()
	if err != nil {
		return windowsInstallFailure(err, "WINDOWS_SERVICE_MANAGER_ACCESS_FAILED", "无法连接 Windows 服务管理器")
	}
	defer manager.Disconnect()
	service, err := manager.OpenService(name)
	if err == nil {
		service.Close()
		return servicelog.WithCause(errors.New("服务已安装，请通过启动入口管理，不要重复安装或改变运行账户"), "WINDOWS_SERVICE_ALREADY_INSTALLED", "Windows 服务已存在，请通过原安装启动入口管理")
	}
	if !errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return windowsInstallFailure(err, "WINDOWS_SERVICE_QUERY_FAILED", "无法核验现有服务注册状态")
	}
	service, err = manager.CreateService(name, executable, mgr.Config{DisplayName: name, StartType: mgr.StartAutomatic, ServiceStartName: domain + `\` + account, Password: strings.TrimRight(string(password), "\r\n")}, args...)
	if err != nil {
		return windowsInstallFailure(err, "WINDOWS_SERVICE_CREATE_FAILED", "Windows 服务管理器未确认创建服务")
	}
	defer service.Close()
	if err := service.SetRecoveryActions([]mgr.RecoveryAction{{Type: mgr.ServiceRestart, Delay: 15 * time.Second}}, 86400); err != nil {
		return windowsInstallFailure(err, "WINDOWS_SERVICE_RECOVERY_CONFIG_FAILED", "服务已创建，但未能设置故障恢复策略")
	}
	return nil
}

func windowsInstallFailure(err error, code, message string) error {
	cause := servicelog.Cause{Code: code, Message: message}
	switch {
	case errors.Is(err, windows.ERROR_ACCESS_DENIED):
		cause.Message += "，系统拒绝访问，请核对安装账户权限"
	case errors.Is(err, windows.ERROR_INVALID_SERVICE_ACCOUNT), errors.Is(err, windows.ERROR_SERVICE_LOGON_FAILED):
		cause.Message += "，Windows 拒绝该服务账户或其登录凭据"
	case errors.Is(err, windows.ERROR_SERVICE_EXISTS):
		cause.Message += "，相同名称的 Windows 服务已存在"
	default:
		cause.CauseCode = servicelog.UnclassifiedCauseCode
	}
	return cause.Wrap(err)
}

// grantServiceLogon 仅授予当前安装账户作为服务登录的权限，不变更其他本地安全策略。
func grantServiceLogon(sid *windows.SID) error {
	dll := windows.NewLazySystemDLL("advapi32.dll")
	type objectAttributes struct {
		Length     uint32
		Root       uintptr
		Name       uintptr
		Attributes uint32
		Descriptor uintptr
		QoS        uintptr
	}
	type unicodeString struct {
		Length        uint16
		MaximumLength uint16
		Buffer        *uint16
	}
	attrs := objectAttributes{}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	var handle uintptr
	status, _, _ := dll.NewProc("LsaOpenPolicy").Call(0, uintptr(unsafe.Pointer(&attrs)), 0x00000800|0x00000010, uintptr(unsafe.Pointer(&handle)))
	convert := func(status uintptr) error {
		code, _, _ := dll.NewProc("LsaNtStatusToWinError").Call(status)
		return windows.Errno(code)
	}
	if status != 0 {
		return convert(status)
	}
	defer dll.NewProc("LsaClose").Call(handle)
	text, err := windows.UTF16FromString("SeServiceLogonRight")
	if err != nil {
		return err
	}
	right := unicodeString{Length: uint16((len(text) - 1) * 2), MaximumLength: uint16(len(text) * 2), Buffer: &text[0]}
	status, _, _ = dll.NewProc("LsaAddAccountRights").Call(handle, uintptr(unsafe.Pointer(sid)), uintptr(unsafe.Pointer(&right)), 1)
	if status != 0 {
		return convert(status)
	}
	return nil
}
