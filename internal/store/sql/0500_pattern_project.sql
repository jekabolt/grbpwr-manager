-- Opaque Lekalo pattern-editor projects and their immutable payload revisions.
--
-- The browser's own lekalo-shirt-project/1 ZIP remains the source of truth. MySQL stores only
-- searchable metadata and private object-storage references; DXF/RUL/PNG bytes never become SQL
-- columns. Revisions are insert-only during normal writes. The service prunes the oldest rows after
-- inserting a new revision according to its configured retention limit.
--
-- ADDITIVE ONLY: two new tables, stable constraint names, no backfill, ANSI_QUOTES-safe literals.
-- CREATE TABLE IF NOT EXISTS makes a retry after interrupted DDL safe.

-- +migrate Up

CREATE TABLE IF NOT EXISTS pattern_project (
    id CHAR(26) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
    title VARCHAR(255) NOT NULL,
    tech_card_id INT NULL,
    format VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    payload_object_key VARCHAR(512) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    payload_sha256 CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    payload_size BIGINT UNSIGNED NOT NULL,
    current_revision INT UNSIGNED NOT NULL DEFAULT 1,
    lock_version BIGINT UNSIGNED NOT NULL DEFAULT 1,
    created_by VARCHAR(255) NOT NULL DEFAULT '',
    created_at TIMESTAMP(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_by VARCHAR(255) NOT NULL DEFAULT '',
    updated_at TIMESTAMP(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
    deleted_by VARCHAR(255) NULL,
    deleted_at TIMESTAMP(6) NULL,
    INDEX idx_pattern_project_tech_card (tech_card_id, deleted_at, updated_at),
    INDEX idx_pattern_project_live (deleted_at, updated_at),
    CONSTRAINT fk_pattern_project_tech_card FOREIGN KEY (tech_card_id) REFERENCES tech_card (id) ON DELETE SET NULL
) ENGINE=InnoDB;

CREATE TABLE IF NOT EXISTS pattern_project_revision (
    project_id CHAR(26) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    revision INT UNSIGNED NOT NULL,
    payload_object_key VARCHAR(512) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    payload_sha256 CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    payload_size BIGINT UNSIGNED NOT NULL,
    author VARCHAR(255) NOT NULL DEFAULT '',
    created_at TIMESTAMP(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (project_id, revision),
    INDEX idx_pattern_project_revision_created (project_id, created_at),
    CONSTRAINT fk_pattern_project_revision_project FOREIGN KEY (project_id) REFERENCES pattern_project (id) ON DELETE CASCADE
) ENGINE=InnoDB;

-- +migrate Down

DROP TABLE IF EXISTS pattern_project_revision;
DROP TABLE IF EXISTS pattern_project;
