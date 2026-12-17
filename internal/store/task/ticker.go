package task

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/store/storeutil"
	"golang.org/x/text/unicode/norm"
)

// TASK TICKERS (0502). A task is shown as "<board ticker>-<board number>" (LEK-67). The board's
// ticker lives on task_board.ticker; the number on task.board_number, drawn from the board's
// next_task_number counter under the board row lock. A task moved to another board takes the next
// number of that board.

// tickerMaxLen is the width of task_board.ticker.
const tickerMaxLen = 8

var (
	tickerQueryRe = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9]{0,7})-([0-9]{1,9})$`)
)

// FormatTaskTicker is "<ticker>-<number>"; empty when either part is missing.
func FormatTaskTicker(ticker string, number sql.NullInt32) string {
	if ticker == "" || !number.Valid || number.Int32 <= 0 {
		return ""
	}
	return ticker + "-" + strconv.Itoa(int(number.Int32))
}

// parseTickerQuery recognises a search for one ticker ("lek-67") → ("LEK", 67).
func parseTickerQuery(raw string) (ticker string, number int, ok bool) {
	m := tickerQueryRe.FindStringSubmatch(strings.TrimSpace(raw))
	if m == nil {
		return "", 0, false
	}
	n, err := strconv.Atoi(m[2])
	if err != nil || n <= 0 {
		return "", 0, false
	}
	return strings.ToUpper(m[1]), n, true
}

var cyrillicLatin = map[rune]string{
	'а': "a", 'б': "b", 'в': "v", 'г': "g", 'ґ': "g", 'д': "d", 'е': "e", 'ё': "e", 'є': "ye",
	'ж': "zh", 'з': "z", 'и': "i", 'і': "i", 'ї': "yi", 'й': "y", 'к': "k", 'л': "l", 'м': "m",
	'н': "n", 'о': "o", 'п': "p", 'р': "r", 'с': "s", 'т': "t", 'у': "u", 'ф': "f", 'х': "kh",
	'ц': "ts", 'ч': "ch", 'ш': "sh", 'щ': "sch", 'ъ': "", 'ы': "y", 'ь': "", 'э': "e", 'ю': "yu",
	'я': "ya",
}

// tickerWords transliterates a board name to lower-case ASCII words (Cyrillic by table, accents
// stripped, everything else a separator).
func tickerWords(name string) []string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		if lat, ok := cyrillicLatin[r]; ok {
			b.WriteString(lat)
			continue
		}
		kept := false
		// é → e + combining accent: keep the ASCII base, drop the mark.
		for _, d := range norm.NFD.String(string(r)) {
			if d < unicode.MaxASCII && (unicode.IsLetter(d) || unicode.IsDigit(d)) {
				b.WriteRune(d)
				kept = true
			}
		}
		if !kept {
			b.WriteByte(' ')
		}
	}
	return strings.Fields(b.String())
}

// baseBoardTicker derives a ticker from a board name: the first three letters of the first word,
// plus the first letter of each next word, at most 5 ("lekalo" → LEK, "лекало фичи" → LEKF).
func baseBoardTicker(name string) string {
	words := tickerWords(name)
	if len(words) == 0 {
		return "BRD"
	}
	first := words[0]
	if len(first) > 3 {
		first = first[:3]
	}
	t := first
	for _, w := range words[1:] {
		if len(t) >= 5 {
			break
		}
		t += w[:1]
	}
	t = strings.ToUpper(t)
	if t[0] < 'A' || t[0] > 'Z' {
		t = "B" + t
	}
	if len(t) > tickerMaxLen {
		t = t[:tickerMaxLen]
	}
	return t
}

// deriveBoardTicker is baseBoardTicker made unique against taken (upper-case keys): LEK, LEK2, …
func deriveBoardTicker(name string, taken map[string]bool) string {
	base := baseBoardTicker(name)
	if !taken[base] {
		return base
	}
	for n := 2; ; n++ {
		suffix := strconv.Itoa(n)
		stem := base
		if len(stem)+len(suffix) > tickerMaxLen {
			stem = stem[:tickerMaxLen-len(suffix)]
		}
		if c := stem + suffix; !taken[c] {
			return c
		}
	}
}

type boardTickerRow struct {
	Id     int            `db:"id"`
	Name   string         `db:"name"`
	Ticker sql.NullString `db:"ticker"`
}

// takenTickers reads every ticker in use, upper-cased.
func takenTickers(ctx context.Context, db dependency.DB) (map[string]bool, error) {
	ts, err := storeutil.QueryScalarListNamed[string](ctx, db,
		`SELECT ticker FROM task_board WHERE ticker IS NOT NULL`, map[string]any{})
	if err != nil {
		return nil, fmt.Errorf("failed to read board tickers: %w", err)
	}
	taken := make(map[string]bool, len(ts))
	for _, t := range ts {
		taken[strings.ToUpper(t)] = true
	}
	return taken, nil
}

// ensureBoardTickers gives every board without a ticker one derived from its name (custom boards
// after 0502, a board an older binary created). Normally a single COUNT that finds nothing.
func (s *Store) ensureBoardTickers(ctx context.Context) error {
	missing, err := storeutil.QueryCountNamed(ctx, s.DB,
		`SELECT COUNT(*) FROM task_board WHERE ticker IS NULL`, map[string]any{})
	if err != nil {
		return fmt.Errorf("failed to count boards without ticker: %w", err)
	}
	if missing == 0 {
		return nil
	}
	return s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		db := rep.DB()
		rows, err := storeutil.QueryListNamed[boardTickerRow](ctx, db,
			`SELECT id, name, ticker FROM task_board ORDER BY id FOR UPDATE`, map[string]any{})
		if err != nil {
			return fmt.Errorf("failed to lock boards for tickers: %w", err)
		}
		taken := make(map[string]bool, len(rows))
		for _, r := range rows {
			if r.Ticker.Valid {
				taken[strings.ToUpper(r.Ticker.String)] = true
			}
		}
		for _, r := range rows {
			if r.Ticker.Valid {
				continue
			}
			t := deriveBoardTicker(r.Name, taken)
			taken[t] = true
			if err := storeutil.ExecNamed(ctx, db,
				`UPDATE task_board SET ticker = :ticker, updated_at = updated_at WHERE id = :id`,
				map[string]any{"ticker": t, "id": r.Id}); err != nil {
				return fmt.Errorf("failed to set board %d ticker: %w", r.Id, err)
			}
		}
		return nil
	})
}

// boardTickerMap returns board id → ticker, deriving missing tickers first.
func (s *Store) boardTickerMap(ctx context.Context) (map[int]string, error) {
	if err := s.ensureBoardTickers(ctx); err != nil {
		return nil, err
	}
	if err := s.ensureTaskNumbers(ctx); err != nil {
		return nil, err
	}
	rows, err := storeutil.QueryListNamed[boardTickerRow](ctx, s.DB,
		`SELECT id, name, ticker FROM task_board`, map[string]any{})
	if err != nil {
		return nil, fmt.Errorf("failed to read board tickers: %w", err)
	}
	out := make(map[int]string, len(rows))
	for _, r := range rows {
		out[r.Id] = r.Ticker.String
	}
	return out, nil
}

// fillTaskTickers sets Task.Ticker for every task from the board map.
func fillTaskTickers(tasks []entity.Task, tickers map[int]string) {
	for i := range tasks {
		tasks[i].Ticker = FormatTaskTicker(tickers[tasks[i].BoardId], tasks[i].BoardNumber)
	}
}

// SetTaskBoardTicker changes a board's ticker (already normalized). sql.ErrNoRows when the board is
// missing; a ticker taken by another board is a unique violation (uniq_task_board_ticker). Task
// numbers do not change: every task of the board is shown under the new ticker.
func (s *Store) SetTaskBoardTicker(ctx context.Context, id int, ticker string) error {
	err := s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		n, err := storeutil.QueryCountNamed(ctx, rep.DB(),
			`SELECT COUNT(*) FROM task_board WHERE id = :id`, map[string]any{"id": id})
		if err != nil {
			return fmt.Errorf("failed to check task board existence: %w", err)
		}
		if n == 0 {
			return sql.ErrNoRows
		}
		old, err := storeutil.QueryScalarListNamed[sql.NullString](ctx, rep.DB(),
			`SELECT ticker FROM task_board WHERE id = :id FOR UPDATE`, map[string]any{"id": id})
		if err != nil {
			return fmt.Errorf("failed to read task board ticker: %w", err)
		}
		if err := storeutil.ExecNamed(ctx, rep.DB(),
			`UPDATE task_board SET ticker = :ticker WHERE id = :id`, map[string]any{"ticker": ticker, "id": id}); err != nil {
			return err
		}
		// The old key keeps opening this board's tasks (links copied before the rename).
		if len(old) == 1 && old[0].Valid && old[0].String != "" && !strings.EqualFold(old[0].String, ticker) {
			return storeutil.ExecNamed(ctx, rep.DB(), `
				INSERT INTO task_board_ticker_alias (ticker, board_id) VALUES (:ticker, :id)
				ON DUPLICATE KEY UPDATE board_id = VALUES(board_id)`,
				map[string]any{"ticker": strings.ToUpper(old[0].String), "id": id})
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("can't set task board ticker: %w", err)
	}
	return nil
}

// allocTaskNumber takes the next number of a board. The UPDATE row-locks the board until commit,
// so two transactions numbering the same board serialize. GREATEST with the board's current
// maximum keeps the counter ahead of numbers an older binary carried in with a cross-board move.
func allocTaskNumber(ctx context.Context, db dependency.DB, boardID int) (int, error) {
	if err := storeutil.ExecNamed(ctx, db, `
		UPDATE task_board
		SET next_task_number = GREATEST(next_task_number,
				(SELECT COALESCE(MAX(t.board_number), 0) + 1 FROM task t WHERE t.board_id = :id)) + 1,
			updated_at = updated_at
		WHERE id = :id`, map[string]any{"id": boardID}); err != nil {
		return 0, fmt.Errorf("failed to bump board %d task number: %w", boardID, err)
	}
	n, err := storeutil.QueryCountNamed(ctx, db,
		`SELECT next_task_number - 1 FROM task_board WHERE id = :id`, map[string]any{"id": boardID})
	if errors.Is(err, sql.ErrNoRows) {
		return 0, entity.ErrTaskBoardNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("failed to read board %d task number: %w", boardID, err)
	}
	return n, nil
}

// renumberTask gives one task the next number of boardID.
func renumberTask(ctx context.Context, db dependency.DB, taskID, boardID int) error {
	// Its old number (from the board it left) must not count toward boardID's highest number.
	if err := storeutil.ExecNamed(ctx, db,
		`UPDATE task SET board_number = NULL, updated_at = updated_at WHERE id = :id`,
		map[string]any{"id": taskID}); err != nil {
		return fmt.Errorf("failed to clear task %d number: %w", taskID, err)
	}
	n, err := allocTaskNumber(ctx, db, boardID)
	if err != nil {
		return err
	}
	if err := storeutil.ExecNamed(ctx, db,
		`UPDATE task SET board_number = :n, updated_at = updated_at WHERE id = :id`,
		map[string]any{"n": n, "id": taskID}); err != nil {
		return fmt.Errorf("failed to number task %d: %w", taskID, err)
	}
	return nil
}

// numberUnnumbered heals what an older binary (deploy overlap, rollback) leaves on a board: tasks
// inserted without a number, and tasks it moved in keeping their old board's number when that
// number is already taken here (the lowest id keeps it). Oldest first; normally finds nothing.
func numberUnnumbered(ctx context.Context, db dependency.DB, boardID int) error {
	ids, err := storeutil.QueryScalarListNamed[int](ctx, db, `
		SELECT t.id FROM task t
		WHERE t.board_id = :id
			AND (t.board_number IS NULL OR EXISTS (
				SELECT 1 FROM task o
				WHERE o.board_id = t.board_id AND o.board_number = t.board_number AND o.id < t.id))
		ORDER BY t.created_at, t.id`, map[string]any{"id": boardID})
	if err != nil {
		return fmt.Errorf("failed to read unnumbered tasks: %w", err)
	}
	for _, id := range ids {
		if err := renumberTask(ctx, db, id, boardID); err != nil {
			return err
		}
	}
	return nil
}

// ensureTaskNumbers numbers the tasks an older binary inserted without a number (deploy overlap,
// rollback) on every board that has one, so a read never shows a task without its ticker. Normally a
// single COUNT that finds nothing.
func (s *Store) ensureTaskNumbers(ctx context.Context) error {
	boards, err := storeutil.QueryScalarListNamed[int](ctx, s.DB,
		`SELECT DISTINCT board_id FROM task WHERE board_number IS NULL ORDER BY board_id`, map[string]any{})
	if err != nil {
		return fmt.Errorf("failed to find unnumbered tasks: %w", err)
	}
	if len(boards) == 0 {
		return nil
	}
	return s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		for _, boardID := range boards {
			if err := numberUnnumbered(ctx, rep.DB(), boardID); err != nil {
				return err
			}
		}
		return nil
	})
}

// GetTaskIdByTicker finds the task a ticker names ("LEK-67", any case): the board whose current key
// it is, else the board that had that key before a rename. sql.ErrNoRows when the ticker is
// malformed or names no task.
func (s *Store) GetTaskIdByTicker(ctx context.Context, ref string) (int, error) {
	ticker, number, ok := parseTickerQuery(ref)
	if !ok {
		return 0, sql.ErrNoRows
	}
	// Numbers and keys a pre-ticker row may still miss are filled on read, as everywhere else.
	if _, err := s.boardTickerMap(ctx); err != nil {
		return 0, err
	}
	ids, err := storeutil.QueryScalarListNamed[int](ctx, s.DB, `
		SELECT t.id FROM task t
		WHERE t.board_number = :number
		  AND t.board_id = COALESCE(
		    (SELECT b.id FROM task_board b WHERE b.ticker = :ticker),
		    (SELECT a.board_id FROM task_board_ticker_alias a WHERE a.ticker = :ticker))
		ORDER BY t.id LIMIT 1`,
		map[string]any{"ticker": ticker, "number": number})
	if err != nil {
		return 0, fmt.Errorf("can't find task by ticker: %w", err)
	}
	if len(ids) == 0 {
		return 0, sql.ErrNoRows
	}
	return ids[0], nil
}
