-- CLOTH FORM (2026-12-10, tmp/plans/cloth-solver-phase0/reports/form-store.md §2).
--
-- WHAT IT STORES. The browser cloth solver drapes a garment on a mannequin; the first drape takes
-- minutes, a re-fit from a previous shape takes seconds. One row = one computed shape for one
-- (card, size, mannequin) slot and one set of inputs: the vertex positions of the fitted garment
-- (f32 xyz, scene vertex order), plus the mesh they were computed on (flat f32 uv + u32 triangles +
-- the panel ranges) so a shape whose mesh was rebuilt can still be transferred onto the new mesh.
--
-- WHY BLOBS IN THE ROW AND NOT AN OBJECT IN SPACES. Metadata and bytes commit together (no orphan
-- object, no half-written pair), the team database is private by construction while team 1's bucket
-- objects are public-read, and the volume is small (~36 bytes a vertex: 20k vertices ~ 0.7 MB).
-- InnoDB DYNAMIC stores long BLOBs off-page, so the metadata scans never read them.
--
-- STALENESS IS SERVER-COMPUTED. The input digest is split in parts (structure, pattern, seams,
-- folds, fabric, mannequin, build), each a 128-bit sha256 prefix. Only `build` (solver version,
-- mesher, body, fabric per panel) comes from the client; every other part is computed by the store
-- from its own tables (entity.ClothFormSources). A read recomputes them: all equal = fresh; same
-- structure and format = stale (kept, the solver re-fits from it); otherwise not usable. The save
-- token comes only from GetTechCard, computed in the same snapshot as the card the shape is computed
-- on, so an edit and its undo between two reads cannot pass for fresh.
--
-- HOW IT WAS OBTAINED (settle_*). A shape after a fixed number of steps is not at rest, and a shape
-- after the rest test still creeps by a millimetre or two, so the row records why the solver stopped
-- (rest | step_limit | fixed), the rest test (largest per-step vertex move below threshold_mm for
-- window_steps steps in a row, threshold 0.01..5 mm, a rest only with the last move below it), the
-- steps taken and the residual move of the last step. A second save of the SAME input replaces the
-- row, except a non-rest never replaces a rest (entity.ClothFormSettleReplaces): no record wins
-- forever. No velocities: a resting shape has none.
--
-- SLOT: model_id NULL = the default mannequin. model_key = COALESCE(model_id, 0) keeps the UNIQUE
-- honest over NULL; it is a PLAIN column written by the store, not the generated column 0297/0411 use,
-- because MySQL forbids ON DELETE CASCADE on the base column of a stored generated column and the
-- cascade from model is wanted. At most entity.ClothFormKeepVersions rows per slot, pruned by the store.
-- The size must be in the card's size range (tech_card_size): checked by the store on every read and
-- save, not by a foreign key — a card save deletes and re-inserts tech_card_size, and a cascade from
-- it would wipe every shape on every save.
--
-- ADDITIVE ONLY: a new table, no CHECK (formats are enforced in Go with field-addressed errors),
-- no backfill. The old binary never reads it, so a rollback is safe. Child of tech_card / size /
-- model with ON DELETE CASCADE: the shape is a cache derived from them.

-- +migrate Up

CREATE TABLE IF NOT EXISTS tech_card_cloth_form (
    id BIGINT AUTO_INCREMENT PRIMARY KEY,
    tech_card_id INT NOT NULL,
    size_id INT NOT NULL,
    model_id INT NULL,
    model_key INT NOT NULL DEFAULT 0,
    format_version SMALLINT UNSIGNED NOT NULL,
    input_digest CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    structure_digest CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    pattern_digest CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    seams_digest CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    folds_digest CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    fabric_digest CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    mannequin_digest CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    build_digest CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    build JSON NOT NULL,
    vertex_count INT UNSIGNED NOT NULL,
    triangle_count INT UNSIGNED NOT NULL,
    panels JSON NOT NULL,
    positions MEDIUMBLOB NOT NULL,
    flat MEDIUMBLOB NOT NULL,
    triangles MEDIUMBLOB NOT NULL,
    payload_bytes INT UNSIGNED NOT NULL,
    settle_reason VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    settle_threshold_mm DOUBLE NOT NULL DEFAULT 0,
    settle_window_steps INT UNSIGNED NOT NULL DEFAULT 0,
    settle_steps INT UNSIGNED NOT NULL,
    settle_residual_mm DOUBLE NOT NULL,
    saved_by VARCHAR(255) NOT NULL DEFAULT '',
    saved_at TIMESTAMP(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    CONSTRAINT uniq_tccf_slot_input UNIQUE (tech_card_id, size_id, model_key, input_digest),
    CONSTRAINT fk_tccf_tech_card FOREIGN KEY (tech_card_id) REFERENCES tech_card (id) ON DELETE CASCADE,
    CONSTRAINT fk_tccf_size FOREIGN KEY (size_id) REFERENCES size (id) ON DELETE CASCADE,
    CONSTRAINT fk_tccf_model FOREIGN KEY (model_id) REFERENCES model (id) ON DELETE CASCADE,
    INDEX idx_tccf_slot_saved (tech_card_id, size_id, model_key, saved_at)
) ENGINE=InnoDB ROW_FORMAT=DYNAMIC;

-- +migrate Down

DROP TABLE IF EXISTS tech_card_cloth_form;
