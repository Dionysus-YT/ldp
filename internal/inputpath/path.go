// Package inputpath 定义导入使用的节点本地路径语法。
package inputpath

import "strings"

// LoaderPath 让 OBLOADER 4.3.5 走 Windows 本地文件分支，避免把盘符当成存储协议。
// 只统一盘符前缀与分隔符，不清理路径段、解码 URI 或推断允许目录。
func LoaderPath(platform, value string) string {
	if platform != "WINDOWS_AMD64" {
		return value
	}
	if len(value) >= 4 && value[0] == '/' && value[3] == '/' && Valid(platform, value[1:]) {
		value = value[1:]
	}
	if !Valid(platform, value) {
		return value
	}
	return strings.ReplaceAll(value, "/", `\`)
}

// Valid 检查匹配节点平台的本地绝对路径；存在性、允许根目录和链接由 Agent 另行核对。
func Valid(platform, value string) bool {
	if value == "" || len(value) > 2048 || strings.ContainsAny(value, "\x00\r\n") {
		return false
	}
	switch platform {
	case "WINDOWS_AMD64":
		return len(value) >= 3 && ((value[0] >= 'A' && value[0] <= 'Z') || (value[0] >= 'a' && value[0] <= 'z')) && value[1] == ':' && (value[2] == '/' || value[2] == '\\') && !strings.ContainsAny(value[2:], `<>":|?*`)
	case "LINUX_AMD64", "LINUX_ARM64":
		return strings.HasPrefix(value, "/")
	default:
		return false
	}
}
