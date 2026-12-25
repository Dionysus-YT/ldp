-- 命令仅保留在执行计划中，任务本身保存冻结配置、版本和绑定事实。
CREATE TABLE execution_plans (
    task_id TEXT PRIMARY KEY REFERENCES tasks(task_id),
    planned_argv_json TEXT NOT NULL CHECK (json_valid(planned_argv_json) AND json_type(planned_argv_json)='array'),
    planned_command_redacted TEXT NOT NULL CHECK (length(planned_command_redacted)>0)
) STRICT, WITHOUT ROWID;

INSERT INTO execution_plans SELECT task_id,planned_argv_json,planned_command_redacted FROM tasks;
ALTER TABLE tasks DROP COLUMN planned_argv_json;
ALTER TABLE tasks DROP COLUMN planned_command_redacted;

CREATE VIEW planned_tasks AS
SELECT t.*,p.planned_argv_json,p.planned_command_redacted
FROM tasks t JOIN execution_plans p ON p.task_id=t.task_id;

CREATE TRIGGER execution_plans_no_update BEFORE UPDATE ON execution_plans
BEGIN
    SELECT RAISE(ABORT,'execution plan is immutable');
END;
CREATE TRIGGER execution_plans_no_delete BEFORE DELETE ON execution_plans
BEGIN
    SELECT RAISE(ABORT,'execution plan is immutable');
END;
