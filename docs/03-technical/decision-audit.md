# 决策差距清单与整改计划

2026-12-16 工作树快照（基于 `e58cd65`，含未提交修改）。[Q1–Q53 索引](../01-product/decision-trace.md)给出每项选择及决策来源。下列 D 编号用于跟踪问题，不是发布严重性定级。审阅覆盖全部题号，代码与测试为定向核对，并非全仓功能认证。未找到实现的地方先标为待核，不据此断言不存在。交付进度以[任务地图](development-task-map.md)为准。

## 如何使用这份审计

2026-12-21 [文档整改](../README.md#文档整改范围)复核：已按入口、产品、业务设计、技术说明、部署验收与历史引用核对。D01–D16 是问题索引，以下实施建议不是文档整改的执行授权。后续只在有新证据时更新对应条目，交付结论仍查任务地图。

未注明日期的差距和整改建议按 2026-12-16 初审理解；D03、D04、D06、D07、D09 的后续复核优先于初审描述。文中的文件链接指向工作树，不是初审时的固定快照。

## 初审时的实施建议（2026-12-16）

最先处理 D07 与 D03：前者决定轮换后的旧凭据能否再用于启动，后者决定失联是否被记成失败。**先修正租约过期事实，不要先启用到期释放。** 只有 D04 的写入保护和恢复核对就绪，才能在释放平台额度后继续阻止同目标重复写入。当前测试通过不代表这些新条件成立。

## 差距与验收条件

<a id="d01"></a>

### D01 产品范围与历史资料（Q1、Q2、Q4）

**2026-12-21 文档复核。** 初审记录把 DEC-045 的私有 ODP 限制当成了现行统一规则。复核时，[产品范围](../01-product/product-scope.md#当前连接范围)已列出导出和普通导入的 OBServer 直连入口。本次按任务归纳连接方式、格式和验证要求，保留[历史决定](../01-product/decisions.md)原文。旁路格式以[当前配置校验](../../internal/directload/config.go)为准，不能从官方工具资料推定平台已开放其他格式。

**待验收。** [直连身份测试](../../internal/server/store/local_connection_identity_test.go)不能代替真实业务结果。导出和普通导入的直连结果须分别取证；旁路历史结果不跨模式、版本或任务复用。当前候选的缺口见[开发任务地图](development-task-map.md)。

<a id="d02"></a>

### D02 OpenAPI 与路由（Q5）

**2026-12-21 静态复核。** [ADR-0002](../adr/0002-openapi-implemented-operations.md)列出的五项操作仍在 [OpenAPI](../../contracts/openapi.json) 中。[契约测试](../../contracts/openapi_test.go)要求保留这些方法，测试通过只能说明声明满足现有断言，不能证明路由可调用。

| 方法与路径 | 声明与仓库内使用情况 |
| --- | --- |
| `POST /api/v2/export-config-templates` | 标记为 `NOT_IMPLEMENTED`。集合 `GET` 用于列表；[工作台](../../web/src/api/browser.ts)从任务的 `:save-template` 入口保存模板。 |
| `GET /api/v2/export-config-templates/{templateId}` | 标记为 `NOT_IMPLEMENTED`。工作台从列表读取模板信息；[浏览器路由](../../internal/server/httpapi/browser_routes.go)中同路径的 `PATCH`、`DELETE` 须单独区分。 |
| `POST /api/v2/tasks/{taskId}/logs:download` | 标记为 `NOT_IMPLEMENTED`。[工作台下载](../../web/src/api/logQuery.ts)使用 [日志中心](../../internal/server/httpapi/log_query.go)的 `POST /api/v2/logs/tasks:download`。 |
| `POST /agent/v2/executions/{executionId}:reconcile` | 未标记 `NOT_IMPLEMENTED`。在[服务端执行路由](../../internal/server/httpapi/execution.go)和 [Agent 执行客户端](../../internal/agent/agentwire/execution.go)中未找到该方法，按规划操作记录。 |
| `POST /agent/v2/executions/{executionId}:release` | 未标记 `NOT_IMPLEMENTED`。同一组服务端和 Agent 执行入口中未找到该方法，按规划操作记录。 |

**待核实。** 外部调用依赖和兼容性影响尚未确认。若有依赖，须先记录迁移方案。后续接口整改需分别验证已实现方法可用、规划方法未暴露，并保留同路径的有效方法。本次仅核对仓库文件，未执行接口请求。

<a id="d03"></a>

### D03 租约、核对与超时（Q3、Q6–Q8、Q10、Q11、Q13）

> **2026-12-17 本地复核**　以下初审结论记录 12 月 16 日的行为。现有[过期回归测试](../../internal/server/store/execution_expiry_regression_test.go)覆盖三个活跃状态保留、待核对及预算占用、既有终态不变、重复扫描和审计失败回滚。过期审计的 `SUCCEEDED` 表示标记待核对成功。任务没有因此成功或结束。独立超时终态和额度释放仍待 D04 联验。

**初审时实现与有效决策相反。** [判定函数](../../internal/server/execution/lease.go)及[测试](../../internal/server/execution/lease_test.go)要求三个活跃状态转 `FAILED`；[持久化事务](../../internal/server/store/execution_expiry.go)还写入 `finished_at` 和失败审计。仅改返回值会留下错误结束时间与审计。对照[状态契约](agent-task-state-contract.md)与 [ADR-0001](../adr/0001-execution-lease-expiry.md)。[基线迁移](../../migrations/ldp/0001_baseline.sql)和 OpenAPI 尚不含 `TIMED_OUT`。

整改：三种活跃状态逐一验证过期后原值不变、附加核对、无结束时间和失败审计；既有终态不变。新增迁移而非编辑历史 SQL。覆盖监管正常不计时、首次截止冻结、重启与重复扫描、全节点离线、恢复监管、到期与真实结果竞态、迟到成功只补录不改统计。与 D04 联验后才开放超时释放。

<a id="d04"></a>

### D04 额度与目标冲突（Q9、Q12、Q14、Q16、Q17）

> **2026-12-21 本地复核**　[增量记录](#2026-12-21-本地增量复核)已覆盖核对超时释放逻辑容量、保留写入保护和冲突队首跳过。不能据此认定人工解除或真实恢复已通过。

**初审时部分实现。** [容量判定](../../internal/server/store/scheduling_admission.go)和[领取事务](../../internal/server/store/execution_claim.go)已有预算与排序，[并发测试](../../internal/server/store/scheduling_policy_test.go)不证明不同节点对同一目标互斥。现有核对占用逻辑不能直接用于已超时后的写入保护。

整改：按 [ADR-0003](../adr/0003-write-conflicts.md)在领取事务复核逻辑范围。并发领取同一映射表只能一个成功；覆盖跨导入类型、整库、父子目录和对象前缀。冲突队首可跳过但保留排位，预算不足不套用该例外。到期额度只释放一次，重叠写入仍阻止，无关任务继续，节点仅恢复心跳不能解除。

<a id="d05"></a>

### D05 人工解除（Q15、Q19、Q21）

**能力待落实。** [权限契约](access-control-contract.md)和[维护手册](deployment-operations.md)中的审计读取授权不是解除授权。授权生命周期以 [ADR-0003](../adr/0003-write-conflicts.md#人工解除权限)为准。

整改：默认关闭；验证普通管理员、审计读取者、错误任务、无外部依据、重放和并发使用均不能额外解除。单个授权仅消费一次，解除、消费和审计一致，失败不得留下解除结果，不改原终态或其他冲突。

<a id="d06"></a>

### D06 等待原因与复检（Q18、Q30–Q32）

> **2026-12-21 本地增量**　已移除领取时的检查点有效期豁免。证明到期后原任务保留等待记录，不分配执行或预算。当前尚无恢复场景自动复检，不能把等待视为已复检。轮换原因与新建资格已在列表、详情和草稿来源间核对，工作台按服务端操作资格引导重新提交。详情已支持同时展示轮换、节点待核对、写入冲突、节点离线及预检查过期。自动复检仍待完成。

**初审记录（2026-12-16）。** [导出契约](export-general-contract.md)和[领取查询](../../internal/server/store/execution_claim.go)仍对 `CHECKPOINT_RESUME` 豁免 TTL；[调度契约](scheduling-policy-contract.md)和接口 `schedulingWaitReason` 只表达单项约束。[派生测试](../../internal/server/store/task_derivation_source_equivalence_test.go)覆盖来源与事务，不等于恢复复检。

整改：原绑定和授权有效时才做必要复检，恢复场景不能强制空目录。过期证明不得直接领取，复检失败不循环。凭据更新和节点离线并存时，列表优先提示需处理，详情列可披露原因，节点恢复不自行启动；不得泄露其他任务信息。检查点继续的复检规则不新增普通导入或旁路执行能力。

<a id="d07"></a>

### D07 凭据轮换（Q20）

> **2026-12-17 本地复核**　[新领取](../../internal/server/store/execution_claim.go)与[执行解析](../../internal/server/store/execution_secrets.go)共用数据库及对象存储修订校验。新增[合成反例](../../internal/server/store/execution_credential_rotation_test.go)覆盖跳过失效任务、直接读取存储材料、完成和成功重放前轮换、审计失败回滚。下文关于 `SUPERSEDED` 的描述保留初审时点。
>
> **2026-12-17 启动与轮换互斥**　[交付回执](../../internal/server/store/execution_secrets.go)与[数据库轮换](../../internal/server/store/data_sources.go)、[对象存储轮换](../../internal/server/store/storage_credentials.go)通过写事务串行判定。交付后启动事实不明时，按[补充决定](../adr/0004-credential-rotation.md#启动事实未确认时的轮换冲突)返回冲突。[预检查反例](../../internal/server/store/precheck_secret_resolution_equivalence_test.go)另覆盖轮换后读取、响应及重放。启动回执丢失后仍须恢复核对，不能靠租约过期解除冲突。排队受阻提示、重提引导、立即撤销与恢复核对仍需独立验收。

**初审时契约与两类凭据实现不一致。** [凭据契约第 7 节](credential-access-security-contract.md)允许特定旧修订继续解析；[执行解析](../../internal/server/store/execution_secrets.go)数据库要求 `ACTIVE`，对象存储两项仍接受 `SUPERSEDED`。后者是查询条件差异，不等于已实测旧密钥成功启动。

整改：按 [ADR-0004](../adr/0004-credential-rotation.md)统一数据库与对象存储，分别验证排队、领取后解析前、解析后启动前、已启动、启动回执丢失及立即撤销。轮换后不使用旧值启动、不静默换新、不自动终止已启动任务；无法确认启动时转核对。不能只改领取查询，须核查 Agent 启动边界。用合成材料并检查输出无秘密。

<a id="d08"></a>

### D08 日志和审计（Q22–Q26）

**部分实现且有数据约束。** [普通日志清理](../../internal/server/store/log_retention.go)的候选与删除复核均只含三类终态；[既有测试](../../internal/server/store/log_retention_test.go)保护待核对日志。基线 `audit_events_no_delete` 和 `audit_events_no_update` 禁止普通修改，不得为清理直接撤掉保护。

整改：按 [ADR-0005](../adr/0005-log-and-audit-retention.md)区分普通日志、在线审计、六类关键证据。验证超时起算、迟到结果不重置、无最低期限、归档失败、摘要不符及重复清理。后几种失败场景必须保留在线记录；成功时只清理匹配批次，普通接口仍不可删改。不得拿现有记录试删。

<a id="d09"></a>

### D09 任务中心与首页（Q27–Q29）

**2026-12-21 静态复核。** [首页查询](../../internal/server/store/overview.go)已将失败与已超时纳入最近异常，趋势单列超时。[列表测试](../../web/src/workbench/tasks/taskListPresentation.test.ts)已区分九种状态与未知值，并限制超时任务操作。任务中心状态图按[取消判定](../../internal/server/execution/cancellation.go)区分未分发、请求停止和待核对。浏览器同屏展示、下钻范围及迟到结果统计仍需端到端验收。

**初审时展示与测试偏差。** [首页查询](../../internal/server/store/overview.go)最近异常任务只查失败；[列表测试](../../web/src/workbench/tasks/taskListPresentation.test.ts)仍断言八种状态，未知值显示核对中。[任务中心状态图](../02-design/task-center-module.md)将等待取消统一画为取消中，[仓储测试](../../internal/server/store/store_test.go)则证实未分发任务可直接取消。

整改：分开未分发且无需核对、已领取和待核对的取消路径。同屏验证未知、核对中、已超时；未知不开放状态操作，超时只允许授权查看、脱敏复制和新建复检，不直接重跑。四卡不变，超时独立分桶，下钻范围一致，迟到结果不重复统计。

<a id="d10"></a>

### D10 历史快照（Q33、Q34）

**缺少分情形验收。** [快照接口](../../internal/server/httpapi/task_queries.go)读取失败返回 `TASK_SNAPSHOT_UNAVAILABLE`；[普通导入](../../internal/server/store/normal_import_reuse.go)与[旁路导入](../../internal/server/store/direct_load_reuse.go)复用要求版本匹配。不能把临时读取故障认作兼容问题。

整改：分别测试无权、暂时不可读、部分不可解析、已知参数退役、依赖不明。仅在完整解析且依赖可判定时允许兼容草稿，列明差异后重验；不复制凭据和证明，不回写旧快照。未知结构不直接展示原文。

<a id="d11"></a>

### D11 升级与回退（Q35–Q38）

**当前许可与未来能力不同。** [运维手册](deployment-operations.md)要求 v2 独立新装；[Windows](../../scripts/distribution/manage.ps1)和 [Linux](../../scripts/distribution/start.sh)仍提供升级分支。[试启动测试](../../internal/server/deployment/upgrade_state_test.go)验证隔离及成对恢复，不证明多组件升级可用。

整改：先核实入口对不支持路径是否拒绝，未验证路径不得宣称开放。未来按 [ADR-0007](../adr/0007-offline-upgrades.md)测试冻结与领取竞态、残留进程、节点分批升级、旧节点隔离、提交回执丢失。提交或开放后不自动覆盖旧库；整套恢复后实测 HTTP、身份和数据，确认外部写入不被重复执行。

<a id="d12"></a>

### D12 备份生命周期（Q39–Q44）

**已有底层快照，未证明整套灾备。** [SQLite 快照](../../internal/server/store/sqlite_backup.go)持写锁生成并验证文件；[升级副本](../../internal/server/deployment/upgrade_state.go)不含身份和根密钥。临时副本不能充当长期恢复备份。

整改：测备份对续租和状态写入的影响；验证默认关闭、登记目录边界、重入、校验失败、连续失败后保留最近三份有效副本、受保护副本不轮换。独立验证跨机器密钥恢复、HTTP、身份与数据；演练环境不得接收真实任务。

<a id="d13"></a>

### D13 备份导航与授权（Q45、Q46）

**产品增量。** DEC-062 的四个子页已被 DEC-064 的四个页签取代，[现行路由](../../web/src/router/index.ts)尚未体现第五页签。按 [ADR-0008](../adr/0008-backup-and-recovery.md#工作台入口与权限)增补，不恢复旧导航。

整改：分别验证无权、普通设置管理、备份查看、备份管理及单项维护授权。直调接口和界面同样拒绝越权；禁止任意路径、完整敏感下载、浏览器恢复及通过审计泄露秘密。

<a id="d14"></a>

### D14 存储故障保护（Q47、Q48）

**范围待核。** [导出路径预检](parameter-command-contract.md)与平台容量判定不能证明控制面、备份盘和 Agent 目录共盘时的影响范围。不得据此认定已有全局保护。

整改：用合成故障区分独立备份失败、共享卷、节点目录不足、根密钥不可用、必要写入失败及库损坏。普通备份失败不终止任务；控制面失去可靠持久化时拒绝新执行，保留在途事实。不自动删文件、改派或换目标。

<a id="d15"></a>

### D15 发布范围与证据（Q49–Q51、Q53）

**2026-12-21 文档复核。** [任务地图](development-task-map.md#构建目标与四环境验收)与[技术栈](technology-stack.md#51-构建产物与正式环境矩阵)均区分三个构建目标和四个验收环境；[交叉构建](../../.github/workflows/ci.yml)不是原生验收。旧候选整体结论不可继承，未受影响的专项按 [ADR-0009](../adr/0009-release-gates.md)逐项论证。

整改：候选清单逐环境列版本、包摘要、核心三类真实任务、业务结果、专项来源、未验证项和阻断缺陷。用缺一项强制证据、共用 ARM 包、S0、局部 S1 和无法判断影响范围作反例。无当前候选基线不放行。

<a id="d16"></a>

### D16 正式能力门禁（Q52）

**待逐入口核实。** [真实验证准入](development-readiness-closure.md)定义验证权限，不是正式包能力清单。仅有页面隐藏、工具参数白名单或某一历史成功组合，均不能证明所有执行入口受控。

整改：从 D01 矩阵抽取已准入和未准入组合，覆盖向导、直接请求、历史配置、模板、派生及领取。未准入请求须由服务端拒绝，不能靠普通设置重开。开发验证开关不得成为正式绕行路径。

## 分批实施与退出条件

以下是初审时的工程建议，不是本轮文档工作清单，也不表示各批已获准实施。

| 顺序 | 事项与依赖 | 完成判据 |
| --- | --- | --- |
| 1 口径与高风险反例 | D01、D02、D03、D07、D16；先查调用方，冻结当前失败样例 | 现行与历史条款可辨，路由逐方法对照，旧行为可复现，新预期有明确反例。 |
| 2 执行安全 | D07、D03、D04、D05、D06、D14、D16；先确定状态与持久化，再改领取、协议和恢复 | 合成验证覆盖重启、竞态、授权失效和重复投递；无核对误判、双写或越权。 |
| 3 消费端与保留 | D08、D09、D10；依赖状态、权限与证据模型 | 迁移、API、页面和日志对同一任务结论一致，拒绝路径与关键证据保护通过。 |
| 4 运维 | D12、D13、D11；先验证恢复材料与权限，再验证升级 | 隔离演练证明可恢复，提交前后失败路径分别验证；未验收前仍限现行新装。 |
| 5 候选核验 | D15 汇总各批，复核 D16 | 公共门禁及拟放行环境分别有证据。未经授权的真实验证保持待验，不以合成结果替代。 |

## 初审验证记录（2026-12-16）

本地定向 Go 测试通过：`internal/server/execution` 的过期和预算，`internal/server/store` 的排队与活跃取消、调度并发及撤权、日志保留、派生来源及快照备份，`internal/server/deployment` 的两项升级状态测试，以及 `contracts` 中 `TestOpenAPI*`。其中 D02、D03 的通过恰好复现旧要求。前端断言仅静态核对；未运行全量回归、官方工具、外部探测、实际安装升级或跨机器演练。

## 2026-12-21 本地增量复核

基于未提交的 v2 工作树（HEAD 为 e58cd65），下列结果更新 D03、D04、D07 的初审判断，保留上文历史记录。本次使用临时数据库与合成依赖。

- D03：复现并修复启动慢已标记核对、随后 Agent 重启却未冻结期限的问题。[调度扫描回归](../../internal/server/store/reconciliation_timeout_test.go)覆盖单纯启动慢不计时、首次失联按默认 24 小时冻结、策略缩短与再次重启不重置、数据库重开、截止前后及重复扫描。已验证[迟到结果](../../internal/server/store/execution_recovery_events_test.go)只补录，保留平台超时终态。
- D04：[冲突回归](../../internal/server/store/write_conflict_test.go)覆盖同表并发互斥、冲突队首跳过、预算不足保序及停止前保护。另验证超时审计失败回滚，重试成功后平台占用归零、目标仍受保护。尚未覆盖真实跨主机恢复和人工解除。
- D07：[执行轮换](../../internal/server/store/execution_credential_rotation_test.go)及预检查轮换定向测试通过。前端首页、任务、调度和首页接口单元测试通过；浏览器端重提引导与实际执行仍需另验。

上述记录不构成全仓回归、真实任务或平台放行结论。
