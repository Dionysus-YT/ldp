-- 只索引尚无执行记录的任务。触发器随原事务维护索引，实际领取资格仍由控制面判定。
CREATE TABLE task_waiting_index (
    task_id TEXT PRIMARY KEY REFERENCES tasks(task_id),
    node_id TEXT NOT NULL,
    task_type TEXT NOT NULL,
    submitted_at TEXT NOT NULL
) STRICT, WITHOUT ROWID;

INSERT INTO task_waiting_index(task_id, node_id, task_type, submitted_at)
SELECT t.task_id, t.node_id, t.task_type, t.submitted_at FROM tasks t
WHERE NOT EXISTS (SELECT 1 FROM task_executions e WHERE e.task_id = t.task_id);

CREATE INDEX idx_task_waiting_node_type_order ON task_waiting_index(node_id, task_type, submitted_at, task_id);

CREATE TRIGGER task_waiting_after_submit AFTER INSERT ON tasks BEGIN
    INSERT INTO task_waiting_index VALUES(NEW.task_id, NEW.node_id, NEW.task_type, NEW.submitted_at);
END;

CREATE TRIGGER task_waiting_after_execution AFTER INSERT ON task_executions BEGIN
    DELETE FROM task_waiting_index WHERE task_id = NEW.task_id;
END;

CREATE TRIGGER task_waiting_after_execution_delete AFTER DELETE ON task_executions BEGIN
    INSERT INTO task_waiting_index
    SELECT task_id, node_id, task_type, submitted_at FROM tasks WHERE task_id = OLD.task_id;
END;

CREATE TRIGGER task_waiting_after_execution_rebind AFTER UPDATE OF task_id ON task_executions
WHEN OLD.task_id != NEW.task_id BEGIN
    DELETE FROM task_waiting_index WHERE task_id = NEW.task_id;
    INSERT INTO task_waiting_index
    SELECT task_id, node_id, task_type, submitted_at FROM tasks WHERE task_id = OLD.task_id;
END;

CREATE INDEX idx_tasks_submitted_order ON tasks(submitted_at DESC, task_id DESC);
CREATE INDEX idx_tasks_precheck ON tasks(precheck_id);
CREATE INDEX idx_tasks_read_scope ON tasks(creator_subject_id, data_source_id);

CREATE INDEX idx_task_executions_active ON task_executions(state, task_id)
WHERE state IN ('STARTING','RUNNING','CANCELLING');

CREATE INDEX idx_task_executions_reconciling ON task_executions(task_id)
WHERE reconciliation_required = 1;

CREATE INDEX idx_task_executions_finished_time ON task_executions(julianday(finished_at), task_id)
WHERE state IN ('SUCCEEDED','FAILED','CANCELLED') AND finished_at IS NOT NULL;

-- 补齐接收时间至纳秒，与日志中心的过滤、排序及已有游标使用同一时间口径。
CREATE INDEX idx_log_batches_query_time ON log_batches(
    (substr(received_at,1,19)||substr((CASE WHEN substr(received_at,20,1)='.' THEN substr(received_at,21,length(received_at)-21) ELSE '' END)||'000000000',1,9))
);
