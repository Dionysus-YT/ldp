# OpenAPI 只描述当前已实现的操作

2026-12-15 确认。调用方使用 OpenAPI 判断当前版本可调用的接口。服务端尚未提供的操作保留在专项技术契约中，明确标为规划，待实现和契约验证同步完成后再纳入 OpenAPI。

接口已实现不表示任何主体均有调用权限，也不等于已通过真实环境验收。清理既有声明前须核对路由、调用方、协议测试与兼容性影响。若已有调用依赖，单列迁移问题，不能靠删除声明消除行为差异。

## 2026-12-16 核查记录

以下为[当前声明](../../contracts/openapi.json)与仓库实现的静态比对，尚未修改接口。按方法和路径逐项处理，保留同一路径上已实现的其他方法。

| 待移出现行规范的操作 | 核查结果 |
| --- | --- |
| `POST /api/v2/export-config-templates` | 标记为未实现。创建入口是任务的 `:save-template` 操作，见[浏览器路由](../../internal/server/httpapi/browser_routes.go)。 |
| `GET /api/v2/export-config-templates/{templateId}` | 标记为未实现。现有页面从列表读取模板信息。 |
| `POST /api/v2/tasks/{taskId}/logs:download` | 标记为未实现。实际下载入口为 `/api/v2/logs/tasks:download`，见[日志查询](../../internal/server/httpapi/log_query.go)。 |
| `POST /agent/v2/executions/{executionId}:reconcile` | 未找到对应[执行路由](../../internal/server/httpapi/execution.go)或 [Agent 调用](../../internal/agent/agentwire/execution.go)。 |
| `POST /agent/v2/executions/{executionId}:release` | 同样未找到运行入口，按规划操作处理。 |

调整时同步核对[契约测试](../../contracts/openapi_test.go)和技术文档。仓库检查不能证明外部调用方不存在。
