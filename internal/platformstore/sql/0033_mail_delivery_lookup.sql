-- +migrate Up
-- The delivery lookup's schedule (accounts-flow D4, platformmail/lookup.go). An invite letter that
-- got no delivery event is asked about at the provider a few times over its first day.
--   lookup_at — when the letter is asked about next; NULL when it never is (not an invite, or its
--               lookup is over). The mail worker reads the due letters by idx_platform_email_lookup_at
--               and by nothing else, so the index holds only the letters still to be asked about.
--   lookup_n  — how many of those questions the provider has answered.
-- Both live in the row, so two instances of the service, or one after a restart, share one schedule.
-- Additive, idempotent, ANSI_QUOTES-safe (single quotes only). Existing rows: 0 and NULL. A build
-- that does not know the columns ignores them.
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

SET @has_lookup_at := (
  SELECT COUNT(*) FROM information_schema.COLUMNS
  WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'platform_email' AND COLUMN_NAME = 'lookup_at'
);
SET @ddl := IF(@has_lookup_at = 0,
  'ALTER TABLE platform_email ADD COLUMN lookup_at DATETIME(3) NULL',
  'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

SET @has_lookup_idx := (
  SELECT COUNT(*) FROM information_schema.STATISTICS
  WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'platform_email' AND INDEX_NAME = 'idx_platform_email_lookup_at'
);
SET @ddl := IF(@has_lookup_idx = 0,
  'ALTER TABLE platform_email ADD INDEX idx_platform_email_lookup_at (lookup_at)',
  'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

-- +migrate Down
-- Additive: the columns and the index stay.
