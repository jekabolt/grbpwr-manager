-- +migrate Up

-- task_template: a saved task tree (the task, its subtasks, checklists, assignees, priority, labels,
-- description) that "create from template" copies onto a board. The tree is one JSON document with
-- dates as offsets from day 0, not tasks on a hidden board: every cross-board read (my work, search,
-- mentions, calendar, reminders, inbox) would otherwise need to skip that board.
--
-- ADDITIVE: a new table; older binaries never read it. IDEMPOTENT: the create is guarded by IF NOT EXISTS.
-- Under ANSI_QUOTES: string literals single-quoted only.

CREATE TABLE IF NOT EXISTS task_template (
  id INT PRIMARY KEY AUTO_INCREMENT,
  name VARCHAR(64) NOT NULL COMMENT 'unique case-insensitively (utf8mb4_0900_ai_ci); saving under an existing name replaces it',
  tree JSON NOT NULL COMMENT 'entity.TaskTemplateNode: root task with nested children',
  created_by VARCHAR(255) NOT NULL DEFAULT '' COMMENT 'admin username of the last save',
  created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
  UNIQUE KEY uniq_task_template_name (name)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci COMMENT 'Task templates (saved task trees)';

-- +migrate Down
DROP TABLE IF EXISTS task_template;
