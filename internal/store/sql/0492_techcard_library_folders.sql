-- +migrate Up
-- Tech card files in the library: the server keeps system folders per card
-- (collection / item / dxf, moodboard, prototyping, fittings / <date>, other) as ordinary
-- library_folder rows marked by system_role and found by (role, tech_card_id / fitting_id /
-- system_key), never by name. Pattern versions get library_file mirror rows (source,
-- source_url). library_card_filed remembers what the server filed, so a file a human moved
-- is never moved back; library_pattern_mirror remembers mirrored pattern objects, so a mirror
-- row the user deleted is never re-created. Additive and idempotent; older binaries ignore it.

SET @col := (SELECT COUNT(*) FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'library_folder' AND COLUMN_NAME = 'system_role');
SET @ddl := IF(@col = 0,
    'ALTER TABLE library_folder ADD COLUMN system_role VARCHAR(16) NULL, ALGORITHM=INSTANT',
    'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

SET @col := (SELECT COUNT(*) FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'library_folder' AND COLUMN_NAME = 'tech_card_id');
SET @ddl := IF(@col = 0,
    'ALTER TABLE library_folder ADD COLUMN tech_card_id INT NULL, ALGORITHM=INSTANT',
    'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

SET @col := (SELECT COUNT(*) FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'library_folder' AND COLUMN_NAME = 'fitting_id');
SET @ddl := IF(@col = 0,
    'ALTER TABLE library_folder ADD COLUMN fitting_id INT NULL, ALGORITHM=INSTANT',
    'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

SET @col := (SELECT COUNT(*) FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'library_folder' AND COLUMN_NAME = 'system_key');
SET @ddl := IF(@col = 0,
    'ALTER TABLE library_folder ADD COLUMN system_key VARCHAR(191) NULL, ALGORITHM=INSTANT',
    'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

SET @idx := (SELECT COUNT(*) FROM information_schema.STATISTICS
    WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'library_folder' AND INDEX_NAME = 'idx_library_folder_card');
SET @ddl := IF(@idx = 0,
    'ALTER TABLE library_folder ADD INDEX idx_library_folder_card (tech_card_id, system_role, fitting_id), ALGORITHM=INPLACE, LOCK=NONE',
    'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

SET @idx := (SELECT COUNT(*) FROM information_schema.STATISTICS
    WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'library_folder' AND INDEX_NAME = 'idx_library_folder_system_key');
SET @ddl := IF(@idx = 0,
    'ALTER TABLE library_folder ADD INDEX idx_library_folder_system_key (system_role, system_key), ALGORITHM=INPLACE, LOCK=NONE',
    'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

SET @col := (SELECT COUNT(*) FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'library_file' AND COLUMN_NAME = 'source');
SET @ddl := IF(@col = 0,
    'ALTER TABLE library_file ADD COLUMN source VARCHAR(32) NULL, ALGORITHM=INSTANT',
    'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

SET @col := (SELECT COUNT(*) FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'library_file' AND COLUMN_NAME = 'source_url');
SET @ddl := IF(@col = 0,
    'ALTER TABLE library_file ADD COLUMN source_url VARCHAR(1024) NULL, ALGORITHM=INSTANT',
    'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

CREATE TABLE IF NOT EXISTS library_card_filed (
  item_source VARCHAR(8) NOT NULL,
  item_id INT NOT NULL,
  tech_card_id INT NOT NULL,
  filed_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
  PRIMARY KEY (item_source, item_id),
  KEY idx_library_card_filed_card (tech_card_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS library_pattern_mirror (
  object_key VARCHAR(512) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  tech_card_id INT NOT NULL,
  created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
  PRIMARY KEY (object_key),
  KEY idx_library_pattern_mirror_card (tech_card_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

-- +migrate Down

DROP TABLE IF EXISTS library_pattern_mirror;

DROP TABLE IF EXISTS library_card_filed;

SET @col := (SELECT COUNT(*) FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'library_file' AND COLUMN_NAME = 'source_url');
SET @ddl := IF(@col = 1,
    'ALTER TABLE library_file DROP COLUMN source_url',
    'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

SET @col := (SELECT COUNT(*) FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'library_file' AND COLUMN_NAME = 'source');
SET @ddl := IF(@col = 1,
    'ALTER TABLE library_file DROP COLUMN source',
    'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

SET @idx := (SELECT COUNT(*) FROM information_schema.STATISTICS
    WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'library_folder' AND INDEX_NAME = 'idx_library_folder_system_key');
SET @ddl := IF(@idx > 0,
    'ALTER TABLE library_folder DROP INDEX idx_library_folder_system_key',
    'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

SET @idx := (SELECT COUNT(*) FROM information_schema.STATISTICS
    WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'library_folder' AND INDEX_NAME = 'idx_library_folder_card');
SET @ddl := IF(@idx > 0,
    'ALTER TABLE library_folder DROP INDEX idx_library_folder_card',
    'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

SET @col := (SELECT COUNT(*) FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'library_folder' AND COLUMN_NAME = 'system_key');
SET @ddl := IF(@col = 1,
    'ALTER TABLE library_folder DROP COLUMN system_key',
    'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

SET @col := (SELECT COUNT(*) FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'library_folder' AND COLUMN_NAME = 'fitting_id');
SET @ddl := IF(@col = 1,
    'ALTER TABLE library_folder DROP COLUMN fitting_id',
    'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

SET @col := (SELECT COUNT(*) FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'library_folder' AND COLUMN_NAME = 'tech_card_id');
SET @ddl := IF(@col = 1,
    'ALTER TABLE library_folder DROP COLUMN tech_card_id',
    'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

SET @col := (SELECT COUNT(*) FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'library_folder' AND COLUMN_NAME = 'system_role');
SET @ddl := IF(@col = 1,
    'ALTER TABLE library_folder DROP COLUMN system_role',
    'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;
