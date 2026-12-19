-- +migrate Up
-- A password a team owner set (accounts-flow S2) marks the account: which team set it, who, when.
-- While the mark stands the account joins, creates and links nothing outside that team (the owner
-- knows the password); a reset by letter or code clears it. Three nullable columns in one ALTER
-- (one DDL statement: all three or none), guarded by the first: additive, online, idempotent.

SET @has_password_set_mark := (
  SELECT COUNT(*) FROM information_schema.COLUMNS
  WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'platform_user' AND COLUMN_NAME = 'password_set_team'
);
SET @ddl := IF(@has_password_set_mark = 0,
  'ALTER TABLE platform_user ADD COLUMN password_set_team BIGINT NULL, ADD COLUMN password_set_by BIGINT NULL, ADD COLUMN password_set_at DATETIME(3) NULL',
  'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

-- +migrate Down
-- Never dropped: the mark outlives a binary rollback (as every platform migration before it).
