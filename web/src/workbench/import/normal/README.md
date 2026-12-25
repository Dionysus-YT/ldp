# 普通导入向导维护索引

2026-10-28 提交恢复：`useNormalImportReview` 冻结一次提交的草稿修订、证明、可选名称、风险确认与幂等键；响应未知时核对同绑定证明，未找回只重试原请求。名称不可改写，过期证明仍可用于原键回执恢复；未知结果期间停止新检查及步骤编辑。成功标识与导航分开处理，导航失败不会再提交；恢复草稿的 `submittedTaskId` 保留原已提交事实。步骤与入口仅装配状态和动作，现有会话代隔离失权、绑定变化、A → B → A 和卸载。负例在 `normalImportPersistence.test.ts`，合成浏览器回执中断/刷新恢复在 `tests/normal-import-persistence.spec.ts`。

2026-10-27 普通向导体验补查：移除通用底栏、重复预检边界及路径传递实现说明；字段错误保留 Form.Item，提交按钮关联当前预检查总览。`normalImportPrecheckPresentation` 是恢复动作的唯一规则入口：当前节点检查能力缺失或工具失败才指向节点，业务失败返回对应步骤；等待、失效、缺项、通过、依赖阻断及未知原因不猜测配置入口。步骤只消费 `goToNode` 导航意图，当前节点取自唯一表单；`useNormalImportWizard` 持有路由调用及卸载保护，六项检查和提交门禁不变。证据码在同一能力缺失时只展示一次，迟到或失效结果不保留修正动作与旧原因码，见[产品体验整改](../../../../../docs/03-technical/evidence/product-experience-fixes-2026-10-27.md)。

2026-10-17 跨模块一致性整改：按用户确认沿用 Task Builder Pattern 的共同摘要、预检查与命令呈现。`useNormalImportReview` 从本模块唯一检查事实派生总览，检查通过与执行开放分开表达；复制失败使用同一会话内的独立反馈并留在命令区，迟到回调不能重放。草稿读取重试复用既有路由会话与 epoch；提交确认显示冻结目标并以安全返回获得初始焦点。高级字段重复校验继续展开和定位，参数抽屉的快速开关沿用公共焦点栈。来源日期仅复用数据源模块的纯呈现函数，读取、资格、清值、检查与提交仍由本模块独立持有。

本轮前端 40 文件 / 521 项单元测试、构建（含类型）、lint、两项架构检查通过；47 个不同仓库 Chrome 场景分批验证，包含三档桌面、普通导入原生 200% 缩放、两模块快速抽屉与数据源标准页回归。外部目录 `ob-data-orch-ui-consistency-fix-20261017` 保留整改报告、79 张采纳截图与验证台账。平台样式审计仍为原有 59 项且无新增，环境 Token、工作面阴影和表格几何三项问题另行处理；本轮不提升真实导入能力或部署状态，未接入真实数据库、凭据、Agent 或官方工具执行。

2026-10-16 执行切片：显式类型领取、固定 Obloader 主类与专用完成证据已接通。入口和步骤布局不变；平台生命周期在 `internal/agent/agentexecution`，导入文件/参数复核与结果归其 `normal_import.go`，固定启动属性归 `internal/agent/agentexec/normal_import.go`。不引入旁路依赖，`load.ckpt` 继续仍关闭；安装和真实状态以[执行证据](../../../../../docs/03-technical/evidence/normal-import-execution-2026-10-16.md)为准。

本模块按用户 2026-10-15 确认，完成前端五步交互与架构重构；[DEC-051](../../../../../docs/01-product/decisions.md#dec-051-普通导入五步向导与旁路模块解耦) 将文件来源和内容与格式合并。设计沿用 [Task Builder](../../../../../design-system/patterns/task-builder.md)、[前端平台基线](../../../../../docs/03-technical/frontend-platform-baseline.md#复杂向导架构与开发规范)和[普通导入业务契约](../../../../../docs/02-design/normal-import-module.md)，不复制导出资格、参数或恢复语义。

同日 [DEC-052](../../../../../docs/01-product/decisions.md#dec-052-普通导入沿用导出布局与三种文件格式) 明确沿用导出的顶部水平 Ant Steps、全宽工作面、摘要 Drawer 与底栏，并将本轮文件类型收窄为 CSV、CUT、SQL。内容使用紧凑按钮单选，格式使用下拉；常用文件、解析与执行字段按导出样式分组，每步只保留一个高级设置区。MIX、POS、ORC、Parquet、Avro 与 Hive 来源不建立表单或活动配置，参数目录不保留未开放或排除项，完整研究另见参数映射基线。

## 范围与事实边界

五步为选择数据源、导入文件与格式、对象与映射、执行参数、预检查与命令。第一步选择数据源时回填默认数据库，第三步在“目标对象”中编辑并校验目标数据库 / Schema。前四步的“下一步”只校验本页输入，不代表文件发现或执行资格。2026-10-17 按用户要求移除第二步“发现输入文件”按钮及独立发现提示；文件核对统一由第五步完整预检查执行，既有文件发现协议保留。五步共用一份表单；用户继续实现后接入服务端草稿，保存当前活动格式与参数，URL 的 `draft` 可刷新恢复。非活动格式仍只在本页暂存，不写入浏览器存储或服务端快照。

引用读取继续使用既有两个授权列表，不使用导出候选资格。草稿、命令和检查使用独立 `/task-drafts/normal-import` 与 `/normal-import-prechecks`，唯一命令生成器加载普通导入自己的 72 条定义；四项受管 sys/字符集/会话说明不作为任务覆盖。文件发现只签发文件用途租约，不能解析数据库密码或替代六项完整预检查。连接、写权限与映射已接入独立固定只读 JDBC v10，装配受固定运行时及完整租约约束；逐表权限和细化原因独立于导出，未知事实仍阻断提交。冻结提交、独立普通导入领取、执行与结果已在 Windows 执行切片接通，旧导出 Worker 不能领取普通导入；`load.ckpt` 继续仍未接入。详细边界见[技术契约](../../../../../docs/03-technical/normal-import-contract.md)。

本地路径原样保留，只做与节点平台匹配的语法检查。远程存储、第三方文件、slow/pause 自定义及条件不足的 ignore-unhex 不建字段或目录项。按 DEC-053，页面目录只列本轮 76 项适用配置与受管派生说明，不表示能力已实现执行或实测。共享 help 的 103 项完整研究保留在参数映射；27 项当前排除项不进入新建目录，包含旁路专属、元参数、废弃/未确认、未开放格式/来源、旧连接环境与失败恢复。`load.ckpt` 继续执行不属于新建参数且仍未接入。

## 所有权与修改入口

`NormalImportWizardView → useNormalImportWizard → form / references / parameters / draft / review → 五步与摘要`。

| 文件 | 唯一职责 |
| --- | --- |
| `../../../views/NormalImportWizardView.vue` | 路由、AbortController、步骤/摘要/参数目录装配、footer 和未保存离开守卫；步骤切换不重建表单 |
| `useNormalImportWizard.ts` | 能力组合、五步导航、防重、本地配置完整度/步骤状态、当前字段反馈及 draft 路由会话失效 |
| `normalImportForm.ts` | 唯一表单、独立格式命名空间及初始未设置值；没有 localStorage、sessionStorage 或历史快照 |
| `normalImportRules.ts` | 数据源资格、本地路径语法、活动配置投影和纯校验；投影不是请求 DTO 或命令 |
| `useNormalImportParameters.ts` | 内容、范围、数据源的清值确认；格式联动；活动参数与风险说明确认失效 |
| `useNormalImportReferences.ts` | 授权引用读取、各请求 epoch、重试与卸载；失败时不可继续使用旧资格，失效节点不自动改派 |
| `normalImportDraftInput.ts` | 活动配置到独立 DTO 的投影，以及恢复到唯一表单；不提交客户端运行事实 |
| `useNormalImportDraft.ts` | 唯一草稿、修订、读写会话、未保存判定；保存期间编辑不被旧响应覆盖 |
| `useNormalImportReview.ts` | 命令获取/复制、独立文件检查、完整预检查轮询/过期与提交名称/冻结确认；绑定变化、A→B→A 和卸载清理 |
| `useNormalImportReviewAutomation.ts` | 第五步配置就绪后依次准备命令与完整检查；每个配置版本自动尝试一次，手动重试与离开/卸载防迟到，不持有业务事实副本 |
| `normalImportPrecheckPresentation.ts` | 固定证据码到状态与安全原因的纯呈现；明确区分失败、前置阻断、未启用、等待和失效，不持有检查副本或调用 API |
| `../../../api/normalImport.ts` | 普通导入 DTO 与严格响应白名单；底层 HTTP 继续由平台 `browser.ts` 注入，复用 CSRF、If-Match、幂等与取消信号 |
| `normalImportOptions.ts` | 已确认步骤、格式、对象文案及执行字段的含义、分组、条件；未设置值继承官方默认 |
| `normalImportParameterCatalog.ts` | 本轮 76 项适用参数检索、名称/含义/条件与唯一步骤位置；不接受任意参数或保留无关占位 |
| `normalImportStepModels.ts` | 各步骤显式 Pick 端口，引用唯一表单；步骤不获得 API 客户端 |
| `steps/` | 五步与摘要的装配、交互和事实展示；摘要只显示活动配置 |
| `steps/NormalImportSubmitConfirmation.vue` | 提交确认弹窗与可选名称输入，复用 review 的唯一短时状态，不改变草稿配置或检查指纹 |
| `components/NormalImportFileSettings.vue`、`NormalImportFormatSettings.vue`、`NormalImportFormatAdvanced.vue` | 第二步的文件来源、常用格式和高级解析字段，只消费同一表单及窄端口，不各自持有业务状态 |
| `../../../components/WizardAdvancedSettings.vue` | 从既有导出高级区提取的共享呈现，保留主题、计数标题与原生开合；错误自动展开只属于视图状态，不拥有表单、参数或 API |
| `components/NormalImportParameterCatalog.vue` | 全部参数 Drawer、搜索和定位；不保存业务输入副本 |
| `components/NormalImportParameterHint.vue` | 消费目录含义，分行展示 CLI 名称与说明；只管理提示呈现，不持有参数状态 |
| `normalImportWizard.css` | 普通导入业务布局，复用平台 Token 与 Ant 状态 |

## 维护规则

- 新字段进入唯一表单与相应规则/步骤/摘要，并同步独立 DTO、服务端规则与命令映射。活动投影同时用于校验和证据失效，不维护第二份监听字段名单；参数目录冻结后须发布新版本。
- 名称不属于预检查必填条件。提交时才在弹窗填写或留空，名称独立冻结；不能把弹窗输入写回唯一配置使检查失效。第五步配置就绪后自动生成完整脱敏命令并检查，保留复制和显式重检，不恢复手动生成按钮或无限自动重试。
- 与旁路模块保持解耦：不引用旁路的状态、参数、规则或资格，不创建共享导入业务模型。`WizardFrame` 接收步骤标题、本地完整度及已配置步骤，不依赖业务模块；普通导入最后一步无真实预检事实时完整度保持 0%，旁路自己的六步不受影响。
- 只有 CSV、CUT、SQL 三个格式命名空间，只投影当前格式；越界格式或 MIX 输入被校验阻断，不进入活动解析或映射。gzip/snappy 清除等级，控制文件/自动映射/显式列名单严格单选；当前仅 CSV 可用自动映射。默认压缩算法继承 zstd，不自动写成显式覆盖。
- 参数设计沿用导出展示标准，业务含义独立。字符集和会话配置归受管连接上下文，不进入任务表单或活动投影；文件编码仍可配置。第四步错误处理常用，性能/JVM/NLS/数据行为高级；数据写入类只对含数据内容适用，DDL 保留线程和 JVM。显式包含列和排除列按平台规则择一，冲突不投影名单并阻断，原输入保留供修正。
- 页面只负责错误定位与焦点：继续配置失败时，按唯一校验结果定位首个错误字段；高级区内的错误自动展开以供修正，不复制校验规则。
- 数据源、内容或范围变化需要删除既有对象或风险配置时先确认，取消不清值。内容清值与格式暂存是不同规则，不能靠步骤卸载清理业务输入。
- 本地“已阅读影响”只表达阅读状态，不授予执行权限，不生成 `--yes`。活动配置、源/凭据修订、兼容模式、环境或节点事实变化后立即失效，A → B → A 不恢复旧确认。
- 引用读取只由 references 管理。新会话、较新请求与卸载使旧成功、错误和 finally 失效；页面 HTTP AbortSignal 只取消等待，不声称撤销服务端操作。草稿读写与检查分别由 draft / review 管理，不把引用列表成功当作运行资格。
- 离开页面或改变 draft 业务会话前保护未保存输入，步骤 query 变化保留输入。有效 draft 从服务端恢复并按修订更新；读取失败或无权时隐藏旧表单，禁止沿用旧草稿保存或继续。

## 验证入口

2026-10-16 中断续作：第二步统一为“导入结构和数据 / 仅导入数据 / 仅导入结构”，节点选项复用 `nodePlatformLabel`，按标识绑定并动态展示登记名称；节点同标识改名及刷新仍保留选择。移除无独立配置作用的“输入位置”静态行，节点本地路径与允许目录说明归入路径字段。含数据的堆低于工具 700 MiB 下限时以独立证据阻断，前后端状态和用途白名单保持失败关闭；控制面拒绝旧通过报告，配置改变后的检查清除旧失败。用户已明确不再重试数据导入，本次仅核对既有执行记录，不发起新任务；实际状态与检查结果见[执行证据](../../../../../docs/03-technical/evidence/normal-import-execution-2026-10-16.md)。

本次 48 项普通导入/API 单测、19 项 Chrome 回归、构建与 lint 通过，低堆取证调整后单项复验通过；截图已检查。业务审计 0 违规/10 项 REVIEW，向导审计 0 违规/4 项 REVIEW。节点平台跨模块引用只消费纯格式化函数，不持有节点事实、状态或 API，复用依据为导出与数据源既有同一显示规范；不为消除 REVIEW 新建公共状态或控件。低堆负例使用合成响应，控制面和 Agent 已按既有二进制流程重建并恢复健康与心跳；没有新真实导入。

2026-10-16 两项 UNKNOWN 续作：同名单表 DROP/CREATE 现在可提取列结构及删除事实，已识别普通表改为逐表 CREATE/INSERT/UPDATE/DELETE/DROP 需求，不要求 ALL 字样；角色、复杂定义、异常授权行与清理范围不完整继续阻断。MySQL 列查询不再依赖非必要的驱动元数据转义接口，固定 JDBC v10 返回状态匹配的安全原因，并拒绝旧帧、未知权限位、用途不符与尾随数据。Java 8 七组夹具、Agent/预检查/控制面/契约等受影响 Go 包测试及 vet、普通导入 SQLite 定向测试通过；前端 39 文件 459 项单测、构建与 lint 通过，六项持久化/自动检查/命名/具体原因 Chrome 场景通过。末次索引名识别、协议负例及清理范围收缩对相应 Go 包和 API 测试复验。截图已检查，临时证据为 `ob-data-orch-normal-import-check-reasons-20261016`。本轮没有真实库、真实凭据或工具执行验证，也没有修改账号授权、替换后端进程或提升执行门禁；生效需控制面、Agent 依次重建并重新预检查。下方为先前切片的历史记录。

本轮末次复核补充：有界前缀切断 UTF-8 尾字符不再误伤前面的完整记录；首条 SQL 的空表达式和同名 CREATE TABLE 后追加 DROP/ALTER 等语句不能作为有效结构证据。受影响的文件/JDBC 适配包测试与 vet 已复验。可选名称摘要文案调整后，构建、lint 和五项持久化/自动检查/命名 Chrome 场景再次通过，证据在 `ob-data-orch-normal-import-optional-summary-20261016`。

2026-10-16 自动准备与可选命名续作：三项只读 Probe、首条列结构/DDL 结构提取、一次槽位解析、绑定缓存、秘密清零、取消及独立失败投影已接入。Java 8 重新构建内嵌 JAR 并通过七组固定查询合成夹具；Go 全量测试与 vet 通过（store 全套 311.673s）。前端 39 文件 457 项单测及 17 项普通导入 Chrome 场景通过，覆盖进入第五步自动生成/检查、工具前置阻断、未启用原因、可选名称/留空提交、旧结果失效、三档桌面和原生 200%。构建、lint、业务/向导审计和秘密扫描通过；两类架构审计仍为既有 9/4 项人工 REVIEW、0 违规。已检查第五步及提交弹窗截图，证据在系统临时目录 `ob-data-orch-normal-import-auto-review-final-20261016`。新增证据码和 SQL 空表达式负例随后对受影响 Go 包与前端全单测复验通过。下方历史样式/Token 基线失败未改变，本轮不重复计为通过。没有真实数据库/凭据/OBLOADER 验证，没有替换现役服务；真实开发模式需控制面和 Agent 终端按 `r` 重建后使用新后端。

2026-10-16 第五步截图问题修复：Windows 普通导入工具检查统一使用 `<toolHome>/bin/windows/obloader.bat`，不再错误查找 `bin/obloader.bat`；合成运行时同时覆盖错误层级、导出文件替代、缺少 JDBC/Hadoop、空上下文与取消负例。工具失败时三项数据库相关检查均明确为前置阻断，专用检查未装配使用仅允许 UNKNOWN 的 `NORMAL_IMPORT_PROBE_NOT_CONFIGURED`。表格保留原布局并增加安全原因，明确显示未通过、未执行与未接入；未补齐实际执行能力，不开放提交。

本次受影响 Go 六包测试/vet、普通导入草稿存储回归、前端 38 文件 447 项、三项持久化/检查 Chrome 场景、构建、lint、业务与向导审计通过；架构审计仍为 0 违规、9/4 个既有 REVIEW。Browser plugin 未提供，沿用仓库 Playwright；浏览器结果位于临时目录 `ob-data-orch-normal-import-precheck-feedback-final-20261016`，包含截图故障与重检后反馈。测试发现隔离页面发生整页刷新干扰断言，隔离 Vite 改用独立预构建缓存并保留自身端口的 HMR，复验无业务或页面运行错误。样式审计报告 `ob-data-orch-normal-import-feedback-platform-20261016.json` 仍为 59 项，与 HEAD 基线忽略行号后的集合一致；该检查和既有 Token 失败不计通过。

控制面与 Agent 已在独立临时目录通过 `CGO_ENABLED=0`、`-trimpath` 构建，未替换现役程序。本机两个开发监视器均启用真实执行保护；按 `scripts/dev/dev-settings.mjs` 的既有规则，源码变化只提示，完成当前测试后需按控制面 → Agent 顺序在原终端输入 `r` 重建恢复，再重新运行普通导入检查。旧检查结果不自动改为通过。本轮未访问真实数据库、解析真实凭据或启动 OBLOADER。

2026-10-16 续作核对（包含 2026-10-15 完成的隔离测试）：Vitest 37 文件 443 项通过，普通导入状态、协议与持久化共 32 项；浏览器 `normal-import` 两个文件共 14 项通过。构建（含 vue-tsc）、lint、业务审计（0 违规、9 个既有 REVIEW）与向导审计（0 违规、4 个既有 REVIEW）通过。异步负例覆盖保存期间编辑、错误修订/配置响应、主动重存、引用变化、检查用途隔离、旧响应与 A→B→A、过期和卸载。浏览器使用合成 API 验证草稿恢复、CSRF/幂等/修订、文件检查、脱敏预览与 UNKNOWN 阻断，不表示真实数据库或 OBLOADER 已接入。

后端验证使用 `go test ./cmd/... ./contracts/... ./internal/... ./migrations/...`、同范围 `go vet`、秘密扫描及 `CGO_ENABLED=0 go build -trimpath`；构建成品输出到临时目录，未安装或替换运行服务。隔离用例覆盖草稿类型/所有权、未知与越界参数、确定性命令、安全槽位、文件清单与租约、错误检查用途、冻结快照及导出 Worker 拒绝普通导入。真实数据库/写权限/映射 Probe、执行日志/结果与 `load.ckpt` 恢复未实现，不计为通过。

本轮浏览器结果位于临时目录 `ob-data-orch-normal-import-g2-final-20261015`；运行入口为 `npm run test:browser -- normal-import`。测试继续使用仓库 Playwright 与隔离 Vite 15174，全部接口合成拦截。参数目录的 76 项展示与服务端 72 条定义保持映射：sys 账号/密码、字符集、会话配置四项只作受管说明，不接受任务覆盖；`--no-sys` 为固定安全派生，恢复 `--retry` 不进入新建目录。实际参数规则见[映射基线](../../../../../docs/02-design/normal-import-parameter-mapping.md)。

2026-10-16 平台样式审计报告 `ob-data-orch-normal-import-g2-platform-audit-20261016.json` 仍为 59 项，与 HEAD 基线报告忽略行号后的集合一致；本轮没有新增违规。该检查及既有 `tokens:check` 仍未通过。构建仅有既有的大包体积提示，未据此扩成无关拆包改动。

同日修正摘要中的前端阶段遗留文案，改为消费草稿与完整检查的唯一状态：已保存、未保存更改、引用变化和 UNKNOWN 均按当前事实展示。追加断言首次在刷新恢复等待处失败，测试改为显式等待草稿 GET 及读取状态结束后，两项持久化场景复验通过，结果位于 `ob-data-orch-normal-import-summary-verified-20261016`；没有改动生产恢复逻辑或放宽通过条件。最终构建与 lint 通过，页面布局未变。

以下记录为前端重构阶段的历史证据，其中“未接入”状态已由上述 G2 实现取代；平台样式与 Token 的既有失败仍保留，不能算通过。

2026-10-15 按 DEC-053 收敛参数后的实际结果：Vitest 35 文件 428 项通过，其中普通导入 18 项；普通导入 12 项浏览器场景通过，含三档桌面和原生 200% 缩放。构建（含 vue-tsc）、lint、业务审计（0 违规、9 个既有 REVIEW）、向导审计（0 违规、4 个既有 REVIEW）通过。76 项目录白名单、旁路/导出/连接覆盖污染、数据写入项与 DDL 分离、列名单冲突、参数提示分行与不误触、错误焦点和摘要均有行为证据；保存、文件发现、预检查、复制与提交未接入，浏览器只请求两个授权列表 GET。

本轮截图位于临时目录 `ob-data-orch-normal-import-parameters-final-20261015`，已人工核对参数执行区、CSV 常用/其他选项与原生 200% 输入页。样式审计报告为 `ob-data-orch-normal-import-parameters-platform-audit-20261015.json`：当前与既有 HEAD 基线均为 59 项，忽略行号后差集为 0；该检查仍不能算通过。Token 源与生成脚本本轮未改，既有 `tokens:check` 失败状态沿用下述记录，不以本轮功能检查覆盖。未运行真实数据库、凭据、Agent、OBLOADER 或替换本机服务。

在 `web/` 运行 `npm test`、`npm run build`、`npm run lint`、`npm run audit:business`、`npm run audit:wizards`。本模块 18 项单测位于 `normalImportState.test.ts`，包括 103 项完整基线减去 27 项排除后的 76 项目录核对、旁路/导出/连接覆盖污染负例、未开放格式与 MIX 阻断、五步定位、三格式/内容/映射互斥、列名单冲突、DDL 数据写入项过滤、风险失效、清值取消及引用竞态/卸载。

浏览器：`npm run test:browser -- normal-import.spec.ts`。现有 Browser plugin / browser Skill 未提供，因此使用仓库 Playwright；隔离地址为 `http://127.0.0.1:15174`，没有控制面代理，所有 API 均合成拦截。环境若设置 SOCKS HTTP 代理，仅为当前测试进程设 `NO_PROXY=127.0.0.1,localhost`。截图与追踪使用 `--output` 指向临时目录，不提交运行产物。

验证范围为五步往返、文件/格式共同校验、旁路独立六步、格式暂存、映射、风险失效、目录定位与修复回跳、确认与焦点、离开/刷新、无权/空列表、三档桌面及原生 200% 缩放。页面和合成验证均不能提升真实导入能力状态。

2026-10-15 按 DEC-052 打磨后的实际结果：Vitest 35 文件 426 项通过，其中本模块 16 项；普通导入 10 项 Chrome/Chromium 场景通过，共享四代表页三档视口、既有导出流程和高级区交互共 5 项回归通过。构建（含 vue-tsc）、lint、业务审计、向导审计及 `git diff --check` 通过。横向步骤栏与全宽工作面的几何、三格式下拉、隐藏高级字段自动展开与错误焦点、格式暂存、参数定位、旁路独立六步及目录排除旁路参数均有行为断言；三档桌面与原生 200% 均无整页横滚，摘要焦点和命令区遮挡检查通过。最后三项布局/旁路/缩放复验等待原生下拉退场后截图，步骤栏只在自身内部滚动以显示当前步骤。

截图保留于临时目录 `ob-data-orch-normal-import-polish-final-20261015`，导出回归在 `ob-data-orch-import-polish-export-regression-20261015`，最终布局与原生 200% 截图在 `ob-data-orch-normal-import-polish-delivery-20261015`。差异核对：上一轮的竖向步骤栏改为与导出相同的顶部 Steps；内容卡片改为紧凑按钮单选，七格式卡片改为三格式下拉，常用区与高级区沿用导出的既有视觉；全局 Shell 与 Token 未改。Browser plugin 未提供，使用仓库 Playwright 的隔离 Vite；未新增浏览器依赖。浏览器请求仅有两个既有授权列表 GET；未访问真实数据库、凭据、Agent 或 OBLOADER，未安装或替换运行服务。

平台样式审计仍未通过：2026-10-15 在仓库 HEAD 的独立临时源码快照与当前工作树分别运行同一检查器，均为 59 项，忽略行号后集合一致。本次移除普通导入占位页唯一使用的 `.subheading` 规则，未新增平台告警；其他历史空选择器、裸视觉值和节点自绘 Primitive 不属于本次重构范围。

`tokens:check` 同样存在既有失败：HEAD 临时源码快照检查退出 1，当前 `tokens.ts`、`tokens.css` 与 HEAD 在忽略 CRLF 后逐字相同，生成脚本未修改。本次未执行 Token 重生成或改动全局视觉值，此项不能算作通过。

2026-10-19 历史配置复用：草稿 DTO 的 sourceTaskId/sourceDerivation 只由服务端提供；useNormalImportDraft 独占 rerunLocked 派生状态，useNormalImportWizard 将其限定在第五步，视图消费状态，不复制锁定资格。服务端及仓储独立复验原配置与来源，提交仍取得新检查与确认。普通导入模板与草稿管理使用独立配置模型，见[复用契约](../../../../../docs/03-technical/normal-import-contract.md#2026-10-19-草稿管理与历史配置复用)。
