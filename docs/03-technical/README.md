# 技术契约与验证

> 现行产品预期与实现证据分开判定。Q1–Q53 查[决策追溯](../01-product/decision-trace.md)，实现差距与分期复核见[决策审计](decision-audit.md)；对应决策是整改目标，不能视为当前代码、API 或运行结果。

## 架构与契约

开发命令见[开发指南](../../DEVELOPMENT.md)。能力范围查[任务地图](development-task-map.md)，真实操作先核对[准入条件](development-readiness-closure.md)。

| 关注点 | 权威入口 |
|---|---|
| 安装、网页使用、启停、升级与验证 | [安装、使用与运维手册](deployment-operations.md) |
| 技术栈、平台、部署 | [技术栈](technology-stack.md) · [技术架构](architecture.md) |
| 前端依赖、Token、组件和样式治理 | [前端平台基线](frontend-platform-baseline.md)；P0/P1 仍决定产品设计 |
| 参数、命令、路径与指纹 | [参数与命令契约](parameter-command-contract.md) |
| Agent、租约、幂等和状态 | [Agent 与任务状态](agent-task-state-contract.md) |
| 凭据、身份、授权和秘密 | [凭据与访问安全](credential-access-security-contract.md) |
| 已认证主体权限、角色范围、原子保存与即时撤权 | [权限配置首批契约](access-control-contract.md) · [前端维护入口](../../web/src/workbench/access-control/README.md) |
| 固定工具启动、进程和恢复 | [工具隔离启动](tool-launch-isolation-contract.md) |
| 日志、脱敏、游标与证据 | [日志与执行证据](log-collection-evidence-contract.md) |
| API、SQLite、迁移与备份 | [API 与 SQLite](api-sqlite-data-contract.md) · [OpenAPI](../../contracts/README.md) · [迁移](../../migrations/README.md) |
| 首页只读快照、UTC 终态分桶与任务中心下钻 | [API 契约 §5.1.1](api-sqlite-data-contract.md#511-首页只读运行快照2026-10-23) · [首页维护入口](../../web/src/workbench/overview/README.md) |
| Export 领域模型与兼容 | [通用导出契约](export-general-contract.md) |
| 普通导入与旁路导入 | [普通导入](normal-import-contract.md) · [旁路导入](direct-load-contract.md) |
| 调度、保留与查询 | [调度策略](scheduling-policy-contract.md) · [日志保留](log-retention-settings-contract.md) · [任务日志](log-center-task-query-contract.md) · [审计日志](log-center-audit-query-contract.md) |
| 只读设置 | [安全策略](security-policy-contract.md) · [工具兼容](tool-compatibility-contract.md) |

## 按问题查规则与差距

遇到 Q1–Q53 的产品问题，先查[决策追溯](../01-product/decision-trace.md)定位现行规则，再查[决策差距](decision-audit.md)判断代码、契约、测试和实测证据的状态。ADR 中的“尚未实现”描述决定当时的情况，后续进展查对应审计项及有日期的复核记录；技术契约中的历史记录只用于解释来源，不能单独恢复已被替代的规则。

<a id="evidence"></a>

## 按问题查验证记录

模板中心的两类复用、操作资格、原键恢复、弹层与响应式，查[本地验收](evidence/template-center-2026-11-02.md)；真实执行和安装仍按任务地图分别判断。

下列记录按当时版本和环境解读。旧版安装、早期计划及阶段门禁见[归档索引](evidence/README.md)。

| 要核对的证据 | 记录 |
|---|---|
| 历史证书机制（当前 HTTP 版不适用） | [旧版 CA 同步记录](evidence/ca-naming-2026-11-05.md) |
| WSL Linux x86_64 原生 Java/官方工具、33 项 API、18 个真实任务、安装升级与同身份重启 | [WSL 真实工具验收](evidence/wsl-real-acceptance-2026-11-05.md)，候选 rc.4；不外推麒麟/aarch64 或正式生产验收 |
| 首页四指标、唯一趋势、节点/任务/异常与权限、迟到隔离、响应式 | [首页本地与合成验收](evidence/home-overview-2026-10-23.md) |
| 工具版本、包摘要与帮助参数 | [4.3.5 工具包基线](evidence/tool-package-baseline.md) |
| 单机直连登记、租户映射、真实 API 导入与日志隔离 | [单机修复验收](evidence/direct-load-standalone-repair-2026-10-22.md)，仅已实证的 Windows/MySQL/4.4.2.3 组合 |
| 旁路提交防重、替换入口和具体结构诊断 | [三项缺陷修复验收](evidence/direct-load-defect-fixes-2026-10-22.md)，新双源 14/14 API、2 个真实任务与单一任务/目标取证通过 |
| Oracle 直连固定预检修复与真实 API 导入 | [Oracle 修复验收](evidence/direct-load-oracle-repair-2026-10-22.md)，12/12 API、7 个真实任务及完整行集/DDL 核对通过；仅精确组合及当前账号 Schema |
| 官方安全文件兼容与错误私钥 | [安全材料验证](evidence/secure-gen-compatibility-spike-2026-07-21.md) |
| 直接 Java 入口、路径与退出码 | [隔离启动验证](evidence/direct-java-launch-spike-2026-07-21.md) |
| 初始切片 P0 结果及阻断 | [P0 执行记录](evidence/first-vertical-slice-p0-2026-07-21.md) |
| SQLite、日志脱敏、JDBC、假 Agent 和最小前端 | [隔离组件验证](evidence/component-validation.md) |
| Windows CSV、权限负例、argv、日志和中断恢复、POS | [Windows 受控验证](evidence/windows-validation.md) |
| 剩余参数两批实测、存储预检查和结果复用 | [Export 增量验证](evidence/export-increment-validation.md) |
| 第五步自动预检查、独立检查与依赖阻断、读取恢复及提交门禁 | [第五步重构验证](evidence/export-precheck-review-2026-10-13.md) |
| MySQL 本地 172 项真实 E2E、失败组合、生命周期、参数追踪与夹具清理 | [2026-10-14 实测结果](evidence/export-mysql-e2e-2026-10-14.md) · [用例矩阵](evidence/export-mysql-e2e-cases.md) · [参数追踪](evidence/export-mysql-parameter-coverage.md) |
| 任务中心列表重构（阶段 1）：冻结展示事实、服务端筛选与行资格、合成回归 | [任务中心阶段 1 记录](evidence/engineering-history.md#archived-review-9) |
| 旁路导入早期开发与验证（含已被现行五步替代的流程） | [旁路开发证据](evidence/direct-load-development-2026-10-19.md) |
| 解释 DEV/F 阶段或旧桌面组件实现的来由 | [工程历史](evidence/engineering-history.md)，按需追溯 |

<details>
<summary>早期阻断记录（仅排查和复盘时查）</summary>

- [单机旁路修复前 API 记录](evidence/direct-load-api-2026-10-22.md)：零任务及阻断事实；当前结论看上表单机修复验收。
- [Oracle 旁路修复前 API 记录](evidence/direct-load-oracle-api-2026-10-22.md)：5 PASS / 1 BLOCKED，零导入任务；当前结论看上表 Oracle 修复验收。
- [普通导入前批 50/72 记录](evidence/normal-import-full-parameter-validation-2026-10-20.md)；[后批验证](evidence/normal-import-capabilities-validation-2026-10-20.md)为 72/72 定义有代表成功场景，并不证明全取值或组合均覆盖。

</details>

日常修改只回写受影响契约、任务地图和对应证据。验证结果不能从“文档有定义”“代码存在”或“构建通过”外推。
