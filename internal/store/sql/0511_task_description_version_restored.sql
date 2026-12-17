-- +migrate Up

-- task_description_version.restored: the version is a restore of an older one (owner 17.12: a
-- restore is its own line in the description history). The recorder (recordTaskDescriptionVersion)
-- writes a restore as a NEW row even inside the author's edit session, and never folds a later save
-- into a restored row, so the restore stays visible between the edits around it.
--
-- ADDITIVE: one NOT NULL column with a default, so existing rows read as ordinary edits and an older
-- binary (deploy overlap, rollback) keeps inserting without naming it.
--
-- IDEMPOTENT: the ALTER is guarded by information_schema; one statement per PREPARE (prod runs
-- without multiStatements). Under ANSI_QUOTES: string literals single-quoted only.
--
-- COST: plain ADD COLUMN on task_description_version (hundreds of rows).

SET @task_description_version_restored_col := (
    SELECT COUNT(*) FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE()
      AND TABLE_NAME = 'task_description_version'
      AND COLUMN_NAME = 'restored'
);
SET @ddl := IF(@task_description_version_restored_col = 0,
    'ALTER TABLE task_description_version ADD COLUMN restored TINYINT(1) NOT NULL DEFAULT 0 COMMENT ''1 = a restore of an older version; never merged with the saves around it'' AFTER description',
    'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

-- +migrate Down
SET @task_description_version_restored_col := (
    SELECT COUNT(*) FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE()
      AND TABLE_NAME = 'task_description_version'
      AND COLUMN_NAME = 'restored'
);
SET @ddl := IF(@task_description_version_restored_col = 1,
    'ALTER TABLE task_description_version DROP COLUMN restored',
    'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;
