-- +migrate Up

-- TASK TICKERS: every task gets a board-local number shown as "<board ticker>-<number>" (LEK-67).
--
-- task_board.ticker is the board's key (A-Z0-9, 1..8, unique). The six seeded boards get a fixed
-- key here; a custom board's key is derived from its name by the store (transliterated, see
-- task.deriveBoardTicker) the first time boards are read, so the derivation lives in one place.
-- task_board.next_task_number is the per-board counter; the store bumps it under the board row lock
-- when a task is created on the board or moved onto it (a moved task takes a NEW number on its new
-- board, so a number is never shared by two tasks of one board).
--
-- task.board_number is that number. NULLable on purpose and its index is NOT unique: an older
-- binary (deploy overlap, rollback) inserts tasks without it and moves tasks between boards keeping
-- it; a UNIQUE key would make that older binary's cross-board move fail. The new binary numbers a
-- NULL row of a board the next time a task is created on that board.
--
-- BACKFILL: existing tasks are numbered per board by created_at, then id (archived included).
-- Only NULL rows are numbered and they continue after the board's current maximum, so a re-run
-- after a mid-file failure never renumbers a task. updated_at is kept: this is not an edit.
--
-- IDEMPOTENT: both ALTERs are guarded by information_schema; one statement per PREPARE (prod runs
-- without multiStatements). Under ANSI_QUOTES: string literals single-quoted only.
--
-- migrationlint:allow-retroactive the UNIQUE key is on ticker, added NULL in the same ALTER, so no existing row can collide
--
-- COST: plain ADD COLUMN on task_board (a handful of rows) and task (hundreds of rows).

SET @task_board_ticker_col := (
    SELECT COUNT(*) FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE()
      AND TABLE_NAME = 'task_board'
      AND COLUMN_NAME = 'ticker'
);
SET @ddl := IF(@task_board_ticker_col = 0,
    'ALTER TABLE task_board ADD COLUMN ticker VARCHAR(8) NULL COMMENT ''task key prefix, A-Z0-9 1..8 (LEK in LEK-67); NULL = derived from name on next read'' AFTER slug, ADD COLUMN next_task_number INT NOT NULL DEFAULT 1 COMMENT ''next board-local task number'' AFTER ticker, ADD UNIQUE KEY uniq_task_board_ticker (ticker)',
    'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

SET @task_board_number_col := (
    SELECT COUNT(*) FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE()
      AND TABLE_NAME = 'task'
      AND COLUMN_NAME = 'board_number'
);
SET @ddl := IF(@task_board_number_col = 0,
    'ALTER TABLE task ADD COLUMN board_number INT NULL COMMENT ''number within board_id (67 in LEK-67); NULL = not numbered yet'' AFTER board_id, ADD INDEX idx_task_board_number (board_id, board_number)',
    'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

-- Seeded boards: fixed keys. Custom boards have no key yet (the store derives them after boot),
-- so nothing can collide; a key already set (re-run) is left alone.
UPDATE task_board b
SET b.ticker = CASE b.slug
        WHEN 'development' THEN 'DEV'
        WHEN 'design' THEN 'DES'
        WHEN 'marketing' THEN 'MKT'
        WHEN 'production' THEN 'PRD'
        WHEN 'sourcing' THEN 'SRC'
        WHEN 'content' THEN 'CNT'
    END,
    b.updated_at = b.updated_at
WHERE b.ticker IS NULL
  AND b.slug IN ('development', 'design', 'marketing', 'production', 'sourcing', 'content');

UPDATE task t
JOIN (
    SELECT id, ROW_NUMBER() OVER (PARTITION BY board_id ORDER BY created_at, id) AS rn
    FROM task
    WHERE board_number IS NULL
) numbered ON numbered.id = t.id
LEFT JOIN (
    SELECT board_id, MAX(board_number) AS max_number
    FROM task
    WHERE board_number IS NOT NULL
    GROUP BY board_id
) existing ON existing.board_id = t.board_id
SET t.board_number = numbered.rn + COALESCE(existing.max_number, 0),
    t.updated_at = t.updated_at;

UPDATE task_board b
JOIN (
    SELECT board_id, MAX(board_number) AS max_number
    FROM task
    GROUP BY board_id
) used ON used.board_id = b.id
SET b.next_task_number = GREATEST(b.next_task_number, COALESCE(used.max_number, 0) + 1),
    b.updated_at = b.updated_at;

-- +migrate Down

SET @task_board_number_col_down := (
    SELECT COUNT(*) FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE()
      AND TABLE_NAME = 'task'
      AND COLUMN_NAME = 'board_number'
);
SET @ddl_down := IF(@task_board_number_col_down = 1,
    'ALTER TABLE task DROP INDEX idx_task_board_number, DROP COLUMN board_number',
    'SELECT 1');
PREPARE stmt FROM @ddl_down;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

SET @task_board_ticker_col_down := (
    SELECT COUNT(*) FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE()
      AND TABLE_NAME = 'task_board'
      AND COLUMN_NAME = 'ticker'
);
SET @ddl_down := IF(@task_board_ticker_col_down = 1,
    'ALTER TABLE task_board DROP INDEX uniq_task_board_ticker, DROP COLUMN next_task_number, DROP COLUMN ticker',
    'SELECT 1');
PREPARE stmt FROM @ddl_down;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;
