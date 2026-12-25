# 开发与真实验证准入

按操作实际涉及的资源判断。历史授权、配置开关和已有测试结果均不能代替本次授权。

| 操作 | 开始前核对 | 结果范围 |
| --- | --- | --- |
| 隔离回归 | 临时工作区、合成身份、假依赖，关闭真实能力 | 仅证明对应代码路径与失败处理 |
| 对象存储可达性 | 仅按[导出契约](export-general-contract.md)限定的 Agent 开关、生命周期与指定端点 | 仅 TCP 可达性，不含凭据、业务数据或执行 |
| 真实探测、凭据解析、工具或数据库操作 | 核对明确授权的环境、节点、操作与数据范围，复验两端身份、权限和该操作的前置条件 | 仅覆盖获准的场景，按[日志与证据契约](log-collection-evidence-contract.md)核对结果 |
| 安装与目标机验收 | 核对版本、空目录、备份、恢复方案和操作授权 | 依[构建目标与四环境验收](development-task-map.md#构建目标与四环境验收)逐项记录 |

具体检查按[导出](export-general-contract.md)、[普通导入](normal-import-contract.md)、[旁路导入](direct-load-contract.md)及[工具启动契约](tool-launch-isolation-contract.md)执行。条件不满足时不执行对应真实操作。

<a id="first-slice"></a>
<a id="windows-entry"></a>

[早期分级门禁与 Windows 操作记录](evidence/previous-readiness.md)仅供追溯。
