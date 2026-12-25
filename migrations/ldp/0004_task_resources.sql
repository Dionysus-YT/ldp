-- 三类草稿和两类模板各自共享一张表，类型仍受检查约束和所有者权限限制。
ALTER TABLE export_drafts RENAME TO task_drafts;
ALTER TABLE export_config_templates RENAME TO task_templates;
