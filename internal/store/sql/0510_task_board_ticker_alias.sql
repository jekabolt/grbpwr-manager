-- +migrate Up

-- OLD BOARD KEYS: a task link carries its ticker (/tasks/LEK-67). When a board's key is renamed
-- (LEK → LKO) the old key is kept here, so a link copied before the rename still opens LKO-67.
-- A board's current key always wins over an alias of another board (the lookup reads task_board
-- first), so an alias never blocks a key and is never cleaned up. Deleting a board drops its aliases.

CREATE TABLE IF NOT EXISTS task_board_ticker_alias (
  ticker VARCHAR(8) NOT NULL PRIMARY KEY COMMENT 'a key the board had before a rename',
  board_id INT NOT NULL,
  created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
  CONSTRAINT fk_task_board_ticker_alias_board FOREIGN KEY (board_id) REFERENCES task_board (id) ON DELETE CASCADE
);

-- +migrate Down
DROP TABLE IF EXISTS task_board_ticker_alias;
