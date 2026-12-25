package platformmail

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/openapi/gen/resend"
)

// lookupSender sends like idSender and answers the delivery lookup from a table.
type lookupSender struct {
	idSender
	state map[string]LetterState // provider id → the provider's answer
	errs  map[string]error       // provider id → the lookup's error
	fail  error                  // every lookup fails with this
	asked []string               // provider ids asked about, in order
	onAsk func()                 // runs while the provider is being asked
}

func (f *lookupSender) LastEvent(_ context.Context, id string) (LetterState, error) {
	f.asked = append(f.asked, id)
	if f.onAsk != nil {
		f.onAsk()
	}
	if f.fail != nil {
		return LetterState{}, f.fail
	}
	if err := f.errs[id]; err != nil {
		return LetterState{}, err
	}
	return f.state[id], nil
}

// lookupRig is one outbox with a worker on a hand-moved clock.
type lookupRig struct {
	t   *testing.T
	st  *platformstore.Store
	w   *Worker
	fs  *lookupSender
	now time.Time
}

func newLookupRig(t *testing.T, st *platformstore.Store) *lookupRig {
	t.Helper()
	for _, q := range []string{`DELETE FROM platform_email`, `DELETE FROM platform_mail_suppression`} {
		if _, err := st.DB().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	r := &lookupRig{t: t, st: st, fs: &lookupSender{state: map[string]LetterState{}, errs: map[string]error{}},
		now: time.Now().UTC().Truncate(time.Second)}
	w, err := New(st.DB(), r.fs, Config{Enabled: true, From: "lekalo <no-reply@lekalo.studio>", BaseDomain: "beta.lekalo.studio"})
	if err != nil {
		t.Fatal(err)
	}
	w.SetClock(func() time.Time { return r.now })
	w.lookup.since = r.now.Add(-lookupWarmup) // long started
	r.w = w
	return r
}

// worker is another instance of the service on the same outbox and clock, with its own memory.
func (r *lookupRig) worker() *Worker {
	r.t.Helper()
	w, err := New(r.st.DB(), r.fs, Config{Enabled: true, From: "lekalo <no-reply@lekalo.studio>", BaseDomain: "beta.lekalo.studio"})
	if err != nil {
		r.t.Fatal(err)
	}
	w.SetClock(func() time.Time { return r.now })
	w.lookup.since = r.now.Add(-lookupWarmup)
	return w
}

// dueAt is the letter's lookup_at: when it is asked about next, not valid when it never is.
func (r *lookupRig) dueAt(to string) sql.NullTime {
	r.t.Helper()
	var at sql.NullTime
	if err := r.st.DB().Get(&at, `SELECT lookup_at FROM platform_email WHERE to_email = ? ORDER BY id DESC LIMIT 1`, to); err != nil {
		r.t.Fatal(err)
	}
	return at
}

func (r *lookupRig) step(to string) int {
	r.t.Helper()
	var n int
	if err := r.st.DB().Get(&n, `SELECT lookup_n FROM platform_email WHERE to_email = ? ORDER BY id DESC LIMIT 1`, to); err != nil {
		r.t.Fatal(err)
	}
	return n
}

// send enqueues one letter, lets the worker send it now and returns the provider's id of it.
func (r *lookupRig) send(to, tpl string) string {
	r.t.Helper()
	l := platformstore.Letter{To: to, Template: tpl, TeamName: "Atelier", Link: "https://beta.lekalo.studio/join#token=LOOKUP-SECRET"}
	if tpl == "verify" {
		l.Code, l.Slug = "482913", "atelier"
	}
	if err := r.st.EnqueueLetter(context.Background(), l); err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.w.Tick(context.Background()); err != nil {
		r.t.Fatal(err)
	}
	d := deliveryOf(r.t, r.st, to, tpl)
	if d.Status != "sent" || d.Provider.String == "" {
		r.t.Fatalf("%s to %s: status %q, provider id %q", tpl, to, d.Status, d.Provider.String)
	}
	return d.Provider.String
}

// at moves the clock to age after the rig's start and runs the lookup n times.
func (r *lookupRig) at(start time.Time, age time.Duration, n int) (changed int, err error) {
	r.t.Helper()
	r.now = start.Add(age)
	for range n {
		c, e := r.w.lookupOne(context.Background())
		if c {
			changed++
		}
		if e != nil {
			err = e
		}
	}
	return changed, err
}

func (r *lookupRig) delivery(to string) string {
	r.t.Helper()
	return deliveryOf(r.t, r.st, to, "invite").Delivery.String
}

func TestDeliveryLookup(t *testing.T) {
	st := openOutbox(t)

	t.Run("asks late, a few times, and records what the provider says", func(t *testing.T) {
		r := newLookupRig(t, st)
		start := r.now
		const to = "late@x.test"
		id := r.send(to, "invite")
		r.fs.state[id] = LetterState{LastEvent: "sent", To: []string{to}}
		for _, step := range []struct {
			age   time.Duration
			asked int
		}{{time.Minute, 0}, {4 * time.Minute, 1}, {5 * time.Minute, 1}, {10 * time.Minute, 1}, {16 * time.Minute, 2}, {40 * time.Minute, 2}} {
			if c, err := r.at(start, step.age, 2); err != nil || c != 0 || len(r.fs.asked) != step.asked {
				t.Fatalf("at %s: asked %d times (want %d), changed %d, err %v", step.age, len(r.fs.asked), step.asked, c, err)
			}
		}
		if d := r.delivery(to); d != "" {
			t.Fatalf("delivery while the provider says sent = %q", d)
		}
		r.fs.state[id] = LetterState{LastEvent: "bounced", To: []string{to}}
		if c, err := r.at(start, 61*time.Minute, 2); err != nil || c != 1 || len(r.fs.asked) != 3 {
			t.Fatalf("bounce: asked %d, changed %d, err %v", len(r.fs.asked), c, err)
		}
		// A bounce of an unknown kind marks the letter and leaves the address off the list.
		if d, s := r.delivery(to), suppressionOf(t, st, to); d != DeliveryUndelivered || s != "" {
			t.Fatalf("after the bounce: delivery %q, suppression %q", d, s)
		}
		if _, err := r.at(start, 7*time.Hour, 3); err != nil || len(r.fs.asked) != 3 {
			t.Fatalf("a letter with an outcome was asked about again: %d (%v)", len(r.fs.asked), err)
		}
	})

	t.Run("a letter is asked about a bounded number of times", func(t *testing.T) {
		r := newLookupRig(t, st)
		start := r.now
		id := r.send("limbo@x.test", "invite")
		r.fs.state[id] = LetterState{LastEvent: "sent"}
		for age := time.Minute; age <= 26*time.Hour; age += time.Minute {
			if _, err := r.at(start, age, 1); err != nil {
				t.Fatal(err)
			}
		}
		if len(r.fs.asked) != len(lookupAges) {
			t.Fatalf("asked %d times over a day, want %d", len(r.fs.asked), len(lookupAges))
		}
		if d := r.delivery("limbo@x.test"); d != "" {
			t.Fatalf("delivery = %q", d)
		}
	})

	t.Run("every provider state", func(t *testing.T) {
		r := newLookupRig(t, st)
		start := r.now
		cases := []struct{ last, delivery, suppressed string }{
			{"delivered", DeliveryDelivered, ""},
			{"opened", DeliveryDelivered, ""},
			{"clicked", DeliveryDelivered, ""},
			{"delivery_delayed", DeliveryDelayed, ""},
			{"bounced", DeliveryUndelivered, ""},
			{"suppressed", DeliveryBounced, ReasonBounce},
			{"complained", DeliveryComplained, ReasonComplaint},
			{"failed", DeliveryFailed, ""},
			{"sent", "", ""},
			{"queued", "", ""},
			{"scheduled", "", ""},
			{"", "", ""},
			{"something_new", "", ""},
		}
		for i, c := range cases {
			to := "state" + string(rune('a'+i)) + "@x.test"
			r.fs.state[r.send(to, "invite")] = LetterState{LastEvent: c.last, To: []string{strings.ToUpper(to)}}
		}
		if _, err := r.at(start, 4*time.Minute, len(cases)+2); err != nil {
			t.Fatal(err)
		}
		if len(r.fs.asked) != len(cases) {
			t.Fatalf("asked %d, want %d", len(r.fs.asked), len(cases))
		}
		for i, c := range cases {
			to := "state" + string(rune('a'+i)) + "@x.test"
			if d, s := r.delivery(to), suppressionOf(t, st, to); d != c.delivery || s != c.suppressed {
				t.Errorf("%q: delivery %q (want %q), suppression %q (want %q)", c.last, d, c.delivery, s, c.suppressed)
			}
		}
	})

	t.Run("only an invite that is sent, fresh and without an outcome", func(t *testing.T) {
		r := newLookupRig(t, st)
		start := r.now
		r.send("signup@x.test", "verify")
		r.send("noid@x.test", "invite")
		r.send("old@x.test", "invite")
		r.send("soft@x.test", "invite")
		r.send("hard@x.test", "invite")
		r.send("asked@x.test", "invite")
		r.send("done@x.test", "invite")
		r.send("failed@x.test", "invite")
		for _, q := range []string{
			`UPDATE platform_email SET provider_id = NULL WHERE to_email = 'noid@x.test'`,
			`UPDATE platform_email SET sent_at = sent_at - INTERVAL 25 HOUR WHERE to_email = 'old@x.test'`,
			`UPDATE platform_email SET delivery = 'soft_bounce' WHERE to_email = 'soft@x.test'`,
			`UPDATE platform_email SET delivery = 'bounced' WHERE to_email = 'hard@x.test'`,
			`UPDATE platform_email SET delivery = 'undelivered' WHERE to_email = 'asked@x.test'`,
			`UPDATE platform_email SET lookup_n = 5, lookup_at = NULL WHERE to_email = 'done@x.test'`,
			`UPDATE platform_email SET status = 'failed' WHERE to_email = 'failed@x.test'`,
		} {
			if _, err := st.DB().Exec(q); err != nil {
				t.Fatal(err)
			}
		}
		for _, age := range []time.Duration{4 * time.Minute, 20 * time.Minute, 2 * time.Hour, 23*time.Hour + time.Minute} {
			if c, err := r.at(start, age, 3); err != nil || c != 0 {
				t.Fatalf("at %s: changed %d, err %v", age, c, err)
			}
		}
		if len(r.fs.asked) != 0 {
			t.Fatalf("asked about %v", r.fs.asked)
		}
		// A letter whose lookup is over leaves the schedule (and its index) at the next reading.
		for _, to := range []string{"old@x.test", "soft@x.test", "hard@x.test", "asked@x.test", "failed@x.test", "signup@x.test"} {
			if at := r.dueAt(to); at.Valid {
				t.Errorf("%s still has lookup_at %s", to, at.Time)
			}
		}
	})

	t.Run("the send gives an invite its first question and nothing to any other letter", func(t *testing.T) {
		r := newLookupRig(t, st)
		start := r.now
		r.send("inv@x.test", "invite")
		r.send("ver@x.test", "verify")
		if at := r.dueAt("inv@x.test"); !at.Valid || !at.Time.Equal(start.Add(lookupAges[0])) {
			t.Fatalf("invite: lookup_at = %+v, want %s", at, start.Add(lookupAges[0]))
		}
		if at := r.dueAt("ver@x.test"); at.Valid {
			t.Fatalf("verify: lookup_at = %s", at.Time)
		}
		// A sender that cannot be asked: no schedule at all.
		r.w.sender = &r.fs.idSender
		r.send("plain@x.test", "invite")
		if at := r.dueAt("plain@x.test"); at.Valid {
			t.Fatalf("a sender without the lookup: lookup_at = %s", at.Time)
		}
	})

	t.Run("a process that has just started asks nothing for the warm-up", func(t *testing.T) {
		r := newLookupRig(t, st)
		start := r.now
		const to = "warm@x.test"
		id := r.send(to, "invite")
		r.fs.state[id] = LetterState{LastEvent: "delivered", To: []string{to}}
		r.w = r.worker()
		r.w.lookup.since = time.Time{} // its first tick is the one below, at 5 minutes
		for _, age := range []time.Duration{5 * time.Minute, 9 * time.Minute, 15*time.Minute - time.Second} {
			if c, err := r.at(start, age, 2); err != nil || c != 0 || len(r.fs.asked) != 0 {
				t.Fatalf("at %s inside the warm-up: changed %d, asked %d, err %v", age, c, len(r.fs.asked), err)
			}
		}
		if c, err := r.at(start, 5*time.Minute+lookupWarmup, 2); err != nil || c != 1 || r.delivery(to) != DeliveryDelivered {
			t.Fatalf("after the warm-up: changed %d, delivery %q, err %v", c, r.delivery(to), err)
		}
	})

	t.Run("letters sent without a schedule (an older build) are taken in, within the hour", func(t *testing.T) {
		r := newLookupRig(t, st)
		start := r.now
		old := r.send("oldbuild@x.test", "invite")
		waited := r.send("oldwaited@x.test", "invite")
		r.send("oldverify@x.test", "verify")
		r.send("olddone@x.test", "invite")
		r.send("oldout@x.test", "invite")
		r.send("oldgone@x.test", "invite")
		r.send("oldnoid@x.test", "invite")
		for _, q := range []string{
			`UPDATE platform_email SET lookup_at = NULL`,
			`UPDATE platform_email SET created_at = created_at - INTERVAL 6 DAY WHERE to_email = 'oldwaited@x.test'`,
			`UPDATE platform_email SET lookup_n = 5 WHERE to_email = 'olddone@x.test'`,
			`UPDATE platform_email SET delivery = 'delivered' WHERE to_email = 'oldout@x.test'`,
			`UPDATE platform_email SET sent_at = sent_at - INTERVAL 25 HOUR WHERE to_email = 'oldgone@x.test'`,
			`UPDATE platform_email SET provider_id = NULL WHERE to_email = 'oldnoid@x.test'`,
		} {
			if _, err := st.DB().Exec(q); err != nil {
				t.Fatal(err)
			}
		}
		r.fs.state[old] = LetterState{LastEvent: "bounced", To: []string{"oldbuild@x.test"}}
		r.fs.state[waited] = LetterState{LastEvent: "delivered", To: []string{"oldwaited@x.test"}}
		if c, err := r.at(start, 7*time.Hour, 6); err != nil || c != 2 || len(r.fs.asked) != 2 {
			t.Fatalf("taken in: changed %d, asked %v, err %v", c, r.fs.asked, err)
		}
		if a, b := r.delivery("oldbuild@x.test"), r.delivery("oldwaited@x.test"); a != DeliveryUndelivered || b != DeliveryDelivered {
			t.Fatalf("deliveries %q %q", a, b)
		}
		for _, to := range []string{"oldverify@x.test", "olddone@x.test", "oldout@x.test", "oldgone@x.test", "oldnoid@x.test"} {
			if at := r.dueAt(to); at.Valid {
				t.Errorf("%s was given lookup_at %s", to, at.Time)
			}
		}
		// A letter such a build sends later is found at the next hourly pass, not before.
		late := r.send("oldlate@x.test", "invite")
		if _, err := st.DB().Exec(`UPDATE platform_email SET lookup_at = NULL WHERE to_email = 'oldlate@x.test'`); err != nil {
			t.Fatal(err)
		}
		r.fs.state[late] = LetterState{LastEvent: "delivered", To: []string{"oldlate@x.test"}}
		if c, err := r.at(start, 7*time.Hour+30*time.Minute, 2); err != nil || c != 0 || len(r.fs.asked) != 2 {
			t.Fatalf("before the hourly pass: changed %d, asked %d, err %v", c, len(r.fs.asked), err)
		}
		if c, err := r.at(start, 8*time.Hour+time.Minute, 2); err != nil || c != 1 || r.delivery("oldlate@x.test") != DeliveryDelivered {
			t.Fatalf("the hourly pass: changed %d, delivery %q, err %v", c, r.delivery("oldlate@x.test"), err)
		}
	})

	t.Run("a question the provider failed to answer is asked again, the last one too", func(t *testing.T) {
		r := newLookupRig(t, st)
		start := r.now
		const to = "last@x.test"
		id := r.send(to, "invite")
		r.fs.state[id] = LetterState{LastEvent: "sent", To: []string{to}}
		for _, age := range []time.Duration{4 * time.Minute, 16 * time.Minute, 61 * time.Minute, 6*time.Hour + time.Minute} {
			if _, err := r.at(start, age, 1); err != nil {
				t.Fatal(err)
			}
		}
		if r.step(to) != 4 || len(r.fs.asked) != 4 {
			t.Fatalf("before the last question: step %d, asked %d", r.step(to), len(r.fs.asked))
		}
		r.fs.fail = errors.New("provider answered 503")
		if _, err := r.at(start, 23*time.Hour+time.Minute, 1); err == nil || r.step(to) != 4 || len(r.fs.asked) != 5 {
			t.Fatalf("the failed last question: err %v, step %d, asked %d", err, r.step(to), len(r.fs.asked))
		}
		if at := r.dueAt(to); !at.Valid || !at.Time.Equal(start.Add(23*time.Hour+time.Minute+lookupLease)) {
			t.Fatalf("after the failure: lookup_at %+v", at)
		}
		// The process restarts: its pause is forgotten, the letter's lease is not.
		r.fs.fail = nil
		r.fs.state[id] = LetterState{LastEvent: "bounced", To: []string{to}}
		r.w = r.worker()
		if c, err := r.at(start, 23*time.Hour+2*time.Minute, 2); err != nil || c != 0 || len(r.fs.asked) != 5 {
			t.Fatalf("inside the lease: changed %d, asked %d, err %v", c, len(r.fs.asked), err)
		}
		if c, err := r.at(start, 23*time.Hour+4*time.Minute, 2); err != nil || c != 1 || r.delivery(to) != DeliveryUndelivered {
			t.Fatalf("after the lease: changed %d, delivery %q, err %v", c, r.delivery(to), err)
		}
		if at := r.dueAt(to); at.Valid {
			t.Fatalf("a letter with an outcome kept lookup_at %s", at.Time)
		}
	})

	t.Run("a letter first asked about past its last age gets its question, after a failure too", func(t *testing.T) {
		r := newLookupRig(t, st)
		start := r.now
		const to = "verylate@x.test"
		id := r.send(to, "invite")
		r.fs.state[id] = LetterState{LastEvent: "bounced", To: []string{to}}
		r.fs.fail = errors.New("provider answered 500")
		if _, err := r.at(start, 23*time.Hour+10*time.Minute, 1); err == nil || r.step(to) != 0 {
			t.Fatalf("the failed question: err %v, step %d", err, r.step(to))
		}
		r.fs.fail = nil
		if c, err := r.at(start, 23*time.Hour+10*time.Minute+lookupPause, 1); err != nil || c != 1 || r.delivery(to) != DeliveryUndelivered {
			t.Fatalf("after the pause: changed %d, delivery %q, err %v", c, r.delivery(to), err)
		}
	})

	t.Run("an instance that died while asking leaves the question to another, after its lease", func(t *testing.T) {
		r := newLookupRig(t, st)
		start := r.now
		const to = "leased@x.test"
		id := r.send(to, "invite")
		r.fs.state[id] = LetterState{LastEvent: "delivered", To: []string{to}}
		r.now = start.Add(4 * time.Minute)
		if err := r.w.readLookups(context.Background(), r.now); err != nil || len(r.w.lookup.queue) != 1 {
			t.Fatalf("queue = %d, %v", len(r.w.lookup.queue), err)
		}
		if mine, err := r.w.claimLookup(context.Background(), r.w.lookup.queue[0], r.now); err != nil || !mine {
			t.Fatalf("claim = %t, %v", mine, err)
		}
		r.w = r.worker() // the first is gone; nothing was asked, nothing counted
		if c, err := r.at(start, 5*time.Minute, 2); err != nil || c != 0 || len(r.fs.asked) != 0 {
			t.Fatalf("inside the lease: changed %d, asked %d, err %v", c, len(r.fs.asked), err)
		}
		if c, err := r.at(start, 4*time.Minute+lookupLease+time.Minute, 2); err != nil || c != 1 || r.step(to) != 1 {
			t.Fatalf("after the lease: changed %d, step %d, err %v", c, r.step(to), err)
		}
	})

	t.Run("a letter that waited in the queue for days before it was sent is asked about all the same", func(t *testing.T) {
		r := newLookupRig(t, st)
		start := r.now
		const to = "waited@x.test"
		id := r.send(to, "invite")
		if _, err := st.DB().Exec(`UPDATE platform_email SET created_at = created_at - INTERVAL 6 DAY WHERE to_email = ?`, to); err != nil {
			t.Fatal(err)
		}
		r.fs.state[id] = LetterState{LastEvent: "bounced", To: []string{to}}
		if c, err := r.at(start, 22*time.Hour, 1); err != nil || c != 1 || r.delivery(to) != DeliveryUndelivered {
			t.Fatalf("changed %d, delivery %q, err %v", c, r.delivery(to), err)
		}
	})

	t.Run("a letter first seen late skips the questions it is too old for", func(t *testing.T) {
		r := newLookupRig(t, st)
		start := r.now
		const to = "seenlate@x.test"
		id := r.send(to, "invite")
		r.fs.state[id] = LetterState{LastEvent: "sent", To: []string{to}}
		// Nobody looked for seven hours (the service was down, or the lookup is new).
		if _, err := r.at(start, 7*time.Hour, 1); err != nil || len(r.fs.asked) != 1 || r.step(to) != 4 {
			t.Fatalf("first: asked %d, step %d, err %v", len(r.fs.asked), r.step(to), err)
		}
		for age := 7*time.Hour + time.Minute; age < 23*time.Hour; age += 7 * time.Minute {
			if _, err := r.at(start, age, 1); err != nil || len(r.fs.asked) != 1 {
				t.Fatalf("at %s: asked %d, err %v", age, len(r.fs.asked), err)
			}
		}
		if _, err := r.at(start, 23*time.Hour+time.Minute, 1); err != nil || len(r.fs.asked) != 2 || r.step(to) != len(lookupAges) {
			t.Fatalf("last: asked %d, step %d, err %v", len(r.fs.asked), r.step(to), err)
		}
	})

	t.Run("two instances and a restart ask once per step between them", func(t *testing.T) {
		r := newLookupRig(t, st)
		start := r.now
		const to = "shared@x.test"
		id := r.send(to, "invite")
		r.fs.state[id] = LetterState{LastEvent: "sent", To: []string{to}}
		other := r.worker()
		for age := time.Minute; age <= 26*time.Hour; age += time.Minute {
			r.now = start.Add(age)
			if age == 2*time.Hour {
				other = r.worker() // restarted: its memory is gone
			}
			// Both read the same due letter before either asks.
			for _, w := range []*Worker{r.w, other} {
				w.lookup.queue, w.lookup.readAt = nil, time.Time{}
				if err := w.readLookups(context.Background(), r.now); err != nil {
					t.Fatal(err)
				}
			}
			for _, w := range []*Worker{r.w, other} {
				if _, err := w.lookupOne(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
		}
		if len(r.fs.asked) != len(lookupAges) {
			t.Fatalf("two instances asked %d times, want %d", len(r.fs.asked), len(lookupAges))
		}
	})

	t.Run("an event that came meanwhile stays", func(t *testing.T) {
		// While the provider is being asked.
		r := newLookupRig(t, st)
		start := r.now
		const to = "race@x.test"
		id := r.send(to, "invite")
		r.fs.state[id] = LetterState{LastEvent: "delivered", To: []string{to}}
		r.fs.onAsk = func() {
			if _, err := st.DB().Exec(`UPDATE platform_email SET delivery = 'soft_bounce' WHERE to_email = ?`, to); err != nil {
				t.Fatal(err)
			}
		}
		if c, err := r.at(start, 4*time.Minute, 1); err != nil || c != 0 || len(r.fs.asked) != 1 {
			t.Fatalf("changed %d, asked %d, err %v", c, len(r.fs.asked), err)
		}
		if d := r.delivery(to); d != DeliverySoftBounce {
			t.Fatalf("delivery = %q, the event's outcome was overwritten", d)
		}

		// Between the reading and the asking: the provider is not asked at all.
		r = newLookupRig(t, st)
		id = r.send(to, "invite")
		r.fs.state[id] = LetterState{LastEvent: "complained", To: []string{to}}
		r.now = r.now.Add(4 * time.Minute)
		if err := r.w.readLookups(context.Background(), r.w.clock()); err != nil || len(r.w.lookup.queue) != 1 {
			t.Fatalf("queue = %d, %v", len(r.w.lookup.queue), err)
		}
		if _, err := st.DB().Exec(`UPDATE platform_email SET delivery = 'delivered' WHERE to_email = ?`, to); err != nil {
			t.Fatal(err)
		}
		if c, err := r.w.lookupOne(context.Background()); err != nil || c || len(r.fs.asked) != 0 {
			t.Fatalf("changed %t, asked %d, err %v", c, len(r.fs.asked), err)
		}
		if d, sup := r.delivery(to), suppressionOf(t, st, to); d != DeliveryDelivered || sup != "" {
			t.Fatalf("delivery %q, suppression %q", d, sup)
		}
	})

	t.Run("an event replaces a looked-up bounce; a looked-up refusal or complaint stays", func(t *testing.T) {
		h, err := NewEventHandler(st.DB(), "whsec_"+strings.Repeat("A", 32))
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct {
			name, last, typ, bounce string
			delivery, suppressed    string
		}{
			{"delivered after all", "bounced", "email.delivered", "", DeliveryDelivered, ""},
			{"a soft bounce", "bounced", "email.bounced", "Transient", DeliverySoftBounce, ""},
			{"a permanent bounce", "bounced", "email.bounced", "Permanent", DeliveryBounced, ReasonBounce},
			{"a complaint", "bounced", "email.complained", "", DeliveryComplained, ReasonComplaint},
			{"delivered against a refusal", "suppressed", "email.delivered", "", DeliveryBounced, ReasonBounce},
			{"delivered against a complaint", "complained", "email.delivered", "", DeliveryComplained, ReasonComplaint},
		} {
			r := newLookupRig(t, st)
			start := r.now
			const to = "later@x.test"
			id := r.send(to, "invite")
			r.fs.state[id] = LetterState{LastEvent: c.last, To: []string{to}}
			if n, err := r.at(start, 4*time.Minute, 1); err != nil || n != 1 {
				t.Fatalf("%s: lookup changed %d, err %v", c.name, n, err)
			}
			var before time.Time
			if err := st.DB().Get(&before, `SELECT delivery_at FROM platform_email WHERE to_email = ?`, to); err != nil {
				t.Fatal(err)
			}
			if err := h.Apply(context.Background(), c.typ, id, []string{to}, c.bounce, start.Add(9*time.Minute)); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			if d, sup := r.delivery(to), suppressionOf(t, st, to); d != c.delivery || sup != c.suppressed {
				t.Errorf("%s: delivery %q (want %q), suppression %q (want %q)", c.name, d, c.delivery, sup, c.suppressed)
			}
			var after time.Time
			if err := st.DB().Get(&after, `SELECT delivery_at FROM platform_email WHERE to_email = ?`, to); err != nil {
				t.Fatal(err)
			}
			// The outcome that stays keeps its own time.
			if kept := c.last != "bounced"; kept != after.Equal(before) {
				t.Errorf("%s: delivery_at %s → %s", c.name, before, after)
			}
		}
	})

	t.Run("delayed is asked about again and ends in what follows", func(t *testing.T) {
		r := newLookupRig(t, st)
		start := r.now
		const to = "slow@x.test"
		id := r.send(to, "invite")
		r.fs.state[id] = LetterState{LastEvent: "delivery_delayed", To: []string{to}}
		if c, err := r.at(start, 4*time.Minute, 2); err != nil || c != 1 || r.delivery(to) != DeliveryDelayed {
			t.Fatalf("first: changed %d, delivery %q, err %v", c, r.delivery(to), err)
		}
		// Still delayed: asked, nothing written again.
		if c, err := r.at(start, 16*time.Minute, 2); err != nil || c != 0 || len(r.fs.asked) != 2 {
			t.Fatalf("second: changed %d, asked %d, err %v", c, len(r.fs.asked), err)
		}
		r.fs.state[id] = LetterState{LastEvent: "complained", To: []string{to}}
		if c, err := r.at(start, 61*time.Minute, 2); err != nil || c != 1 {
			t.Fatalf("third: changed %d, err %v", c, err)
		}
		if d, s := r.delivery(to), suppressionOf(t, st, to); d != DeliveryComplained || s != ReasonComplaint {
			t.Fatalf("delivery %q, suppression %q", d, s)
		}
	})

	t.Run("a key that cannot read letters turns the lookup off", func(t *testing.T) {
		r := newLookupRig(t, st)
		start := r.now
		r.send("one@x.test", "invite")
		r.send("two@x.test", "invite")
		r.fs.fail = ErrLookupDenied
		for _, age := range []time.Duration{4 * time.Minute, 20 * time.Minute, 2 * time.Hour, 7 * time.Hour} {
			if c, err := r.at(start, age, 3); err != nil || c != 0 {
				t.Fatalf("at %s: changed %d, err %v", age, c, err)
			}
		}
		if len(r.fs.asked) != 1 {
			t.Fatalf("asked %d times with a send-only key, want 1", len(r.fs.asked))
		}
	})

	t.Run("a provider failure pauses the lookup", func(t *testing.T) {
		r := newLookupRig(t, st)
		start := r.now
		const to = "retry@x.test"
		id := r.send(to, "invite")
		r.send("other@x.test", "invite")
		r.fs.state[id] = LetterState{LastEvent: "delivered", To: []string{to}}
		r.fs.fail = errors.New("provider answered 500")
		if _, err := r.at(start, 4*time.Minute, 1); err == nil || len(r.fs.asked) != 1 || r.step(to) != 0 {
			t.Fatalf("failure: err %v, asked %d, step %d", err, len(r.fs.asked), r.step(to))
		}
		for _, age := range []time.Duration{5 * time.Minute, 10 * time.Minute, 18 * time.Minute} {
			if _, err := r.at(start, age, 3); err != nil || len(r.fs.asked) != 1 {
				t.Fatalf("at %s inside the pause: asked %d, err %v", age, len(r.fs.asked), err)
			}
		}
		r.fs.fail = nil
		if c, err := r.at(start, 20*time.Minute, 3); err != nil || c != 1 || r.delivery(to) != DeliveryDelivered {
			t.Fatalf("after the pause: changed %d, delivery %q, err %v", c, r.delivery(to), err)
		}
	})

	t.Run("a letter the provider does not know, or of another address, is left alone", func(t *testing.T) {
		r := newLookupRig(t, st)
		start := r.now
		gone := r.send("gone@x.test", "invite")
		other := r.send("mine@x.test", "invite")
		nobody := r.send("nobody@x.test", "invite")
		r.fs.errs[gone] = ErrLookupUnknown
		r.fs.state[other] = LetterState{LastEvent: "bounced", To: []string{"somebody-else@x.test"}}
		r.fs.state[nobody] = LetterState{LastEvent: "complained"} // an answer that names no recipient
		for _, age := range []time.Duration{4 * time.Minute, 20 * time.Minute, 2 * time.Hour, 7 * time.Hour} {
			if c, err := r.at(start, age, 3); err != nil || c != 0 {
				t.Fatalf("at %s: changed %d, err %v", age, c, err)
			}
		}
		if len(r.fs.asked) != 3 || r.delivery("gone@x.test") != "" || r.delivery("mine@x.test") != "" || r.delivery("nobody@x.test") != "" {
			t.Fatalf("asked %v, deliveries %q %q %q", r.fs.asked, r.delivery("gone@x.test"), r.delivery("mine@x.test"), r.delivery("nobody@x.test"))
		}
		if sup := suppressionOf(t, st, "nobody@x.test"); sup != "" {
			t.Fatalf("an answer without a recipient listed the address: %q", sup)
		}
	})

	t.Run("one letter per call, the longest due first, never more than a batch per reading", func(t *testing.T) {
		r := newLookupRig(t, st)
		start := r.now
		var first string
		for i := range lookupBatch + 5 {
			to := "many" + string(rune('a'+i)) + "@x.test"
			r.now = start.Add(time.Duration(i) * time.Second)
			id := r.send(to, "invite")
			if i == 0 {
				first = id
			}
			r.fs.state[id] = LetterState{LastEvent: "delivered", To: []string{to}}
		}
		if c, _ := r.at(start, 5*time.Minute, 1); c != 1 || len(r.fs.asked) != 1 || r.fs.asked[0] != first {
			t.Fatalf("first call: changed %d, asked %v, want the longest due %q", c, r.fs.asked, first)
		}
		// The same minute: the rest of the queued batch, then nothing until the next reading.
		if c, _ := r.at(start, 5*time.Minute, lookupBatch+10); c != lookupBatch-1 || len(r.fs.asked) != lookupBatch {
			t.Fatalf("one reading: changed %d, asked %d, want a batch of %d", c+1, len(r.fs.asked), lookupBatch)
		}
		if c, _ := r.at(start, 7*time.Minute, 10); c != 5 {
			t.Fatalf("next reading: changed %d, want the remaining 5", c)
		}
	})

	t.Run("no lookup without a sender that can be asked, or with the mailer off", func(t *testing.T) {
		r := newLookupRig(t, st)
		start := r.now
		id := r.send("quiet@x.test", "invite")
		r.fs.state[id] = LetterState{LastEvent: "bounced"}
		r.w.cfg.Enabled = false
		if c, err := r.at(start, 4*time.Minute, 2); err != nil || c != 0 || len(r.fs.asked) != 0 {
			t.Fatalf("mailer off: changed %d, asked %d, err %v", c, len(r.fs.asked), err)
		}
		r.w.cfg.Enabled = true
		r.w.sender = &fakeSender{}
		if c, err := r.at(start, 6*time.Minute, 2); err != nil || c != 0 || r.delivery("quiet@x.test") != "" {
			t.Fatalf("plain sender: changed %d, err %v", c, err)
		}
	})
}

// A looked-up bounce is recorded with its time; the people screen's «not delivered» reads it
// (platformstore: TestInviteFailedLetterShowsBounced).
func TestDeliveryLookupRecordsTheBounce(t *testing.T) {
	st := openOutbox(t)
	r := newLookupRig(t, st)
	start := r.now
	const to = "invitee@x.test"
	id := r.send(to, "invite")
	r.fs.state[id] = LetterState{LastEvent: "bounced", To: []string{to}}
	if c, err := r.at(start, 4*time.Minute, 1); err != nil || c != 1 {
		t.Fatalf("changed %d, err %v", c, err)
	}
	var row struct {
		Delivery string       `db:"delivery"`
		At       sql.NullTime `db:"delivery_at"`
	}
	if err := st.DB().Get(&row, `SELECT delivery, delivery_at FROM platform_email WHERE to_email = ?`, to); err != nil {
		t.Fatal(err)
	}
	if row.Delivery != DeliveryUndelivered || !row.At.Valid {
		t.Fatalf("row = %+v", row)
	}
}

func TestLookupAgesAndStates(t *testing.T) {
	for _, c := range []struct {
		age  time.Duration
		step int
	}{
		{0, 0}, {3*time.Minute - time.Second, 0}, {3 * time.Minute, 1}, {4 * time.Minute, 1}, {15 * time.Minute, 2},
		{5 * time.Hour, 3}, {6 * time.Hour, 4}, {23 * time.Hour, 5}, {30 * time.Hour, 5},
	} {
		if got := lookupStep(c.age); got != c.step {
			t.Errorf("lookupStep(%s) = %d, want %d", c.age, got, c.step)
		}
	}
	if lookupAges[len(lookupAges)-1] >= lookupWindow {
		t.Fatal("the last asking falls outside the window")
	}
	if lookupLease <= lookupTimeout || lookupLease >= lookupPause {
		t.Fatal("the lease must outlast one question and end inside the pause after a failure")
	}
	// A bounce of an unknown kind is never the hard outcome and never lists an address by itself.
	if d, reason, ok := classifyLastEvent(" Bounced "); !ok || d != DeliveryUndelivered || reason != "" || hardDelivery(d) {
		t.Fatalf("bounced = %q %q %t", d, reason, ok)
	}
	if _, _, ok := classifyLastEvent("sent"); ok {
		t.Fatal("sent is not an outcome")
	}
}

func TestResendLastEvent(t *testing.T) {
	const secret = "LETTER-BODY-WITH-A-JOIN-LINK"
	var path, auth string
	code, body := http.StatusOK, `{"object":"email","id":"re_1","to":["a@x.test"],"html":"`+secret+`","last_event":"bounced"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, auth = r.URL.Path, r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	cli, err := resend.NewClient(srv.URL+"/", resend.WithRequestEditorFn(func(_ context.Context, r *http.Request) error {
		r.Header.Set("Authorization", "Bearer test-key")
		return nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	s := &resendSender{cli: cli}
	var _ DeliveryLookup = s

	st, err := s.LastEvent(context.Background(), "re_1")
	if err != nil || st.LastEvent != "bounced" || len(st.To) != 1 || st.To[0] != "a@x.test" {
		t.Fatalf("ok answer = %+v, %v", st, err)
	}
	if path != "/emails/re_1" || auth != "Bearer test-key" {
		t.Fatalf("request = %q %q", path, auth)
	}
	for _, c := range []struct {
		code int
		want error
	}{{http.StatusUnauthorized, ErrLookupDenied}, {http.StatusForbidden, ErrLookupDenied}, {http.StatusNotFound, ErrLookupUnknown}} {
		code, body = c.code, `{"statusCode":`+http.StatusText(c.code)+`,"message":"`+secret+`"}`
		if _, err := s.LastEvent(context.Background(), "re_1"); !errors.Is(err, c.want) {
			t.Fatalf("%d = %v, want %v", c.code, err, c.want)
		}
	}
	// Any other answer is an error the worker pauses on; the answer's body never reaches it.
	for _, c := range []int{http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway} {
		code, body = c, secret
		_, err := s.LastEvent(context.Background(), "re_1")
		if err == nil || errors.Is(err, ErrLookupDenied) || errors.Is(err, ErrLookupUnknown) || strings.Contains(err.Error(), secret) {
			t.Fatalf("%d = %v", c, err)
		}
	}
	code, body = http.StatusOK, `{"html":"`+secret+`", "last_event": 7`
	if _, err := s.LastEvent(context.Background(), "re_1"); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("broken answer = %v", err)
	}
}

// The due letters are read by an index of their own (migration 0033).
func TestLookupIndex(t *testing.T) {
	st := openOutbox(t)
	var n int
	if err := st.DB().Get(&n, `SELECT COUNT(*) FROM information_schema.STATISTICS
WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'platform_email' AND INDEX_NAME = 'idx_platform_email_lookup_at'
  AND COLUMN_NAME = 'lookup_at' AND SEQ_IN_INDEX = 1`); err != nil || n != 1 {
		t.Fatalf("idx_platform_email_lookup_at: %d, %v", n, err)
	}
}
