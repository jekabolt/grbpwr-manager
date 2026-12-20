-- +migrate Up
-- platform_email.lookup_n (accounts-flow D4): how many times the mail worker has asked the provider
-- what became of this letter (platformmail/lookup.go). An invite letter that got no delivery event
-- is asked about a few times over its first day; the count lives in the row, so two instances of the
-- service, or one after a restart, never ask about the same letter twice for the same step.
-- Additive, idempotent, ANSI_QUOTES-safe (single quotes only). Existing rows: 0. A build that does
-- not know the column ignores it.
SET @has_lookup_n := (
  SELECT COUNT(*) FROM information_schema.COLUMNS
  WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'platform_email' AND COLUMN_NAME = 'lookup_n'
);
SET @ddl := IF(@has_lookup_n = 0,
  'ALTER TABLE platform_email ADD COLUMN lookup_n TINYINT UNSIGNED NOT NULL DEFAULT 0',
  'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

-- +migrate Down
-- Additive: the column stays.
