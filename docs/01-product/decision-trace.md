# Q1–Q53 决策追溯

2026-12-16 核对。按原评审顺序保留选择，未设置字母的题目记录确认内容。Q1、Q2 是治理原则，Q4 为术语决定，其余按专题归入九份 ADR。此表是索引，不是新的执行授权。完整条款见各组链接；末列对应[差距清单与实施顺序](../03-technical/decision-audit.md)，不表示功能已经交付。

## 裁决依据与接口边界

[领域术语](../../CONTEXT.md) · [产品决策](decisions.md) · [ADR-0001](../adr/0001-execution-lease-expiry.md) · [ADR-0002](../adr/0002-openapi-implemented-operations.md)

| 编号 | 确认 | 决策摘要 | 核查项 |
| --- | --- | --- | --- |
| Q1 | 按建议 | 有效决策定预期，源码和测试说明实现，实测另取证；偏差不反向改写需求。 | [D01](../03-technical/decision-audit.md#d01) |
| Q2 | 按建议 | P0–P5 全范围审阅、分批整改，文档和代码分开跟踪。 | [D01](../03-technical/decision-audit.md#d01) |
| Q3 | A | 租约过期保留最后可信状态，附加核对，不改判失败或重派。 | [D03](../03-technical/decision-audit.md#d03) |
| Q4 | 四种口径 | 官方支持、平台已实现、实际已验证、正式支持分别判定。 | [D01](../03-technical/decision-audit.md#d01) |
| Q5 | A | OpenAPI 只列已实现操作，规划留技术契约，移除前查调用依赖。 | [D02](../03-technical/decision-audit.md#d02) |

## 执行、冲突和授权

[ADR-0001 租约与超时](../adr/0001-execution-lease-expiry.md) · [ADR-0003 写入与调度](../adr/0003-write-conflicts.md) · [ADR-0004 凭据轮换](../adr/0004-credential-rotation.md)

| 编号 | 确认 | 决策摘要 | 核查项 |
| --- | --- | --- | --- |
| Q6 | C | 长期无法核对时自动结束；不是等待管理员判定执行结果。 | [D03](../03-technical/decision-audit.md#d03) |
| Q7 | C | 全局可配置，默认 24 小时，连续核对计时不因重启重置。 | [D03](../03-technical/decision-audit.md#d03) |
| Q8 | B | `TIMED_OUT` 独立终态，不计入失败。 | [D03](../03-technical/decision-audit.md#d03) |
| Q9 | B | 释放平台额度和逻辑预算，不自动重跑；节点复调度前核查残留。 | [D04](../03-technical/decision-audit.md#d04) |
| Q10 | B | 仅对非终态且无法确认进程的执行计时。 | [D03](../03-technical/decision-audit.md#d03) |
| Q11 | B | 首次符合条件即冻结截止时间，配置变更不追溯。 | [D03](../03-technical/decision-audit.md#d03) |
| Q12 | B | 超时后仍可能写入时，阻止重叠目标的新执行。 | [D04](../03-technical/decision-audit.md#d04) |
| Q13 | B | 迟到结果和恢复时间另记，不改原终态、统计或审计事实。 | [D03](../03-technical/decision-audit.md#d03) |
| Q14 | B | 按映射后表、库、节点目录或端点与 Bucket 前缀识别逻辑重叠。 | [D04](../03-technical/decision-audit.md#d04) |
| Q15 | B | 原节点永久损毁时，外部核实、风险确认、审计后可受控解除。 | [D05](../03-technical/decision-audit.md#d05) |
| Q16 | B | 正常运行和未核实写入均保护；可提交，冲突时等待。 | [D04](../03-technical/decision-audit.md#d04) |
| Q17 | B | 可跳过写入冲突队首，保留其排位，不改变预算不足规则。 | [D04](../03-technical/decision-audit.md#d04) |
| Q18 | B | 原授权、绑定和配置仍有效时，调度条件满足再自动复检；失败不循环。 | [D06](../03-technical/decision-audit.md#d06) |
| Q19 | B | 解除权限独立、默认关闭，限受控维护入口授予。 | [D05](../03-technical/decision-audit.md#d05) |
| Q20 | B | 两类凭据轮换后未启动任务须重验重提，已启动不自动终止。 | [D07](../03-technical/decision-audit.md#d07) |
| Q21 | B | 解除授权绑定单个异常任务，使用一次失效。 | [D05](../03-technical/decision-audit.md#d05) |

## 保留、展示和历史兼容

[ADR-0005 日志与审计](../adr/0005-log-and-audit-retention.md) · [ADR-0001 首页与任务中心](../adr/0001-execution-lease-expiry.md#首页与任务中心) · [ADR-0003 复检](../adr/0003-write-conflicts.md#检查点继续的复检) · [ADR-0006 历史配置](../adr/0006-historical-task-compatibility.md)

| 编号 | 确认 | 决策摘要 | 核查项 |
| --- | --- | --- | --- |
| Q22 | B | 超时终态起算普通日志期限，关键证据另存。 | [D08](../03-technical/decision-audit.md#d08) |
| Q23 | B | 审计独立配置，默认不自动清理。 | [D08](../03-technical/decision-audit.md#d08) |
| Q24 | B | 归档校验成功后才清理对应在线记录。 | [D08](../03-technical/decision-audit.md#d08) |
| Q25 | C | 部署环境规定最低期限，未配置则保持关闭。 | [D08](../03-technical/decision-audit.md#d08) |
| Q26 | B | 六类关键事实独立保护，范围按 ADR-0005。 | [D08](../03-technical/decision-audit.md#d08) |
| Q27 | B | 首页保留四卡，趋势与最近异常单列超时，按终态窗口下钻。 | [D09](../03-technical/decision-audit.md#d09) |
| Q28 | B | 超时后按权查看、复制脱敏命令及新建复检，不重跑、继续或取消。 | [D09](../03-technical/decision-audit.md#d09) |
| Q29 | B | 未知状态与核对中分开，禁用依赖状态的操作，不阻断其他行。 | [D09](../03-technical/decision-audit.md#d09) |
| Q30 | B | 检查点继续不豁免有效期，执行恢复专用复检，不扩大类型资格。 | [D06](../03-technical/decision-audit.md#d06) |
| Q31 | B | 不可自动恢复的等待任务标记需要处理，停止调度，不阻塞后续。 | [D06](../03-technical/decision-audit.md#d06) |
| Q32 | B | 列表突出主要原因，详情列全部已确认且可披露的原因及建议。 | [D06](../03-technical/decision-audit.md#d06) |
| Q33 | B | 无法完整解析时局部只读，禁止依赖快照的派生。 | [D10](../03-technical/decision-audit.md#d10) |
| Q34 | B | 可完整解析且依赖明确时，兼容部分可建草稿，确认差异并重验。 | [D10](../03-technical/decision-audit.md#d10) |

## 部署、备份和故障保护

[ADR-0007 停机升级](../adr/0007-offline-upgrades.md) · [ADR-0008 备份与恢复](../adr/0008-backup-and-recovery.md)

| 编号 | 确认 | 决策摘要 | 核查项 |
| --- | --- | --- | --- |
| Q35 | B | 未来仅支持矩阵内已验证的同系列停机升级；不授权旧系列升级至 v2。 | [D11](../03-technical/decision-audit.md#d11) |
| Q36 | B | 冻结排队并保留顺序，先核清在途进程和遗留风险，升级后复核。 | [D11](../03-technical/decision-audit.md#d11) |
| Q37 | B | 服务端与工作台配套，Agent 分批核验，不兼容节点隔离，不改派。 | [D11](../03-technical/decision-audit.md#d11) |
| Q38 | B | 提交或开放业务后禁止自动回退，先核对增量和外部影响。 | [D11](../03-technical/decision-audit.md#d11) |
| Q39 | B | 升级前完整备份独立保留，默认不自动清理。 | [D12](../03-technical/decision-audit.md#d12) |
| Q40 | B | 受控手动与定期备份，恢复只走受控维护入口。 | [D12](../03-technical/decision-audit.md#d12) |
| Q41 | B | 自动备份默认关闭，启用时推荐系统时区每日 02:00。 | [D12](../03-technical/decision-audit.md#d12) |
| Q42 | B | 仅用预登记本机目录，异地复制由部署环境负责。 | [D12](../03-technical/decision-audit.md#d12) |
| Q43 | B | 仅轮换自动备份，推荐 14 天，保留最近至少 3 份有效副本。 | [D12](../03-technical/decision-audit.md#d12) |
| Q44 | B | 每次校验文件和数据一致性，恢复演练独立验证。 | [D12](../03-technical/decision-audit.md#d12) |
| Q45 | B | 备份与恢复作为平台设置第五页签，不新增侧栏菜单。 | [D13](../03-technical/decision-audit.md#d13) |
| Q46 | B | 查看、管理独立授权，目录登记、敏感材料与恢复另行受控。 | [D13](../03-technical/decision-audit.md#d13) |
| Q47 | B | 普通备份失败告警；控制面关键持久化失效时阻止新执行。 | [D14](../03-technical/decision-audit.md#d14) |
| Q48 | B | 按存储实际影响范围保护，共享磁盘合并判断。 | [D14](../03-technical/decision-audit.md#d14) |

## 验收与发布

[ADR-0009 分环境放行](../adr/0009-release-gates.md)

| 编号 | 确认 | 决策摘要 | 核查项 |
| --- | --- | --- | --- |
| Q49 | B | 公共与目标环境门禁均通过，才可按指定环境独立放行。 | [D15](../03-technical/decision-audit.md#d15) |
| Q50 | B | 每环境三类核心真实任务，扩展能力和平台差异专项验证。 | [D15](../03-technical/decision-audit.md#d15) |
| Q51 | B | 仅继承可证明未受影响的专项证据，当前候选仍复验基线。 | [D15](../03-technical/decision-audit.md#d15) |
| Q52 | B | 未准入能力默认关闭，服务端拒绝，工作台不呈现为可用。 | [D16](../03-technical/decision-audit.md#d16) |
| Q53 | B | S0 全局阻断，S1 按影响阻断，S2/S3 有条件放行；缺强制证据仍阻断。 | [D15](../03-technical/decision-audit.md#d15) |
