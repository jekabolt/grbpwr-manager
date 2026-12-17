-- task_mention: "@username" in a task comment or description (K). One row per mentioned person per
-- place: a comment mentions each person once; a description writes a row only for people newly added
-- to it, so an autosave every second does not mention anybody twice.
--
-- ADDITIVE ONLY: one new table, stable constraint names, no backfill. CREATE TABLE IF NOT EXISTS
-- makes a retry after an interrupted file safe.
--
-- The mentioned person is mentioned_id, the live account (as task_comment.author_id, 0339): a username
-- freed by a deleted account and taken by somebody new must not hand over the old person's mentions.
-- mentioned / author keep the usernames as written. Every foreign key CASCADEs: deleting the task, the
-- comment or the mentioned account takes the mentions with it. comment_id NULL = the description;
-- the description's "once" is enforced by the writer (task row lock + no unread twin), since a unique
-- key cannot see NULLs as equal.

-- +migrate Up

CREATE TABLE IF NOT EXISTS task_mention (
  id INT NOT NULL AUTO_INCREMENT,
  task_id INT NOT NULL,
  comment_id INT DEFAULT NULL COMMENT 'task_comment that mentions; NULL = the task description',
  mentioned_id INT NOT NULL COMMENT 'admins.id of the person mentioned',
  mentioned VARCHAR(255) NOT NULL COMMENT 'username of the person mentioned, as written',
  author VARCHAR(255) NOT NULL DEFAULT '' COMMENT 'username of the person who wrote the mention',
  excerpt VARCHAR(400) NOT NULL DEFAULT '' COMMENT 'text around the mention as saved',
  created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
  read_at TIMESTAMP NULL DEFAULT NULL COMMENT 'NULL = unread',
  PRIMARY KEY (id),
  UNIQUE KEY uniq_task_mention_comment (comment_id, mentioned_id),
  KEY idx_task_mention_mentioned (mentioned_id, read_at, id),
  KEY idx_task_mention_task (task_id),
  CONSTRAINT fk_task_mention_task FOREIGN KEY (task_id) REFERENCES task (id) ON DELETE CASCADE,
  CONSTRAINT fk_task_mention_comment FOREIGN KEY (comment_id) REFERENCES task_comment (id) ON DELETE CASCADE,
  CONSTRAINT fk_task_mention_admin FOREIGN KEY (mentioned_id) REFERENCES admins (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT 'People mentioned with @ in task comments and descriptions';

-- +migrate Down
DROP TABLE IF EXISTS task_mention;
