# WSL Linux x86_64 真实工具验收（2026-11-05）

## 结论与范围

按用户“先使用 WSL 测试 Linux x86_64 的实机和真实工具验收”的要求，完成 **33/33 项真实 API 验收，18 个真实导入导出任务成功**，并独立核对目标库行集、表结构和导出文件。控制面、Agent、Java、JDBC、OBLOADER、OBDUMPER 均为 WSL 内实际运行的 Linux x86_64 进程，没有使用假工具或把 Windows 工具结果算作 Linux 结果。

最终候选包为 **1.0.0-rc.4**。本轮证明 Ubuntu WSL2/Linux AMD64 的下述组合可用；不外推麒麟各发行版、Linux aarch64、Oracle、对象存储、全部参数组合、GUI 操作或生产环境验收。正式支持矩阵仍以[技术栈](../technology-stack.md#51-构建产物与正式环境矩阵)为准。此前候选状态见[三平台记录](three-platform-execution-2026-11-04.md)。

## 环境、授权与连接

- Ubuntu 22.04.5 LTS，WSL2 内核 `6.18.33.1-microsoft-standard-WSL2`，`x86_64`，glibc 2.35，systemd 为 PID 1；约 15.56 GiB 内存。
- 官方 Eclipse Temurin JRE `1.8.0_504`，从 Adoptium 官方发行渠道取得；归档 SHA-256 为 `52dcd578baca1d3e449ea86768a9129c0ee04d7b22565695498353cc66940c61`。
- 本机官方 OB Loader/Dumper `4.3.5-RELEASE` 的 143 个 JAR 只读复制到 Linux 独立目录。主 JAR SHA-256 为 `b43f88caafd2c62462cfdeff38a0fd7088b0195c5d064074f977bc0b363fec06`。Java 与两种工具的真实版本查询通过。
- 仅使用已有授权的 `TEST / MYSQL / test-mysql`，创建两个带 `odo_owner` 的本轮专属小型合成库。没有读取或写入业务表，没有修改原 Windows 服务、身份或数据源配置。
- WSL 安装根为 `/opt/ldp-wsl-acceptance/20261105-b121f3ba209a`，HTTPS 回环端口 `19443`；独立 CA、管理员、机器身份及状态目录。服务账户分别为 `ldp_server`（UID 999）和 `ldp_agent`（UID 998）。
- 本机使用 Mirrored 网络与 Windows VPN；WSL 直达原 TEST 地址的 TCP 检查超时。实际成功路径为 **Linux 原生进程 → Windows 回环 TCP 转发 → 原 TEST SQL/RPC 端口**。只在隔离实例的克隆数据源登记 `127.0.0.1:19481`，旁路 RPC 对应 `19482`；不据此证明 WSL 的 VPN 直达路由可用。转发不记录载荷。曾试验的 Agent UID/单一地址限定 NAT 规则已移除，没有改变 VPN、默认路由或防火墙默认策略。
- 认证沿用正常 HTTPS 登录、会话与 CSRF；数据库密码由固定只读辅助进程解密，经匿名管道及正常业务 API 建立隔离源，不进入 argv、环境变量或凭据文件。

测试期间保持专用 WSL 前台会话。Microsoft 明确说明 [systemd 服务不会维持 WSL 实例运行](https://devblogs.microsoft.com/commandline/systemd-support-is-now-available-in-wsl/)；初轮临时 `wsl.exe` 退出后实例停止，曾导致连接中断。随后保持前台会话并正常重新登录，没有关闭或重启其他 WSL 工作负载。

## 本轮发现与修复

| 缺陷 | 真实表现与修复 |
|---|---|
| systemd 工作目录外层引号 | 真实 `systemctl` 报 `WorkingDirectory= path is not absolute`。生成的 `WorkingDirectory` 改用路径原值，`ExecStart` 保留参数引号。实际重新生成、加载并启动两个 unit 通过 |
| 首次安装没有私有工作区 | 环境检查报告工作区缺失，固定版本探针返回不可用。读取已关联运行时配置后先创建受限私有根目录，失败继续阻断；Windows 与 Linux 原生测试覆盖首次创建、`0700` 和文件占位拒绝 |
| 服务已启动但 HTTPS 未就绪 | 真实重启后第一次健康检查退出 1，一秒后退出 0。入口增加最多六次健康复验；延迟成功及持续失败夹具通过，真实安装与升级健康复验通过 |
| Linux 命令证据被误拒绝 | 四个普通导入任务已成功，但证据接口拒绝唯一生成器产生的 `-p '******'`。只增认精确 Linux 占位形态，任意真实值、附加字符及额外密码形式仍拒绝；正常授权接口与负例测试通过 |

验收脚本同时适配 Linux 路径、按场景选择及正常 API transport；导出脚本的占位符断言兼容 Linux 引号。第一轮夹具复制路径错误没有产生任务；修正后，Windows 生成的 CUT 文件因 CRLF 与显式 LF 不匹配而被预检查正确阻断。仅转换本轮合成 CUT 文件的换行后，以新预检查提交，保留失败记录，不修改产品的映射规则。

## 实际任务与内容证据

| 范围 | 验收结果 | 独立结果核对 |
|---|---|---|
| 普通导入 | 13/13，5 个真实任务：CUT、SQL、仅 DDL、全字段引用 CSV、DDL+引用 CSV | 完整行集、六列顺序与结构；NULL、空字符串、空白、引号、反斜杠、多行文本、中文与 emoji、DECIMAL |
| 导出 | 6/6，6 个真实任务：CSV、zstd、snappy、SQL、CUT、仅 DDL | 全部 9 个输出文件；清单数量/字节、CSV 头与行、解压后完整内容、SQL 字面量、CUT 字段和 DDL 对象 |
| 旁路导入 | 14/14，7 个真实任务：基础、分片、分隔符、增量、清空、线程、并行 | 七表完整行集；增量保留原行、清空移除原行；同表 commit 日志、退出码 0、计划/实际匹配 |

普通导入还核对未引用空白、列数不匹配、低堆、空输入、旁路字段及任务密码字段拒绝，文件发现不能解锁提交，修改配置使旧证据失效。旁路核对 BIT、VARBINARY、虚拟列、带索引替换与 LOB 替换阻断，以及最终确认、同幂等键重放、跨键重复提交拒绝和旧证明失效。

所有任务通过正常草稿、唯一命令生成器、固定预检查、提交、Agent 领取、真实工具、终态和日志链路。成功任务退出码均为 0、计划/实际参数匹配且无待核对状态；退出码本身不作为内容通过依据。

版本推进事实：四个普通导入任务在 rc.3 执行成功，随后在 rc.4 正常读取修复后的命令证据，并通过不提交的等价新草稿比较和独立读回复验，没有重复写入。这次 rc.3→rc.4 的业务修复位于控制面命令展示检查，Agent 执行逻辑未变。CUT、六个导出及七个旁路任务均在 rc.4 执行。最终安装程序与 rc.4 成品摘要一致。

## 安装、重启、安全与清理

- 真实 systemd 安装入口、unit 生成/加载、启用、启动、升级及 HTTPS 健康检查通过。先修复旧入口，再按“停止 → 端口释放核验 → 删除旧程序 → 安装成品 → 恢复验证”升级；不覆盖运行中的程序。
- 使用与 rc.4 相同的已修复 launcher 在 rc.3 重新生成两个真实 unit；再用 rc.4 完整包升级。原配置、CA、根密钥及 Agent 身份文件逐字节保留。
- 最终实际重启两个服务，核对新 PID、`/proc/<pid>/exe` 与成品摘要、非 root UID；正常登录、健康、同一节点/Agent 身份、新 boot ID 与 `NORMAL` 环境恢复。
- Agent 私有工作区 `0700`、所有者 UID 998；任务结束后 execution 目录及清理护栏均为 0，没有自动清理未知历史残留。
- 108 个持久化文本证据文件、860468 字节通过现有 TEST 密码及其可恢复编码核对，也未发现本轮管理员明文。源码秘密扫描通过；没有把秘密、数据库、私钥或工具输出加入 Git。
- 两个专用库均在核对 `odo_owner` 后删除并验证不存在；隔离数据源归档，未提交草稿清理，无活动或待核对任务。
- 两个测试服务最终均 `inactive / disabled / MainPID=0`，保留私有安装与身份供复核；临时回环转发、试验 NAT 规则和前台保活进程均已结束，五个测试端口均未监听。

## 工程检查与交付

- 全量 Go 测试及 vet 通过；受影响控制面、Agent、执行/环境组件与固定夹具测试通过。
- 新增工作区测试在 Linux AMD64 测试二进制中原生执行通过。
- Linux 分发夹具 33 项、命名迁移夹具 14 项通过；两个 E2E JavaScript 入口语法检查通过。
- Vue 类型检查/生产构建、三平台完整打包通过；保留既有 chunk 大小提示。
- 三个 ZIP 的逐项 CRC、展开字节、SHA-256 和清单长度通过；六种唯一程序的 OS/架构、CGO=0、trimpath、嵌入版本/提交/构建时间通过。PowerShell 入口保留 UTF-8 BOM，解析无错误。

发布目录：`artifacts/release-wsl-1.0.0-rc.4-20261105/`；源码提交标识 `e58cd65994eb98c2cc221cac2e37da9509855a25-dirty`，构建时间 `2026-11-05T02:25:37Z`。本轮没有提交、推送或对外部署。

| 安装包 | SHA-256 |
|---|---|
| `ldp_server-linux-x86_64.zip` | `a9dea7d84e4348e692486f2b2e9efaff3508ec0c1a753b9e6a9fac163a917160` |
| `ldp_server-linux-aarch64.zip` | `5e1dd7a1defc210e21d4b1c9bb6e6409cc6128e5edc8b17e7bb4a9881c435740` |
| `ldp_server-windows-x86_64.zip` | `6509901b7a8b920364abf227223a9ae438a5bdc67201151edaf436a1ee429a5a` |

可复核证据位于 `artifacts/wsl-real-acceptance-20261105/`：`normal-final.json`、`export-final.json`、`direct-independent-verification.json`、`native-upgrade-rc4.json`、`native-installer-rc3.json`、`native-lifecycle.json`、`lifecycle-api.json`、`cleanup.json`、`native-final-state.json`、`evidence-secret-audit.json`、包清单及检查日志。旁路原始回执位于 `artifacts/direct-load-e2e-20261105-6f36b74b74a9/`。中途失败报告保留，最终汇总不把未完成或早期失败计为通过。
