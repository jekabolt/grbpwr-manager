// Package taskog serves link previews of task links (/tasks/LEK-67) to messengers: the og tags a
// robot reads (Telegram, Slack, iMessage, WhatsApp) and the 1200×630 card picture they show.
//
// The admin is a static SPA, so its own index.html has no per-task tags. The web app routes /tasks/*
// through a small function that fetches GET /api/og/task/{team}/{ref}/meta from here and puts the
// returned tags into index.html; people still get the SPA, robots get the tags.
//
// What leaves the team is deliberately small: ticker, title, board name, column and deadline. Anyone
// holding the link sees them without signing in (the owner accepted that, 18.12). A ref that names no
// task, a team that does not exist or is gone, and any lookup failure all answer the same generic
// lekalo preview, so a probe cannot tell them apart.
package taskog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"html"
	"image/color"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/middleware"
	"github.com/jekabolt/grbpwr-manager/internal/ratelimit"
)

// Lookup returns the preview of the task ref names in team slug. ok=false when there is no such
// team or task; err only for a real failure (it is logged and answered as "no task").
type Lookup func(ctx context.Context, slug, ref string) (p entity.TaskPreview, ok bool, err error)

// Config: BaseDomain is the teams' parent domain ("beta.lekalo.studio": a team lives at
// <slug>.<BaseDomain>); APIBase is the public origin of this API ("https://api.beta.lekalo.studio"),
// which the og:image URL points at.
type Config struct {
	BaseDomain string
	APIBase    string
}

const (
	siteName       = "lekalo"
	prefix         = "/api/og/"
	cacheMax       = 512
	cacheTTL       = time.Hour
	lookupTimeout  = 3 * time.Second
	perIPPerMinute = 600
)

var (
	slugRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	refRe  = regexp.MustCompile(`^[A-Za-z0-9]{1,8}-[0-9]{1,9}$|^[0-9]{1,9}$`)
)

// Service answers /api/og/*.
type Service struct {
	c      Config
	lookup Lookup
	now    func() time.Time
	ipLim  *ratelimit.Limiter

	mu    sync.Mutex
	cache map[string]cached // card hash → png
}

type cached struct {
	png []byte
	at  time.Time
}

// New builds the service. lookup must be non-nil.
func New(c Config, lookup Lookup) *Service {
	c.APIBase = strings.TrimRight(c.APIBase, "/")
	return &Service{
		c:      c,
		lookup: lookup,
		now:    time.Now,
		ipLim:  ratelimit.NewLimiter(time.Minute, perIPPerMinute),
		cache:  map[string]cached{},
	}
}

// Stop releases the rate limiter's janitor.
func (s *Service) Stop() { s.ipLim.Stop() }

// Handler serves GET/HEAD:
//
//	/api/og/task/{slug}/{ref}/meta      the og tags (an HTML fragment for <head>)
//	/api/og/task/{slug}/{ref}/card.png  the task card
//	/api/og/card.png                    the generic lekalo card
func (s *Service) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !s.ipLim.Allow(middleware.GetClientIP(r.Context())) {
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		rest := strings.TrimPrefix(r.URL.Path, prefix)
		if rest == "card.png" {
			s.servePNG(w, r, card{Generic: true}, "public, max-age=86400")
			return
		}
		parts := strings.Split(rest, "/")
		if len(parts) != 4 || parts[0] != "task" || (parts[3] != "meta" && parts[3] != "card.png") {
			http.NotFound(w, r)
			return
		}
		slug, ref := strings.ToLower(parts[1]), parts[2]
		c, ok := s.resolve(r.Context(), slug, ref)
		switch parts[3] {
		case "meta":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "public, max-age=60")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			body := s.meta(slug, c, ok)
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(body))
			}
		default:
			s.servePNG(w, r, c, "public, max-age=300")
		}
	})
}

// resolve looks the task up and turns it into a card; ok=false = generic.
func (s *Service) resolve(ctx context.Context, slug, ref string) (card, bool) {
	if !slugRe.MatchString(slug) || !refRe.MatchString(ref) {
		return card{Generic: true}, false
	}
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	p, ok, err := s.lookup(ctx, slug, ref)
	if err != nil {
		slog.Default().WarnContext(ctx, "taskog: lookup failed; answering the generic preview",
			slog.String("slug", slug), slog.String("err", err.Error()))
		return card{Generic: true}, false
	}
	if !ok {
		return card{Generic: true}, false
	}
	return s.cardOf(p), true
}

var statusLabel = map[entity.TaskStatus]struct {
	label string
	col   color.RGBA
}{
	entity.TaskStatusBacklog:    {"backlog", colLabel},
	entity.TaskStatusTodo:       {"todo", colInk},
	entity.TaskStatusInProgress: {"in progress", colBlue},
	entity.TaskStatusReview:     {"review", colPurp},
	entity.TaskStatusDone:       {"done", colGreen},
}

func (s *Service) cardOf(p entity.TaskPreview) card {
	c := card{Ticker: p.Ticker, Title: strings.TrimSpace(p.Title), Board: strings.ToLower(strings.TrimSpace(p.BoardName))}
	if st, ok := statusLabel[p.Status]; ok {
		c.Status, c.StatusColor = st.label, st.col
	}
	if p.DueDate.Valid {
		now := s.now().UTC()
		due := p.DueDate.Time.UTC()
		c.Due = strings.ToLower(due.Format("Jan 2"))
		if due.Year() != now.Year() {
			c.Due += " " + due.Format("2006")
		}
		today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
		dueDay := time.Date(due.Year(), due.Month(), due.Day(), 0, 0, 0, 0, time.UTC)
		c.Overdue = p.Status != entity.TaskStatusDone && dueDay.Before(today)
	}
	if c.Overdue {
		c.StatusColor = colRed
	}
	return c
}

func (c card) title() string {
	if c.Generic {
		return siteName
	}
	if c.Ticker == "" {
		return c.Title
	}
	return c.Ticker + " · " + c.Title
}

func (c card) description() string {
	if c.Generic {
		return ""
	}
	var parts []string
	for _, p := range []string{c.Board, c.Status} {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if c.Due != "" {
		parts = append(parts, "due "+c.Due)
	}
	return strings.Join(parts, " · ")
}

// hash identifies the drawn picture: the image URL carries it, so a messenger that caches by URL
// fetches a new card once anything on it changes.
func (c card) hash() string {
	h := sha256.Sum256([]byte(strings.Join([]string{
		c.Ticker, c.Title, c.Board, c.Status, c.Due,
		hex.EncodeToString([]byte{c.StatusColor.R, c.StatusColor.G, c.StatusColor.B}),
	}, "\x00")))
	return hex.EncodeToString(h[:6])
}

func (s *Service) meta(slug string, c card, ok bool) string {
	img := s.c.APIBase + prefix + "card.png"
	pageURL := ""
	if ok {
		// The image and page are addressed by the ticker only, never by the record id: an unnumbered
		// task (a pre-ticker row) keeps the generic picture and no og:url.
		if ref := c.Ticker; ref != "" {
			img = s.c.APIBase + prefix + "task/" + url.PathEscape(slug) + "/" + url.PathEscape(ref) + "/card.png?v=" + c.hash()
			if s.c.BaseDomain != "" {
				pageURL = "https://" + slug + "." + s.c.BaseDomain + "/tasks/" + url.PathEscape(ref)
			}
		}
	}
	var b strings.Builder
	tag := func(attr, key, val string) {
		b.WriteString(`<meta ` + attr + `="` + key + `" content="` + html.EscapeString(val) + `">` + "\n")
	}
	tag("property", "og:site_name", siteName)
	tag("property", "og:type", "website")
	tag("property", "og:title", c.title())
	if d := c.description(); d != "" {
		tag("property", "og:description", d)
		tag("name", "description", d)
	}
	if pageURL != "" {
		tag("property", "og:url", pageURL)
	}
	tag("property", "og:image", img)
	tag("property", "og:image:type", "image/png")
	tag("property", "og:image:width", "1200")
	tag("property", "og:image:height", "630")
	tag("name", "twitter:card", "summary_large_image")
	tag("name", "twitter:title", c.title())
	if d := c.description(); d != "" {
		tag("name", "twitter:description", d)
	}
	tag("name", "twitter:image", img)
	return b.String()
}

func (s *Service) servePNG(w http.ResponseWriter, r *http.Request, c card, cacheControl string) {
	key := "generic"
	if !c.Generic {
		key = c.hash()
	}
	png, err := s.png(key, c)
	if err != nil {
		slog.Default().ErrorContext(r.Context(), "taskog: render failed", slog.String("err", err.Error()))
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "render failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", cacheControl)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method == http.MethodGet {
		_, _ = w.Write(png)
	}
}

func (s *Service) png(key string, c card) ([]byte, error) {
	now := s.now()
	s.mu.Lock()
	if e, ok := s.cache[key]; ok && now.Sub(e.at) < cacheTTL {
		s.mu.Unlock()
		return e.png, nil
	}
	s.mu.Unlock()
	b, err := render(c)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	if len(s.cache) >= cacheMax {
		for k, e := range s.cache {
			if now.Sub(e.at) >= cacheTTL || len(s.cache) >= cacheMax {
				delete(s.cache, k)
			}
		}
	}
	s.cache[key] = cached{png: b, at: now}
	s.mu.Unlock()
	return b, nil
}
