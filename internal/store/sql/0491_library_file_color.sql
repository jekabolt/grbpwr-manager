-- +migrate Up
-- File colour mark: the same optional words as library_folder.color (0490), set through
-- LabelLibraryItems. Additive and idempotent: the nullable column is guarded.

SET @col := (SELECT COUNT(*) FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'library_file' AND COLUMN_NAME = 'color');
SET @ddl := IF(@col = 0,
    'ALTER TABLE library_file ADD COLUMN color VARCHAR(16) NULL, ALGORITHM=INSTANT',
    'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

-- +migrate Down

SET @col := (SELECT COUNT(*) FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'library_file' AND COLUMN_NAME = 'color');
SET @ddl := IF(@col = 1,
    'ALTER TABLE library_file DROP COLUMN color',
    'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;
