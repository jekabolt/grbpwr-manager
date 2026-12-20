-- +migrate Up
-- user_session.rights_revoked_at (accounts-flow D1): set, with revoked_at, only when a change of the
-- person's rights in the team (sections or role) ended the session. Such a session may be swapped once
-- for a new one with the current rights (RefreshTeamSession), so a toggle does not send the person to
-- sign in. Every other ending (sign-out, other devices, password change or reset, removal, a fresh
-- join) clears it. Additive, idempotent, ANSI_QUOTES-safe (single quotes only). Existing rows: NULL.
SET @has_rights_revoked_at := (
  SELECT COUNT(*) FROM information_schema.COLUMNS
  WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'user_session' AND COLUMN_NAME = 'rights_revoked_at'
);
SET @ddl := IF(@has_rights_revoked_at = 0,
  'ALTER TABLE user_session ADD COLUMN rights_revoked_at DATETIME(3) NULL',
  'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

-- +migrate Down
-- Additive: the column stays.
