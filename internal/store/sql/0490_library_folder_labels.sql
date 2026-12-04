-- +migrate Up
-- Folder labels: one optional colour mark and the same topic vocabulary used by library files.
-- Additive and idempotent: the nullable column is guarded and the new table uses IF NOT EXISTS.

SET @col := (SELECT COUNT(*) FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'library_folder' AND COLUMN_NAME = 'color');
SET @ddl := IF(@col = 0,
    'ALTER TABLE library_folder ADD COLUMN color VARCHAR(16) NULL, ALGORITHM=INSTANT',
    'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

CREATE TABLE IF NOT EXISTS library_folder_topic (
  folder_id INT NOT NULL,
  topic_id INT NOT NULL,
  PRIMARY KEY (folder_id, topic_id),
  KEY idx_library_folder_topic_topic (topic_id),
  CONSTRAINT fk_library_folder_topic_folder FOREIGN KEY (folder_id)
    REFERENCES library_folder (id) ON DELETE CASCADE,
  CONSTRAINT fk_library_folder_topic_topic FOREIGN KEY (topic_id)
    REFERENCES file_topic (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

-- +migrate Down

DROP TABLE IF EXISTS library_folder_topic;

SET @col := (SELECT COUNT(*) FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'library_folder' AND COLUMN_NAME = 'color');
SET @ddl := IF(@col = 1,
    'ALTER TABLE library_folder DROP COLUMN color',
    'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;
