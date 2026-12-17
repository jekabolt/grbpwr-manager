-- task_description_version: history of a task card's description (B4) — who changed it and when.
--
-- One row = one edit session: the client autosaves about every second while typing, so the store
-- (recordTaskDescriptionVersion) updates the latest row in place while the same author keeps saving
-- within 10 minutes, and inserts a new row otherwise. Written only inside the task write
-- transaction (AddTask / UpdateTask), never by a separate rpc.
--
-- The author pair is the one task_comment carries (0339): `author` is the username as of writing
-- and survives the account; `author_id` is the live link, set to NULL with the account.
--
-- ADDITIVE ONLY: one new table with stable constraint names, plus a backfill.
-- CREATE TABLE IF NOT EXISTS makes a retry after an interrupted file safe; the backfill is guarded
-- by NOT EXISTS, so a re-run adds nothing. Timestamps follow `task` (TIMESTAMP, here with ms precision).

-- +migrate Up

CREATE TABLE IF NOT EXISTS task_description_version (
  id INT NOT NULL AUTO_INCREMENT,
  task_id INT NOT NULL,
  author VARCHAR(255) NOT NULL DEFAULT '' COMMENT 'admin account username as of writing; empty = unknown',
  author_id INT NULL COMMENT 'live link to the author account; NULL = account gone or unknown',
  description TEXT NOT NULL COMMENT 'full description text of this version; empty = cleared',
  created_at TIMESTAMP(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at TIMESTAMP(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_task_description_version_task (task_id, id),
  KEY idx_task_description_version_author (author_id),
  CONSTRAINT fk_task_description_version_task FOREIGN KEY (task_id) REFERENCES task (id) ON DELETE CASCADE,
  CONSTRAINT fk_task_description_version_author FOREIGN KEY (author_id) REFERENCES admins (id) ON DELETE SET NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT 'Task description history, one row per edit session';

-- Backfill: every task with a non-empty description gets ONE initial version, written by the task's
-- creator (created_by) at the task's last update. A creator without an account keeps the name and
-- gets author_id NULL.
INSERT INTO task_description_version (task_id, author, author_id, description, created_at, updated_at)
SELECT t.id, t.created_by, a.id, t.description, t.updated_at, t.updated_at
FROM task t
LEFT JOIN admins a ON a.username = t.created_by AND t.created_by <> ''
WHERE t.description IS NOT NULL
  AND TRIM(t.description) <> ''
  AND NOT EXISTS (SELECT 1 FROM task_description_version v WHERE v.task_id = t.id);

-- +migrate Down
DROP TABLE IF EXISTS task_description_version;
