-- PIECE CLOTH CONTROLS.
--
-- WHAT IT STORES. One optional drape override per cut piece: CLO layer (NULL means the client derives
-- it from seams, closures and folds) and a calibrated interlining key ('' means none chosen). The
-- server stores and validates only the key; the solver owns its calibrated numbers.
--
-- WHY A TABLE. The 0443 argument applies unchanged: the drape screen writes rows one at a time while
-- the card form autosaves. Putting these values on tech_card_piece would make them ride UpdateTechCard,
-- its section digests and the lock_version race. This table's dedicated RPC never bumps lock_version.
--
-- NO FK TO THE PIECE. line_key is the contract identity, as in 0443. A card save explicitly removes
-- cloth rows of deleted pieces. The card FK cascades when the whole card is removed.
--
-- ADDITIVE ONLY: a new table, no CHECK (dictionary and bounds live in Go), no backfill, and single-
-- quoted literals only for ANSI_QUOTES. CREATE TABLE IF NOT EXISTS makes retry after interruption a
-- no-op. The older binary never reads the table, so rollback is safe.

-- +migrate Up

CREATE TABLE IF NOT EXISTS tech_card_piece_cloth (
    id INT AUTO_INCREMENT PRIMARY KEY,
    tech_card_id INT NOT NULL,
    piece_line_key CHAR(26) NOT NULL,
    layer SMALLINT NULL,
    interlining VARCHAR(16) NOT NULL DEFAULT '',
    created_by VARCHAR(255) NOT NULL DEFAULT '',
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_by VARCHAR(255) NOT NULL DEFAULT '',
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
    CONSTRAINT uniq_tcpc_card_piece UNIQUE (tech_card_id, piece_line_key),
    CONSTRAINT fk_tcpc_tech_card FOREIGN KEY (tech_card_id) REFERENCES tech_card (id) ON DELETE CASCADE
) ENGINE=InnoDB;

-- +migrate Down

DROP TABLE IF EXISTS tech_card_piece_cloth;
