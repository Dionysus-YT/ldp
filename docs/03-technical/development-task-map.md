# 开发任务地图

## 当前状态

本页为当前实现和交付证据入口；产品预期查[关键决策](../01-product/decisions.md)及[决策追溯](../01-product/decision-trace.md)。产品决定尚未进入代码、契约和测试前，不得将其写成当前已实现能力。发布门禁按[正式支持决定](../adr/0009-release-gates.md)分别判断构建产物和目标环境。

本页区分代码能力与实测结果。工作台、服务端、Agent 和数据库须按同一开发基线核对。旧候选包的结果不能作为当前 v2 放行依据。

| 范围 | 当前依据 | 待核对或验证 |
| --- | --- | --- |
| 任务链路 | [架构与实现](architecture.md)和 [v2 接口](../../contracts/openapi.json)覆盖导出、普通导入和旁路导入 | 按工具版本、数据库、连接方式和平台组合复验。OBServer 直连导出与普通导入需独立取证 |
| 导出 | [导出契约](export-general-contract.md)覆盖结果集、参数和预检查 | CONS-05 运行时对齐仍需收口。EX-V1 的对象存储实际端点、凭据验证和 `dump.ckpt` 续跑须按授权范围取证 |
| 部署 | [构建目标](../../scripts/build-targets.json)与[新装边界](deployment-operations.md) | 当前开发版尚无完整新装、HTTP 就绪及四环境放行结论。三种构建目标与四个环境逐项对应，Linux aarch64 产物须分别验证麒麟 V10 SP1、V11 2503；麒麟原生认证、Linux aarch64 原生运行和生产验收分别待核实 |

## 下一步

先按[开发指南](../../DEVELOPMENT.md#开发验证)完成受影响范围的隔离回归，再按[准入条件](development-readiness-closure.md)判断能否开展真实验证。记录候选版本、平台、已覆盖场景和剩余缺口。

### 构建目标与四环境验收

构建、合成回归、真实任务和目标机验收分开判定。三个构建目标为 Windows x86_64、Linux x86_64 和 Linux aarch64；正式环境是 Windows x86_64、Kylin V10 SP3 2403 Hygon C86、Kylin V10 SP1 ARM64 Kunpeng、Kylin V11 2503 ARM64 Kunpeng，共四个环境。两个 ARM 环境可使用同一构建产物，但须分别记录同一冻结源码对应的安装包摘要、原生安装、服务与同身份重启、三类核心真实任务和结果、备份恢复及平台专项。麒麟原生认证单列。仅交叉构建不构成环境验收，退出码不能单独证明任务成功，历史或缺失证据不算当前候选通过。专项证据仅在可追溯变更影响分析证明未受影响时有条件继承；每环境仍须用当前候选重测基线，且不得继承真实操作授权。详见[发布门禁](../adr/0009-release-gates.md)。

<a id="template-center-redesign"></a>

## 历史计划

[早期开发路线与模板中心记录](evidence/previous-task-map.md#template-center-redesign)和[历次验证](README.md#evidence)仅供追溯。
