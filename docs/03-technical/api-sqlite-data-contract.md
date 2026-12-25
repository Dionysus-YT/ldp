# 首条切片 API 与 SQLite 数据模型最小契约

> 路径声明查 [OpenAPI](../../contracts/openapi.json)，可调用性须逐方法核对路由。模板集合 POST、单项 GET、旧任务日志下载以及 Agent 核对和释放共五项不是已确认可用入口，详见 [D02](decision-audit.md#d02)，新库查 [LDP 迁移](../../migrations/README.md)。下文 v1 路由、旧编号迁移及首条切片表集仅供历史对照，不可用于初始化当前库。

> 2026-11-05 数据源列表及详情在同一查询内读取操作资格。任务中心、首页、节点任务统计和草稿查询使用 `0044` 的等待任务与读取索引。执行节点列表提供可选 `diskUsage`，只返回已核验的磁盘总量和可用量，目录及摘要仍留在原授权范围内。见[模块整改记录](evidence/module-performance-2026-11-05.md)。

2026-11-02 当前账户由部署认证适配器提供 `GET /api/v1/session` 与 `POST /api/v1/session/password`，协议以 OpenAPI 和[账户安全契约](credential-access-security-contract.md#当前账户与修改密码)为准。修改原部署配置中的盐和派生校验值，不增加 SQLite 表、迁移、主体选择或密码字段；成功撤销全部浏览器会话，业务归属保持不变。

> 2026-11-02 模板中心实施在现役列表安全摘要中新增只读 availableActions（CREATE_DRAFT、RENAME、DELETE），分别复验当前使用与管理职责；不授予底层数据源/节点或来源任务权限。旧服务缺失时前端只读，未知或重复资格拒绝。OpenAPI 同步该投影，不新增路由、表或迁移。保存/创建的请求摘要统一包含精确名称或目标绑定，浏览器会话保留原键、30 秒等待上限与结果未知状态，已创建后的导航失败只重开草稿；不生成新键盲补写。历史版本的未决键发生冲突时先核对，不改写旧回执。范围及本地验收见[模板中心](../02-design/template-center-module.md)与[证据](evidence/template-center-2026-11-02.md)，没有安装服务、升级现役 SQLite 或新增真实验证。

> 2026-11-02 Oracle 对象目录、草稿表达式和 Agent 预检查扩展 PACKAGE/TRIGGER/SYNONYM/PUBLIC_SYNONYM/TYPE。ALL 按模式要求完整五类或十类，目录分组上限和类型数量上限为 10，不限制对象名称数量；单类失败不返回对象名。0043 仅前向增加受约束 catalog_oracle_object_type 列，旧列/迁移与历史记录保持。源码链为 43 项迁移、43 张 STRICT 表；未升级现役库。新增对象的完整配置使用独立 v13，MySQL 与 DATA_ONLY 的可执行配置拒绝新增类型；既有认证、授权、租约和幂等边界不变。详见[通用契约](export-general-contract.md#2026-11-02-oracle-指定对象补齐)。

> 2026-10-28 远端结果读取：浏览器任务执行摘要按可信 outputLocation.kind 投影。LOCAL 保留精确 fileCount/totalBytes/files；OSS/S3/COS/OBS 固定为 null，兼容读取旧持久化 0/空数组但不改写旧事件。导出未知输出类型省略整个 resultSummary；普通/旁路导入没有输出位置，仍保留其既有导入结果结论，前端不显示为导出文件证据；远端 VERIFIED 仅证明受控工具成功，不能声称远端对象已逐项验证。

> 2026-10-27 Schema 策略沿用现有可选 boolean `ddlBehavior.compactSchema`，不新增 HTTP 路径、字段或迁移。新建/明确保存 MySQL retainSchema 配置时使用不可变 v12 并保留派生的 false；DATA_ONLY 显式值、retain/native true 冲突及独立 false 返回 422。原版本只读预览和冻结任务保持原命令/指纹，明确更新产生新修订并失效旧预检，见[通用导出契约](export-general-contract.md#2026-10-27-mysql-保留-schema-的结构策略)和[验收](evidence/export-retain-schema-2026-10-26.md)。

> 2026-10-26 单管理员首次审计授予采用独立部署命令，不新增 HTTP 路径、认证主体或通用授权接口。0042 为既有 subject_permission_versions 增加 audit_bootstrap_consumed，保护使用证据不可重置/删除；只回填已有或曾经获授审计的初始身份，不增加任何授予。当前源码链为 42 项迁移、43 张 STRICT 表。授予、版本、未提交证明失效、标记及 PERMISSION_INITIAL_AUDIT_GRANTED 审计原子提交；普通管理员显式授予或撤销初始身份审计时也消耗该入口。现役库不随源码修改自动升级，边界见 [DEC-065](../01-product/decisions.md#dec-065-单管理员首版与一次性审计读取授予)。

> 2026-10-24 工具状态新增只读 `GET /api/v1/settings/tools`，复验当前持久系统管理员，仅读实际内置目录与模块目标。没有设置写入、节点事实查询或新迁移，当前仍为 39 项迁移、41 张 STRICT 表；OpenAPI 118 项操作，见[工具与兼容契约](tool-compatibility-contract.md)。

> 2026-10-24 安全状态新增只读 `GET /api/v1/settings/security`，由当前持久系统管理员授权，读取前后复验；只返回启动配置和非秘密安全元信息，没有写接口、迁移或业务数据访问，详见[安全契约](security-policy-contract.md)。本机开发实例已按一致备份、正常停服、删除旧成品、源码重建及恢复流程升级到 39 项迁移，业务记录与身份绑定保留；该安装事实取代下文同日切片尚未迁移的历史状态，不提升真实任务或平台发布门禁。

> 2026-10-24 候选顺序使用独立 `GET/PATCH /api/v1/settings/scheduling/candidates`、迁移 0039 与独立修订；当前链为 39 项迁移、41 张 STRICT 表。`EXISTING/ONLINE_FIRST` 仅影响下次三类任务候选读取，不自动选中或改派；配置、审计、幂等原子提交。普通/旁路以 `candidateOrder=platform` 请求同快照授权节点与预算，先限制精确 NODE_MANAGE 范围再解析事实，不附加任务汇总，隐藏坏数据不影响候选。导出仍沿用 NODE_USE 精简投影，排序只在授权后读取最小心跳并返回前复验；管理与连接测试列表顺序不变。详见[调度契约](scheduling-policy-contract.md)，尚未迁移现役库。

> 2026-10-24 时间策略使用独立修订与 `GET/PATCH /api/v1/settings/scheduling/timing`，不要求先设置平台并发。0038 新增窄单例和按 Agent/任务类型的检查时点，执行只增加不可改写的可空启动期限；历史不回填。当前 38 项迁移、40 张 STRICT 表，配置、审计及回执原子提交，检查时点与领取同事务。旧合成领取先取得 SQLite 写意图再读取策略，避免跨连接读快照升级冲突，保留一次成功/一次已领取语义。详见[调度契约](scheduling-policy-contract.md)，未迁移现役库。

> 2026-10-24 调度首批新增 `GET/PATCH /api/v1/settings/scheduling` 与迁移 0037 独立单例。初始空上限为明确未配置状态，不替代既有节点预算；首次设置后为 1–1024。策略、版本、审计、幂等短事务提交，新领取在同一写事务读取上限与全局占用。任务执行投影可含固定等待原因；全局数量按现有任务权限裁剪且响应前复验。完整迁移链为 37 项、38 张 STRICT 表，仅临时 SQLite 验证，详见[调度契约](scheduling-policy-contract.md)。

> 2026-10-23 普通日志保留设置：新增独立 `GET/PATCH /api/v1/settings/log-retention` 与前向迁移 0036 单例覆盖表；空覆盖继承部署配置，SQLite 显式覆盖优先。版本、策略、审计、幂等回执原子提交，写失败不部分保存；只返回普通日志安全投影，不返回部署设置。详情见[保留设置契约](log-retention-settings-contract.md)。本轮仅隔离验证，不代表现役数据库已迁移。

> 2026-10-23 权限配置首批：已有认证主体投影、固定角色和精确对象范围使用独立有界读取及原子全量替换接口。0035 增加权限版本、模板范围和首次插入冻结授权字段；成功授权、版本、未提交预检查失效、审计和幂等在同一短事务，审计失败回滚。自身只读，未知/停用主体仅收缩，未接入能力拒绝新增。详见[权限配置契约](access-control-contract.md)。仅源码/隔离验证，不代表现役 SQLite 已迁移或多用户认证已上线。

> 2026-10-22 旁路三项修复：同一完整预检在串行写事务中只允许冻结一个任务，不新增迁移。原幂等键与原请求可读取已提交结果，换键或异内容返回 409；所有者 GET 预检增加可选 submittedTaskId，原任务名称/原键只供服务端内部比较。结构原因码仅限对应检查与 FAILED/UNKNOWN 状态，旧通用码保持读取兼容；详见[旁路契约](direct-load-contract.md#2026-10-22-提交与诊断修复)。

> 数据源创建和更新接受 `ODP` 或 `OBSERVER_DIRECT`，两者都保存结构化租户，直连的集群字段须为空。2026-11-18，导出和普通导入的候选、草稿、命令和预检查使用同一连接范围。预检查取密仍要求 Agent JDBC 成功事实，并核对当前凭据修订、用途、租约和对象授权。见 [DEC-058](../01-product/decisions.md#dec-058-单机旁路直连链路与数据源登记)。

> 2026-10-19 旁路开发：独立草稿、参数目录、命令预览、FILES/PREFLIGHT、受权限和预检查约束的提交及配置派生接口沿用浏览器身份、对象范围、CSRF、幂等与修订。0034 前向重建封闭枚举，保留历史记录及索引/触发器/外键；统一草稿分页增加旁路，旧导出端点隔离。冻结只接受独立配置、输入清单、安全配置投影指纹和当前九项绑定证明，RERUN 配置只读。本轮未升级现役 SQLite 或做真实 DLV，详见[旁路技术契约](direct-load-contract.md)。

> 2026-10-19 任务复用闭环：新增 GET /api/v1/task-drafts，由同一 SQL 所有权、筛选、游标和计数分页当前主体的导出/普通导入草稿；旧 export-drafts 保持导出限定。新增 config-templates 的列表、改名、删除与 create-draft，模板 taskType 显式且不可变；0032 在既有模板表增加类型及约束，历史默认导出。任务派生返回 taskType，普通导入沿用独立配置/检查入口并在提交时原子核对来源关系。正常复用不继承秘密、检查、风险确认或执行证据；load.ckpt 仍阻断。详见[普通导入复用契约](normal-import-contract.md#2026-10-19-草稿管理与历史配置复用)。

> 2026-10-17 导出内容手选补充：只有 EDITING 草稿允许 `contentSelection.contentKind=""`，按原值持久化和返回；READY 不允许空内容。空值不派生为 DATA_ONLY，不进入命令或执行快照。沿用既有草稿 JSON 与修订，不新增迁移，详见[通用导出契约](export-general-contract.md#2026-10-17-未完成草稿与导入交互同步)。

> 2026-10-17 导出未完成草稿：v6 增加可选 `draftState=EDITING|READY`，缺省为完整校验；EDITING 文档及独立 `export-draft-edit-v1` 能力标记成对持久化。复用既有 `export_drafts` 的可空 node_id，不新增或改写迁移。源引用必须已授权、启用且测试成功，节点可空；无来源任务的编辑草稿允许授权重绑定，补齐后同 ID/If-Match 原子提升为完整配置。保存修订、未用于任务的旧预检查失效和 `EXPORT_DRAFT_SAVED` 审计在同一事务；历史任务证据保留。编辑状态不提供列表 SUBMIT，HTTP 及 Store 独立禁止预检查和提交；详细格式和边界见[通用导出契约](export-general-contract.md#2026-10-17-未完成草稿与导入交互同步)。仅源码与隔离验证，不代表现役服务已安装。

> 2026-10-16 节点自动复验：当前 agents 使用受约束的 environment_inspection_authorized 布尔字段，旧行默认为 0，不改写历史迁移。批准接入时授予固定复验权限；存量节点明确授权检查在同一事务写入 ACTIVE Agent 授权及检查绑定，关联重放不恢复撤销范围。自动/手动检查保留管理状态，启用和新执行领取复核持续授权。浏览器 environmentStatus 增加 UNCONFIRMED，ENVIRONMENT_CHECK_AUTHORIZATION_REQUIRED 表示待授权，TOOL_RUNTIME_UNAVAILABLE 表示证据待核验；已证实失败仍为 ABNORMAL。检查回执 PASSED/FAILED 枚举不变，完整证据与结论原子保存，旧版仅布局通过回执拒绝。实施与限制见[自动复验证据](evidence/execution-node-auto-inspection-2026-10-16.md)。

> 2026-10-16 普通导入执行：不新增迁移。显式机器能力只领取相同 task_type，默认领取保持导出；配置及含可选 `metadataDigest` 的输入证据进入信封摘要。租约、秘密、取消、日志和事件复用既有短事务。结果以 `normalImport:true` 严格区分，不接受导出文件计数，也不以缺省零值返回浏览器结果；任务中心开放该类型创建、筛选及取消，派生/模板/检查点仍关闭。见 `contracts/normal-import.json` 与[技术契约](normal-import-contract.md)。

> 2026-10-16 普通导入命名补充：`:submit` 接收可选 `taskName`，空值服务端按目标库、格式、UTC 时间与任务 ID 生成，最多 200 个 Unicode 字符且无控制字符。名称写入 `NormalImportSnapshot.taskName` 并绑定幂等摘要，不改写已预检查的配置、指纹或数据库表结构；旧快照展示回退到 `config.taskName`。页面在提交确认弹窗编辑名称，进入第五步自动生成命令和预检查，接口仍沿用已保存修订。

> 2026-10-16 普通导入 G2 补充：独立 `/normal-import-drafts` 与 `/normal-import-prechecks` 使用普通导入配置与校验；0030 仅前向扩展历史草稿表的类型、预检查用途/输入清单及任务类型。导出所有读写限定自身类型，文件用途检查不能提交任务，普通导入冻结任务不能被导出 Worker 领取。类型化协议见 `contracts/normal-import.json`，详细契约与当前未实现项见[普通导入技术契约](normal-import-contract.md)。仅临时 SQLite 验证，未升级现役数据。

> 2026-10-14 任务中心阶段 2–3 补充：概览复用列表的冻结展示与服务端动作资格；授权派生数量及链接最多展开 100 条。快照提供五步字段白名单，路径仅创建者可见，凭据只标记脱敏；历史字段来源为 `UNKNOWN`，不透传原始 JSON。`GET /tasks/{id}/operations` 在当前任务范围合并任务审计白名单与执行事件，固定每页 50 条，游标绑定主体/任务，被拒绝事件标记 `DENIED`。`GET /export-drafts` 仅当前主体未提交且未删除草稿，关键字/计数/游标同一所有权范围；`DELETE /export-drafts/{id}` 要求 CSRF、If-Match、幂等键，原子复验提交与活动预检查租约后标记删除、失效预检查、登记审计及回执。0028 日志清理账本与 0029 草稿删除标记只经隔离 SQLite 验证；实施与限制见[收尾证据](evidence/task-center-phases2-3-2026-10-14.md)，不代表服务安装或现役数据升级已完成。

> 2026-10-14 草稿读取修复：v6 GET 的浏览器严格解码须保留已定义的读取开关、完整 timestampFormats、compressionLevel 和 ddlBehavior（含 sequencePolicy），避免读取后 PATCH 静默丢失活动参数。类型与序列枚举仍失败关闭，未知私有字段不传入编辑表单；业务回填继续归 exportFormMapping。MySQL 页面刷新已真实复验，其余读取形态与非法输入有合成反例；不改变 int64 SCN 的浏览器安全整数限制。见[真实 E2E 记录](evidence/export-mysql-e2e-2026-10-14.md)。

> 文档状态：首条纵向切片专项契约已确认，AD-R01～AD-R20 已确认
> 适用范围：私有 ODP 单表 CSV 导出首条切片
> 关联基线：TD-001～TD-008、TS-R01～TS-R14、PC-R01～PC-R15、AS-R01～AS-R16、CS-R01～CS-R18、TL-R01～TL-R18、LG-R01～LG-R20
> 实现状态：`0001` 的 20 表基线与当前迁移链仍只作为本机 SQLite 事实边界；F3.1 已在不新增表的前提下接入授权任务游标列表，F3.3 增加当前任务已持久化日志的分段索引、固定快照/增量游标和 SSE 断线续读代码及合成测试。该本机代码证据不等于 G3 完成；真实 Agent、真实工具、跨进程故障恢复和各项目标环境验证继续受 G3/G4 门禁约束
> 更新日期：2026-08-12

> 2026-10-12 节点详情诊断：`GET/PATCH /execution-nodes/{nodeId}`、固定环境检查和启用动作返回 `ExecutionNodeDetailEnvelope`。详情增加已保存 `environmentCheck` 的标识、请求/完成时间和绑定事实版本，以及只读 `agentDiagnostics` 的安全 Agent/协议标识、当前事实版本、两侧配置摘要、启动时间、安装版本及日志队列统计。活动执行从严格心跳观察与当前数据库租约、任务读取授权取交集后返回。列表不增加诊断明细，未知统计省略，空授权列表不暴露隐藏数量。
> 新采集项写入现有 `agents.facts_json` 当前快照，沿用心跳请求摘要/幂等、事务和重启恢复；没有迁移、新表或无限遥测历史。版本来源只允许固定元数据枚举，所有序号/容量限制在浏览器安全整数与固定队列上限内；结构错误、未知字段和矛盾值失败关闭。

> 同日完整采集增量：可选 host、完整固定 inspection、近期授权任务和节点活动进入严格详情模型。`AgentNodeEnvironmentInspectionCompletion` 替代此端点自由 payload 占位；完整清单仅接受十项固定类型、稳定结果码、固化绝对路径和纯版本标识。Direct Load 只允许三个已核对的非负毫秒值及安全投影指纹，真实零保留。
> 用户请求审计 safe_diff_json 增加 checkId/versionProbeAllowed 的类型化绑定，自动请求明确记录 false；完成时复验当前配置/事实版本、许可及 ACTIVE 主体，与检查状态原子写入 facts_json。下一次心跳幂等摘要仍只绑定请求本身，保留的 inspection 不进入请求摘要。无新迁移或表，历史数据不改写。
> 人工环境检查原子写入当前 ACTIVE Agent 的 facts_revision 至 environment_check_facts_revision，避免下一次同版本心跳因空绑定而替换成无版本查询许可的自动检查。完成回执同时匹配请求绑定与当前机器事实；真实漂移仍重新排队，自动请求保持 false。不回填历史请求，不更改迁移或权限模型。
> 近期任务复用 TaskListQuery 的 NodeID/SubjectID/可信 GlobalRead，最多五项，只返回状态、类型和时间。节点事件/操作各取已保存白名单审计的最近五项，不返回账号、safe_diff_json 或关联材料；检查来源独立按当前 checkId 读取，不能被近期窗口挤掉。读取失败省略，不把未知投影为零。

## 1. 目标与范围

> 2026-10-10 永久删除节点补充：新增 `0025_decouple_execution_node_history.sql` 将历史 FK 改向仅含 `node_id` 的不可变 `execution_node_references`；`execution_nodes` 只保存现存配置。历史任务/快照/执行/已完成预检查/事件/审计/日志不改写或级联删除；永久删除保留创建幂等回执并禁止重用同一 node_id，撤销机器身份与接入授权。未完成预检查、连接测试与目录请求失效，已有成功数据源连接事实不随节点配置删除而重写。两张预算证据表在新迁移中补齐 STRICT，记录与不可变约束保持。新前端固定调用 `:delete`；旧服务拒绝新路径而不会自动归档。当前只验证隔离 SQLite，不表示用户库已升级。

> 2026-10-10 执行节点接入补充：新增不可改写历史迁移 `0024_execution_resource_budget.sql`。节点 `execution_budget_policy_json` 保存可配置预留策略；Agent 新列 `execution_worker_limit/execution_workers_active` 保存并行事实，旧单任务 CHECK 列保留兼容，不重建被外键引用表。`execution_resource_allocations` 冻结每份执行的 heap/budget；`execution_claim_receipts` 保存原子领取幂等回执，两个表都禁止 UPDATE/DELETE。释放由可信事件派生，不按超时删除。预算策略修改不重写旧成本。
>
> 浏览器节点列表新增可选 `executionQuota`、`taskSummary` 及 `budgetPolicy/defaultJvmMemory`，不包含其他账号任务标识或任何秘密。任务列表新增可选 `nodeId/scope=MINE|ALL`：计数、列表、游标使用同一范围；ALL 须可信全局角色与读取能力共同授权，客户端参数不授予权限。普通账号默认沿用已授权任务范围，节点页本人链接额外裁剪到 MINE；全局管理员默认全局读取。详情和 SSE 重验身份与当前权限。API 结构详见 `contracts/openapi.json`，账号安全边界见[凭据与访问契约](credential-access-security-contract.md)。资源与 Worker 动态采样不失效环境绑定；旧 Agent 缺总内存或未知旧分配阻断新领取。未执行正式库迁移或安装服务，本地临时 SQLite 迁移验证不代表生产升级。

本契约把已经确认的领域和协议语义落到两层实现边界：

1. 浏览器、控制面与 Agent 之间有哪些最小 API；
2. 哪些事实必须进入 SQLite，哪些只进入分段文件或版本化发布资源；
3. 幂等、并发、不可变快照、租约、事件和审计由什么约束保证；
4. 数据库如何初始化、迁移、备份和跨平台验证。

首条切片只覆盖：

```text
已认证用户
→ 数据源新增/编辑/测试/启停
→ 单表 CSV 导出草稿
→ 所选 Agent 任务预检查
→ 脱敏命令预览
→ 幂等提交不可变任务
→ Agent 领取并执行
→ 状态、结果和脱敏日志查看/下载
```

本轮不设计普通导入、旁路导入、模板、定时调度、取消/重试、全量系统设置 API，也不创建 ORM 实体、GraphQL、通用工作流、通用远程命令或微服务间接口。

## 2. 本轮发现的既有契约缺口

产品基线要求“提交前”完成数据库对象、执行节点、工具环境和输出路径预检查；CS-R09 又要求由所选 Agent 验证节点到数据库的真实连接。现有 AS 契约只定义已提交任务的 `ClaimExecution`，无法承载提交前的远端检查。

本契约提出一个受控补充：

- 新增固定能力 `EXPORT_PREFLIGHT`，只执行登记的连接、对象、工具、路径和空间检查；
- 预检查绑定草稿 revision、规范配置指纹、数据源 credential revision、nodeId、Agent 和短租约；
- Agent 通过独立 `ClaimPrecheck` 主动领取，不接受 Shell、任意 SQL、任意路径浏览或工具命令；
- 预检查结果有有效期，草稿、权限、数据源、凭据、节点或工具事实变化后立即失效；
- 提交事务重新核对全部绑定值，不能把过期预检查升级为任务；
- 正式执行仍使用既有 `ClaimExecution`，预检查不创建 TaskExecution，也不占用任务 eventSeq。

AD-R09 已确认，本轮同步修订 AS/CS 契约。实现不得自行选择“控制面代检”或“先提交再检查”。

## 3. API 总体约定

### 3.1 接口域

| 接口域 | 前缀 | 身份 | 用途 |
|---|---|---|---|
| 浏览器业务 API | `/api/v2` | 已认证用户会话 | 页面查询和用户操作 |
| Agent 协议 API | `/agent/v2` | Agent 机器凭据 | 心跳、预检查、执行、事件、日志和秘密槽位 |

两个接口域使用不同认证中间件、请求模型、限流和审计策略。浏览器会话不能调用 Agent API；机器凭据不能调用业务 API。

### 3.2 数据格式

- HTTP + UTF-8 JSON；下载和 SSE 除外；
- JSON 字段使用 `camelCase`，枚举使用稳定大写标识；
- 控制面新建的浏览器资源 ID 与响应 `requestId` 使用规范小写 UUIDv4，不暴露 SQLite rowid；当前 Agent v2 实现由受认证 Agent 使用同一生成规则产生新的 `agentId`、`bootId` 与协议 `requestId`。这与旧版“外部 ID 均由服务端生成”的表述存在归属冲突，保留为 `TD-ID-01` 待技术决策；在决策前已持久化的非 UUID 旧标识只为恢复和重放保持不透明兼容，禁止原地重写。G3 新 Worker 的 `leaseId` 必须由共享 UUIDv4 生成器产生后再进入协议；
- 时间统一输出 RFC 3339 UTC，页面再按平台时区展示；
- 金额以外的计数使用 JSON 整数；可能超过 JavaScript 安全整数的字节数、行数在 API 中使用十进制字符串；
- 空值、缺失和空集合语义分开，更新接口不把“字段缺失”解释为空字符串；
- 浏览器 JSON 默认最大 1 MiB；Agent 事件/日志继续服从 AS/LG 批次上限；
- 浏览器写入遇到未知字段直接返回校验错误；Agent 关键字段按协议版本拒绝，只有明确登记为非关键的扩展字段才可忽略。

### 3.3 响应和追踪

成功响应至少携带 `requestId`；创建资源返回 `201` 和资源 ID，异步预检查返回 `202`。列表使用不透明游标，不返回无权对象的总数。

涉及数据源详情、命令、任务、日志、凭据状态或 Agent 事实的响应使用 `Cache-Control: no-store`。服务端日志只记录 requestId、路由模板、主体摘要、结果码和耗时，不记录请求/响应正文。

OpenAPI 3 文档是 API 结构契约来源；前后端类型从同一契约生成或校验，但 OpenAPI 不替代服务端业务、权限和状态测试。

## 4. 认证与授权边界

V1.0 不建设用户名密码库、组织、用户组、自定义角色或 IAM 平台。控制面只接收认证系统已经确认的稳定 `subjectId`，保存必要身份投影和授权绑定：

- 会话建立方式和首次管理员引导属于独立部署安全阻断项；本契约不默认信任任意 HTTP 用户头；
- Cookie 会话必须使用 Secure、HttpOnly、SameSite，并对写操作校验 CSRF；Token 方案不得把 Token 放入 URL；
- 每个 API 同时校验身份状态、固定角色/独立能力和对象范围；
- 任务本人访问是固定规则，数据源使用、数据源管理、节点使用和任务运维范围分开；
- 无权对象默认返回统一 `404`，避免用 `403`、数量或耗时帮助枚举；
- 权限加载失败时失败关闭，不使用前端缓存或空范围猜测放行。

## 5. 浏览器业务 API

### 5.1 会话、节点候选与最小声明配置

| 方法与路径 | 用途 | 关键规则 |
|---|---|---|
| `GET /api/v2/session` | 当前身份和有效能力摘要 | 不返回认证凭据；范围只给必要摘要 |
| `GET /api/v2/execution-nodes?eligibleFor=OBDUMPER_EXPORT` | 选择节点候选 | G2 只返回有权且管理状态启用的最小投影；候选不等于在线、工具、路径或提交保证，仍由预检查核对 |
| `GET /api/v2/execution-nodes?eligibleFor=DATA_SOURCE_CONNECTION_TEST` | 选择基础连接诊断节点 | 可返回有权、管理状态为 `DISABLED` 或 `ENABLED`、受认证 Agent 当前在线、平台匹配且容量空闲的最小投影；`MAINTENANCE`、`ARCHIVED` 或事实不完整节点拒绝，诊断候选不获得任务资格 |
| `GET /api/v2/agent-admissions` | 近期在线的待接入申请 | 仅节点管理员；返回申请 ID、机器名、平台、来源 IP 和识别码 |
| `GET /api/v2/execution-nodes/{nodeId}` | 读取最小配置与失败关闭状态投影 | 返回声明配置和管理状态；未有 Agent 事实时只返回 `PENDING`、`NEVER_CONNECTED`、`NOT_CHECKED`、`UNKNOWN` 与 `acceptsNewTasks=false`，不返回机器凭据 |
| `PATCH /api/v2/execution-nodes/{nodeId}` | 完整替换节点最小声明配置 | 需要 If-Match；请求仍只允许 `displayName`、`platform`、`allowedRoots`，保留既有管理状态，拒绝浏览器写入 Agent、心跳、环境、容量或管理状态 |
| `POST /api/v2/agent-admissions/{admissionId}:approve` | 确认接入 | 节点管理员、CSRF 和幂等键；仅提交 displayName、platform，平台必须匹配。原子创建禁用节点、绑定身份并授权固定环境复验 |
| `POST /api/v2/agent-admissions/{admissionId}:reject` | 拒绝接入 | 节点管理员、CSRF，空请求体；拒绝后身份不可重试恢复 |
| `POST /api/v2/execution-nodes/{nodeId}:delete` | 永久删除节点 | `If-Match`、CSRF 和节点管理范围必填；运行、待核对或未释放预算阻断；撤销机器凭据/接入授权并物理删除配置，历史证据保留；旧服务 404 时不得回退到旧自动归档 DELETE |
| `DELETE /api/v2/execution-nodes/{nodeId}` | 永久删除兼容入口 | 新服务与 `:delete` 相同；固定 `outcome=DELETED`、`revision=0`、`agentAccessRevoked`，绝不自动归档 |

这一组接口只形成 G2 的节点声明配置闭环，不形成固定环境检查、节点启停/维护或真实任务可执行性闭环。`GET /api/v2/execution-nodes?eligibleFor=OBDUMPER_EXPORT` 仍只读取既有 `ENABLED` 节点；本轮新建节点固定为 `DISABLED`，不能通过浏览器伪造成导出候选。基础连接诊断是独立例外：已关联且具有当前机器事实的 `DISABLED` 节点可以被选择执行诊断，以解除“必须先启用才能诊断、但启用又依赖验证”的循环；该例外不改变节点管理状态、`acceptsNewTasks` 或导出候选规则。

节点创建与更新共用严格的完整替换请求模型：

- `displayName`、`platform` 和 `allowedRoots` 必须同时出现，未知字段按浏览器 JSON 规则拒绝；
- `platform` 仅接受 `WINDOWS_AMD64`、`LINUX_AMD64` 或 `LINUX_ARM64`；
- `allowedRoots` 为 1 至 32 个不重复根目录。Windows 新配置必须使用 `/E:/exports` 正斜杠盘符路径，Linux 根目录必须以 `/` 开头；控制面把它们保存为节点侧不透明字符串，不作 URI 或跨平台转换；
- Agent、工具、心跳、环境、容量和管理状态均不是浏览器可写事实。受认证机器协议完成后，列表和详情只能投影最小关联、在线、平台匹配和容量摘要；固定环境检查完成前仍显示 `NOT_CHECKED` 且不能接收任务。

### 5.1.1 首页只读运行快照（2026-10-23）

`GET /api/v2/overview?range=24h|7d` 是固定浏览器只读入口，默认 `24h`。重复范围、未知参数、客户端主体/全局范围和其他窗口一律拒绝；浏览器、Agent 认证域保持隔离。响应结构见 OpenAPI 的 `OverviewReadResponse`，始终 `no-store`。

> 本节记录 2026-10-23 的首页切片。当前[首页查询](../../internal/server/store/overview.go)的终态总数还包含 `TIMED_OUT`，趋势单列已超时，最近异常同时查询失败和已超时；四张卡不变。见 [D09](decision-audit.md#d09)。

- **快照与权限：** 使用单个短只读 SQLite 事务读取当前身份投影、精确任务指标、终态分桶、本人重点任务、最近失败、节点事实与持久预算。没有新表、迁移、后台聚合或节点/数据库探测，也不读取日志文件、配置秘密或启动工具。任务沿用列表的本人、`TASK_OPERATE_BY_DATA_SOURCE` 与可信全局读取谓词；全局读取仍同时要求可信角色和能力。节点先只读取活动主体所需的标识并在事务外核对既有 `NODE_MANAGE`，只对通过的标识读取环境/预算事实，防止隐藏节点的坏数据通过错误差异泄露存在性；事务结束后再次授权，隔离读取期间的撤销，通过后才形成展示、数量、排序和异常条目。授权服务不进入 SQLite 事务。
- **时间口径：** 当前系统设置尚未提供生效时区，因此明确返回 `timeZone=UTC`、`timeZoneSource=BUILTIN_UTC`；不声称这是系统设置或浏览器偏好。快照与窗口边界统一为毫秒。今日按 UTC 自然日；24 小时窗口为精确过去 24 小时，按 UTC 整点切桶，非整点时保留首尾部分桶（至多 25 桶）；7 天从 6 天前 UTC 零点到快照时刻，按自然日分桶。所有窗口为 `[from,to)`，不改写任何原始事件时间。
- **指标与下钻：** 仅 `RUNNING` 和 `WAITING_SCHEDULE` 分别计入运行/等待；`STARTING`、`CANCELLING` 不混入。今日成功/失败与趋势只看终态及 `finished_at`；趋势总数包括 `SUCCEEDED`、`FAILED`、`CANCELLED`。任务列表新增 `finishedFrom/finishedTo` RFC 3339 半开区间筛选，列表、计数与游标绑定均使用相同谓词；首页卡片将精确边界带入任务中心，条件可见且可单独移除；趋势按下述 DEC-068 在独立分析弹窗使用相同筛选。既有创建/开始时间筛选语义不变。
- **有限事实列表：** 本人重点任务最多 5 条，仅本人创建，最近 24 小时失败优先，其次执行中、等待和最近完成，同组按更新时间排序；复用原进度证据与核对标记，不把 100% 解释为成功。可见节点先按不能接收、实际占用和采样时间排序，最多展示 5 条；完整可见数量在限量前计算。心跳、环境、容量和预算接收规则与节点页共用，不依据资源百分比新增健康判断。
- **异常覆盖：** 最近 24 小时失败按真实终态时间排序，一任务一条；节点不能接收使用本次快照核对时间，不能冒充历史状态转移事件。当前只覆盖 `TASK_STATE` 和已授权 `NODE_STATE`，最多 5 条；没有独立调度/工具日志检索或通用事件采集，不把无匹配提升为所有来源没有异常，也不提供不可用的日志中心下钻。
- **未知与范围：** 每个分区显式为 `READY/UNAVAILABLE/RESTRICTED`；只有 `READY` 有 `data`，读取失败不得返回零值或旧数据。没有任何可见节点时固定 `RESTRICTED` 且不带名称/数量，不区分未注册与隐藏对象。活动身份可读自己的空任务范围；身份投影不存在/停用统一拒绝且不查询对象。缺失认证/授权/读取依赖失败关闭。
- **受控摘要（2026-10-31）：** `summary` 继续由 `internal/server/overview.Describe` 唯一生成，省略零计数并优先异常、不能接收及非零等待/运行事实；部分不可用和受限范围不能被省略成正常。今日零失败时，已授权的有限异常列表仍可证明最近 24 小时存在失败，但不得按条目数推算总量；节点不能接收不得推断为离线。仅精简固定文案，不新增结构、读取、统计或授权能力。
- **刷新生命周期：** 当前工程取值为可见页面串行 30 秒刷新、90 秒标记快照过期，聚合请求 5 秒上限；不增加设置页面。完整请求失败保留上次整份快照并明确旧时间，部分失败整体替换为本次成功/不可用分区，禁止拼接旧新分区。范围切换期间保留整份旧快照并显式说明旧范围；切换 A → B → A、卸载、授权失效、迟到成功/失败/finally 均隔离。401/403 清除快照并停止自动读取，隐藏页面暂停轮询。

**首页分析呈现（2026-10-28 DEC-068）：** 指标仍下钻任务中心；趋势先在独立弹窗使用现有 `GET /api/v2/tasks` 的 `finishedFrom/finishedTo` 和可选终态筛选查询授权任务，详情链接沿用原对象权限。图表捕获的快照与任务列表的当前读取分别标明语义，不承诺跨请求事务一致；无效桶/窗口不发无筛选请求，失权清除弹窗和首页旧事实。不新增接口、字段、迁移或统计定义。

本切片只读取已有控制面事实，不提升 EX-V1、NIV、DLV、G3/G4、运行安装或真实工具支持状态。实现入口为 `internal/server/overview/`、`internal/server/store/overview.go`、`internal/server/httpapi/overview.go` 与 `web/src/workbench/overview/`。

### 5.2 数据源

| 方法与路径 | 用途 | 关键规则 |
|---|---|---|
| `GET /api/v2/data-sources` | 授权列表 | 管理页传 `limit=10`；支持 keyword（名称、主机、集群、租户，不区分大小写）、environment、state、compatibilityMode、connectionStatus。先逐项读取授权，再筛选和按 ID 稳定排序；响应 items、nextCursor（末页为空字符串）、total（授权筛选范围内数量）。游标绑定调用者和查询条件，每次重新授权；无查询参数保留旧调用的完整授权列表。只返回普通业务用户名，不返回 sys 账号、组合用户名或凭据材料 |
| `POST /api/v2/data-sources` | 新增 | 需要 `Idempotency-Key`；密码为仅写字段；业务与审计原子提交 |
| `GET /api/v2/data-sources/{dataSourceId}` | 详情 | 读取范围可获取最小详情；仅同时拥有同一对象数据源管理范围的主体可回显拆分保存的普通业务 `username`；不返回密码、密文、nonce、长度、sys 账号或 `<username>@<tenant>#<cluster>` 组合用户名 |
| `PATCH /api/v2/data-sources/{dataSourceId}` | 编辑/轮换密码 | 需要 `If-Match`；密码缺失表示不变，非空表示新 revision；成功响应复用已确认管理范围的详情投影，可回显普通业务 `username` |
| `POST /api/v2/data-sources/{dataSourceId}:test-connection` | 基础连接测试 | 提交明确 `nodeId`、`If-Match` 与幂等键后异步排队；允许符合当前机器事实的 `DISABLED` 或 `ENABLED` 节点，拒绝 `MAINTENANCE`/`ARCHIVED`；控制面不在 DB 事务中进行网络连接，结果标明测试节点与节点事实版本 |
| `POST /api/v2/data-sources/{dataSourceId}:disable` | 禁用 | 幂等状态操作；阻断新任务，不伪装取消运行任务 |
| `POST /api/v2/data-sources/{dataSourceId}:enable` | 启用 | 不自动恢复旧连接测试或预检查 |
| `DELETE /api/v2/data-sources/{dataSourceId}` | 永久删除 | `If-Match`、CSRF 和数据源管理范围必填；服务端在写事务内复验活动任务；等待调度、STARTING、RUNNING、CANCELLING 或状态待核对时返回 `DATA_SOURCE_DELETE_INELIGIBLE` 与当前 `lifecycleEligibility`（原因码 `UNFINISHED_TASKS_EXIST`），绝不自动归档；其他情况物理删除配置与凭据，保留历史记录，未完成连接测试及可用预检查失效 |
| `POST /api/v2/data-sources/{dataSourceId}:archive` | 显式归档 | `If-Match`、CSRF 和数据源管理范围必填；服务端在写事务内复验历史引用，有引用才归档；无引用返回 `DATA_SOURCE_ARCHIVE_INELIGIBLE` 与当前 `lifecycleEligibility`，不会退化为删除 |

数据源列表在服务端逐项通过读取范围校验后，返回拆分保存的普通业务 `username`，不需要额外的数据源管理范围。单个详情仍仅在服务端同时确认读取与管理范围时，才额外返回该字段；成功 `PATCH` 已在同一对象管理范围下执行，因此复用该详情投影。`lifecycleEligibility` 同样只在对象管理范围通过时返回，固定包含 enable、disable、delete、archive 四项服务端资格；其稳定原因码可说明当前动作受阻，`referenceCount` 只在管理范围且存在历史引用时出现，绝不返回引用对象标识。它不是服务端返回的可执行组合身份，服务端不得据此拼接或返回 `username@tenant` / `username@tenant#cluster`。创建、状态、删除和其他非详情响应仍不返回 `username`。任何数据源响应均不返回密码、密文、nonce、密码长度、sys 账号、sys 密码或凭据引用。连接测试只返回固定状态、节点、节点事实版本、完成时间和脱敏代码，不返回导入/导出权限、对象诊断、性能结论、SQL、JDBC URL、用户名、密码或异常原文。

### 5.3 导出草稿、预检查和提交

| 方法与路径 | 用途 | 关键规则 |
|---|---|---|
| `POST /api/v2/task-drafts/export` | 新建草稿 | 需要 `Idempotency-Key`；只接受首条切片字段 |
| `GET /api/v2/task-drafts/export/{draftId}` | 读取草稿 | 返回 revision、活动/阻断字段和失效原因 |
| `PATCH /api/v2/task-drafts/export/{draftId}` | 更新草稿 | 必须 `If-Match`；只保存草稿值，不生成提交事实 |
| `POST /api/v2/task-drafts/export/{draftId}:precheck` | 发起 Agent 预检查 | `202`；绑定当前 revision/fingerprint/node/credential；需要幂等键 |
| `GET /api/v2/prechecks/{precheckId}` | 查询预检查 | 返回分域结果、执行位置、时间、完整性和过期状态 |
| `POST /api/v2/task-drafts/export/{draftId}:preview` | 重算命令预览 | 不解析秘密；返回只隐藏密码的有序令牌、固定 `-p ******` 占位、指纹、阻断和证据版本；实际 argv 不含 `-p` |
| `POST /api/v2/task-drafts/export/{draftId}:submit` | 提交任务 | 需要 `If-Match` 和 `Idempotency-Key`；重算并原子冻结任务/审计 |

预检查采用轮询，不为短时操作新增 WebSocket/SSE。相同配置指纹可以在独立草稿或明确保存的新修订中创建不同任务；指纹不是业务唯一键。普通导入与导出同一草稿修订只允许冻结一个新任务，换幂等键或重新预检查不能重复冻结；冲突返回 `409 SUBMISSION_CONFLICT`。同一幂等键和相同请求摘要在当前授权仍成立时返回原任务，已消费证明过期不阻断成功回执恢复。

### 5.4 任务、执行和日志

| 方法与路径 | 用途 | 关键规则 |
|---|---|---|
| `GET /api/v2/tasks` | 授权任务列表 | 本人或 `TASK_OPERATE_BY_DATA_SOURCE` 数据源范围；`limit` 只允许 10、20、50，默认 10 的不透明游标分页；`totalPages` 只按同一授权范围与当前页大小计算，不返回全局任务总数、创建者标识、配置、命令、错误或日志；阶段/进度无可靠证据时明确返回 `UNAVAILABLE`。2026-10-14 按 DEC-050 增加 keyword、type、state、createdFrom/To、startedFrom/To、dataSourceId、environment、creatorId 筛选：只收窄授权范围，计数与列表共用同一谓词，游标绑定主体与全部条件；未知枚举、重复单值、倒置区间返回 400，非可信全局身份按他人 creatorId 返回 403。新增 displayName、冻结的 dataSourceName/environment/nodeName、dataSourceDeleted/nodeDeleted、creatorName、cancelRequested 与 availableActions；后者只是展示资格，全局只读身份不获得写操作，写接口仍各自复验 |
| `GET /api/v2/tasks/filter-options` | 任务筛选候选 | 只取当前授权任务中出现过的数据源、节点、环境，每类至多 100 个；只有可信全局读取身份获得创建人候选；不接受查询参数 |
| `GET /api/v2/tasks/{taskId}` | 任务概要 | 当前状态是执行事实投影，不覆盖提交快照 |
| `GET /api/v2/tasks/{taskId}/snapshot` | 不可变配置快照 | 仅必要非敏感数据和 credential revision 引用摘要 |
| `GET /api/v2/tasks/{taskId}/command-evidence` | 计划/实际命令证据 | 始终隐藏密码；不调用秘密解析 |
| `GET /api/v2/tasks/{taskId}/execution` | 执行、进程和结果事实 | 不把未知证据伪装成成功/失败 |
| `GET /api/v2/tasks/{taskId}/logs` | 日志快照查询 | `cursor` 继续固定水位，`after` 从最后可靠游标增量读取；两者主体/任务绑定且不能并用，不返回段路径、SQLite 行号或总数。正文已双层遮蔽秘密，并保留已确认的非秘密运行上下文 |
| `GET /api/v2/tasks/{taskId}/logs/stream` | 单活动任务 SSE | 只发送已双层完成秘密遮蔽且已持久化记录；正文保留与查询相同的非秘密运行上下文。每条事件 ID 是最后可靠游标，断线使用 `Last-Event-ID` 或 `after` 续读，不把重连写成采集完整 |
| `POST /api/v2/tasks/{taskId}/logs:download` | 旧规划，标记 `NOT_IMPLEMENTED`；现用 `POST /api/v2/logs/tasks:download` | 复用筛选和权限；服从 100,000 条/100 MiB 上限并审计 |
| `POST /api/v2/tasks/{taskId}:cancel` | 提交有界取消意图 | 要求 CSRF、`Idempotency-Key` 和任务创建者/`TASK_OPERATE_BY_DATA_SOURCE` 范围；排队任务立即取消，运行中任务进入 `CANCELLING`，不由浏览器直接终止进程 |

首条切片历史契约没有取消、重试、重新执行、检查点继续和任务删除 API；当前 Export v1 仅新增上述单任务取消入口，重试、重新执行、检查点继续和删除仍按各自契约受限。

### 5.4.1 工具进度安全投影（2026-10-19）

`GET /api/v2/tasks` 与 `GET /api/v2/tasks/{taskId}/execution` 共用 `TaskProgressRead`，只在原有授权范围内返回，沿用 `no-store`。无证据时 `stageEvidence=UNAVAILABLE`、`progressEvidence=UNAVAILABLE` 且省略 `progress`；阶段事实为 `RELIABLE/UNAVAILABLE`；数值事实为 `RELIABLE/PERCENT`。三种组合由 OpenAPI 与前端解码共同校验。

`progress` 只包含固定 `phase`、`updatedAt`、`incomplete`，数据阶段另有 0–100、最多两位小数的 `percent` 与安全非负整数 `completedTasks/runningTasks`；阶段完成事实不虚构百分比或计数。六种阶段为 `EXPORT_DATA/IMPORT_DATA` 和对应的 `SCHEMA_COMPLETE/RECORD_COMPLETE`。不返回原始日志、路径、对象名、ETA、行数或数据库写入量；100% 不触发成功。列表/详情使用同一投影和展示规则，失败、取消、缺口及核对中保留末次可信值。

新增前向迁移 `0033_execution_progress.sql`，仅在 `task_executions` 增加可空、`json_valid` 约束的 `progress_json`。内部摘要还保存固定版本及流/epoch/序号；无历史回填，不改写既有迁移。进度与批次索引同事务提交，不改变执行状态或修订，不增加网络/文件操作包围的长事务。升级顺序、源码入口和合成验证见[本轮证据](evidence/task-progress-2026-10-19.md)。

## 6. Agent 协议 API

首次关联交换后，Agent 请求使用机器凭据认证和 AS 通用信封。执行与预检查均通过 SQLite 持久租约领取。路径中的 ID 不能替代信封内 nodeId、agentId、bootId、requestId、租约和摘要交叉校验。历史预检查结果仍按原格式读取，新任务冻结要求现行完整证明。

### 6.1 既有执行协议落点

| 方法与路径 | 语义 |
|---|---|
| `POST /agent/v2/admissions:apply` | 首次报到与重试。机器凭据仅请求写入；202 等待审批或配置，200 返回已绑定身份与运行配置，401 拒绝 |
| `POST /agent/v2/heartbeats` | `Heartbeat`；仅有效 Agent Bearer，严格 `agent-v2/HEARTBEAT` 信封和最小环境事实 |
| `POST /agent/v2/executions:claim-next` | 按固定能力和当前机器租约事实在 SQLite 事务内领取。无候选返回 204 |
| `POST /agent/v2/executions/{executionId}:acknowledge-lease` | `AcknowledgeLease` |
| `POST /agent/v2/executions/{executionId}:renew-lease` | `RenewLease` |
| `POST /agent/v2/executions/{executionId}:poll-control` | 在同一有效租约内轮询固定取消意图；校验 execution、Agent、lease epoch、冻结信封摘要和租约有效期 |
| `POST /agent/v2/executions/{executionId}/secret-slots:resolve` | 有效租约内解析固定秘密槽位，响应 `no-store` |
| `POST /agent/v2/executions/{executionId}:events:append` | `AppendExecutionEvents` |
| `POST /agent/v2/executions/{executionId}:logs:append` | LG 已脱敏日志批次 |
| `POST /agent/v2/executions/{executionId}:logs:gap` | 无正文的日志序号缺口 |
| `POST /agent/v2/executions/{executionId}:reconcile` | `ReconcileExecution`（规划，未找到已接入路由） |
| `POST /agent/v2/executions/{executionId}:release` | `ReleaseTerminalExecution`（规划，未找到已接入路由） |

### 6.2 新增预检查协议落点

| 方法与路径 | 语义 |
|---|---|
| `POST /agent/v2/prechecks:claim-next` | `ClaimNextPrecheck`，在一个 SQLite 短事务中只领取明确绑定本节点的下一条 `EXPORT_PREFLIGHT`；严格 `agent-v2/EXPORT_PREFLIGHT_CLAIM_NEXT` 信封只允许固定 capability，不接受 precheckId、leaseId、路径、命令、SQL 或秘密；无工作返回 `204 No Content` 且不写回执，成功响应返回冻结 binding、bindingDigest、六项 checkSet |
| `POST /agent/v2/prechecks/{precheckId}:acknowledge-lease` | 严格 `agent-v2/EXPORT_PREFLIGHT_ACKNOWLEDGE_LEASE` 信封；确认 leaseId、leaseEpoch 和 bindingDigest，不重新发送或修改 binding |
| `POST /agent/v2/prechecks/{precheckId}/secret-slots:resolve` | 只解析已确认租约的固定 `DATABASE_CONNECTION`，或仅在对象存储输出的 `STORAGE_AUTH` 阶段解析冻结的 `STORAGE_CREDENTIAL`；两个槽位分别使用 requestId/摘要/回执，响应 `no-store` 且只短时存在于 Agent 内存 |
| `POST /agent/v2/prechecks/{precheckId}:complete` | 严格 `agent-v2/EXPORT_PREFLIGHT_COMPLETE` 信封；按固定顺序提交六项 `{check,status,evidenceCode}`，不接收独立 `succeeded`、任意文件、SQL、路径或命令 |

预检查和正式执行分别领取；Agent 同时只运行一个执行工作，预检查是否占用空闲容量由固定规则决定。控制面不主动连接 Agent，不增加入站端口。

`0007` 的 `agent_precheck_receipts` 为每个 Agent 的 claim、acknowledge、complete 保存请求摘要、租约和安全状态投影。相同 `agentId + requestId + 请求摘要` 在控制面重启后必须返回原确认；同一 `agentId + requestId` 而摘要不同必须失败关闭，不能覆盖或新建租约。`precheck_runs` 持有当前租约、冻结 binding、bindingDigest、节点事实版本，以及 `0019` 增加的可选 `storage_credential_id/revision`；后者只冻结引用，不保存密钥明文，且仅对象存储输出草稿绑定凭据时存在。`agent_precheck_secret_resolution_receipts` 对数据库和存储槽位分别记录 requestId/摘要/授权结果，不能把两个槽位合并为一次秘密响应。acknowledge 只增加回执确认，不能把 `LEASED` 改写为成功。租约到期一律使用控制面时钟：迟到的 acknowledge 或 complete 不能改变通过状态，迟到 complete 只能得到/记录 `EXPIRED` 的安全结论，并与该 Agent 请求的 `EXPORT_PRECHECK_COMPLETION_EXPIRED` 审计事实同事务持久化。

六项结果的 `evidenceCode` 不是自由文本或正则字段，合法检查、状态与证据码的组合以共享 `internal/precheckcontract/contract.go` 和 OpenAPI 为准。2026-10-13 新增 `PRECHECK_BLOCKED_BY_TOOL`、`PRECHECK_BLOCKED_BY_DATABASE`、`PRECHECK_BLOCKED_BY_STORAGE_CONNECTIVITY`、`PRECHECK_BLOCKED_BY_OUTPUT_PATH`：只允许对应依赖项的 UNKNOWN，说明未执行；既有不可用码说明无法取得可验证结论。两类 UNKNOWN 均阻断提交，不新增业务状态或迁移。OBJECT_ACCESS 的冻结对象及数据库级投影语义见 Agent 契约，不持久化对象名称、查询文本、结果行或数据库错误。新增固定检查或证据码必须同步共享契约、OpenAPI 与负例测试；路径、SQL、命令、日志、错误原文或其编码形式均拒绝持久化。

### 6.3 关联与心跳的 G2 边界

- Agent 只向已配置的 HTTP 地址发送请求，关联后地址保存在受保护的机器身份中；禁止代理和重定向；
- 机器凭据只在 HTTP 边界的短时字节缓冲中存在。控制面只持久化 SHA-256 摘要，Agent 本机只以 AES-GCM 加密状态保存；
- 关联交换的响应丢失允许同一 `requestId` 重试。心跳保存最后一份请求标识和稳定摘要：同一请求重放返回原 `factsRevision`，同一标识但内容不同返回 `409 AGENT_HEARTBEAT_CONFLICT`；
- 环境摘要包含平台、Agent 版本、观测时间、Worker 容量、CPU/内存百分比及物理内存总量/可用量。浏览器授权节点摘要可选成对返回 `memoryTotalBytes/memoryAvailableBytes`：总量为正、可用量为非负安全整数且不超过总量，真实零可用量保留；旧 Agent 缺总量或非法采样整对省略，客户端拒绝部分缺失或精度溢出。已用量只由同一采样相减，不从百分比或执行预算反推。它不含工具或 Java 路径、磁盘路径、数据库连接、密码、命令、日志或任意文件内容；
- 关联、心跳、平台匹配或容量可用都不等于 `EXPORT_PREFLIGHT` 成功。节点的 `environmentStatus` 在固定检查完成前始终为 `NOT_CHECKED`，任务接收保持关闭。

## 7. 统一错误契约

错误响应固定为：

```json
{
  "requestId": "opaque-request-id",
  "code": "DRAFT_REVISION_CONFLICT",
  "message": "草稿已发生变化，请刷新后重试",
  "retryable": false,
  "fieldErrors": [],
  "safeDetails": {}
}
```

- `400`：JSON/协议结构错误、未知字段；
- `401`：身份或机器认证失败；
- `403`：主体已确认但平台级能力明确禁止，且不存在对象枚举风险；
- `404`：资源不存在或主体无权发现；
- `409`：状态冲突、幂等键内容冲突、批次/事件冲突；
- `412`：`If-Match` revision 已过期；
- `422`：字段、参数、预检查或提交门禁不通过；
- `429`：明确限流/容量保护；
- `503`：数据库繁忙超时、Agent/依赖暂时不可用或安全上下文无法建立。

错误不得包含 SQL、表名、堆栈、本地路径、完整用户名、密码、密文、命令原文或无权对象差异。`retryable=true` 只表示相同安全请求可以重试，不表示客户端可绕过 revision、预检查或租约。

## 8. 幂等与并发

### 8.1 浏览器操作

- 有创建副作用的 POST 要求 `Idempotency-Key`；键绑定主体、操作和规范请求摘要；
- 相同键与相同摘要返回原结果，相同键与不同摘要返回 `409 IDEMPOTENCY_CONFLICT`；
- 普通导入/导出提交以 `(draftId, draftRevision)` 在串行写事务中复验是否消费；任务、审计、回执原子提交。不对历史重复任务追加唯一约束、不回写旧记录。GET 草稿/检查可选 `submittedTaskId` 仅投影当前仍获授权的唯一受理结果；历史多任务不猜测恢复目标。响应丢失后客户端保留原键及原请求，已返回任务标识后只恢复导航。
- 存储凭据轮换在所有者与 ACTIVE 主体复验后，先核对幂等键、非秘密请求摘要、对象与原 `If-Match`，再检查新写入版本。成功重放返回当次修订与时间，不再次轮换或重复审计；后来发生其他轮换也不把旧回执伪装成最新。回执不保存秘密或秘密摘要。
- 首版浏览器幂等记录保留至少 24 小时；任务提交记录至少保留到任务创建事实可稳定查询；
- 草稿和数据源编辑使用 `If-Match: "rev-N"`，服务端执行 `WHERE revision=N` 的原子更新；
- 状态动作以当前状态作为条件，同状态重发返回当前结果，不重复审计成功动作。

### 8.2 Agent 操作

- requestId、eventId/eventSeq、日志来源序号和批次摘要分别去重，不能只靠 HTTP 请求 ID；关联材料与最近心跳请求使用专用摘要状态，不能复用浏览器主体的幂等记录；
- 预检查 claim、acknowledge、complete 使用 `agent_precheck_receipts` 的 `(agent_id, request_id)` 及请求摘要重放；同请求同摘要返回原租约/确认/终态，同请求异摘要返回冲突，控制面重启不得重新签发或提升预检查结果；
- 预检查租约以控制面时钟为准，过期后 `precheck_runs` 不再接受成功或失败提升；迟到 complete 只可留下 `EXPIRED` 回执及其 Agent 审计，不得绕过绑定摘要、epoch 或固定检查集；
- 同一任务最多一个 TaskExecution；数据库唯一约束确保并发领取只有一个成功；
- 事件必须外键绑定 executionId + leaseId + leaseEpoch，并按 executionId + eventSeq 唯一；
- 相同配置指纹允许形成不同 taskId，避免把用户明确的两次独立运行错误合并。

## 9. SQLite 数据边界

### 9.1 进入 SQLite

- 身份投影、固定授权绑定；
- 数据源非敏感连接信息和凭据密文修订；
- 节点、Agent 身份和当前运行事实；
- 草稿、预检查、不可变任务快照；
- execution、lease、事件、状态/结果投影，以及每个执行唯一的固定安全进度摘要；
- 幂等记录和审计事实；
- 日志流、段、批次、摘要、偏移和完整性索引。

### 9.2 不进入 SQLite

- 数据源密码明文、根密钥、Agent 机器凭据原值、关联材料原值；
- 包含密码原值的命令、未脱敏日志和工具原始文件；
- 导出 CSV 文件和 OBDUMPER 发布包；
- 每一条工具日志正文；
- 可由版本化发布资源确定的完整参数元数据正文。

参数元数据随应用以只读版本化资源发布，任务只保存精确版本和摘要。SQLite 不成为在线参数编辑器。

## 10. 首条切片最小表集

`0001` 基线为 20 张窄表；应用当前 `0007` 后为 21 张窄表，不对应 21 个服务或模块（EX-I6 切片经 `0014` 增加 `export_config_templates`，经 `0017` 增加对象存储凭据两表）：

| 表 | 作用 | 关键约束 |
|---|---|---|
| `schema_migrations` | 迁移版本、名称、校验和和应用时间 | version 主键；已应用校验和不可变化 |
| `auth_subjects` | 已认证身份只读投影 | 不保存密码；稳定外部 subject 唯一 |
| `subject_grants` | 五类固定角色和独立能力 | 固定枚举；不支持自定义角色/表达式 |
| `subject_object_scopes` | 数据源使用/管理、节点使用/管理、任务运维范围 | 主体+范围类型+对象唯一；无隐式全部 |
| `data_sources` | 非敏感连接、环境、状态、revision、最近测试摘要 | 名称按规范唯一；密码不在本表；引用后归档 |
| `credential_revisions` | AES-GCM 密文、nonce、keyId、AAD 元数据和状态 | credentialId+revision 唯一；绑定 dataSourceId |
| `execution_nodes` | G2 节点声明配置、管理状态、平台和允许根目录 | 创建固定 `DISABLED`；声明配置与 Agent 在线、环境和容量事实分开，浏览器不能修改管理状态 |
| `agent_admissions` | 机器申请、摘要、来源、最近报到和审批状态 | 仅保存单向凭据摘要；同一身份不得重复绑定，删除节点保留撤销记录 |
| `agents` | agentId、nodeId、凭据校验材料、boot/心跳/容量当前事实 | 一个有效 Agent 绑定一个节点；不存机器凭据原值 |
| `export_drafts` | 所有者、revision、首条切片草稿 JSON 和失效摘要 | 乐观锁；可编辑；不含密码 |
| `precheck_runs` | 草稿/指纹/节点/credential 绑定、节点事实版本、bindingDigest、领取 Agent、短租约、检查项 JSON、状态和有效期 | 不创建 TaskExecution；结果只对精确 binding、当前 epoch 和控制面时钟有效 |
| `agent_precheck_receipts` | claim、acknowledge、complete 的 Agent 请求摘要、租约、绑定摘要、到期与安全状态投影 | `(agentId,requestId)` 唯一；不保存秘密、路径、命令、SQL 或原始检查输出；用于重启后的同摘要重放及异摘要冲突检测 |
| `tasks` | 提交后的不可变快照、计划命令证据和版本摘要 | 禁止更新/删除；同 fingerprint 可多任务 |
| `task_executions` | task 一对一执行、节点/Agent、状态投影、进程和结果摘要 | taskId 唯一；状态更新有 revision |
| `execution_leases` | leaseId/epoch/Agent/控制面时间和状态 | execution+epoch 唯一；保留历史租约事实 |
| `execution_events` | 追加式状态/进程/终态事件 | eventId、execution+eventSeq 唯一；复合租约外键 |
| `request_idempotency` | 主体/操作/键、请求摘要和原资源结果 | 复合主键；不保存秘密请求正文 |
| `audit_events` | 主体、动作、对象、结果和非敏感差异 | 追加式；业务成功与审计同事务 |
| `audit_query_positions` | 审计追加水位技术索引 | 0041 回填；触发器与既有审计同事务追加，不复制差异或正文 |
| `log_streams` | 来源流、epoch、期望序号、采集和完整性状态 | stream+epoch 唯一 |
| `log_segments` | 分段文件标识、偏移范围、摘要、状态和保留期 | 不保存本地绝对路径或正文；封段不可变 |
| `log_batches` | 已确认批次序号范围、摘要、段偏移和 Gap 摘要 | 同流同 firstSeq 唯一；冲突拒绝 |
| `storage_credentials` | EX-I6 主体级对象存储凭据主表：displayName/provider/current_revision/revision（无任何秘密） | provider 只接受 OSS/S3/COS/OBS；创建/轮换受幂等键与 If-Match 乐观锁 |
| `storage_credential_revisions` | EX-I6 access-key/secret-key 分别加密的独立信封表（AAD 绑定 storageCredentialId/credentialId/revision/secretType） | `(storage_credential_id, revision, secret_type)` 唯一；状态 ACTIVE/SUPERSEDED/REVOKED |

已提交但尚无 `task_executions` 记录的任务派生为“等待调度”；领取成功后状态来自 `task_executions` 投影。任务状态不写回不可变 `tasks`，也不因列表查询临时修改历史快照。

`tasks` 通过 `storage_credential_id/storage_credential_revision` 只引用对象存储凭据标识与修订；密钥绝不进入该表。EX-I6 存储预检查的检查结果与本地六项共用 `precheck_runs.result_json`，按输出类型为本地六项或存储六项两种受控形态之一（2026-08-14）。

数据源连接测试使用单条当前 run、短租约和 Agent 回执保证控制面重启后的幂等与绑定复验；它不是通用任务或历史诊断表。`0022` 起同一短租约表以 `operation_kind` 区分基础连接测试与导出对象元数据查询；后者额外冻结数据库、兼容模式、对象类型、关键字，对象目录结果保存完整名称集合（无条数上限，探针响应预算 16 MiB）；数据库目录仍最多保存 100 个名称及截断标记，不能更新 `data_sources` 最近测试摘要，也不计入数据源或节点的历史引用资格；有效期过后由连接测试过期清理流程清空已保存对象名。仅已通过 G3 的基础 `AGENT_JDBC` 终态才能更新该摘要；G2 合成终态只用于协议验证，绝不成为启用或导出准入依据。`audit_events` 保存无秘密动作事实。Agent 心跳只更新当前事实，不保存无限心跳历史。显式日志缺口作为版本化 GAP 记录写入脱敏段，并在 `log_streams/log_batches` 保存摘要，不另建缺口表。

数据库目录在领域/API 中使用 `objectType=DATABASE` 且 `database` 为空。现役 `0022` 的 `catalog_object_type` CHECK 仅允许 `TABLE/VIEW` 或 `NULL`；Store 将数据库目录的对象类型以 `NULL` 存储，并只在 `operation_kind=EXPORT_OBJECT_CATALOG` 且数据库名为空时还原为 `DATABASE`。绑定摘要、Agent 租约和浏览器响应均使用还原后的领域值；历史迁移不原地修改。

`0023` 新增 `catalog_extended_object_type` 保存 `FUNCTION/PROCEDURE/SEQUENCE`，同时保留 `catalog_object_type=NULL` 的旧列约束。Store 对这三类以扩展列还原领域类型；表、视图及数据库的历史编码不变。指定对象草稿的每个表达式可带 `objectType`，跨分类时必须携带；预检查按冻结表达式顺序传递对象名和类型，非表对象通过固定 JDBC 元数据核对。

五类批量目录使用 `catalogObjectType=ALL`；在已有 0022/0023 约束下以“数据库非空且两类对象列均为空”编码，数据库目录仍以“数据库为空且两列为空”编码。成功结果的 `catalog_objects_json` 保存固定顺序的五个分组，每组完整名称集合及不可用标志；对象目录截断标志必须为 false；其他目录仍保存名称数组。失败、过期或授权失效不返回对象名或分组。

导出对象查询处于 `PENDING` 超过 30 秒后按过期投影；过期清理和领取事务都必须阻止迟到 Agent 执行。已领取的查询继续遵守原短租约期限，页面不自动重发真实数据库查询。

## 11. 字段和约束规则

- 所有外部 ID 为 `TEXT` UUID，数据库内部不得把 rowid 返回 API；
- 表使用 SQLite `STRICT`；布尔值为 0/1 并带 CHECK；枚举带 CHECK 或由版本化迁移管理；
- 时间保存规范 UTC 文本，写入前由应用解析并格式化；数据库不保存本地时区时间；
- JSON 列带 `json_valid`，写入规范 JSON；用于摘要的 JSON 必须使用 PC-R11 规范化规则；
- revision、epoch 和序号为正整数；更新必须带期望 revision；
- tasks、execution_events、audit_events 和封段后的 log_segments 是追加/不可变事实；
- 删除使用受控归档/保留清理，不使用外键级联删除历史任务、事件、审计或日志索引；
- 密文、nonce 和摘要使用 BLOB/TEXT 精确类型，不用 Base64 假装普通业务字段；
- schema 只保存受控相对文件标识，绝不保存用户可提交的控制面绝对路径。

## 12. 关键事务边界

| 操作 | 同一短事务内 | 事务外 |
|---|---|---|
| 新增/编辑数据源 | 数据源、credential revision、授权影响、审计、幂等结果 | 无数据库连接测试 |
| 基础连接测试 | 先冻结数据源/凭据/节点/Agent/事实版本并写入审计意图；Agent 终态后另一个事务复验并更新最新结果和审计结果 | Agent 节点侧固定 JDBC 连接 |
| 发起预检查 | 冻结草稿 revision/fingerprint/绑定、创建 PrecheckRun、审计、幂等 | Agent 实际检查 |
| Agent 领取预检查 | 重校验 Agent/node、冻结 bindingDigest 和节点事实版本、签发短租约、写 claim 回执 | 长轮询/实际检查不持有事务 |
| 确认预检查租约 | 校验当前 lease/epoch/bindingDigest 与固定 checkSet、写 acknowledge 回执 | 不解析秘密、不执行检查 |
| 完成预检查 | 校验短租约、bindingDigest、固定结果和回执摘要，保存结构化结果/有效期、complete/expired 回执和审计 | 无工具进程启动 |
| 提交任务 | 重校验权限和所有绑定、重算规范配置/命令、创建不可变 task、审计、幂等结果 | 不等待 Agent |
| Agent 领取 | 原子创建唯一 TaskExecution 和 lease、投影启动中、写调度事件 | 长轮询等待不持有事务 |
| 追加执行事件 | 去重/顺序/租约校验、事件写入、状态/结果投影、确认水位 | 无文件或网络等待 |
| 日志批次 | 文件追加+fsync 后，SQLite 登记批次/段偏移/摘要 | 文件写入不占 SQLite 事务，顺序遵循 LG-R12 |
| 权限变更 | 完整角色、范围、能力差异和审计原子保存 | 身份目录查询 |

任何 TCP、数据库探测、Agent 长轮询、文件 fsync、工具运行、下载流或外部身份查询期间都不得持有 SQLite 写事务。

## 13. SQLite 运行配置

- 数据库文件只放控制面本机磁盘，禁止网络共享盘和多控制面共享；
- 每个连接启用 `foreign_keys=ON`；启动核对实际值；
- 使用 WAL、`synchronous=FULL` 和 5 秒 `busy_timeout` 首版值；不能无限重试 `SQLITE_BUSY`；
- 一个受控写连接/写队列串行短事务，另设有界只读连接；工具运行不占连接或事务；
- 启动先完成迁移、`quick_check`/必要完整性核对和日志索引恢复，再开放 API；
- 正常关闭执行 WAL checkpoint；异常退出由 SQLite WAL 和各契约恢复流程处理；
- 数据库目录、WAL/SHM、备份和日志目录使用专用服务账户权限；
- 数据库繁忙超过边界返回可追踪的 `503`，不把未提交操作声明成功。

上述配置是首版安全默认，不进入普通系统设置页面。运行证据证明需要调整时再版本化修改。

## 14. 迁移、升级和回退

1. SQL 文件按单调版本编号，内容、名称和 SHA-256 进入 `schema_migrations`；
2. 已应用迁移的校验和变化时拒绝启动，禁止修改历史迁移“修库”；
3. 每个迁移尽量单事务；SQLite 需要重建表时使用新表、复制、约束核对、替换的受控流程；
4. 应用拒绝打开比自身支持版本更高的数据库；不在运行时猜测降级；
5. 发布前先用 Online Backup API 或 `VACUUM INTO` 生成一致备份并验证可读性；不能运行中直接复制 `.db`；
6. 生产升级只前向迁移；应用回退依赖升级前数据库备份和明确兼容矩阵，不提供未经验证的自动 down migration；
7. SQLite 备份不捆绑根密钥，跨机器恢复继续服从 CS-R05；
8. Windows AMD64 和三个麒麟目标运行同一迁移集合及升级/备份恢复夹具。

## 15. 查询、索引和保留

首版只为实际访问路径建索引：

- 数据源授权列表：状态、环境、规范名称；
- 草稿：owner + updatedAt；
- 预检查：draft/revision、node、status、expiresAt；
- 预检查 Agent 回执：precheck、操作和创建时间；
- 任务：creator、createdAt；授权任务范围按 dataSourceId 快照摘要；
- execution：task 唯一、node/agent、state；
- lease：execution/epoch、expiresAt；
- event：execution/eventSeq；
- 日志：scope、来源、epoch、时间和序号范围；
- 审计：主体、对象、动作和时间。

不为未来筛选提前建立大量复合索引。任务、事件、审计和日志保留遵循产品/安全契约；幂等记录、预检查 Agent 回执和已消费关联材料按独立短保留清理。清理分批短事务执行，不阻塞 Agent 心跳和事件写入。

## 16. 安全与数据最小化

- API 模型区分 `SecretInput`、`CredentialReference` 和普通字符串；
- 通用 JSON map 不允许承载密码、机器凭据或秘密槽位原值；
- 数据库、备份、迁移夹具、OpenAPI 示例和错误快照搜索不到秘密；
- credential ciphertext 仍按对象权限隔离，普通数据访问层不提供“读取密文”接口；
- 任务快照只保存 credentialId/revision，不保存连接密码或可逆命令；
- 预检查结果只保存结构化结论和脱敏证据摘要，不保存查询结果行、任意 SQL 或数据库错误原文；
- 审计事件不复制业务正文，只保存必要非敏感差异；
- 备份、迁移失败和完整性错误不得把文件路径、SQL 或密文返回浏览器。

## 17. 最小验证矩阵

1. 同一幂等键同摘要返回同一资源，不同摘要冲突；
2. 两个并发领取只能创建一个 TaskExecution；
3. 草稿旧 revision 更新为 0 行并返回 412；
4. task 快照不可修改，相同 fingerprint 可以创建两个独立任务；
5. 事件重复序号、错误 lease 或旧 epoch 均拒绝且不改变投影；
6. 业务成功与审计成功同事务，回滚不留下半个事实；
7. 数据源密码在 API 读取、SQLite 普通列、备份、日志、错误和测试输出中不存在；
8. 网络连接测试、Agent 长轮询和文件 fsync 期间没有写事务；
9. 日志相同序号不同摘要冲突，文件/SQLite 崩溃恢复符合 LG-R12；F3.3 当前已有文件 fsync 后短事务登记、未登记尾部在下一次追加前截断、固定快照游标与单条 SSE 事件游标的合成覆盖，完整跨进程故障矩阵仍待 G3/G4；
10. 权限变化后旧游标、预检查和提交立即失效；
11. 迁移校验和变化、数据库版本过高、外键关闭和完整性失败均拒绝启动；
12. 同一 Agent 预检查 claim、acknowledge、complete 的同 requestId/同摘要在重启后返回原回执，同 requestId/异摘要、旧 epoch、bindingDigest 漂移和过期 complete 均不能改变通过状态；
13. Windows AMD64、麒麟 V10 SP3 C86、V10 SP1 ARM64、V11 ARM64 完成初始化、迁移、并发领取、事件、备份和恢复。

当前已完成核心约束及仓储短事务的本地合成验证，详见[API/数据模型 SQLite 约束验证](evidence/component-validation.md#api-sqlite)。该结果不开放浏览器 API、Agent 协议或真实任务。

## 18. 明确禁止

- 为全部 V1.0 页面一次性建立 API 和表；
- 把数据库表一一映射为公开 CRUD 接口；
- 由前端生成可信命令、状态、权限或快照；
- 使用 fingerprint 替代 taskId 或幂等键；
- 用控制面路径检查冒充 Agent 节点路径检查；
- 为预检查开放 Shell、任意 SQL、任意文件或通用远程执行；
- 在任务提交后修改原快照以“同步最新数据源”；
- 把运行状态直接写回不可变 task 表；
- 把工具日志逐行写 SQLite；
- 在网络调用、文件写入或工具运行期间持有写事务；
- 在网络共享盘使用 WAL 或让多个控制面共享数据库；
- 修改已应用迁移、自动执行未验证降级或运行时直接复制 `.db`；
- 在 API、SQLite、备份、审计或错误中保存秘密原值。

## 19. 对现有契约的影响

- 给 TD-001 模块化单体、TS-R06 REST/OpenAPI、TS-R11 显式 SQL/迁移提供实现边界；
- 把 PC 草稿、预检查、指纹和不可变快照落到 API/数据约束；
- 给 AS 的 ClaimExecution、租约、事件和状态投影确定 URL 与关系约束；
- 新增 `EXPORT_PREFLIGHT/ClaimPrecheck`，并通过 AD-R09 同步补充 AS 和 CS 的预检查秘密槽位边界；
- 落实 CS 的 credential revision、审计原子性和普通 API 无秘密原则；
- 落实 LG 的分段文件 + SQLite 索引、批次幂等和游标边界；
- 本契约确认后仍需认证接入/首次管理员、正式 SQL 迁移、OpenAPI、跨平台运行及已有 P0，不直接获得业务代码准入。

## 20. 本轮评审项

| ID | 评审项 | 建议结论 | 状态 |
|---|---|---|---|
| AD-R01 | 切片范围 | 只定义数据源、最小节点声明配置、单表 CSV 草稿/预检查/提交、执行、任务和日志接口/数据 | 已确认 |
| AD-R02 | 接口域 | 浏览器 `/api/v2` 与 Agent `/agent/v2` 分离认证和模型 | 已确认 |
| AD-R03 | API 格式 | HTTP、UTF-8 JSON、UTC、随机 UUID、OpenAPI、不透明游标和 no-store | 已确认 |
| AD-R04 | 授权 | 身份、固定能力和对象范围同时校验；无权对象默认 404，失败关闭 | 已确认 |
| AD-R05 | 错误 | 使用稳定错误码和安全详情，不返回 SQL、堆栈、路径、秘密或枚举差异 | 已确认 |
| AD-R06 | 乐观并发 | 数据源/草稿使用 revision + If-Match；旧 revision 返回 412 | 已确认 |
| AD-R07 | 幂等 | 创建类 POST 绑定主体+操作+键+请求摘要；同键异内容 409 | 已确认 |
| AD-R08 | 数据源 API | 密码仅写，编辑缺失表示不变；测试不持事务且只覆盖基础连接 | 已确认 |
| AD-R09 | 远端预检查 | 新增固定 `EXPORT_PREFLIGHT/ClaimPrecheck`；绑定短租约，禁止 Shell/任意 SQL/文件 | 已确认 |
| AD-R10 | 提交 | 提交事务重算权限、绑定、规范配置和命令，冻结不可变 task；相同指纹可多任务 | 已确认 |
| AD-R11 | 任务日志 API | 概要、快照、命令、执行和日志分资源；日志在任务对象授权内仅遮蔽秘密并保留非秘密运行上下文；无取消/重试/删除 API | 已确认 |
| AD-R12 | Agent API | 落实领取、租约、槽位、事件、日志、核对和释放；机器身份不能调业务 API | 已确认 |
| AD-R13 | 数据边界 | SQLite 存业务事实/索引；秘密原值、导出文件、工具包和逐行日志不入库 | 已确认 |
| AD-R14 | 最小表集 | 采用第 10 节 `0001` 的 20 表基线及 `0007` 后当前 21 张窄表，不为全 V1.0 或每次心跳/连接测试建表 | 已确认 |
| AD-R15 | 不可变/唯一约束 | task、事件、审计、封段不可变；execution/task、eventSeq、lease 和日志批次由约束保护 | 已确认 |
| AD-R16 | 事务 | 业务与审计原子；外部 I/O、长轮询、工具运行和 fsync 不占 SQLite 写事务 | 已确认 |
| AD-R17 | SQLite 运行 | 本机单实例、WAL、FULL、foreign_keys、5 秒 busy、单写有界读；控制面在打开 SQLite 和恢复日志前取得数据目录的跨进程锁 | 已确认 |
| AD-R18 | 迁移与备份 | 前向校验和 SQL 迁移；升级前一致备份；不改历史迁移、不自动 down migration | 已确认 |
| AD-R19 | 认证未决边界 | 不信任任意用户头；会话接入和首次管理员继续作为独立生产阻断 | 已确认 |
| AD-R20 | 平台门禁 | Windows 和三个麒麟目标分别验证初始化、迁移、并发、事件、备份恢复和安全 | 已确认 |

对象目录完成回执仍执行机器身份、冻结绑定、租约、幂等与未知字段校验，仅该连接测试完成接口的 JSON 字节预算扩大到 17 MiB（16 MiB 目录 + 1 MiB 信封）。其他 Agent 请求及浏览器写入预算不变。超限不保存部分结果，不放宽对象名称和查询范围校验。

### 2026-10-13 导出参数与 sys 预检查绑定

草稿 v6 在既有 filterConfig、ddlBehavior 和 timestampFormats 内接入专家字段，路径和浏览器身份边界不变。迁移 `0026_export_sys_precheck_binding.sql` 只在 precheck_runs 增加 nullable sys 引用/修订；两侧必须同时为空或同时有效，参与绑定摘要。没有 sys 的历史摘要保持原值。

任务内部 snapshot_json 的 `_sysCredential` 只存引用与修订，提交时须与预检查精确一致，浏览器仍使用白名单快照而非返回 SQLite 原文。sys 材料只在有效机器租约的连接响应中以成对内存字节返回；解密后重验当前修订。Agent 上下文增加可选的三个固定参数检查标志，未启用时省略，OBJECT_ACCESS 使用两个新增稳定参数证据码。无需新秘密请求入口或通用诊断 API；本轮仅临时 SQLite 的迁移/回滚验证。

## 2026-10-13 当前预检查证明与历史读取

OpenAPI 的机器 checkSet/results 更新为七项与九项两个固定形态；增加静态资源、选择元数据和存储写权限的证据白名单。完成时对照当前冻结上下文及控制面资源政策；需要列/分区检查的指定对象不能以普通对象通过码代替。读接口保留历史六项的精确顺序与有限证据码，损坏结果仍失败关闭。

新任务提交在原 SQLite 事务内要求当前完整清单、全部 PASSED 和当前静态资格。历史六项与旧布尔合成回执不能满足该证明；已有任务与历史报告读取不重写。资源政策变化仍会再次复核，不新增迁移、不静默改历史快照。真实领取依旧执行原实时额度分配。

## 2026-10-25 日志查询索引增量

0040 只建立 `log_query_positions(sequence,batch_id)`，以不可重用单调序号固定日志查询水位，不存正文。登记与序号同短事务、保留删除外键级联，旧批次仅回填技术索引。完整链为 40 项/42 张 STRICT 表（不含 SQLite 内部表），固定 API 及负例见[任务查询契约](log-center-task-query-contract.md)。现役迁移完成与否以本轮证据为准。

## 审计查询 SQLite 扩展（0041）

0041 增加 `audit_query_positions(sequence,audit_event_id)` 和审计规范化时间排序索引，固定晚到事件及访问审计之前的快照水位。新事件通过 AFTER INSERT 与原审计短事务共同登记，回滚不遗留水位。当前完整链为 41 项迁移、43 张 STRICT 表（不含 SQLite 内部表）；无历史 SQL 改写、审计全文复制或手工删除入口。按当前对象授权读取后仅返回固定安全字段；扫描预算按 UTF-8 字节计费，不使用 SQLite 字符数代替。业务与接口边界见[审计查询契约](log-center-audit-query-contract.md)，现役状态见[验收记录](evidence/log-center-audit-query-2026-10-25.md)。
