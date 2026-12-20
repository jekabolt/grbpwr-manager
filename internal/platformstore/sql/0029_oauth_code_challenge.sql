-- +migrate Up
-- A provider sign-in code bound to the browser that started the flow (accounts-flow C1): the start
-- form carries the page's challenge (sha256 hex of a verifier only that browser holds), the attempt
-- row keeps it, and the sign-in code the callback mints is stored with it, so ExchangeSignInCode
-- spends it only with the verifier. One nullable column at the end: additive, online, idempotent
-- (the ADD COLUMN guarded by information_schema), ANSI_QUOTES-safe (single quotes only). A row
-- from before has NULL; its callback mints no usable code (the flow is started again).

SET @has_state_challenge := (
  SELECT COUNT(*) FROM information_schema.COLUMNS
  WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'oauth_state' AND COLUMN_NAME = 'code_challenge'
);
SET @ddl := IF(@has_state_challenge = 0,
  'ALTER TABLE oauth_state ADD COLUMN code_challenge CHAR(64) NULL',
  'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

-- +migrate Down
-- Never narrowed: added columns are never dropped by a migration.
