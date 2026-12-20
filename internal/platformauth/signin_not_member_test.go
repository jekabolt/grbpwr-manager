package platformauth

import (
	"bytes"
	"fmt"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/auth/pwhash"
	"github.com/jekabolt/grbpwr-manager/proto/gen/auth"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// The team sign-in of a person the team does not have (accounts-flow D3): the right password of an
// active account with no active membership of an active team answers not_member, after the password
// and the same limits, with no token and no session. A wrong password and an unknown account keep
// their one answer, byte for byte, and both still pay one full password hash.

const nmPassword = "nm-password-1"

// seedNotMember: team 40 nm-alpha (active) with a member, a removed member, a declined and a pending
// applicant and a stranger; team 41 suspended, 42 in review, 43 deleted, each with nobody of them.
// Account 407 is deleted inside its window.
func seedNotMember(t *testing.T, f *flow, hasher *pwhash.PasswordHasher) {
	t.Helper()
	hash, err := hasher.HashPassword(nmPassword)
	if err != nil {
		t.Fatal(err)
	}
	purge := f.clock.Add(20 * 24 * time.Hour)
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO platform_user (id, email, handle, password_hash, status) VALUES
 (401, 'nm-member@x.test', 'nm-member', ?, 'active'), (402, 'nm-removed@x.test', 'nm-removed', ?, 'active'),
 (403, 'nm-declined@x.test', 'nm-declined', ?, 'active'), (404, 'nm-pending@x.test', 'nm-pending', ?, 'active'),
 (405, 'nm-stranger@x.test', 'nm-stranger', ?, 'active'), (406, 'nm-owner@x.test', 'nm-owner', '!x', 'active')`,
			[]any{hash, hash, hash, hash, hash}},
		{`INSERT INTO platform_user (id, email, handle, password_hash, status, deleted_at, purge_at) VALUES
 (407, 'nm-deleted@x.test', 'nm-deleted', ?, 'deleted', ?, ?)`, []any{hash, f.clock, purge}},
		{`INSERT INTO team (id, slug, name, db_name, status) VALUES
 (40, 'nm-alpha', 'nm alpha', 'lk_t_nmalpha', 'active'), (41, 'nm-paused', 'nm paused', 'lk_t_nmpaused', 'suspended'),
 (42, 'nm-review', 'nm review', '', 'review'), (43, 'nm-gone', 'nm gone', 'lk_t_nmgone', 'deleted')`, nil},
		{`INSERT INTO team_member (team_id, user_id, role, status, entry_pending) VALUES
 (40, 406, 'owner', 'active', 0), (40, 401, 'member', 'active', 0), (40, 402, 'member', 'removed', 0),
 (40, 407, 'member', 'frozen', 0), (42, 406, 'owner', 'joining', 0)`, nil},
		{`INSERT INTO team_join_request (team_id, user_id, gen, status, decided_at, decided_by) VALUES
 (40, 403, 1, 'declined', ?, 406)`, []any{f.clock}},
		{`INSERT INTO team_join_request (team_id, user_id, gen, status) VALUES (40, 404, 1, 'pending')`, nil},
	} {
		if _, err := f.st.DB().Exec(q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	f.teams.mu.Lock()
	f.teams.ensured["nm-member"] = nil
	f.teams.ensured["nm-removed"] = nil
	f.teams.adminDisable("nm-removed") // a removal disables the team row too
	f.teams.mu.Unlock()
}

func (f *flow) sessionCount() int {
	f.t.Helper()
	var n int
	if err := f.st.DB().Get(&n, `SELECT COUNT(*) FROM user_session`); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// statusBytes is the wire form of a refusal: what the gateway turns into the JSON body.
func statusBytes(t *testing.T, err error) []byte {
	t.Helper()
	b, merr := proto.Marshal(status.Convert(err).Proto())
	if merr != nil {
		t.Fatal(merr)
	}
	return b
}

func TestTeamSignInNotMember(t *testing.T) {
	f := newFlow(t)
	seedNotMember(t, f, f.svc.d.Hasher)
	ip := 0
	signIn := func(slug, login, pw string) (*auth.SignInResponse, error) {
		ip++ // one address per attempt: the per-IP sign-in limit is not what is tested here
		return f.svc.SignIn(ctxFrom(fmt.Sprintf("10.40.%d.%d", ip/200, ip%200+1), slug),
			&auth.SignInRequest{Login: login, Password: pw, Target: auth.SignInTarget_SIGN_IN_TARGET_TEAM})
	}

	// A member with the right password gets the team token.
	if r, err := signIn("nm-alpha", "nm-member@x.test", nmPassword); err != nil || r.GetToken() == "" {
		t.Fatalf("member sign-in = %v, %v", r, err)
	}

	// The right password, no active membership: not_member, no token, no session, no team list.
	for _, c := range []struct{ who, login string }{
		{"removed member", "nm-removed@x.test"},
		{"declined applicant", "nm-declined@x.test"},
		{"pending applicant", "nm-pending@x.test"},
		{"stranger", "nm-stranger@x.test"},
		{"stranger by handle", "@nm-stranger"},
	} {
		before := f.sessionCount()
		r, err := signIn("nm-alpha", c.login, nmPassword)
		wantKey(t, err, codes.PermissionDenied, "not_member", c.who)
		if r != nil {
			t.Fatalf("%s: a not_member answer carries %v", c.who, r)
		}
		if n := f.sessionCount(); n != before {
			t.Fatalf("%s: not_member opened %d sessions", c.who, n-before)
		}
	}

	// Wrong password and unknown account: the generic refusal, the same bytes, for every case —
	// members and non-members alike (the password is checked before membership is looked at).
	wrong, err := signIn("nm-alpha", "nm-stranger@x.test", "not-the-password")
	wantCode(t, err, codes.Unauthenticated, "wrong password")
	if wrong != nil {
		t.Fatalf("wrong password answered %v", wrong)
	}
	ref := statusBytes(t, err)
	for _, c := range []struct{ who, slug, login, pw string }{
		{"unknown account", "nm-alpha", "nobody@x.test", nmPassword},
		{"unknown handle", "nm-alpha", "@nobody", nmPassword},
		{"wrong password of a member", "nm-alpha", "nm-member@x.test", "not-the-password"},
		{"wrong password of a removed member", "nm-alpha", "nm-removed@x.test", "not-the-password"},
		{"wrong password of a declined applicant", "nm-alpha", "nm-declined@x.test", "not-the-password"},
		// The answer is the team's, before: a team not active keeps the generic refusal.
		{"stranger on a suspended team", "nm-paused", "nm-stranger@x.test", nmPassword},
		{"stranger on a team in review", "nm-review", "nm-stranger@x.test", nmPassword},
		{"stranger on a deleted team", "nm-gone", "nm-stranger@x.test", nmPassword},
		{"stranger on no such team", "nm-nowhere", "nm-stranger@x.test", nmPassword},
		{"stranger on no team header", "", "nm-stranger@x.test", nmPassword},
	} {
		r, err := signIn(c.slug, c.login, c.pw)
		if r != nil || !bytes.Equal(statusBytes(t, err), ref) {
			t.Fatalf("%s: got %v, %v; want the generic refusal", c.who, r, err)
		}
	}

	// A deleted account in its window keeps its answer (the restore date, no token), membership or not.
	r, err := signIn("nm-alpha", "nm-deleted@x.test", nmPassword)
	if err != nil || r.GetToken() != "" || r.GetAccountDeletedUntil() == nil {
		t.Fatalf("deleted account = %v, %v", r, err)
	}

	// A member whose team row an admin disabled keeps the generic refusal: the membership is active.
	f.teams.mu.Lock()
	f.teams.adminDisable("nm-member")
	f.teams.mu.Unlock()
	if r, err := signIn("nm-alpha", "nm-member@x.test", nmPassword); r != nil || !bytes.Equal(statusBytes(t, err), ref) {
		t.Fatalf("disabled member = %v, %v", r, err)
	}

	// The same limits come first: a not-member at the per-account attempt cap hears too many attempts,
	// not not_member (the right password never reaches the membership past the limit).
	ctx := ctxFrom("10.41.0.1", "nm-alpha")
	var last error
	for range 30 {
		_, last = f.svc.SignIn(ctx, &auth.SignInRequest{Login: "nm-declined@x.test", Password: "not-the-password", Target: auth.SignInTarget_SIGN_IN_TARGET_TEAM})
		if status.Code(last) == codes.ResourceExhausted {
			break
		}
	}
	wantCode(t, last, codes.ResourceExhausted, "the limit before the membership")
	_, err = f.svc.SignIn(ctx, &auth.SignInRequest{Login: "nm-declined@x.test", Password: nmPassword, Target: auth.SignInTarget_SIGN_IN_TARGET_TEAM})
	wantCode(t, err, codes.ResourceExhausted, "right password past the limit")
}

// TestTeamSignInNotMemberTiming: an unknown account and a wrong password both still pay one full
// password hash (the dummy one for the unknown account), so the new answer did not make either
// shorter. The hash is made expensive here so it dominates the database round trips.
func TestTeamSignInNotMemberTiming(t *testing.T) {
	f := newFlow(t)
	slow, err := pwhash.New(16, 400_000)
	if err != nil {
		t.Fatal(err)
	}
	f.svc.d.Hasher = slow
	if f.svc.dummyHash, err = slow.HashPassword("dummy-password-for-timing"); err != nil {
		t.Fatal(err)
	}
	seedNotMember(t, f, slow)

	one := time.Hour
	for range 3 {
		start := time.Now()
		_ = slow.Validate("x", f.svc.dummyHash)
		one = min(one, time.Since(start))
	}
	ip := 0
	fastest := func(login, pw string) time.Duration {
		d := time.Hour
		for range 3 {
			ip++
			start := time.Now()
			_, _ = f.svc.SignIn(ctxFrom(fmt.Sprintf("10.42.0.%d", ip), "nm-alpha"),
				&auth.SignInRequest{Login: login, Password: pw, Target: auth.SignInTarget_SIGN_IN_TARGET_TEAM})
			d = min(d, time.Since(start))
		}
		return d
	}
	unknown := fastest("nobody@x.test", nmPassword)
	wrong := fastest("nm-stranger@x.test", "not-the-password")
	notMember := fastest("nm-declined@x.test", nmPassword)
	t.Logf("one hash %v · unknown account %v · wrong password %v · not member %v", one, unknown, wrong, notMember)
	for name, d := range map[string]time.Duration{"unknown account": unknown, "wrong password": wrong} {
		if d < one*8/10 {
			t.Fatalf("%s took %v, less than one password hash (%v)", name, d, one)
		}
	}
	if diff := unknown - wrong; diff > one/2 || -diff > one/2 {
		t.Fatalf("unknown account %v and wrong password %v differ by more than half a hash (%v)", unknown, wrong, one)
	}
}
