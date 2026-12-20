-- +migrate Up
-- Google on a join link (accounts-flow S4): a provider flow started on a team's /join page carries
-- the link it joins by. One new ENUM member and one nullable column at the end: additive, online,
-- idempotent (the ADD COLUMN guarded by information_schema), ANSI_QUOTES-safe (single quotes only).
-- A row from before has NULL and another target; nothing is backfilled. The number skips 0023–0025,
-- taken by migrations of open PRs.

ALTER TABLE oauth_state MODIFY target ENUM('signin','invite','link','join_link') NOT NULL;

SET @has_state_join_link := (
  SELECT COUNT(*) FROM information_schema.COLUMNS
  WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'oauth_state' AND COLUMN_NAME = 'join_link'
);
SET @ddl := IF(@has_state_join_link = 0,
  'ALTER TABLE oauth_state ADD COLUMN join_link VARCHAR(128) NULL',
  'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

-- +migrate Down
-- Never narrowed: widened ENUM members and added columns are never dropped by a migration.
