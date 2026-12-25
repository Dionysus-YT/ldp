# API 契约

三类草稿使用 /api/v2/task-drafts/{kind}/{draftId} 和固定动作 :preview、:precheck、:submit。类型段与持久草稿不匹配时拒绝请求。

当前开发版只注册 /api/v2 与 /agent/v2。机器信封精确匹配 agent-v2。领取成功必须携带 taskType，三类输入互斥。公共操作定义见 [execution.go](../internal/agentprotocol/execution.go)。专用受认证机器通道仅按凭据契约第 9 节短时交付，普通响应和领取信封不承载秘密。下文日期条目记录历史能力，现行路径以 [OpenAPI](openapi.json) 为准。

修改接口时同步核对 [OpenAPI](openapi.json)、[HTTP 实现](../internal/server/httpapi/)与 [Agent 协议](../internal/agentprotocol/)。在根目录运行 `go test ./contracts ./internal/server/httpapi ./internal/agentprotocol`，覆盖鉴权、请求校验和响应边界。

[旧接口变更记录](../docs/03-technical/evidence/previous-api.md)仅供追溯。
