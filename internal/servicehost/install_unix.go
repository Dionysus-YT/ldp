//go:build !windows

package servicehost

import (
	"errors"

	"ob-data-orch/internal/servicelog"
)

// Install 的 Linux 服务安装由同一安装包中的 systemd 启动入口处理。
func Install(_ string, _ []byte, _ ...string) error {
	return servicelog.WithCause(errors.New("请使用安装包启动入口安装 systemd 服务"), "SYSTEMD_INSTALL_ENTRY_REQUIRED", "Linux 服务请通过安装包启动入口安装 systemd 单元")
}
