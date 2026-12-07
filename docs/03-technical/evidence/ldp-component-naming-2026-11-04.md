# LDP 运行组件命名统一（2026-11-04）

> 本记录是首轮源码与隔离成品阶段；后续目录迁移及本机安装的当前结论分别见[目录记录](ldp-local-directory-rename-2026-11-04.md)和[命名收口](ldp-naming-closeout-2026-11-04.md)。以下阶段事实保留原始范围，不外推为后续安装结论。

## 范围与维护入口

按用户确认，将服务端和执行节点程序、系统服务、安装包、下载入口及 Go 启动目录统一命名。未新增业务能力、依赖、数据库迁移或机器协议字段。

| 对象 | 服务端 | 执行节点 |
|---|---|---|
| Go 入口 | `cmd/ldp_server/` | `cmd/ldp_agent/` |
| 程序 / Windows 服务 | `ldp_server` | `ldp_agent` |
| Linux unit | `ldp_server.service` | `ldp_agent.service` |
| ZIP | `ldp_server-<平台>-<架构>.zip` | `ldp_agent-<平台>-<架构>.zip` |

Windows 程序追加 `.exe`；平台组合仍为 `windows-x86_64`、`linux-x86_64`、`linux-aarch64`，Go 构建目标仍为 `windows/amd64`、`linux/amd64`、`linux/arm64`。

- `internal/buildinfo/components.go` 是 Go 正式组件名的维护入口；程序版本输出、服务注册和下载资源选择使用该定义，下载路由共用包名前缀。
- `scripts/build-package.ps1`、`scripts/dev-agent-packages.mjs`、`scripts/dev.mjs`、verify 与 CI 同步采用新入口和文件名。开发模式明确分开模式、状态目录和组件名，原 `var/dev/control-plane/`、`var/dev/agent/` 保留。
- `internal/deployment/packages.go`、`browser.go` 与 `web/src/workbench/nodes/nodePlatformRules.ts` 同步新下载名；原有三平台映射、认证、方法和缺失资源拒绝边界保持。
- 本地用户可以从文件名和服务状态辨认组件；维护人员和 Agent 可以从同名 `cmd/` 入口定位构建与生命周期，节点页面仍由原平台规则唯一派生下载地址，无新增状态所有者。

保留 Go module `ob-data-orch`、`OB_DATA_ORCH_*`、`/api/v1`、`/agent/v1`、JSON/SQLite 格式、身份、密钥、CA、状态目录和日志上传队列。历史验证记录保留当时名称。

## 旧安装迁移

具体操作见[部署手册](../deployment-operations.md#2026-11-04-ldp-组件命名切换)。旧安装先更新原目录启动器，再选择“3 升级”，不能让旧启动器直接查找新包。

Windows 识别 `OBDataOrch` / `OBDataOrchAgent`，核验原目录与账户 SID 后，使用标准输入短时取得原账户密码，为新名称安装服务。原服务先停止并禁用，新服务保留启动参数、启动方式、服务级环境和延迟自启；新服务与控制面健康检查通过才删除旧注册。新旧服务冲突、原服务状态转换中或目标新程序已存在时拒绝迁移。

Linux 识别 `ob-data-orch` / `ob-data-orch-agent`，明确分开服务名与运行账户；保留旧账户、unit 参数、环境及自启状态。只按字面前缀替换唯一 `ExecStart` 及默认描述，不执行 unit 内容；非标准 unit、drop-in、未知状态和新名称冲突均拒绝自动迁移。

两平台在独占恢复目录暂存程序与页面/分发资源，不复制或覆盖身份和业务数据。失败时恢复原资源及原运行状态；恢复失败保留快照并报错。控制面通过新版 `-check-stopped` 仅在数值本机监听地址短时绑定端口，配置损坏、DNS 名称和端口占用拒绝替换，不访问数据库、存储或外部端点。

命名改造不新增 SQLite 迁移。跨其他版本时仍可能执行既有前向迁移；恢复目录只覆盖程序资源，旧程序对超出自身支持的 schema 失败关闭，不自动降级数据库。

## 本地验证

| 检查 | 实际结果 |
|---|---|
| `go test ./cmd/... ./contracts/... ./internal/... ./migrations/...` | 通过；最终版本输出、下载与停服核验另做定向复验通过 |
| `go vet ./cmd/... ./contracts/... ./internal/... ./migrations/...` | 通过 |
| Windows 原有分发入口夹具 | Windows PowerShell 5.1 通过；包含路径、SID、初始化、重新注册、升级资源缺失与配置保留 |
| `scripts/tests/component-naming.ps1` | Windows PowerShell 5.1 下 14 个场景通过；覆盖来源识别、冲突、两组件切换、安装/健康/停服失败、恢复失败留证、禁用及转换状态拒绝 |
| Linux 原有分发入口夹具 | Git Bash 下 32 个合成场景通过，所有 systemd/账户命令均为夹具 |
| `scripts/tests/component-naming.sh` | Git Bash 下 13 个合成场景通过；账户/参数/环境、自启保留及启动、健康、端口、恢复、资源和 unit 边界均覆盖 |
| 开发包、设置与就绪 | Node 13 项通过；旧名二进制与旧平台资源整套替换场景最终复验通过 |
| 前端类型与节点生命周期 | 类型检查通过，`nodeLifecycle.test.ts` 54 项通过 |
| 定向 ESLint、业务架构审计 | 通过；审计测试 11 项，0 violations，保留 30 项人工 REVIEW；本次没有新增状态副本、跨模块依赖或改动业务请求边界 |
| 前端生产构建 | 通过；保留既有大 chunk 提示，未更改构建阈值 |
| 秘密扫描、Go 格式和差异检查 | 通过 |

Windows/Linux 迁移夹具已分别接入对应 verify 入口，并加入 CI 的两平台分发夹具任务。这里记录本地执行结果，不将工作流配置变更说成远端 CI 已运行。

## 成品与隔离联调

成品位于 Git 忽略目录 `artifacts/release-ldp-naming-20261104/`。三个完整控制面 ZIP 均包含三平台 Agent 分发素材，Agent 完整注册包仍由部署实例在下载时绑定其公开地址与 CA，不将合成实例的绑定包作为交付物。

- 使用 `CGO_ENABLED=0` 和 `-trimpath` 构建。三个 ZIP 共 442 个文件逐项核对字节、CRC、路径和完整性；12 份包内二进制核对 Go module 入口、GOOS/GOARCH、CGO 与 trimpath 信息，Windows 版本输出使用正式组件名。
- `SHA256SUMS.txt` 保存三个完整 ZIP 的 SHA-256；`verification.json` 保存包内二进制摘要、文件计数和实际隔离下载结果。
- 新构建 Windows 服务端使用临时数据目录、动态回环端口、合成管理员、独立 CA 和关闭的真实执行开关启动。HTTPS 健康 200、登录 303；三平台新名称 HEAD/GET 均为 200，文件名、ZIP 条目、程序字节、执行权限、配置绑定和 CA 公钥全部核对通过。
- 匿名下载 303，旧名称/旧构建架构别名/未支持平台 404，写方法 405；停服后 `-check-stopped` 通过，与 `-version` 混用拒绝。临时服务已停止，临时配置和身份材料已清除。

仅完成源码、合成验证与独立成品构建。未提交、推送、替换或重启用户的控制面/Agent；未安装真实 Windows 服务、修改系统账户或信任库，也未在三个麒麟目标原生执行。未运行真实 Agent 注册、数据库/存储探测或官方工具；不提升既有真实能力及 G3/G4/发布门禁。
