-- +migrate Up
-- Tags (file_topic) list newest-interaction first: file_topic.last_used_at is bumped when a tag is
-- created, added to or removed from a file, photo or folder, renamed, merged into, or picked as a
-- library filter. Never used (NULL) sorts after every used tag, then by name.
-- Additive and idempotent: the nullable column is guarded, the backfill only fills NULLs.
-- Backfill: the latest file link (library_file_topic.created_at) or the tag's own creation; photo and
-- folder links carry no timestamp.

SET @col := (SELECT COUNT(*) FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'file_topic' AND COLUMN_NAME = 'last_used_at');
SET @ddl := IF(@col = 0,
    'ALTER TABLE file_topic ADD COLUMN last_used_at TIMESTAMP(3) NULL, ALGORITHM=INSTANT',
    'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

UPDATE file_topic ft
LEFT JOIN (
    SELECT topic_id, MAX(created_at) AS last_link FROM library_file_topic GROUP BY topic_id
) l ON l.topic_id = ft.id
SET ft.last_used_at = GREATEST(ft.created_at, COALESCE(l.last_link, ft.created_at))
WHERE ft.last_used_at IS NULL;

-- +migrate Down

SET @col := (SELECT COUNT(*) FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'file_topic' AND COLUMN_NAME = 'last_used_at');
SET @ddl := IF(@col = 1,
    'ALTER TABLE file_topic DROP COLUMN last_used_at',
    'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;
