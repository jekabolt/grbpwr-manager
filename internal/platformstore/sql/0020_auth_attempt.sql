-- +migrate Up
-- Authentication failures must survive a process restart and be shared by every instance. Keys
-- are SHA-256 digests built by the auth service from the attempt kind, account and trusted client
-- source, so this table stores neither a login nor an IP address. Idempotent and ANSI_QUOTES-safe.
CREATE TABLE IF NOT EXISTS auth_attempt (
  attempt_key CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  window_started_at DATETIME(3) NOT NULL,
  attempt_count SMALLINT UNSIGNED NOT NULL DEFAULT 0,
  blocked_until DATETIME(3) NULL,
  updated_at DATETIME(3) NOT NULL,
  PRIMARY KEY (attempt_key),
  KEY idx_auth_attempt_cleanup (updated_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

-- +migrate Down
-- Never dropped: a binary rollback must not clear live authentication blocks.
