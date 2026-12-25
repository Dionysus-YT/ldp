# LDP 开发指南

从仓库根目录执行下列命令。安装包使用见 [README](README.md)，按业务查规则见[文档导航](docs/README.md)。

## 开发环境

Go 版本以 [go.mod](go.mod) 为准。Node.js、npm 版本和前端任务见 [web/package.json](web/package.json)，依赖按锁文件安装。构建目标见 [build-targets.json](scripts/build-targets.json)，交叉构建不代表目标机验收。三个构建目标对应[四个验收环境](docs/03-technical/development-task-map.md#构建目标与四环境验收)，两套 ARM 环境共用产物也要分别实测。

## 工程结构

| 目录 | 内容 |
|---|---|
| `cmd/` | 服务端与 Agent 的程序入口 |
| `internal/` | 业务实现、Agent 协议及基础设施 |
| `contracts/`、`migrations/` | API 契约与 SQLite 迁移 |
| `web/`、`design-system/` | Vue 前端与设计规范 |
| `scripts/` | 构建、启动器与验证脚本 |
| `docs/` | 产品、设计、技术与证据文档 |

- 服务端入口 `cmd/ldp_server/`，业务在 `internal/server/`。执行端入口 `cmd/ldp_agent/`，执行逻辑在 `internal/agent/`。通信协议见 `internal/agentprotocol/`。
- 工具参数目录见 `internal/parammeta/`，命令生成见 `internal/commandgen/`。改动前核对[参数契约](docs/03-technical/parameter-command-contract.md)及对应任务类型的测试。
- 工作台按 `web/src/workbench/` 下各模块的 README 定位实现。设计 Token 从 `web/src/platform/tokens.ts` 生成，修改后执行 `npm --prefix web run tokens:generate`，同时核对工作台和登录页样式。

## 源码开发模式

开发入口区分 `server` 与 `agent`，项目环境变量使用 `LDP_*` 前缀。安装版与开发版不得共用数据目录。

Windows x86_64 本地开发先跑隔离回归。**开发版和安装版启动后均可领取已获授权的真实任务**。启动前检查节点绑定和待运行任务；未获授权不得发起外部探测、凭据解析或业务操作。

```powershell
# 先跑合成导出回归，使用临时 SQLite 与假依赖
.\scripts\verify-export-synthetic.ps1

# 首次或前端锁文件变化后安装依赖
npm --prefix web ci

# 终端一：开发服务端 + Vite，首次提示设置开发 admin 密码
.\scripts\dev.ps1

# 终端二：需要节点联调时启动开发 Agent，首次自动报到
.\scripts\dev.ps1 -Agent
```

浏览器访问 **`http://127.0.0.1:18443`**，以 `admin` 登录。开发 Agent 无需下载安装。首次启动后，在「执行节点 → 待接入」核对终端识别码，点「确认接入」，填入本机工具目录、Java 8 可执行文件和任务数据目录并保存。等待心跳和环境检查通过后启用。此回环地址不能用于其他机器。

后续启动复用 `var/dev/ldp_agent/data/agent-security/` 身份，无需再次注册。监视器使用 `18444`、`18445` 回环端口防止重复运行；端口占用时退出，不接管已有进程。

开发控制面启动时核对源码（含嵌入资源）、启动器、Go 构建环境及成品摘要。命中时复用控制面和三平台资源；删除 `var/dev/ldp_server/dev-build.json` 后再启动可强制重建。使用自定义 GOFLAGS 或启用 Go 工作区时跳过复用。Vite 同步预热首页模块，开发终端显示构建、SQLite 校验与迁移、身份与授权等耗时，HTTP 健康检查和 Vite 客户端请求均成功后才提示可访问。

需要重建时并行生成 `var/dev/ldp_server/agents/` 下的 Windows x86_64、Linux x86_64 和 Linux aarch64 下载资源。三套二进制与启动入口先在独立目录构建，全部成功后发布；失败时保留上一套完整资源。节点列表页生成的 ZIP 仍由下载处理器绑定本机控制面地址，不依赖 `artifacts/` 中的历史成品。此过程不安装或启动分发的 Agent，Linux 交叉构建不等于原生验收。

| 修改内容 | 开发反馈 |
|---|---|
| `web/src/` 内 Vue、TS、CSS | Vite HMR，无需重编译控制面 |
| 对应 `cmd/`、`internal/`、`contracts/`、`migrations/` 的源码和嵌入资源，以及 `go.mod` / `go.sum`；控制面同时监视 `cmd/ldp_agent/` 和 `scripts/distribution/` | 约一秒检测；发现变化只提示，结束测试后输入 `r` 并回车重建重启 |
| Go 编译失败 | 保留数据；修复后输入 `r` 重试；不运行旧程序冒充新版本 |
| 控制面重启 | SQLite和 Agent 身份保留；浏览器重新登录 |
| 启动器或开发配置变化 | 退出对应终端后重新执行入口 |

按 `Ctrl+C` 停止对应入口。固定停止标记触发正常关闭流程；停止超时则阻止二进制替换。不要直接关闭终端窗口来代替正常退出。

修改 Agent 心跳字段、并发预算或其他两端协议后，结束当前测试，先在控制面终端输入 `r` 并回车，待重建与健康检查完成，再在 Agent 终端输入 `r` 并回车。前端 HMR 或只重启 Agent 不会更新正在运行的控制面。旧控制面可能返回心跳 HTTP 400 拒绝新字段；这属于协议不匹配，不能据此删除 `agent-security/`或重新注册节点。心跳 HTTP 401/403 才归类为机器认证拒绝；其他非成功状态保留安全的 HTTP 状态码，不显示响应正文。

开发入口独占终端输入，Vite 不读取 stdin，避免其 CLI 快捷键与控制面 `r` 重建争抢输入。判断更新是否生效须核对控制面进程启动时间、二进制构建时间及健康响应，不能只凭 Vite 页面重载或 Agent 重启判断。

要停止整套开发环境，先结束当前测试任务，在 Agent 终端按 `Ctrl+C`，再在控制面终端按 `Ctrl+C`；后者会同时退出它管理的 Vite。关闭浏览器不等于停止开发服务。开发数据和身份会保留，下次使用相同命令启动即可。

`scripts/dev.ps1` 是开发用户入口，由同目录的 `dev.mjs` 编排启动。开发辅助脚本集中在 `scripts/dev/`，构建目标共用 `scripts/build-targets.json`。`build-package.ps1` 用于稳定版本构建，`distribution/` 是安装包启动器。`tests/`、`verify*` 和 `check-secrets*` 属于验证工具。`build-jdbc-probe.ps1` 用于固定 JDBC 探针构建，`visual-regression-diff.ps1` 是通用图片差异工具。

开发控制面启动后最多等待 120 秒就绪，包含 SQLite 校验与迁移；每次 HTTP 检查最多 2 秒且受剩余总时限约束。进程提前退出或用户取消会终止等待。超时会报告最后一次健康检查错误，再按原流程正常停止进程；随后 SQLite 的 `context canceled` 可能是停止触发，不能单凭该错误判断数据库损坏。不要因此删除数据库、WAL 或根密钥。隔离回归入口为 `node --test scripts/tests/dev-readiness.test.mjs`，覆盖超过旧十秒窗口、持续失败、剩余预算、提前退出与取消。

`var/dev/` 在首次启动后生成。已有 `var/local-mvp.db`（含 WAL/SHM）、根密钥、`local-mvp-logs/` 和 `local-mvp-obdumper-4.3.5/` 仍可能承载旧数据、证据和测试工具，不因名称包含 `local-mvp` 就判定可删；它们不会由开发启动器自动迁移或删除。

开发实例只使用 `var/dev/`。导出、普通导入、旁路预检查和旁路导入随服务启动提供，不需要额外参数。启动不创建任务；已注册的 Agent 可能领取已有任务。协议与工作台同步更新，升级时先结束在途作业，再重建控制面和所有 Agent，不混用旧版。

仅可按当前已授权范围验证数据库、固定 JDBC 探针和官方工具；正常任务授权、环境校验、预检查、命令生成及证据门禁不变。前端 HMR 继续工作，Go 保存不会自动中断测试；输入 `r` 或 `Ctrl+C` 是明确重启/停止动作，执行前应结束当前测试。启动器清除继承的业务环境变量。管理员登录、CSRF、浏览器/机器身份隔离继续生效，只有认证后的页面与 HMR 转发给 Vite。

## 开发验证

在仓库根目录按影响范围选检查。总门禁会用 `npm ci` 重装 `web/node_modules`。只改局部时可复用已按锁文件安装的依赖。

| 范围 | Windows | Linux / Shell |
|---|---|---|
| 整体工程检查 | `./scripts/verify.ps1` | `sh scripts/verify.sh` |
| Export 合成回归 | `./scripts/verify-export-synthetic.ps1` | `sh scripts/verify-export-synthetic.sh` |
| 启动入口隔离回归 | `powershell.exe -NoProfile -ExecutionPolicy Bypass -File scripts/tests/distribution.ps1` | `bash scripts/tests/distribution.sh` |

本地和 [CI](.github/workflows/ci.yml) 共用以下入口。

- 三类任务行为差分用 `node scripts/tests/compare-task-behavior.mjs`。本地需有提交 `e58cd65`、Go 依赖缓存和 tar。脚本通过临时源码目录和 Go overlay 比较命令生成与任务投影，退出时清理，详见[验证说明](docs/03-technical/architecture.md#稳定性验证)。
- Go 格式、测试与 vet 用 `node scripts/verify-go.mjs`。定位时可缩小到包，例如 `go test ./internal/server/exportdomain`。
- 开发脚本与合成夹具用 `node --test "scripts/*/*.test.mjs"`。CI 另跑命名证据检查 `python3 -B scripts/tests/test-naming-evidence.py`。
- 前端用 `npm --prefix web run verify`，构建时已检查类型。交互改动按[前端基线](docs/03-technical/frontend-platform-baseline.md)另跑受影响的浏览器用例，例如 `npm --prefix web run test:browser -- tests/account-menu.spec.ts`。

合成回归使用临时数据和假依赖，不构成真实数据库、官方工具或目标平台运行验收。启动入口测试使用假服务操作，不安装系统服务。

文档或入口变更运行 `node --test scripts/tests/docs.test.mjs`。迁移隔离测试运行 `go test ./internal/server/migrate`。涉及接口、机器协议或任务状态时运行 `go test ./contracts ./internal/agentprotocol ./internal/server/task ./internal/server/execution`。安全和状态变更补拒绝或失败用例。

## 从源码构建

在 Windows 开发机的仓库根目录执行。

```powershell
# 首次构建或前端锁文件更新后安装依赖
npm --prefix web ci

# 构建前端及三个目标的服务端、Agent 成品包
./scripts/build-package.ps1 -Version 1.0.0-local
```

`-Target` 可选 `windows-x86_64`、`linux-x86_64` 或 `linux-aarch64`。例如在构建命令后加 `-Target linux-aarch64`，只生成该平台的服务端 ZIP。省略 `-Target` 时生成三个服务端 ZIP。每个 ZIP 都含三平台 Agent 下载资源。

### 节点离线安装包

开发控制面直接读取仓库 `var/installers/`，独立于 `var/dev/`，原包不入 Git。发布脚本只将 `internal/server/deployment/installers.json` 列出的原包复制到各服务端的 `installers/`，有固定摘要的包在发布前校验 SHA-256。缺包时构建提示、页面禁用对应项；启动和下载都不联网。补齐清单内的原包后刷新执行节点页即可。更换版本时同步更新清单中的文件名、大小、SHA-256 和 `NodeDownloads.vue`，再重建控制面（开发终端输入 `r` 并回车）。不要把凭据、已配置目录或解压后的工作目录放入这里。

[导数工具环境要求](https://www.oceanbase.com/docs/common-oceanbase-dumper-loader-1000000004997314)列出 Oracle JDK 8u3xx 和 OpenJDK 8。当前本地提供的 Oracle JDK 8u511 不在上述 3xx 范围内，仅供下载，未做任务执行适配验证。Windows x64 使用 ZIP，Linux x64 和 aarch64 使用 TAR.GZ。保留原包、许可和声明，仅在取得相应分发授权后提供 Oracle JDK，不以其他版本改名替换。

输出位于 `artifacts/release-时间/`，包含目标 ZIP、对应目录、`SHA256SUMS.txt` 和 `release-manifest.json`。程序嵌入版本、源码提交（含 dirty 标记）和 UTC 构建时间。构建不会安装、停止或更新现有服务。完整包中的 `web/` 和 `agents/` 必须与服务端程序一起交付。

## 按任务阅读

- 改业务或页面先查[模块设计](docs/02-design/README.md)和[设计系统](design-system/MASTER.md)，交互与组件治理见[前端基线](docs/03-technical/frontend-platform-baseline.md)。
- 改协议或存储先查 [OpenAPI](contracts/openapi.json) 和[迁移说明](migrations/README.md)。按[技术索引](docs/03-technical/README.md)定位授权、任务状态或启动隔离契约。
- 判断是否能交付时查[任务地图](docs/03-technical/development-task-map.md)，安装和恢复见[运维手册](docs/03-technical/deployment-operations.md)。
