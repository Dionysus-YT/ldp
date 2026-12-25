# LDP 本地目录更名（2026-11-04）

## 用户确认与实际状态

用户明确选择“仓库根目录和运行目录都改”。目标为：

| 对象 | 原目录 | 目标目录 | 当前结果 |
|---|---|---|---|
| 仓库 | `E:\workespace\ob-data-orch` | `E:\workespace\ldp` | 用户完成管理员收尾后已复核，旧根目录不存在 |
| 开发服务端 | `var/dev/control-plane/` | `var/dev/ldp_server/` | 已原地移动，320 个文件逐项 SHA-256 一致 |
| 开发 Agent | `var/dev/agent/` | `var/dev/ldp_agent/` | 已原地移动，旧名兼容 junction 已移除；20 个文件完整，后续仅服务日志追加 |

准备阶段预检没有运行中的开发服务、18443/15173/18444/18445 监听或仓库内活动程序。`OBDataOrchAgent` 服务原为 `Stopped`，运行账户未改变；为避免留下失效注册，准备阶段曾保留 Agent 旧名 junction。用户完成管理员收尾后，服务路径已更新到新仓库和 `ldp_agent` 目录，junction 已移除；本步骤只迁移目录与注册路径，没有复制数据库或机器身份，也没有升级程序及服务名称。

配置、证书、身份、日志、SQLite 及 WAL 等原有文件均按字节校验，没有解析真实凭据、重写状态或迁移任务路径。配置中的身份与 CA 使用相对路径，没有旧仓库路径绑定；真实能力开关保持原值。本轮不安装或替换程序，也不启动原先停止的服务。

## 准备阶段阻塞与证据（目录迁移已解除）

从父目录使用原生 PowerShell `Move-Item -LiteralPath E:\workespace\ob-data-orch -Destination E:\workespace\ldp`，Windows 返回：`The process cannot access the file because it is being used by another process.` 原根目录保留，目标没有创建。

使用当前已有的 Windows SDK 类型只读核验进程当前目录，确认当前 Codex 会话的 `codex.exe`、`node_repl.exe` 和 `node.exe` 仍以仓库为工作目录。未终止这些进程，避免中断当前工作会话；只读诊断程序已清除。

当前终端没有管理员令牌。对 `OBDataOrchAgent` 原程序路径进行幂等写入权限核验，`Win32_Service.Change` 返回 `2`，没有发生注册修改。该失败属于 Windows 权限边界，不通过其他接口绕过。

## 源码与操作入口

- `scripts/dev-paths.mjs` 明确映射开发模式、正式组件名和运行目录，检查未迁移旧状态；旧/新实体冲突、错误或无法解析的链接拒绝启动，防止产生第二份数据或身份。
- `scripts/dev.mjs`、`dev-initialize.ps1`、开发包夹具和现行 README/部署说明采用新运行目录。当前 E2E 辅助脚本的默认目录与固定仓库路径同步更新，但没有执行这些真实读取/网络脚本；历史证据不改写。
- `scripts/complete-local-directory-rename.ps1` 是当时受阻操作的收尾入口；当前已完成，无须再次执行。旧布局需先关闭项目，在独立管理员终端执行；脚本自身切换到父目录，避免占用待更名目录。
- 收尾只处理 `ob-data-orch → ldp`、两个已迁移运行目录以及绑定本仓库的四种已知服务名。目标存在、未知根目录、运行中服务、程序缺失或错误链接均拒绝；路径改写保留程序名、其他参数、账户和停止状态。写入失败尝试恢复原目录及服务路径，最后才删除过渡 junction，不递归删除其目标数据。

```powershell
powershell.exe -NoProfile -ExecutionPolicy Bypass -File "E:\workespace\ob-data-orch\scripts\complete-local-directory-rename.ps1"
```

## 验证

- Node 开发路径、开发包、设置和就绪测试共 21 项通过，包含旧状态、冲突、正确/错误过渡链接以及无副作用负例。
- Windows PowerShell 5.1 下收尾夹具 7 项通过：成功、已更名根目录、无注册服务、服务拒绝访问后的回退、活动服务拒绝、目标冲突和错误链接拒绝。夹具只移动临时目录和合成身份，服务端口均为假实现。
- 修改的 Python/MJS/PowerShell 辅助脚本只做语法验证，Go E2E 入口只做隔离构建；未执行真实 E2E、访问现有数据库或外部端点。
- 运行目录在本轮最终复核时，全部 340 个文件仍与移动前哈希清单一致。秘密扫描与差异检查通过。原三平台交付 ZIP 的 SHA-256 不变。

实际根目录更名和服务路径改写已完成，旧目录与过渡链接均已消失；目录层面的阻塞已解除。后续本机程序、分发素材和服务名称升级见[命名收口记录](ldp-naming-closeout-2026-11-04.md)。未提交或推送，不提升真实能力或发布门禁。
