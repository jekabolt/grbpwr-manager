-- +migrate Up

-- Board columns must be a gap-free 0..n-1 per (board_id, status) over active cards: the board
-- client turns a drop slot into a position from the cards' own positions. Hard-deleted cards left
-- holes (DeleteTask did not compact until now), so a card dropped below a hole landed above the
-- slot it was dropped in. This renumbers every column in its current order (position, then id).
-- Archived cards keep their frozen position. Idempotent: a second run matches no row.
-- compat: lazy backfill; MoveTask/DeleteTask re-sequence a column by order, so the code works on a gapped column

UPDATE task t
JOIN (
    SELECT id, ROW_NUMBER() OVER (PARTITION BY board_id, status ORDER BY position, id) - 1 AS rn
    FROM task
    WHERE archived_at IS NULL
) r ON r.id = t.id
SET t.position = r.rn
WHERE t.position <> r.rn;

-- +migrate Down
