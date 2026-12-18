package taskog

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/stretchr/testify/require"
)

var testNow = time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

func dueOn(y int, m time.Month, d int) sql.NullTime {
	return sql.NullTime{Time: time.Date(y, m, d, 0, 0, 0, 0, time.UTC), Valid: true}
}

var tasks = map[string]entity.TaskPreview{
	"grbpwr/GRB-42": {Ticker: "GRB-42", Title: "lining pattern for coat 4807", BoardName: "design",
		Status: entity.TaskStatusInProgress, DueDate: dueOn(2026, 12, 22)},
	"grbpwr/GRB-37": {Ticker: "GRB-37", Title: "grade sizes xs–xl for trench, check sleeve cap ease",
		BoardName: "pattern", Status: entity.TaskStatusTodo, DueDate: dueOn(2026, 12, 15)},
	"grbpwr/LEK-7": {Ticker: "LEK-7", Title: `лекало: "превью" <ссылок> & карточка задачи для телеграма, слака и аймесседжа — длинное название`,
		BoardName: "Лекало фичи", Status: entity.TaskStatusReview},
	"grbpwr/DES-1": {Ticker: "DES-1", Title: "done late", BoardName: "design",
		Status: entity.TaskStatusDone, DueDate: dueOn(2027, 1, 3)},
}

func newTestService(t *testing.T) *Service {
	t.Helper()
	s := New(Config{BaseDomain: "beta.lekalo.studio", APIBase: "https://api.beta.lekalo.studio/"},
		func(_ context.Context, slug, ref string) (entity.TaskPreview, bool, error) {
			if slug == "broken" {
				return entity.TaskPreview{}, false, errors.New("db down")
			}
			p, ok := tasks[slug+"/"+strings.ToUpper(ref)]
			return p, ok, nil
		})
	s.now = func() time.Time { return testNow }
	t.Cleanup(s.Stop)
	return s
}

func get(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func TestMetaForTask(t *testing.T) {
	h := newTestService(t).Handler()
	rec := get(t, h, "/api/og/task/grbpwr/GRB-42/meta")
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "text/html; charset=utf-8", rec.Header().Get("Content-Type"))
	body := rec.Body.String()
	require.Contains(t, body, `<meta property="og:site_name" content="lekalo">`)
	require.Contains(t, body, `<meta property="og:title" content="GRB-42 · lining pattern for coat 4807">`)
	require.Contains(t, body, `<meta property="og:description" content="design · in progress · due dec 22">`)
	require.Contains(t, body, `<meta property="og:url" content="https://grbpwr.beta.lekalo.studio/tasks/GRB-42">`)
	require.Contains(t, body, `<meta property="og:image" content="https://api.beta.lekalo.studio/api/og/task/grbpwr/GRB-42/card.png?v=`)
	require.Contains(t, body, `<meta name="twitter:card" content="summary_large_image">`)
}

func TestMetaEscapesAndNoDue(t *testing.T) {
	body := get(t, newTestService(t).Handler(), "/api/og/task/grbpwr/lek-7/meta").Body.String()
	require.NotContains(t, body, `<ссылок>`)
	require.Contains(t, body, `&lt;ссылок&gt; &amp; карточка`)
	require.Contains(t, body, `&#34;превью&#34;`)
	require.Contains(t, body, `content="лекало фичи · review">`)
	require.NotContains(t, body, "due")
}

func TestMetaOtherYearAndOverdue(t *testing.T) {
	s := newTestService(t)
	body := get(t, s.Handler(), "/api/og/task/grbpwr/DES-1/meta").Body.String()
	require.Contains(t, body, "design · done · due jan 3 2027")

	c, ok := s.resolve(context.Background(), "grbpwr", "GRB-37")
	require.True(t, ok)
	require.True(t, c.Overdue)
	require.Equal(t, colRed, c.StatusColor)

	c, _ = s.resolve(context.Background(), "grbpwr", "GRB-42")
	require.False(t, c.Overdue)
}

func TestMetaGenericForAnythingElse(t *testing.T) {
	h := newTestService(t).Handler()
	for _, path := range []string{
		"/api/og/task/grbpwr/GRB-999/meta",   // no such task
		"/api/og/task/other/GRB-42/meta",     // another team
		"/api/og/task/broken/GRB-42/meta",    // lookup failure
		"/api/og/task/grbpwr/not_a_ref/meta", // malformed ref
		"/api/og/task/BAD..slug/GRB-42/meta",
	} {
		rec := get(t, h, path)
		require.Equal(t, http.StatusOK, rec.Code, path)
		body := rec.Body.String()
		require.Contains(t, body, `<meta property="og:title" content="lekalo">`, path)
		require.Contains(t, body, `<meta property="og:image" content="https://api.beta.lekalo.studio/api/og/card.png">`, path)
		require.NotContains(t, body, "og:description", path)
		require.NotContains(t, body, "og:url", path)
		require.NotContains(t, body, "GRB-42", path)
	}
}

func TestRoutesAndMethods(t *testing.T) {
	h := newTestService(t).Handler()
	require.Equal(t, http.StatusNotFound, get(t, h, "/api/og/task/grbpwr/GRB-42").Code)
	require.Equal(t, http.StatusNotFound, get(t, h, "/api/og/task/grbpwr/GRB-42/other").Code)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/og/card.png", nil))
	require.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, "/api/og/task/grbpwr/GRB-42/card.png", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "image/png", rec.Header().Get("Content-Type"))
	require.Zero(t, rec.Body.Len())
}

// TestCards renders every card and checks it is a 1200×630 PNG. With OG_CARD_DIR set it also writes
// the pictures there, to look at them.
func TestCards(t *testing.T) {
	h := newTestService(t).Handler()
	paths := map[string]string{
		"generic": "/api/og/card.png",
		"missing": "/api/og/task/grbpwr/NOPE-1/card.png",
	}
	for k := range tasks {
		paths[strings.Split(k, "/")[1]] = "/api/og/task/" + k + "/card.png"
	}
	dir := os.Getenv("OG_CARD_DIR")
	for name, path := range paths {
		rec := get(t, h, path)
		require.Equal(t, http.StatusOK, rec.Code, name)
		require.Equal(t, "image/png", rec.Header().Get("Content-Type"), name)
		img, err := png.Decode(bytes.NewReader(rec.Body.Bytes()))
		require.NoError(t, err, name)
		require.Equal(t, 1200, img.Bounds().Dx(), name)
		require.Equal(t, 630, img.Bounds().Dy(), name)
		require.Less(t, rec.Body.Len(), 300_000, name)
		if dir != "" {
			require.NoError(t, os.WriteFile(filepath.Join(dir, name+".png"), rec.Body.Bytes(), 0o644))
		}
	}
	// Second fetch comes from the cache, byte for byte.
	a := get(t, h, "/api/og/task/grbpwr/GRB-42/card.png").Body.Bytes()
	b := get(t, h, "/api/og/task/grbpwr/GRB-42/card.png").Body.Bytes()
	require.Equal(t, a, b)
}

func TestWrap(t *testing.T) {
	require.NoError(t, loadFonts())
	f, err := newFace(regularFont, 76)
	require.NoError(t, err)
	defer f.Close()
	lines := wrap(f, "short", textWidth, maxLines)
	require.Equal(t, []string{"short"}, lines)

	long := strings.Repeat("word ", 60)
	lines = wrap(f, long, textWidth, maxLines)
	require.Len(t, lines, maxLines)
	require.True(t, strings.HasSuffix(lines[2], "…"))
	for _, l := range lines {
		require.LessOrEqual(t, width(f, l), textWidth, l)
	}

	huge := strings.Repeat("ж", 200)
	lines = wrap(f, huge, textWidth, maxLines)
	require.Len(t, lines, maxLines)
	require.True(t, strings.HasSuffix(lines[2], "…"))
	for _, l := range lines {
		require.LessOrEqual(t, width(f, l), textWidth, l)
	}
}
