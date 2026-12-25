// Package agentwire 负责 Agent 的出站 HTTP、机器身份和运行配置同步。
package agentwire

import "ldp/internal/agentprotocol"

// Version 直接沿用共用的机器协议版本。
const Version = agentprotocol.Version
