-- +migrate Up

-- task_event: one line per change of a task (owner 18.12, board gaps 1, 2 and 7). The task store writes
-- it inside the transaction of the change, so a card and its log can never disagree. Three readers:
--   - the task's change history (who changed the due date, assignees, priority, board, parent, links);
--   - the inbox (task_inbox below): a person is told they were assigned, that someone commented on a
--     task they follow, that a task blocking theirs closed;
--   - the morning digest worker (internal/taskremind), which reads unread inbox lines.
--
-- Values are snapshots as text (a board name, a date, "LEK-3 · cut pattern"), so a line keeps saying
-- what happened after the board is renamed or the linked task is deleted. ref_task_id is the live
-- other task (parent, link, blocker) and goes NULL when that task is deleted. comment_id ties a comment
-- line to its comment: deleting the comment takes the line and its inbox rows with it.
--
-- task_inbox: who is told about which event. The person is the live account (admins.id), like
-- task_mention.mentioned_id (0505): a username freed and taken by somebody new must not inherit the old
-- person's inbox. Followers of a task (its author, its assignees, everyone who commented) are derived
-- by the writer at the time of the event, so no follower table is kept.
--
-- task_notice_sent: one row per letter the reminder worker queued (the digest of a day, the due
-- reminder of a task for a due day), so a restart or a second replica never sends one twice.
--
-- ADDITIVE ONLY: three new tables, stable constraint names, no backfill (history starts now; status
-- changes before it stay in task_status_history). CREATE TABLE IF NOT EXISTS makes a retry after an
-- interrupted file safe. Under ANSI_QUOTES: string literals single-quoted only.

CREATE TABLE IF NOT EXISTS task_event (
  id INT NOT NULL AUTO_INCREMENT,
  task_id INT NOT NULL,
  kind VARCHAR(24) NOT NULL COMMENT 'created, status, board, title, priority, due, start, assignee_added, assignee_removed, parent, link_added, link_removed, comment, blocker_done',
  actor VARCHAR(255) NOT NULL DEFAULT '' COMMENT 'admin username who made the change; empty for system paths',
  from_value VARCHAR(400) NOT NULL DEFAULT '' COMMENT 'value before, as text',
  to_value VARCHAR(400) NOT NULL DEFAULT '' COMMENT 'value after, as text (a comment line: its excerpt)',
  ref_task_id INT DEFAULT NULL COMMENT 'the other task of a parent, link or blocker line',
  comment_id INT DEFAULT NULL COMMENT 'task_comment of a comment line',
  created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP COMMENT 'last fold of a later save into this line',
  PRIMARY KEY (id),
  KEY idx_task_event_task (task_id, id),
  KEY idx_task_event_ref (ref_task_id),
  KEY idx_task_event_comment (comment_id),
  CONSTRAINT fk_task_event_task FOREIGN KEY (task_id) REFERENCES task (id) ON DELETE CASCADE,
  CONSTRAINT fk_task_event_ref FOREIGN KEY (ref_task_id) REFERENCES task (id) ON DELETE SET NULL,
  CONSTRAINT fk_task_event_comment FOREIGN KEY (comment_id) REFERENCES task_comment (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT 'Changes of a task: history, inbox and digest source';

CREATE TABLE IF NOT EXISTS task_inbox (
  id INT NOT NULL AUTO_INCREMENT,
  event_id INT NOT NULL,
  recipient_id INT NOT NULL COMMENT 'admins.id of the person told',
  created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
  read_at TIMESTAMP NULL DEFAULT NULL COMMENT 'NULL = unread',
  PRIMARY KEY (id),
  UNIQUE KEY uniq_task_inbox_event_recipient (event_id, recipient_id),
  KEY idx_task_inbox_recipient (recipient_id, read_at, id),
  CONSTRAINT fk_task_inbox_event FOREIGN KEY (event_id) REFERENCES task_event (id) ON DELETE CASCADE,
  CONSTRAINT fk_task_inbox_admin FOREIGN KEY (recipient_id) REFERENCES admins (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT 'Task events a person is told about';

CREATE TABLE IF NOT EXISTS task_notice_sent (
  id INT NOT NULL AUTO_INCREMENT,
  recipient_id INT NOT NULL COMMENT 'admins.id of the person written to',
  kind VARCHAR(16) NOT NULL COMMENT 'digest or due',
  notice_key VARCHAR(64) NOT NULL COMMENT 'digest: the local day; due: task id and due day',
  created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
  PRIMARY KEY (id),
  UNIQUE KEY uniq_task_notice_sent (recipient_id, kind, notice_key),
  CONSTRAINT fk_task_notice_sent_admin FOREIGN KEY (recipient_id) REFERENCES admins (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT 'Task letters already queued (digest per day, due reminder per task and day)';

-- +migrate Down
DROP TABLE IF EXISTS task_notice_sent;
DROP TABLE IF EXISTS task_inbox;
DROP TABLE IF EXISTS task_event;
