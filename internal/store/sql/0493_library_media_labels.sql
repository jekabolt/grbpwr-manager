-- +migrate Up
-- Photo labels in the library: the same optional colour mark as library_file.color (0491) and
-- the same topic vocabulary as library_file_topic, set through LabelLibraryItems on media rows.
-- Additive and idempotent: the nullable column is guarded and the new table uses IF NOT EXISTS.
-- A topic link is a label, not a usage: deleting the photo or the topic drops the link.

SET @col := (SELECT COUNT(*) FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'media' AND COLUMN_NAME = 'lib_color');
SET @ddl := IF(@col = 0,
    'ALTER TABLE media ADD COLUMN lib_color VARCHAR(16) NULL, ALGORITHM=INSTANT',
    'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

CREATE TABLE IF NOT EXISTS library_media_topic (
  media_id INT NOT NULL,
  topic_id INT NOT NULL,
  PRIMARY KEY (media_id, topic_id),
  KEY idx_library_media_topic_topic (topic_id),
  CONSTRAINT fk_library_media_topic_media FOREIGN KEY (media_id)
    REFERENCES media (id) ON DELETE CASCADE,
  CONSTRAINT fk_library_media_topic_topic FOREIGN KEY (topic_id)
    REFERENCES file_topic (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

-- +migrate Down

DROP TABLE IF EXISTS library_media_topic;

SET @col := (SELECT COUNT(*) FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'media' AND COLUMN_NAME = 'lib_color');
SET @ddl := IF(@col = 1,
    'ALTER TABLE media DROP COLUMN lib_color',
    'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;
