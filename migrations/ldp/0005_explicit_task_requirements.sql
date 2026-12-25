-- 无存量版本只接受空业务表，任何冲突都在改表前终止事务。
CREATE TEMP TABLE require_empty_task_resources (
    empty INTEGER NOT NULL CONSTRAINT new_installation_required CHECK (empty=1)
);
INSERT INTO require_empty_task_resources SELECT
    NOT EXISTS(SELECT 1 FROM tasks) AND NOT EXISTS(SELECT 1 FROM task_drafts)
    AND NOT EXISTS(SELECT 1 FROM task_templates);
DROP TABLE require_empty_task_resources;

DROP VIEW planned_tasks;
DROP INDEX idx_templates_owner_type;
DROP INDEX idx_drafts_kind_owner;
DROP TRIGGER config_templates_type_immutable;
DROP TRIGGER task_waiting_after_execution_delete;
DROP TRIGGER task_waiting_after_execution_rebind;
DROP TRIGGER task_waiting_after_submit;
DROP TRIGGER task_submissions_binding;

ALTER TABLE task_templates DROP COLUMN task_type;
ALTER TABLE task_templates ADD COLUMN task_type TEXT NOT NULL
    CHECK (task_type IN ('OBDUMPER_EXPORT','OBLOADER_NORMAL_IMPORT'));
ALTER TABLE task_drafts DROP COLUMN draft_kind;
ALTER TABLE task_drafts ADD COLUMN draft_kind TEXT NOT NULL
    CHECK (draft_kind IN ('OBDUMPER_EXPORT','OBLOADER_NORMAL_IMPORT','OBLOADER_DIRECT_LOAD'));
ALTER TABLE tasks DROP COLUMN task_type;
ALTER TABLE tasks ADD COLUMN task_type TEXT NOT NULL
    CHECK (task_type IN ('OBDUMPER_EXPORT','OBLOADER_NORMAL_IMPORT','OBLOADER_DIRECT_LOAD'));
ALTER TABLE execution_plans ADD COLUMN heap_bytes INTEGER NOT NULL CHECK (heap_bytes>0);

CREATE VIEW planned_tasks AS
SELECT t.*,p.planned_argv_json,p.planned_command_redacted,p.heap_bytes
FROM tasks t JOIN execution_plans p ON p.task_id=t.task_id;

CREATE INDEX idx_templates_owner_type ON task_templates(owner_subject_id, task_type);
CREATE INDEX idx_drafts_kind_owner ON task_drafts(draft_kind, owner_subject_id, updated_at DESC) WHERE deleted_at IS NULL;

CREATE TRIGGER config_templates_type_immutable
BEFORE UPDATE OF task_type ON task_templates
WHEN NEW.task_type <> OLD.task_type
BEGIN
    SELECT RAISE(ABORT, 'template type is immutable');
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

CREATE TRIGGER task_waiting_after_submit AFTER INSERT ON tasks BEGIN
    INSERT INTO task_waiting_index VALUES(NEW.task_id, NEW.node_id, NEW.task_type, NEW.submitted_at);
END;

CREATE TRIGGER task_submissions_binding BEFORE INSERT ON task_submissions
WHEN NOT EXISTS (
    SELECT 1 FROM tasks t JOIN precheck_runs p ON t.precheck_id=p.precheck_id
    WHERE t.task_id=NEW.task_id AND t.task_type=NEW.task_type
      AND t.precheck_id=NEW.precheck_id AND p.draft_id=NEW.draft_id
      AND p.draft_revision=NEW.draft_revision AND t.derivation_kind IS NOT 'CHECKPOINT_RESUME'
)
BEGIN
    SELECT RAISE(ABORT,'invalid task submission binding');
END;
