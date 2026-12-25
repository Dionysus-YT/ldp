# 技术架构

## 任务编排重构基线

产品组件统一称为 LDP 工作台（Web）、LDP 服务端（Server）与 LDP 执行端（Agent）。节点是被管理的资源，执行端是向服务端主动发起请求的机器身份。以下职责以当前已接入的实现为准，接口和新库要求整套配对。

| 职责 | 维护入口与约束 |
|---|---|
| 接口 | [httpapi](../../internal/server/httpapi/) 分别处理浏览器和机器请求。普通响应禁止秘密。仅现有专用受认证机器通道按[凭据契约 §9](credential-access-security-contract.md#9-任务秘密槽位解析)短时交付，不得借提交、领取、日志或诊断响应传送。 |
| 提交 | [task.Begin 和 task.Submit](../../internal/server/task/submission.go) 在当前授权下先恢复已受理回执，再对新提交校验证明时效、绑定和命令。写事务复核并原子消费，导出和普通导入按草稿修订防重，旁路按完整证明防重。 |
| 计划 | [operation.For](../../internal/server/operation/requirements.go) 集中定义输入、输出、证据和检查项。[plan.Seal](../../internal/server/plan/requirements.go) 将要求与快照、证明、非秘密参数、展示命令和堆预算一起计算摘要。执行信封另绑定机器、执行与租约。 |
| 操作 | [task.Action](../../internal/server/task/actions.go) 编排取消和检查点继续。派生必须显式提供有效任务类型，继续执行在新任务上重新冻结。 |
| 交互 | [submitWithReceipt](../../web/src/workbench/task-builder/submission.ts) 每次只发送一次提交，明确拒绝直接结束；丢失响应只按同一证明和原 Idempotency-Key 回读。服务端在当前授权下匹配主体、证明、消费记录和请求键。向导保留原幂等键、风险确认和导航处理。 |
| 执行准入 | 开发版和安装版均装配导出、普通导入、旁路探针及旁路执行。服务端和 Agent 各自复核授权、环境、绑定、检查证明与租约，启动不代表任务已获准。 |
| 执行事件 | [DecideEvent](../../internal/server/execution/event.go) 处理确认、启动、取消、退出和工具终态，并交给 [DecideResult](../../internal/server/execution/result.go) 判断结果。[取消决定](../../internal/server/execution/cancellation.go) 区分排队取消、请求停止和等待停止。事务负责证据读取、投影、审计与租约。心跳失联、启动期限到和换 bootId 仅标记核对。[执行租约到期](../../internal/server/execution/lease.go)保留最后可信状态并标记核对，不自动重派或释放预算。另行达到[核对超时条件](../adr/0001-execution-lease-expiry.md)才进入 `TIMED_OUT` 并释放逻辑容量；进程未证实停止时仍保护冲突写入。 |

隔离验证入口包括 `go test ./internal/server/task ./internal/server/execution ./internal/agentprotocol`、服务端与执行端集成回归，以及工作台提交恢复单测。

### 任务资格与冻结要求

- 普通导入和旁路导入在提交、新领取、执行凭据解析与回执投影时都复验数据源管理范围。旁路、高风险普通导入、生产环境普通导入保留原管理员要求。撤权不会终止已运行进程。
- [0005](../../migrations/ldp/0005_explicit_task_requirements.sql) 仅接受空任务、草稿和模板表，显式指定任务类型。消费关系只查 task_submissions，检查点派生不覆盖原始受理。执行计划冻结 heap_bytes，领取时根据当前节点策略计算成本，并结合可用内存和已占预算判定准入。
- [0006](../../migrations/ldp/0006_plan_binding.sql) 要求所有执行计划包含要求和摘要。领取时重建并核验绑定，不一致整笔回滚。导出参数只从[统一目录](../../internal/parammeta/export-4.3.5.json)装载，旧切片只参与测试比对。
- 服务端写入 SQLite 的比较时间统一使用固定九位小数的 UTC 文本。普通提交与新领取只接受当前时间严格早于证明截止时间，原回执恢复及检查点继续按各自规则处理。

### 配套版本和存储边界

- 工作台仅使用 /api/v2，执行端仅使用 /agent/v2 和 agent-v2 信封。旧路径在身份分派前返回 404。确认、续租、控制、凭据槽、事件和日志动作见[公共定义](../../internal/agentprotocol/execution.go)。任务专属配置和工具元数据各自版本独立。
- 服务端[新库检查](../../internal/server/migrate/baseline.go)在启用 WAL 前只读核对已有库，首装仅允许空库。备份必须通过完整性、系列和摘要检查。旧程序、旧库和旧身份保留在原目录，禁止混用。
- [存储包](../../internal/server/store/)按数据源、节点、身份、草稿、预检查、执行、日志、模板和备份拆分。共用写事务。事件去重、序号、租约、预算和审计仍在服务端复核。
- 所有草稿经[统一动作分派](../../internal/server/httpapi/task_draft_routes.go)。集合 /api/v2/task-drafts 提供跨类型列表，子路径 /api/v2/task-drafts/{kind} 接受 export、normal-import 或 direct-load。类型段确定请求结构，读写必须匹配持久化类型、所有者和当前权限。单项动作包括 :preview、:precheck 和 :submit，只有导入允许 :discover-files。
- [task_submissions](../../migrations/ldp/0002_task_submissions.sql) 记录首次受理。[execution_plans](../../migrations/ldp/0003_execution_plans.sql) 保存不可变参数和脱敏命令，任务保留唯一配置、版本及指纹。planned_tasks 连接两者。检查点继续核验来源计划，生成独立计划，不重复消费证明。堆需求由同一组令牌确定，领取时重新核对实时预算。
- [task_drafts 和 task_templates](../../migrations/ldp/0004_task_resources.sql) 按资源命名。数据库没有部署权限引导记录时拒绝提交、任务查询授权及模板授权。专家分类来自规范化后的业务配置，分类缺失时保守要求专家权限。
- 工作台[草稿与预检查会话](../../web/src/workbench/task-builder/sessions.ts) 管理代次和轮询，切换或卸载时唤醒等待者。表单、风险确认、检查清单和轮询间隔按业务保留。
- [机器入口](../../internal/server/httpapi/machine_routes.go) 单独装配解密器与凭据槽。浏览器处理器不持有这些依赖。[执行端](../../internal/agent/agentexecution/worker.go) 要求显式任务类型。路径先于材料解析核验，启动前复查导入清单和输出目录。三类任务分别选择日志与结果处理，进程回收和证据上报共用同一生命周期。
- 新库没有历史重放入口。导出命令目录使用 v5、v7、v9 至 v13 的现行组合，保留构造这些组合所需的继承资源。目录版本和草稿配置版本独立。导出检查只接受本地七项或对象存储九项。


> 文档状态：技术架构、技术路线与首条切片最小实现契约已确认
> 适用范围：V1.0 首条纵向切片及后续三类任务共用基础
> 产品依据：[产品范围](../01-product/product-scope.md)、[关键决策](../01-product/decisions.md)、[产品设计基线收口](../01-product/decisions.md#dec-034-产品设计语义基线收口)
> 更新日期：2026-07-21

### 单一部署入口（DEC-048，2026-09-14）

服务端同一 HTTP 服务托管编译后的 Vue 静态资源、登录、业务 API、Agent 协议和动态生成的 Agent 安装包；Vite 用于源码开发与前端构建，不属于安装包运行依赖。安装后的固定数据目录与程序资源分离，后台服务使用固定账户。构建脚本只输出独立成品包，不更换运行服务。启动入口统一管理首次配置、安装、自启、停止、升级与状态。

### 源码开发入口（2026-09-15 用户补充）

安装包流程只用于稳定版本；Windows x86_64 日常开发使用 `scripts/dev.ps1` 和 `-Agent`。服务端以显式开发参数将认证后的页面与 HMR WebSocket 代理到回环 Vite，API 和 Agent 协议仍在原 HTTP 入口处理。仅允许回环访问，独立数据位于 `var/dev/`。Go 变化只提示，由终端 r 明确触发正常取消、停止、删除旧开发程序、重新构建并启动；前端 HMR 无需打包。详见[开发使用说明](deployment-operations.md#源码开发模式)。

<a id="export-handoff"></a>

## 第一次接手一条导出任务

先在仓库根目录运行 `./scripts/verify-export-synthetic.ps1`（Windows）或 `./scripts/verify-export-synthetic.sh`（Shell）。夹具使用临时 SQLite、回环 HTTP 和合成依赖。产品边界见[产品范围](../01-product/product-scope.md)，当前支持和验收状态见[任务地图](development-task-map.md#当前状态)。

| 从哪里开始查 | 代码和状态所有者 |
| --- | --- |
| 五步向导保存和回填 | [导出向导维护索引](../../web/src/workbench/export/README.md) 指向唯一表单、参数规则、对象目录及草稿会话。[浏览器 API](../../web/src/api/exportDrafts.ts) 解码草稿和预检查响应。 |
| 草稿与命令 | [草稿写入](../../internal/server/httpapi/export_draft_write.go) 控制保存权限和修订。[草稿编解码](../../internal/server/httpapi/export_draft_codec.go) 适配持久格式，[导出领域规则](../../internal/server/exportdomain/normalize_config.go) 校验与归一化配置。[导出命令入口](../../internal/server/httpapi/export_command.go) 为新草稿选版本或使用已保存版本复算，`commandgen` 生成确定性命令。 |
| 预检查通过却无法提交 | [预检查](../../internal/server/httpapi/export_precheck.go) 绑定草稿修订和当前事实。[提交入口](../../internal/server/httpapi/export_submission.go) 复核授权、修订、证明有效期和命令指纹。[提交事务](../../internal/server/store/task_submission.go) 原子写入任务、审计和幂等结果。相同意图重试可复读已受理回执。 |
| Agent 心跳正常但未领取或未完成 | [领取事务](../../internal/server/store/execution_claim.go) 按节点能力、调度约束和当前事实确定租约。[执行入口](../../cmd/ldp_agent/task_execution.go) 轮询已启用任务类型，[执行 Worker](../../internal/agent/agentexecution/worker.go) 上报进程与结果事实。预检查领取由 [precheckworker](../../internal/agent/precheckworker/worker.go) 负责。 |
| 日志、任务结果或状态核对 | [任务日志段及索引](../../internal/server/store/task_log_segments.go) 持久化安全索引，正文由 `logstream` 管理。[任务详情维护索引](../../web/src/workbench/tasks/README.md) 区分任务读取、日志补页和 SSE。失联由服务端核对，日志缺口和过期有独立完整性语义。 |

最短回归入口为 [草稿至任务冻结](../../internal/integration/dev04_test.go) 和 [受认证的 HTTP 预检查](../../internal/integration/agent_precheck_http_test.go)。

### 名称对照

| 看见的名称 | 对应含义 |
| --- | --- |
| LDP、服务端、Agent | LDP 是产品名。服务端负责配置、权限和任务状态，Agent 负责执行节点的受控检查、工具进程和事实回报。 |
| `ldp_server`、`ldp_agent` | Go 入口目录、发布程序及当前服务名。新写入的服务端系统审计使用 `ldp_server`。 |
| `server`、`agent` | [源码开发模式](../../scripts/dev/dev-paths.mjs)，分别映射到 ldp_server 和 ldp_agent。 |
| `ldp`、`LDP_*`、`ldp-root-v1` | Go 模块、配置环境变量前缀和新装根密钥标识。[部署约束](deployment-operations.md)保留原磁盘文件名和身份字段。 |
| `task_drafts`、`draft_kind` | 三类任务共用草稿表，类型必填。 |
| 草稿、预检查、任务、执行与租约 | 草稿可编辑；预检查证明只对当前绑定有效；任务冻结提交配置；执行保存节点与进程事实；租约约束哪个 Agent 能回报本次执行。 |
| `WINDOWS_AMD64`、`windows-x86_64`、`windows/amd64` | 分别对应节点协议值、安装包目标与 Go 构建目标。按 [build-targets.json](../../scripts/build-targets.json) 查后两者。 |

### 源码从哪开始找

| 要修改的行为 | 入口 |
| --- | --- |
| 页面导航、向导、任务状态展示 | [Web 路由](../../web/src/router/index.ts) 与各 [workbench 模块](../../web/src/workbench/) |
| 浏览器或机器 API 的授权与请求处理 | [服务端](../../internal/server/httpapi/) |
| 任务提交、租约、事实投影与 SQLite | [服务端仓储](../../internal/server/store/) 及 [迁移](../../migrations/) |
| 服务端登录、HTTP、分发与升级 | [服务端部署](../../internal/server/deployment/) |
| Agent 关联、出站请求及运行配置同步 | [Agent 客户端](../../internal/agent/agentwire/) |
| 预检查、命令启动、结果采集与日志重放 | [预检查 Worker](../../internal/agent/precheckworker/)、[执行 Worker](../../internal/agent/agentexecution/) 与 [本机日志队列](../../internal/agent/agentlogqueue/) |
| 机器协议版本与运行配置字段 | [协议共有定义](../../internal/agentprotocol/protocol.go) 及 [OpenAPI](../../contracts/openapi.json) |

两个运行端通过协议交换事实，生产包不直接依赖另一端的实现。固定命令生成、参数元数据和确有两端调用的能力按各自职责维护。完整目录见[技术栈](technology-stack.md#9-源码目录与职责)。

## 1. 设计目标

技术架构需要支持数据源管理、三类任务配置、参数元数据、完整命令、预检查、执行节点、任务状态、日志、模板、权限和系统设置，同时保持轻量、可测试、可追踪和可回退。

首版不建设微服务平台、通用工作流引擎、通用数据迁移引擎、远程运维平台、日志分析平台或 IAM 平台。

## 2. 已确认架构结论

采用“模块化单体服务端 + 独立执行 Agent”作为 V1.0 技术架构基线：

```text
浏览器
  ↓ HTTP
服务端应用
  ├── 认证与权限边界
  ├── 数据源管理
  ├── 参数元数据与配置校验
  ├── 命令生成与脱敏预览
  ├── 任务与调度
  ├── 节点管理
  ├── 日志与审计入口
  └── 模板与系统设置
  ↓ 持久化                         ↓ 受认证任务通道
SQLite 元数据与索引                 执行 Agent
                                   ├── 环境事实与心跳
                                   ├── 工作目录与进程管理
                                   ├── OB Loader/Dumper 启动
                                   └── stdout/stderr/工具日志采集
```

选择模块化单体是为了减少当前轻量项目的部署、事务和排障成本；执行 Agent 独立是因为工具、工作目录、日志和资源事实位于执行节点，不能由服务端服务器伪造或直接替代。

系统边界和组件职责由 TD-001～TD-008 确认；语言、前端、SQLite、通信、日志和部署范围由[技术路线与部署选型基线](technology-stack.md)中的 TS-R01～TS-R14 确认。参数、Agent、凭据、启动、日志以及 [API 与 SQLite 数据模型最小契约](api-sqlite-data-contract.md)均已确认；不再重复评选技术栈。

## 3. 组件职责

| 组件 | 负责 | 不负责 |
|---|---|---|
| Web 界面 | 已确认页面、字段条件、命令脱敏预览、任务与日志查看 | 拼接未经服务端校验的命令、保存敏感明文 |
| 服务端 API | 权限校验、业务规则、快照、任务编排和审计 | 直接在服务端服务器执行 Loader/Dumper |
| 参数元数据模块 | 参数名称、类型、层级、模式适用性、条件、风险和版本 | 猜测未验证参数行为、在线任意编辑参数定义 |
| 配置校验模块 | 字段条件、互斥、依赖、活动值、提交门禁 | 用前端隐藏代替服务端校验 |
| 命令生成模块 | 从不可变活动配置确定性生成参数序列和脱敏预览 | 接受任意命令片段、静默增加用户未选择参数 |
| 任务与调度模块 | 草稿、提交快照、等待、分配、状态核对和派生任务关系 | 自行扩展官方工具执行能力 |
| 节点管理模块 | Agent 关联、四维状态、环境事实、容量和状态化操作 | SSH、远程终端、工具安装升级或自动调参 |
| 执行 Agent | 启动受控工具进程、采集事实、报告状态和日志 | 决定产品参数、越权读取其他任务或数据源 |
| 日志入口 | 保留真实来源、时间、完整性、权限和脱敏语义 | AI 诊断、跨来源因果推断、未脱敏下载 |
| 凭据边界 | 安全引用、短时解密使用、审计和清理 | 将密码、密钥、Token 或 sys 凭据写入任务快照、模板或普通日志 |

## 4. 核心工程不变量

1. **参数元数据版本化**：每个任务快照记录使用的工具目标版本和参数元数据版本。
2. **命令生成确定性**：相同活动配置、派生事实和元数据版本必须生成相同的参数序列；参数顺序规范化。
3. **提交快照不可变**：提交后配置、命令、数据源非敏感摘要和节点事实不被原对象变化回写。
4. **计划命令与实际命令分离**：两者分别保存脱敏证据，并记录平台运行时增加内容的来源。
5. **无证据不开放**：P0 未通过或环境阻断的参数组合保持隐藏、只读或阻断。
6. **服务端重复校验**：字段条件、权限、对象范围、预检查和风险确认不能只依赖前端。
7. **状态来自事实**：任务终态、进度、结果和节点状态只能来自已确认事件、进程或工具证据。
8. **失联不等于失败**：Agent 或日志通道中断时保留最后可信状态并进入核对，而非直接判定任务失败。
9. **秘密不进入普通数据面**：凭据不进入 URL、命令预览、日志、审计正文、模板或 Git。
10. **所有高风险操作可审计**：权限变更、生产提交、敏感命令查看、节点维护和配置高影响保存均保留结构化审计事实。

工具启动脚本的退出码不能单独作为“工具已启动”证据。已在 Windows 4.3.5 包上观察到环境变量缺失时脚本打印错误但返回 0；Agent 必须先验证 Java 和工具版本，并结合进程、预期输出及任务事实判断启动结果，详见[本地工具包证据](evidence/tool-package-baseline.md)。

## 5. 首条切片运行序列

```text
用户选择已有数据源
→ 服务端校验对象权限与数据源可用状态
→ 用户配置基础 CSV 导出
→ 参数元数据计算活动字段并完成服务端校验
→ 预检查连接、对象、输出路径和执行节点事实
→ 命令生成模块产生计划命令与脱敏预览
→ 用户确认后固化任务快照
→ 调度选择已确认可接收任务的节点
→ Agent 取得一次性执行上下文并启动 OBDUMPER
→ Agent 回报进程、阶段、日志和结果事实
→ 服务端形成任务终态、实际命令证据和日志入口
```

首条切片不包含 POS、ORC、Parquet、Avro、对象存储、检查点继续、自动取消、旁路导入或高级调度。

## 6. 概念数据边界

本阶段只定义概念实体，不创建数据库表：

| 实体 | 关键边界 |
|---|---|
| DataSource | 保存基础连接信息、环境、类型和凭据引用；不保存任务权限诊断结果 |
| ParameterMetadataVersion | 保存目标工具版本下的参数定义、适用状态和来源证据 |
| TaskDraft | 可编辑配置；引用数据源和元数据版本，不包含运行事实 |
| TaskSnapshot | 提交后的不可变配置、派生摘要、确认和计划命令证据 |
| TaskExecution | 分配节点、状态、阶段、进程和终态事实 |
| ExecutionNode | 管理状态、Agent 事实、环境事实、容量和资源快照 |
| LogRecord | 真实来源、来源时间、接收时间、级别、脱敏正文和完整性 |
| CredentialReference | 指向安全存储的引用和用途范围，不包含可展示明文 |
| AuditEvent | 主体、动作、对象、范围、时间、结果和非敏感差异 |

## 7. 安全与通信边界

- 浏览器只与服务端通信，不直接连接执行节点或数据库；
- Agent 主动向服务端建立认证通道，避免服务端开放 SSH 或远程终端；
- 数据源连接测试和任务预检查在明确执行位置运行，并记录执行位置和时间；
- 执行上下文使用短时授权，任务结束、取消确认或超时后清理；
- 页面、复制、下载、日志和审计复用同一脱敏语义；
- 生产任务和敏感命令继续要求独立权限、对象范围、二次确认和审计。

Agent 通道、凭据安全、启动隔离和日志协议已经形成确认基线。提交前的固定 `EXPORT_PREFLIGHT` 按 [AD-R09](api-sqlite-data-contract.md#20-本轮评审项)运行。安装版已装配本地管理员登录与独立机器认证，正式环境的认证、根密钥恢复和发布准入仍按[任务地图](development-task-map.md#当前状态)及部署契约核对。

## 8. 已确认技术决策

TD-001～TD-008 已于 2026-07-21 确认。这里确认的是架构原则；具体产品选型、安全协议和实现参数仍按第 9 节补齐。

| 编号 | 议题 | 架构基线 | 状态 |
|---|---|---|---|
| TD-001 | 服务端形态 | 模块化单体 | 已确认 |
| TD-002 | 执行形态 | 独立 Agent，不在服务端执行工具 | 已确认 |
| TD-003 | Agent 通信 | Agent 主动建立认证通道并领取受控任务 | 已确认 |
| TD-004 | 元数据存储 | 关系型存储保存配置、版本、状态和审计元数据 | 已确认 |
| TD-005 | 参数模型 | 声明式、版本化、三种任务模式共享基础定义并分别标记适用状态 | 已确认 |
| TD-006 | 命令生成 | 纯确定性生成器，禁止任意命令片段 | 已确认 |
| TD-007 | 凭据 | 安全引用与短时使用，不进入普通业务快照 | 已确认 |
| TD-008 | 日志 | 真实来源事件流与查询存储分离，完整性显式表达 | 已确认 |

## 9. 首条切片的历史发布前检查

首条切片最小实现契约和 DR-R01～DR-R18 分层准入已经确认。G1/G2 可把契约转成合成环境下的可运行证据；进入 G3/G4 前仍必须补齐：

- 首条纵向切片尚未通过的相关 P0；
- Windows 和三个麒麟目标上的正式 Agent、启动、凭据、日志、SQLite 迁移及恢复运行证据；
- 认证接入、首次管理员和跨机器根密钥恢复；
- 已确认 API 的 OpenAPI 文件、正式前向 SQL 迁移和契约测试；
- 参数、Agent 状态、凭据、日志和数据模型的崩溃/并发/安全门禁；
- 需求—字段—参数—验证—测试—实现的追踪矩阵。

## 稳定性验证

- `node scripts/tests/compare-task-behavior.mjs` 固定重构前源码 e58cd65994eb98c2cc221cac2e37da9509855a25。通过 git archive 和临时 Go overlay 运行同一组合成输入，GOPROXY 关闭，缺失基线或依赖时失败。只比较命令可加 `--commands-only`。禁止改用现场数据库。
- 生成器按请求、接受或拒绝和完整结果摘要比较，保留重复次数。已退役目录由当前原生测试单独校验。任务对照检查幂等、当前资格、取消、事件、租约、核对标记、命令及结果。只规范化 observedAt 同一时刻的字符串精度。普通导入两项预期差异分别为 OBServer 直连可用、证据不足时可记录失败结果。旧版的拒绝点和新版终态均须满足。撤权和服务日志断言另由当前原生测试执行。
- 在隔离终端仅对测试进程设置 `LDP_SYNTHETIC_PROFILE=1`，运行 `go test -count=10 -v ./internal/server/store -run Test架构固定负载`。额外设置 `LDP_SYNTHETIC_SYNC_PROBE=1` 可在每组写入后独立写入临时文件并计时 Sync，同时观察进程内定时器间隔。为减少干扰，避免与构建和其他测试同时进行。
- PROFILE 为总微秒数和 SQL 驱动调用次数。PHASE 在操作名后依次记录进入驱动前、BeginTx、事务体、Commit、提交返回后的微秒数，以及 ExecContext 和 QueryContext 的累计微秒数、最长一次微秒数、该调用的序号和定时器最大间隔微秒数。后四项与前五项重叠，不能重复相加。驱动耗时含调度等待，不含随后单独的 Rows.Next。SYNC 仅记录独立文件同步微秒数。保持 WAL、FULL 和原有授权约束。
