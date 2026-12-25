# 自动化测试网络监听专项排查

## 根因

`deployment.test.exe` 中，`TestUpgradeState恢复数据库和对应日志` 原先先申请并释放一个回环端口，再把该端口写入 `PublicURL`，由 `OpenSettings` 生成安装配置。正式安装规则只从公开 URL 取端口，写入的 `ListenAddress` 形如 `:端口`。两次备份和两次恢复各经 `CheckStopped` 调用 `net.Listen("tcp", settings.ListenAddress)`，因此会尝试在通配地址绑定四次。回环公开 URL 并不限制监听接口。源码证实了触发路径，本机未取得可与原弹窗对应的历史防火墙审计事件。

调用链见 [升级恢复用例](../../../internal/server/deployment/upgrade_state_test.go)、[安装配置生成](../../../internal/server/deployment/settings.go)、[备份和恢复](../../../internal/server/deployment/upgrade_state.go)及[停机检查](../../../internal/server/deployment/health.go)。

## 监听清单

本次扫描覆盖 Go 测试、Vitest、Playwright、脚本及 CI 入口。Go 测试中有 47 个文件使用 Recorder，23 个文件使用 `httptest` 临时 HTTP 服务，2 个文件使用 `net.Pipe`。标准库的 `httptest` 优先绑定 IPv4 回环动态端口，IPv4 不可用时回退到 IPv6 回环。日常开发脚本的固定端口属于独立启动入口。

| 测试类别 | 端点及清理 |
| --- | --- |
| Go HTTP 处理器 | 路由、权限和响应校验使用 `httptest.NewRecorder`；确实依赖连接的测试使用 `httptest` 回环临时服务并关闭服务。 |
| 控制面与模拟 Agent | Agent 注册、心跳、预检查、执行回执及控制面 SSE 使用本机 `httptest` HTTP(S) 服务验证协议，测试释放请求和服务。部分探针使用 `net.Pipe` 在进程内模拟连接。 |
| TCP 与旁路 RPC 探测 | 停机检测、启动冲突和旁路 RPC 探测用 `tcp4` 绑定 `127.0.0.1:0`。占用测试在断言期间保留监听器，旁路探测收尾等待 Accept 协程退出。开发控制面重启用例在两次启动间复用同一个动态分配的回环端口，以验证同地址重启。 |
| Playwright 和 HMR | 测试专用 Vite HTTP 和 WebSocket 使用同一个 `127.0.0.1:0` 监听器。Playwright 把实际 origin 传给浏览器和扩展，退出时关闭 Vite。开启 `OBDO_TEST_VITE=1` 的独立联调使用同一夹具，经回环 HTTPS 转发 HMR，在测试清理中关闭子进程输入并等待退出。 |
| 跨主机联调 | [导出](../../../scripts/export-e2e)、[普通导入](../../../scripts/normal-import-e2e)和[旁路导入](../../../scripts/direct-load-e2e)保留显式运行入口，按各自准入要求配置目标环境。默认 Go 门禁和浏览器回归使用合成数据。 |

整改在升级恢复测试中写入显式回环地址；同一测试辅助函数也校验停机和首次审计夹具地址。浏览器夹具用系统分配端口替换固定的 `15174`，隔离 Vite 配置也移除了来自日常开发配置的固定 HMR 客户端端口。本次未执行防火墙配置操作，正式监听和业务实现文件维持原样。

## 验证范围

Linux 编译使用 `CGO_ENABLED=0`，通过 `go test -c` 生成并运行各架构测试程序。覆盖 `deployment`、`ldp_server`、`agentjdbc`、`controlplane`、`integration` 和 `agentwire` 中与监听相关的用例，包含停机端口占用、升级恢复、开发控制面重启、旁路 TCP、TLS、SSE 及 Agent 注册和预检查。

Windows 升级恢复、停机检测、开发控制面重启和旁路 TCP 定向测试通过。单独执行的 `OBDO_TEST_VITE=1` 联调验证了动态 Vite 地址、回环 HTTPS 代理及 WebSocket 更新通知。并发启动两个 Vite 夹具时，两者取得不同回环端口，关闭后两个端口均拒绝连接。Playwright 定向复跑 5/5 通过，覆盖三档视口首页启动、原生 200% 缩放和账户菜单。原生缩放用例放宽了各页面首次按需编译后的挂载等待，继续验证原有缩放与可达性断言。前端类型检查、ESLint 与 Go vet 通过。

Linux x86_64 在独立的 WSL2 Alpine 环境实际执行，通过六个 Go 测试包的网络相关用例。Linux ARM64 由 QEMU 10.0.13 用户态仿真执行 AArch64 ELF；首轮扩大到安装审计口令场景时，在 PBKDF2 运算中超过测试进程时限。缩小为网络专项用例后，升级恢复、停机检测、开发控制面重启、旁路 TCP、SSE 及 Agent TLS 用例通过。端口占用用例首轮在 SQLite 迁移阶段超过 8 秒的测试时限，将该用例的上限调整为 30 秒后在 Windows、Linux x86_64 和 Linux ARM64 均通过，并断言了实际的 `LISTEN_ADDRESS_IN_USE`。

Windows 全仓 Go 首轮出现端口占用用例和 Agent 版本探针超时，两者降低并行度后通过。`internal/server/store` 在首轮耗尽 10 分钟的包测试上限，全仓门禁未通过。ARM64 全量 Go 测试未执行。

三类跨主机真实任务、原生 ARM64 与麒麟目标机、全量 Playwright 回归、Linux 浏览器回归及组织防火墙弹窗复验未执行。
