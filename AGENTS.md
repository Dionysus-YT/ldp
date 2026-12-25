# LDP 仓库协作规范

本文件只维护长期有效的项目边界。开发与验证按需查阅 [开发指南](DEVELOPMENT.md)，业务与技术细节从[文档导航](docs/README.md)定位。

## 项目入口

- 判断能力范围时，按[领域术语](CONTEXT.md)区分产品预期、实际行为和验证结论。查决策依据看[产品决策](docs/01-product/decisions.md)，查交付进度看[任务地图](docs/03-technical/development-task-map.md)。
- 服务端从 `cmd/ldp_server/` 进入 `internal/server/`，Agent 从 `cmd/ldp_agent/` 进入 `internal/agent/`。改接口时对照 [OpenAPI](contracts/openapi.json)、`internal/server/httpapi/` 和 `internal/agentprotocol/`；改库表时按[迁移说明](migrations/README.md)在 `migrations/ldp/` 追加迁移。
- 改工具参数时，对照[参数契约](docs/03-technical/parameter-command-contract.md)、参数目录 `internal/parammeta/` 和命令生成器 `internal/commandgen/`。
- 改工作台时，从 `web/src/workbench/` 对应模块的 README 和[设计系统](design-system/MASTER.md)入手。修改 [Token 源文件](web/src/platform/tokens.ts)后，在仓库根目录运行 `npm --prefix web run tokens:generate`，同时核对工作台和服务端登录页样式。

## 产品与架构

- LDP 只编排 OB Loader/Dumper 的导出、普通导入和旁路导入。仅支持项目明确准入的工具版本、参数和执行方式，不因工具具备某项能力就自动开放。
- 服务端负责编排、授权和任务状态判定。Agent 主动连接服务端，执行获准的任务并上报事实。两端通过协议协作，实现相互隔离。
- 工作台只访问服务端。浏览器与 Agent 身份隔离，浏览器不得直接连接 Agent 或启动工具。
- 禁止远程 Shell、任意命令执行、任意文件浏览和独立 SQL 执行。结果集导出仅接受单条 `SELECT`，必须设置正整数行数上限，与对象选择及其他筛选互斥，禁止通过文件引用输入 SQL。

## 工程契约

- 修改接口、权限、任务状态或工具启动逻辑前，核对现行契约、实现和测试。发现冲突先报告，不据此扩大能力或权限。历史文档和验收记录不能替代当前授权。
- 执行参数与脱敏展示共用同一命令生成器。界面沿用项目设计系统和组件规范，设计 Token 从唯一来源生成，禁止手改生成产物。新增或修改的代码注释用中文。
- 优先复用现有依赖。新增第三方依赖或升级依赖主版本前，先向用户确认。
- 不主动增加历史兼容层，保留明确要求的升级、回退和数据保护契约。
- 功能、接口或架构发生实质变化时，同步更新对应的现行文档。

## 安全与数据

- 工作台和 Agent 统一使用 HTTP，仅部署在可信隔离网络。HTTP 不加密传输，不提供服务端身份验证。不得因此取消登录、机器认证、授权、CSRF 或秘密用途限制。
- 认证或授权不足即拒绝。明文秘密仅短时使用，禁止持久化或进入命令行、日志、快照、审计、错误、普通响应、Git 和测试输出。凭据加密存储，根密钥独立保护。向 Agent 交付秘密仅限专用认证通道，按用途和有效授权提供所需值。
- SQLite 仅限单控制面使用本机磁盘。不得静默改写历史迁移。工作台、服务端与 Agent 必须版本兼容。独立新装使用空目录，不覆盖旧安装或复用旧库。升级与回退须保留身份、根密钥和数据，回退时整套恢复匹配的程序与数据。

## 执行与验收

- 默认使用临时数据库和合成依赖做隔离验证。启动开发实例前核对实际生效的执行开关，不能因省略启动参数就假定真实能力已关闭。
- 真实外部探测、真实凭据解析、官方工具执行和真实业务数据库操作须满足项目准入并获明确授权。受控 TCP 例外仅限开关启用时由 Agent 检查指定对象存储端点的可达性，不发送凭据或业务数据，不授权凭据验证或业务执行。
- 涉及安全、任务状态或平台差异时补失败反例。构建、合成回归、真实任务和各目标平台验收分别报告。任务成功须核对结果证据，不能仅凭退出码或历史记录判定。安装、升级和回退后实测 HTTP 就绪。

## 开发与质量约束

- 开发阶段以正确设计为先，不为废弃设计产生的历史数据引入兼容分支；允许重建测试数据，禁止未经授权清理真实业务数据。
- 改动须保证用户体验（效果与信息密度）、开发维护（可读可测）、Agent 协作（可查可复算）三方面均不退化；任一维度退化或破坏现有有效功能，均视为验收不通过。
- UI 与交付物优先删除冗余文案；若精简后难以理解，应优化布局与信息架构，而非堆叠解释性文字。

### 按变更范围选择检查

局部变更做定向验证；跨模块变更或涉及关键行为的变更，执行整体检查及对应的专项验证。

从仓库根目录执行。Go 版本见 [go.mod](go.mod)，Node.js 和 npm 版本见 [web/package.json](web/package.json)。前端首次安装或锁文件变化后先运行 `npm --prefix web ci`。

- 文档或入口：`node --test scripts/tests/docs.test.mjs`。
- Go 格式、测试和静态检查：`node scripts/verify-go.mjs`。接口、机器协议、任务状态和迁移的定向测试见[开发验证](DEVELOPMENT.md#开发验证)。
- 前端：`npm --prefix web run verify` 不含浏览器用例。交互改动按[前端基线](docs/03-technical/frontend-platform-baseline.md)另跑受影响的用例。
- 整体检查：Windows 用 `./scripts/verify.ps1`，Linux 用 `sh scripts/verify.sh`。两者都会重装 `web/node_modules`。
