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
}

func (f *lookupSender) LastEvent(_ context.Context, id string) (LetterState, error) {
	f.asked = append(f.asked, id)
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
	r.w = w
	return r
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
		if d, s := r.delivery(to), suppressionOf(t, st, to); d != DeliveryBounced || s != "" {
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
			{"bounced", DeliveryBounced, ""},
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
		r.send("failed@x.test", "invite")
		for _, q := range []string{
			`UPDATE platform_email SET provider_id = NULL WHERE to_email = 'noid@x.test'`,
			`UPDATE platform_email SET sent_at = sent_at - INTERVAL 25 HOUR WHERE to_email = 'old@x.test'`,
			`UPDATE platform_email SET delivery = 'soft_bounce' WHERE to_email = 'soft@x.test'`,
			`UPDATE platform_email SET delivery = 'bounced' WHERE to_email = 'hard@x.test'`,
			`UPDATE platform_email SET status = 'failed' WHERE to_email = 'failed@x.test'`,
		} {
			if _, err := st.DB().Exec(q); err != nil {
				t.Fatal(err)
			}
		}
		for _, age := range []time.Duration{4 * time.Minute, 20 * time.Minute, 2 * time.Hour} {
			if c, err := r.at(start, age, 3); err != nil || c != 0 {
				t.Fatalf("at %s: changed %d, err %v", age, c, err)
			}
		}
		if len(r.fs.asked) != 0 {
			t.Fatalf("asked about %v", r.fs.asked)
		}
	})

	t.Run("an event that came meanwhile stays", func(t *testing.T) {
		r := newLookupRig(t, st)
		const to = "race@x.test"
		id := r.send(to, "invite")
		r.fs.state[id] = LetterState{LastEvent: "delivered", To: []string{to}}
		r.now = r.now.Add(4 * time.Minute)
		if err := r.w.readLookups(context.Background(), r.w.clock()); err != nil || len(r.w.lookup.queue) != 1 {
			t.Fatalf("queue = %d, %v", len(r.w.lookup.queue), err)
		}
		if _, err := st.DB().Exec(`UPDATE platform_email SET delivery = 'soft_bounce' WHERE to_email = ?`, to); err != nil {
			t.Fatal(err)
		}
		if c, err := r.w.lookupOne(context.Background()); err != nil || c || len(r.fs.asked) != 1 {
			t.Fatalf("changed %t, asked %d, err %v", c, len(r.fs.asked), err)
		}
		if d := r.delivery(to); d != DeliverySoftBounce {
			t.Fatalf("delivery = %q, the event's outcome was overwritten", d)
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
		if _, err := r.at(start, 4*time.Minute, 1); err == nil || len(r.fs.asked) != 1 {
			t.Fatalf("failure: err %v, asked %d", err, len(r.fs.asked))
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
		r.fs.errs[gone] = ErrLookupUnknown
		r.fs.state[other] = LetterState{LastEvent: "bounced", To: []string{"somebody-else@x.test"}}
		for _, age := range []time.Duration{4 * time.Minute, 20 * time.Minute, 2 * time.Hour, 7 * time.Hour} {
			if c, err := r.at(start, age, 3); err != nil || c != 0 {
				t.Fatalf("at %s: changed %d, err %v", age, c, err)
			}
		}
		if len(r.fs.asked) != 2 || r.delivery("gone@x.test") != "" || r.delivery("mine@x.test") != "" {
			t.Fatalf("asked %v, deliveries %q %q", r.fs.asked, r.delivery("gone@x.test"), r.delivery("mine@x.test"))
		}
	})

	t.Run("one letter per call, the newest first, never more than a batch per reading", func(t *testing.T) {
		r := newLookupRig(t, st)
		start := r.now
		var last string
		for i := range lookupBatch + 5 {
			to := "many" + string(rune('a'+i)) + "@x.test"
			r.now = start.Add(time.Duration(i) * time.Second)
			last = r.send(to, "invite")
			r.fs.state[last] = LetterState{LastEvent: "delivered", To: []string{to}}
		}
		if c, _ := r.at(start, 5*time.Minute, 1); c != 1 || len(r.fs.asked) != 1 || r.fs.asked[0] != last {
			t.Fatalf("first call: changed %d, asked %v, want the newest %q", c, r.fs.asked, last)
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

// The people screen's «not delivered» reads the invite's own letter: a looked-up bounce shows there.
func TestDeliveryLookupMarksTheInvite(t *testing.T) {
	st := openOutbox(t)
	r := newLookupRig(t, st)
	start := r.now
	const to = "invitee@x.test"
	id := r.send(to, "invite")
	var bounced int
	q := `SELECT COUNT(*) FROM platform_email e WHERE e.to_email = ? AND (e.delivery IN ('bounced', 'complained', 'failed') OR e.status = 'failed')`
	if err := st.DB().Get(&bounced, q, to); err != nil || bounced != 0 {
		t.Fatalf("before: %d, %v", bounced, err)
	}
	r.fs.state[id] = LetterState{LastEvent: "bounced", To: []string{to}}
	if c, err := r.at(start, 4*time.Minute, 1); err != nil || c != 1 {
		t.Fatalf("changed %d, err %v", c, err)
	}
	if err := st.DB().Get(&bounced, q, to); err != nil || bounced != 1 {
		t.Fatalf("after: %d, %v", bounced, err)
	}
	var at sql.NullTime
	if err := st.DB().Get(&at, `SELECT delivery_at FROM platform_email WHERE to_email = ?`, to); err != nil || !at.Valid {
		t.Fatalf("delivery_at = %v, %v", at, err)
	}
}

func TestLookupAgesAndStates(t *testing.T) {
	for _, c := range []struct{ age, next time.Duration }{
		{0, 3 * time.Minute}, {3 * time.Minute, 15 * time.Minute}, {4 * time.Minute, 15 * time.Minute},
		{5 * time.Hour, 6 * time.Hour}, {6 * time.Hour, 23 * time.Hour}, {23 * time.Hour, lookupNever}, {30 * time.Hour, lookupNever},
	} {
		if got := nextLookupAge(c.age); got != c.next {
			t.Errorf("nextLookupAge(%s) = %s, want %s", c.age, got, c.next)
		}
	}
	if lookupAges[len(lookupAges)-1] >= lookupWindow {
		t.Fatal("the last asking falls outside the window")
	}
	// A bounce of an unknown kind never puts an address on the list by itself.
	if d, reason, ok := classifyLastEvent(" Bounced "); !ok || d != DeliveryBounced || reason != "" {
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
