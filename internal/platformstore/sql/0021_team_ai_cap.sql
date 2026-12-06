-- +migrate Up
-- teams-guard lane 3: each team's monthly AI spend cap in USD. cap_usd NULL = the default of this
-- installation (TEAM_AI_CAP_USD, $20 when unset), 0 = no cap, > 0 = this team's cap. A team without
-- a row is on the default. A new small table: additive, online, idempotent, ANSI_QUOTES-safe.
-- Team #1 (the owner's) starts with no cap (cap_usd = 0); the code never puts team #1 on the
-- default either. A re-run never overwrites a cap the operator set.

CREATE TABLE IF NOT EXISTS team_ai_cap (
  team_id BIGINT NOT NULL,
  cap_usd DECIMAL(12,2) NULL,
  updated_at DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (team_id)
);

INSERT INTO team_ai_cap (team_id, cap_usd) VALUES (1, 0)
  ON DUPLICATE KEY UPDATE cap_usd = COALESCE(cap_usd, 0);

-- +migrate Down
-- Never dropped: a rollback binary ignores the table (as 0001-0020).
