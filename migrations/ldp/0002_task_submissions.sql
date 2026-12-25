-- 只记录从草稿受理的任务。检查点继续复用来源证明，不再消费草稿。
CREATE TABLE task_submissions (
    task_id TEXT PRIMARY KEY REFERENCES tasks(task_id),
    task_type TEXT NOT NULL CHECK (task_type IN ('OBDUMPER_EXPORT','OBLOADER_NORMAL_IMPORT','OBLOADER_DIRECT_LOAD')),
    draft_id TEXT NOT NULL REFERENCES export_drafts(draft_id),
    draft_revision INTEGER NOT NULL CHECK (draft_revision > 0),
    precheck_id TEXT NOT NULL REFERENCES precheck_runs(precheck_id)
) STRICT;

CREATE UNIQUE INDEX task_submissions_revision ON task_submissions(draft_id,draft_revision)
    WHERE task_type IN ('OBDUMPER_EXPORT','OBLOADER_NORMAL_IMPORT');
CREATE UNIQUE INDEX task_submissions_direct_proof ON task_submissions(precheck_id)
    WHERE task_type = 'OBLOADER_DIRECT_LOAD';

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

INSERT INTO task_submissions(task_id,task_type,draft_id,draft_revision,precheck_id)
SELECT t.task_id,t.task_type,p.draft_id,p.draft_revision,t.precheck_id
FROM tasks t JOIN precheck_runs p ON p.precheck_id=t.precheck_id
WHERE t.derivation_kind IS NOT 'CHECKPOINT_RESUME';

CREATE TRIGGER task_submissions_no_update BEFORE UPDATE ON task_submissions
BEGIN
    SELECT RAISE(ABORT,'task submission is immutable');
END;
CREATE TRIGGER task_submissions_no_delete BEFORE DELETE ON task_submissions
BEGIN
    SELECT RAISE(ABORT,'task submission is immutable');
END;
