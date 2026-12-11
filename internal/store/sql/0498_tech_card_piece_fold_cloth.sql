-- Cloth-solver controls of one fold line.
--
-- angle_deg uses CLO's scale (180 = flat, 0 = folded right over); NULL means the solver default 0.
-- strength is a multiple of the fabric's own bending stiffness; NULL means the solver default 1.
-- Both remain nullable so an explicit default stays distinguishable from a value the owner never set.
--
-- ADDITIVE ONLY: two nullable columns, no CHECK (bounds live in Go), no backfill. The older binary
-- names every column it writes and ignores these two, so rollback is safe. Safe under ANSI_QUOTES.
-- One atomic INSTANT ALTER, gated on the first column exactly as 0468; retrying a partially applied
-- migration is a no-op because MySQL applies the ALTER atomically.

-- +migrate Up

SET @has_col = (SELECT COUNT(*) FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'tech_card_piece_fold' AND COLUMN_NAME = 'angle_deg');
SET @ddl = IF(@has_col = 0, 'ALTER TABLE tech_card_piece_fold ADD COLUMN angle_deg DECIMAL(4,1) NULL COMMENT ''CLO fold angle: 180 flat, 0 folded over; NULL = default 0'', ADD COLUMN strength DECIMAL(5,2) NULL COMMENT ''multiple of fabric bending stiffness; NULL = default 1'', ALGORITHM=INSTANT', 'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

-- +migrate Down

SET @has_col = (SELECT COUNT(*) FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'tech_card_piece_fold' AND COLUMN_NAME = 'angle_deg');
SET @ddl = IF(@has_col > 0, 'ALTER TABLE tech_card_piece_fold DROP COLUMN angle_deg, DROP COLUMN strength', 'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;
