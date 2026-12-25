-- 按无存量新装约定，已有计划不能凭空生成缺失的证明和摘要。
ALTER TABLE execution_plans ADD COLUMN requirements_json TEXT NOT NULL
    CHECK (json_valid(requirements_json) AND json_type(requirements_json)='object');
ALTER TABLE execution_plans ADD COLUMN plan_digest TEXT NOT NULL
    CHECK (length(plan_digest)=64 AND plan_digest NOT GLOB '*[^0-9a-f]*');
DROP VIEW planned_tasks;
CREATE VIEW planned_tasks AS
SELECT t.*,p.planned_argv_json,p.planned_command_redacted,p.heap_bytes,p.requirements_json,p.plan_digest
FROM tasks t JOIN execution_plans p ON p.task_id=t.task_id;
