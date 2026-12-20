-- +migrate Up
-- My profile (accounts-flow P): an account without an email adds one by a code sent to the new
-- address (email_token.email holds that address until the code is typed), and a password change
-- from the profile sends a letter. ENUM members appended at the end (instant) plus one nullable
-- column guarded by information_schema: additive, online, idempotent, single quotes only. The
-- template list keeps 'password_set' of 0023.

ALTER TABLE email_token MODIFY purpose ENUM('verify','reset','handoff','signin','restore','verify_join','email_add') NOT NULL;

ALTER TABLE platform_email MODIFY template ENUM('verify','invite','reset','team_request','team_approved','restore','account_deleted','operator_setup','operator_alert','join_code','join_request','join_approved','task_digest','task_due','password_set','password_changed','email_add') NOT NULL;

SET @has_token_email := (
  SELECT COUNT(*) FROM information_schema.COLUMNS
  WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'email_token' AND COLUMN_NAME = 'email'
);
SET @ddl := IF(@has_token_email = 0,
  'ALTER TABLE email_token ADD COLUMN email VARCHAR(254) NULL',
  'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

-- +migrate Down
-- Never narrowed: widened ENUM members and the nullable column are never dropped by a migration.
