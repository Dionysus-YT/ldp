# LDP 文档导航

| 任务 | 先读 | 需要细节时 |
| --- | --- | --- |
| 使用或部署 | [快速开始](../README.md) | [安装、启停与回退](03-technical/deployment-operations.md) |
| 开发、构建或验证 | [开发指南](../DEVELOPMENT.md) | [架构与代码路径](03-technical/architecture.md) |
| 判断产品边界 | [产品范围](01-product/product-scope.md) | [决策依据](01-product/decisions.md) |
| 追溯决策与核对差距 | [Q1–Q53 索引](01-product/decision-trace.md) | [差距清单与整改计划](03-technical/decision-audit.md)、[领域术语](../CONTEXT.md) |
| 修改业务或页面 | [模块设计](02-design/README.md) | [设计系统](../design-system/MASTER.md)、[页面规范](../design-system/pages/)、[前端基线](03-technical/frontend-platform-baseline.md) |
| 修改接口、权限、任务或数据 | [技术契约索引](03-technical/README.md) | [接口定义](../contracts/openapi.json)、[迁移说明](../migrations/README.md) |
| 判断交付范围 | [任务地图](03-technical/development-task-map.md) | [准入条件](03-technical/development-readiness-closure.md)、[历史证据](03-technical/README.md#evidence) |

## 如何判断文档结论

已确认的产品预期、当前实现和目标环境实测分别记录。决策追溯表用于找到规则，决策审计与任务地图用于判断实现和验证进度；ADR 本身不授予真实操作、升级或发布许可。

- **现行**文档约束对应版本的行为。修改时交叉检查接口定义、代码、配置和测试，发现不一致先报告。
- **参考**材料解释选型与决策。版本和运行参数查当前项目配置。
- **归档**记录只说明当时的范围与环境，不提供本次操作授权。交付进度只在任务地图维护。

## 文档整改范围

按入口与来源（P0）、产品与术语（P1）、业务设计（P2）、技术说明（P3）、部署与验收（P4）、历史引用（P5）、全局校验（P6）逐项核对。这是文档审阅顺序，不是设计优先级或开发排期。

每项先查有效决策和适用版本，再核对正文、字段表、场景及引用。只修正说明；实现偏差记入[决策审计](03-technical/decision-audit.md)，不据此修改接口、代码或测试。需要改变规则、授权或移除历史资料时，先确认再处理。

<a id="history"></a>

## 历史资料

<details>
<summary>展开历史文档路径与原始版本</summary>

原始 PRD、Export 早期研究与跳转页、重复开发准入清单、旧实现盘点和旧视觉截图已从工作树删除；现役规则由上面的入口承接。模块字段与场景、分散测试记录已合并，不再维护旧路径副本。

需要追溯删除前原文时，在仓库根目录使用 `git show 94adccdd421f54ad22fba0b087448c7ad6379880:<原仓库相对路径>`。该提交用于查历史，不代表当前功能状态。冻结参数元数据里的历史 `sourceDocuments` 原样保留，解释见 [兼容契约](03-technical/export-general-contract.md#25-ex-d0-冻结边界的承接)。

以下材料使用表内提交，按 `git show <提交>:<原文件路径>` 读取。

| 历史材料 | 原路径 | 提交 |
| --- | --- | --- |
| 2026-08-14 交接快照 | `HANDOFF.md` | [`19bc829`](https://github.com/Dionysus-YT/ob-data-orch/commit/19bc829e27dd689dc5db3c3d43068140e0be3bf5) |
| Export v6 全量参数设计稿 | `internal/parammeta/drafts/obdumper-4.3.5-slice-v6.draft.json` | [`62b3f1f`](https://github.com/Dionysus-YT/ob-data-orch/commit/62b3f1f647a15d1335bb988e3207c78bc1b23288) |
| Export v8 参数分层评审稿 | `internal/parammeta/drafts/obdumper-4.3.5-slice-v8.draft.json` | [`ba820a2`](https://github.com/Dionysus-YT/ob-data-orch/commit/ba820a2595d1bb710a5fc9fb83124baf141142c3) |
| 前端样式迁移清单 | `docs/03-technical/evidence/frontend-foundation-audit/` 下的 `inventory.json` 和 `migration-start.json` | [`19bc829`](https://github.com/Dionysus-YT/ob-data-orch/commit/19bc829e27dd689dc5db3c3d43068140e0be3bf5) |

有独立验证价值的实施记录保留在 [工程历史](03-technical/evidence/engineering-history.md)；默认阅读路径不包含它。后续维护直接更新对应入口和正文，不再新增重复进度表或仅作跳转的文档。

</details>
