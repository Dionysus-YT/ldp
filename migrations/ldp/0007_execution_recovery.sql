-- 在同一事务内重建带状态约束的表，保留原执行、引用、索引和等待队列触发器。
PRAGMA defer_foreign_keys = ON;
CREATE TABLE next_executions (
    execution_id TEXT PRIMARY KEY,
    task_id TEXT NOT NULL UNIQUE REFERENCES tasks(task_id),
    node_id TEXT NOT NULL REFERENCES "execution_node_references"(node_id),
    agent_id TEXT REFERENCES agents(agent_id),
    state TEXT NOT NULL CHECK (state IN ('STARTING', 'RUNNING', 'CANCELLING', 'SUCCEEDED', 'FAILED', 'CANCELLED', 'TIMED_OUT')),
    revision INTEGER NOT NULL CHECK (revision > 0),
    reconciliation_required INTEGER NOT NULL DEFAULT 0 CHECK (reconciliation_required IN (0, 1)),
    process_evidence_json TEXT CHECK (process_evidence_json IS NULL OR json_valid(process_evidence_json)),
    result_summary_json TEXT CHECK (result_summary_json IS NULL OR json_valid(result_summary_json)),
    created_at TEXT NOT NULL,
    started_at TEXT,
    finished_at TEXT,
    updated_at TEXT NOT NULL
, cancellation_request_id TEXT, cancellation_requested_at TEXT, cancellation_deadline TEXT, cancellation_reason TEXT CHECK (
    cancellation_reason IS NULL OR cancellation_reason IN ('USER_REQUEST', 'TIMEOUT')
), progress_json TEXT CHECK (progress_json IS NULL OR json_valid(progress_json)), startup_deadline TEXT) STRICT, WITHOUT ROWID;

INSERT INTO next_executions SELECT * FROM task_executions;
DROP TABLE task_executions;
ALTER TABLE next_executions RENAME TO task_executions;

CREATE INDEX idx_task_executions_active ON task_executions(state, task_id)
WHERE state IN ('STARTING','RUNNING','CANCELLING');

CREATE INDEX idx_task_executions_finished_time ON task_executions(julianday(finished_at), task_id)
WHERE state IN ('SUCCEEDED','FAILED','CANCELLED','TIMED_OUT') AND finished_at IS NOT NULL;

CREATE INDEX idx_task_executions_node_state ON task_executions(node_id, state);

CREATE INDEX idx_task_executions_reconciling ON task_executions(task_id)
WHERE reconciliation_required = 1;
CREATE TRIGGER task_execution_startup_deadline_immutable
BEFORE UPDATE OF startup_deadline ON task_executions
WHEN NEW.startup_deadline IS NOT OLD.startup_deadline
BEGIN
    SELECT RAISE(ABORT, 'execution startup deadline is immutable');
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

CREATE TABLE next_timing (
    policy_id TEXT PRIMARY KEY CHECK (policy_id = 'execution-timing'),
    heartbeat_seconds INTEGER CHECK (heartbeat_seconds BETWEEN 60 AND 3600),
    startup_seconds INTEGER CHECK (startup_seconds BETWEEN 15 AND 3600),
    polling_seconds INTEGER CHECK (polling_seconds BETWEEN 1 AND 60),
    reconciliation_seconds INTEGER CHECK (reconciliation_seconds BETWEEN 1 AND 31536000),
    revision INTEGER NOT NULL CHECK (revision > 0 AND revision < 9007199254740991),
    modified_by TEXT REFERENCES auth_subjects(subject_id),
    modified_at TEXT,
    CHECK ((heartbeat_seconds IS NULL AND startup_seconds IS NULL AND polling_seconds IS NULL AND reconciliation_seconds IS NULL AND modified_by IS NULL AND modified_at IS NULL)
        OR ((heartbeat_seconds IS NOT NULL OR startup_seconds IS NOT NULL OR polling_seconds IS NOT NULL OR reconciliation_seconds IS NOT NULL) AND modified_by IS NOT NULL AND modified_at IS NOT NULL))
) STRICT, WITHOUT ROWID;

INSERT INTO next_timing SELECT policy_id,heartbeat_seconds,startup_seconds,polling_seconds,NULL,revision,modified_by,modified_at
FROM platform_scheduling_timing_policy;
DROP TABLE platform_scheduling_timing_policy;
ALTER TABLE next_timing RENAME TO platform_scheduling_timing_policy;

-- 核对截止、可信停止和迟到结果独立于原始平台终态。
CREATE TABLE execution_recoveries (
    execution_id TEXT PRIMARY KEY REFERENCES task_executions(execution_id),
    stopped_at TEXT,
    recovered_at TEXT,
    actual_result TEXT CHECK(actual_result IN ('SUCCEEDED','FAILED','CANCELLED','STOPPED','RUNNING')),
    deadline TEXT
) STRICT, WITHOUT ROWID;
CREATE INDEX idx_recovery_deadline ON execution_recoveries(deadline) WHERE deadline IS NOT NULL;
CREATE INDEX idx_execution_agent_timeout ON task_executions(agent_id) WHERE state='TIMED_OUT';
