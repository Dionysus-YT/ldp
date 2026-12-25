// Package agentprotocol 定义服务端与执行端 共用的机器协议版本和运行配置数据结构。
package agentprotocol

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// Version 是当前受控 Agent 关联与心跳信封的精确协议版本。
const Version = "agent-v2"

// RuntimeConfiguration 是受认证注册或配置同步返回的固定工具配置，不包含秘密。
type RuntimeConfiguration struct {
	Platform     string   `json:"platform"`
	ToolHome     string   `json:"toolHome"`
	JavaPath     string   `json:"javaPath"`
	AllowedRoots []string `json:"allowedRoots"`
	Revision     int64    `json:"revision"`
	Digest       string   `json:"digest"`
}

// ContentDigest 只绑定平台和目录配置，首次接入和后续同步使用相同的摘要规则。
func (configuration RuntimeConfiguration) ContentDigest() string {
	content, _ := json.Marshal(struct {
		Platform     string   `json:"platform"`
		ToolHome     string   `json:"toolHome"`
		JavaPath     string   `json:"javaPath"`
		AllowedRoots []string `json:"allowedRoots"`
	}{configuration.Platform, configuration.ToolHome, configuration.JavaPath, configuration.AllowedRoots})
	digest := sha256.Sum256(content)
	return hex.EncodeToString(digest[:])
}
