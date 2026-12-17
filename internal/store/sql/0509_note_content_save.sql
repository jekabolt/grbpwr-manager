-- note_content_save: who saved a markdown note's text, and when (B5). One row per successful save.
--
-- The note page shows an unsaved browser draft against the saved text and names everyone who saved
-- the note after the draft was started. library_file keeps only the last saver
-- (content_updated_by / content_updated_at), so the saves need their own log. Written only inside the
-- note write transaction (CreateNote with text, SaveNoteContent after the compare-and-set passed),
-- never on a conflict and never by a separate rpc.
--
-- The author pair is the one library_file_comment carries (0316): `author` is the username as of
-- writing and survives the account; `author_id` is the live link, set to NULL with the account.
-- sha256 is the fingerprint the save wrote, so a client can tell which saved version a row is.
--
-- ADDITIVE ONLY: one new table, stable constraint names, no backfill (a note without rows falls back
-- to the file's last saver). CREATE TABLE IF NOT EXISTS makes a retry after an interrupted file safe.

-- +migrate Up

CREATE TABLE IF NOT EXISTS note_content_save (
  id BIGINT NOT NULL AUTO_INCREMENT,
  file_id INT NOT NULL,
  author VARCHAR(255) NOT NULL DEFAULT '' COMMENT 'admin account username as of saving; empty = unknown',
  author_id INT NULL COMMENT 'live link to the author account; NULL = account gone or unknown',
  sha256 CHAR(64) COLLATE utf8mb4_bin NOT NULL DEFAULT '' COMMENT 'hex sha256 of the text this save wrote',
  saved_at TIMESTAMP(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_note_content_save_file (file_id, saved_at),
  KEY idx_note_content_save_author (author_id),
  CONSTRAINT fk_note_content_save_file FOREIGN KEY (file_id) REFERENCES library_file (id) ON DELETE CASCADE,
  CONSTRAINT fk_note_content_save_author FOREIGN KEY (author_id) REFERENCES admins (id) ON DELETE SET NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT 'Markdown note save log, one row per successful save';

-- +migrate Down
DROP TABLE IF EXISTS note_content_save;
