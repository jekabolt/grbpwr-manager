-- +migrate Up
-- A team's join link is off until a team admin turns it on (accounts-flow, owner's default 20.12).
-- One column at the end of team_join_link: additive, online, idempotent (guarded by
-- information_schema), ANSI_QUOTES-safe (single quotes only). Every existing row gets 0: links that
-- were live stop answering until an admin turns them on again, which issues a new generation.

SET @has_join_link_enabled := (
  SELECT COUNT(*) FROM information_schema.COLUMNS
  WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'team_join_link' AND COLUMN_NAME = 'enabled'
);
SET @ddl := IF(@has_join_link_enabled = 0,
  'ALTER TABLE team_join_link ADD COLUMN enabled TINYINT(1) NOT NULL DEFAULT 0',
  'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

-- +migrate Down
-- Never dropped: added columns stay.
