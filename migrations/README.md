# SQLite 迁移

当前服务端仅加载 [ldp 系列](ldp/)，由 [embed.go](ldp/embed.go) 嵌入。迁移包括[初始结构](ldp/0001_baseline.sql)、[草稿消费](ldp/0002_task_submissions.sql)、[执行计划](ldp/0003_execution_plans.sql)、[任务资源命名](ldp/0004_task_resources.sql)、[显式类型与冻结堆需求](ldp/0005_explicit_task_requirements.sql)、[计划绑定](ldp/0006_plan_binding.sql)、[执行核对](ldp/0007_execution_recovery.sql)和[执行节点接入](ldp/0008_agent_admission.sql)。0008 用 `agent_admissions` 替换旧签发记录，未使用的注册码失效，已关联的 `agents` 身份不变。0005 仅适用于无存量新装，已有任务、草稿或模板时事务拒绝执行，不清空原库。新库使用 SQLite application_id 0x4C445032，迁移摘要随系列独立登记。旧库只读检查不通过时拒绝启动。V2 不提供 V1 迁移或原地升级路径。[基线测试](../internal/server/migrate/baseline_test.go)在临时库中验证默认策略、账本保护和非 V2 库拒绝行为。后续变更在 ldp 目录追加迁移。

`ldp/0006_plan_binding.sql` 为独立新库的执行计划增加必填的 requirements_json 和 plan_digest，并更新 planned_tasks 投影。已有计划不能回填推测值，禁止在在用库上直接应用。

在根目录运行 `go test ./internal/server/migrate`。参见[原系列迁移记录](../docs/03-technical/evidence/previous-migrations.md)。
