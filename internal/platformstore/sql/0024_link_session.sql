-- +migrate Up
-- A Google connect belongs to the session that started it (accounts-flow S3): the ticket and the
-- link state carry that session's sid, and the connect completes only while the session is live,
-- so logging its device out ends a connect in flight at any step. Two nullable columns at the end:
-- additive, instant, idempotent (each ADD COLUMN guarded by information_schema), ANSI_QUOTES-safe
-- (single quotes only). No backfill: a ticket or state from before has NULL, and such a connect
-- (minutes old at most) is refused, never completed. No FK, as every control-plane table.

SET @has_ticket_sid := (
  SELECT COUNT(*) FROM information_schema.COLUMNS
  WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'oauth_link_ticket' AND COLUMN_NAME = 'sid'
);
SET @ddl := IF(@has_ticket_sid = 0,
  'ALTER TABLE oauth_link_ticket ADD COLUMN sid CHAR(32) NULL',
  'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

SET @has_state_sid := (
  SELECT COUNT(*) FROM information_schema.COLUMNS
  WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'oauth_state' AND COLUMN_NAME = 'link_sid'
);
SET @ddl := IF(@has_state_sid = 0,
  'ALTER TABLE oauth_state ADD COLUMN link_sid CHAR(32) NULL',
  'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

-- +migrate Down
-- Never dropped: a rollback binary ignores the columns (as 0001-0023).
