package platformauth

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/proto/gen/auth"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The header's join (accounts-flow C2b): a person signed in at the site sees the live invites to
// their verified email in ListMyTeams and joins one with the root session, no letter, no password.

const c2bEve = "delivered+c2b-eve@resend.dev"

// c2bTeam inserts a team of the given status and returns its id.
func (j *joinTeam) c2bTeam(slug, name, st string) int64 {
	j.t.Helper()
	r, err := j.st.DB().Exec(`INSERT INTO team (slug, name, db_name, status) VALUES (?, ?, ?, ?)`, slug, name, "lkb_t_"+slug[4:], st)
	if err != nil {
		j.t.Fatal(err)
	}
	id, _ := r.LastInsertId()
	return id
}

// inviteTo inserts an invite to teamID with the given rights and expiry, and returns its id.
func (j *joinTeam) inviteTo(teamID int64, email, role, perms string, expires time.Time) int64 {
	j.t.Helper()
	_, hash, err := NewToken()
	if err != nil {
		j.t.Fatal(err)
	}
	r, err := j.st.DB().Exec(`INSERT INTO team_invite (team_id, email, role, permissions, token_hash, invited_by, expires_at)
VALUES (?, ?, ?, ?, ?, ?, ?)`, teamID, email, role, perms, hash, j.ownerID, expires)
	if err != nil {
		j.t.Fatal(err)
	}
	id, _ := r.LastInsertId()
	return id
}

func (j *joinTeam) memberOf(teamID int64, email string) (status, role string, entryPending int) {
	j.t.Helper()
	var rows []struct {
		Status       string `db:"status"`
		Role         string `db:"role"`
		EntryPending int    `db:"entry_pending"`
	}
	if err := j.st.DB().Select(&rows, `SELECT m.status, m.role, m.entry_pending FROM team_member m
JOIN platform_user u ON u.id = m.user_id WHERE m.team_id = ? AND u.email = ?`, teamID, email); err != nil {
		j.t.Fatal(err)
	}
	if len(rows) == 0 {
		return "", "", 0
	}
	return rows[0].Status, rows[0].Role, rows[0].EntryPending
}

func inviteSlugs(r *auth.ListMyTeamsResponse) []string {
	var out []string
	for _, i := range r.GetInvites() {
		out = append(out, i.GetSlug())
	}
	return out
}

func wantInvites(t *testing.T, r *auth.ListMyTeamsResponse, err error, want ...string) {
	t.Helper()
	if err != nil {
		t.Fatalf("list my teams: %v", err)
	}
	got := inviteSlugs(r)
	if len(got) != len(want) {
		t.Fatalf("invites = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("invites = %v, want %v", got, want)
		}
	}
}

func TestAcceptMyInvite(t *testing.T) {
	j := newJoinTeam(t, "c2b-home")
	ctx := ctxFrom("10.12.0.1", "")
	// eve joins the home team by letter: an account with a password, a member of one team.
	tok, _ := j.invite(c2bEve, writeProducts)
	if _, err := j.svc.AcceptInvite(ctx, &auth.AcceptInviteRequest{Token: tok, Password: "eve-password-1", Handle: "eve", TermsAccepted: true, Challenge: hsChallenge}); err != nil {
		t.Fatal(err)
	}
	si, err := j.svc.SignIn(ctxFrom("10.12.0.2", ""), &auth.SignInRequest{Login: c2bEve, Password: "eve-password-1", Target: auth.SignInTarget_SIGN_IN_TARGET_ROOT})
	if err != nil || si.GetToken() == "" {
		t.Fatalf("root sign-in = %v, %v", si, err)
	}
	root := si.GetToken()

	const viewRights = `[{"section":"products","access":"read"}]`
	far := j.clock.Add(InviteLetterTTL)
	other := j.c2bTeam("c2b-other", "Other", "active")
	j.inviteTo(other, c2bEve, "member", viewRights, far)
	inviteID := j.inviteTo(other, c2bEve, "member", viewRights, far) // a second live one: one row, the newest joins
	zed := j.c2bTeam("c2b-zed", "Zed", "active")
	j.inviteTo(zed, "delivered+c2b-zed@resend.dev", "member", viewRights, far)
	old := j.c2bTeam("c2b-old", "Old", "active")
	j.inviteTo(old, c2bEve, "member", viewRights, j.clock.Add(-time.Minute))
	gone := j.c2bTeam("c2b-gone", "Gone", "active")
	goneID := j.inviteTo(gone, c2bEve, "member", viewRights, far)
	if _, err := j.st.DB().Exec(`UPDATE team_invite SET revoked_at = ? WHERE id = ?`, j.clock, goneID); err != nil {
		t.Fatal(err)
	}
	shut := j.c2bTeam("c2b-shut", "Shut", "suspended")
	j.inviteTo(shut, c2bEve, "member", viewRights, far)
	wait := j.c2bTeam("c2b-wait", "Wait", "review")
	j.inviteTo(wait, c2bEve, "member", viewRights, far)
	// an invite to the home team, where eve is already active: not listed
	j.inviteTo(j.teamID, c2bEve, "member", viewRights, far)

	accept := func(tok, slug string) (*auth.AcceptMyInviteResponse, error) {
		return j.svc.AcceptMyInvite(ctxFrom("10.12.0.3", ""), tok, &auth.AcceptMyInviteRequest{TeamSlug: slug, Challenge: hsChallenge})
	}

	// An unverified email lists nothing and joins nothing: the root session does not prove the inbox.
	if _, err := j.st.DB().Exec(`UPDATE platform_user SET email_verified_at = NULL WHERE email = ?`, c2bEve); err != nil {
		t.Fatal(err)
	}
	lt, err := j.svc.ListMyTeams(ctx, root, &auth.ListMyTeamsRequest{})
	wantInvites(t, lt, err)
	_, err = accept(root, "c2b-other")
	wantKey(t, err, codes.PermissionDenied, "no access", "join with an unverified email")
	if _, err := j.st.DB().Exec(`UPDATE platform_user SET email_verified_at = ? WHERE email = ?`, j.clock, c2bEve); err != nil {
		t.Fatal(err)
	}

	// Listed: only the live invite, to an open team, not yet a member of; one row per team.
	lt, err = j.svc.ListMyTeams(ctx, root, &auth.ListMyTeamsRequest{})
	wantInvites(t, lt, err, "c2b-other")
	if n := lt.GetInvites()[0].GetName(); n != "Other" {
		t.Fatalf("invite name = %q", n)
	}

	// Refused: someone else's address, expired, revoked, a team on review, a suspended team.
	for _, c := range []struct {
		slug, key string
		code      codes.Code
		what      string
	}{
		{"c2b-zed", "no access", codes.PermissionDenied, "someone else's invite"},
		{"c2b-old", "no access", codes.PermissionDenied, "an expired invite"},
		{"c2b-gone", "no access", codes.PermissionDenied, "a revoked invite"},
		{"c2b-wait", "no access", codes.PermissionDenied, "a team on review"},
		{"c2b-shut", "team_read_only", codes.FailedPrecondition, "a suspended team"},
		{"c2b-nope", "no access", codes.PermissionDenied, "no such team"},
	} {
		_, err := accept(root, c.slug)
		wantKey(t, err, c.code, c.key, c.what)
	}
	// No oracle: a team whose database is behind answers no access to an account it has not invited
	// (as a team that does not exist), updating only to one it has.
	lagOut := j.c2bTeam("c2b-lag-out", "Lag out", "active")
	j.inviteTo(lagOut, "delivered+c2b-zed@resend.dev", "member", viewRights, far)
	lagIn := j.c2bTeam("c2b-lag-in", "Lag in", "active")
	lagInvite := j.inviteTo(lagIn, c2bEve, "member", viewRights, far)
	j.behind[lagOut], j.behind[lagIn] = true, true
	_, err = accept(root, "c2b-lag-out")
	wantKey(t, err, codes.PermissionDenied, "no access", "a lagging team the account is not invited to")
	_, err = accept(root, "c2b-lag-nope")
	wantKey(t, err, codes.PermissionDenied, "no access", "no such team")
	_, err = accept(root, "c2b-lag-in")
	wantKey(t, err, codes.Unavailable, "team is being updated", "a lagging team the account is invited to")
	j.behind[lagOut], j.behind[lagIn] = false, false
	if _, err := j.st.DB().Exec(`UPDATE team_invite SET revoked_at = ? WHERE id = ?`, j.clock, lagInvite); err != nil {
		t.Fatal(err)
	}

	if n := j.count(`SELECT COUNT(*) FROM team_member m JOIN platform_user u ON u.id = m.user_id WHERE u.email = ? AND m.team_id <> ?`, c2bEve, j.teamID); n != 0 {
		t.Fatalf("memberships after the refusals: %d", n)
	}

	// A bridged root (the header's `join`, C10) joins without the site's own log in: the same
	// checks, the invite's role. Its chain's head signed out: refused at the service and under the
	// locks (bridgedHeadTx), nothing reserved.
	teamSI, err := j.teamSignIn("10.12.0.4", c2bEve, "eve-password-1")
	if err != nil {
		t.Fatal(err)
	}
	bridged, bridgedSID := j.bridge(ctxFrom("10.12.0.4", "c2b-home"), teamSI.GetToken())
	viaBridge := j.c2bTeam("c2b-bridge-in", "Bridge in", "active")
	j.inviteTo(viaBridge, c2bEve, "member", viewRights, far)
	headOut := j.c2bTeam("c2b-bridge-out", "Bridge out", "active")
	headOutInvite := j.inviteTo(headOut, c2bEve, "member", viewRights, far)
	lb, err := j.svc.ListMyTeams(ctx, bridged, &auth.ListMyTeamsRequest{})
	wantInvites(t, lb, err, "c2b-bridge-in", "c2b-bridge-out", "c2b-other")
	jb, err := accept(bridged, "c2b-bridge-in")
	if err != nil || jb.GetCode() == "" || jb.GetTeam().GetSlug() != "c2b-bridge-in" {
		t.Fatalf("join with a bridged root = %v, %v", jb, err)
	}
	if st, role, _ := j.memberOf(viaBridge, c2bEve); st != "active" || role != "member" {
		t.Fatalf("bridged join membership = %s %s", st, role)
	}
	var head string
	if err := j.st.DB().Get(&head, `SELECT parent_sid FROM user_session WHERE sid = ?`, bridgedSID); err != nil {
		t.Fatal(err)
	}
	if _, err := j.st.DB().Exec(`UPDATE user_session SET revoked_at = ? WHERE sid = ?`, j.clock, head); err != nil {
		t.Fatal(err)
	}
	_, err = accept(bridged, "c2b-bridge-out")
	wantCode(t, err, codes.Unauthenticated, "join with a bridged root whose head signed out")
	_, err = j.st.AcceptMyInvite(context.Background(), platformstore.MyAcceptParams{
		Root: platformstore.RootAccept{UserID: j.userID(c2bEve), SID: bridgedSID, NotBefore: j.clock.Add(-time.Hour)},
		Slug: "c2b-bridge-out", Now: j.clock, Handoff: platformstore.NewToken{TokenHash: "c2bhash-head", ExpiresAt: j.clock.Add(time.Minute)},
		Stage: j.svc.stageInvite, Enable: j.svc.enableInvite,
	})
	if !errors.Is(err, platformstore.ErrTokenInvalid) {
		t.Fatalf("join under the locks with a bridged root whose head signed out = %v", err)
	}
	if n := j.count(`SELECT COUNT(*) FROM team_member m JOIN platform_user u ON u.id = m.user_id WHERE u.email = ? AND m.team_id = ?`, c2bEve, headOut); n != 0 {
		t.Fatalf("memberships after the dead head: %d", n)
	}
	// the later checks list c2b-other alone
	if _, err := j.st.DB().Exec(`UPDATE team_invite SET revoked_at = ? WHERE id = ?`, j.clock, headOutInvite); err != nil {
		t.Fatal(err)
	}

	// A root session signed out between the check and the join: the store refuses (the re-check
	// under the account's lock), nothing is reserved.
	_, err = j.st.AcceptMyInvite(context.Background(), platformstore.MyAcceptParams{
		Root: platformstore.RootAccept{UserID: j.userID(c2bEve), SID: "c2bsignedout00000000000000000000", NotBefore: j.clock.Add(-time.Hour)},
		Slug: "c2b-other", Now: j.clock, Handoff: platformstore.NewToken{TokenHash: "c2bhash", ExpiresAt: j.clock.Add(time.Minute)},
		Stage: j.svc.stageInvite, Enable: j.svc.enableInvite,
	})
	if !errors.Is(err, platformstore.ErrTokenInvalid) {
		t.Fatalf("join with a dead root session = %v", err)
	}

	// Two joins at once: one wins, one active membership, one hand-off.
	var wg sync.WaitGroup
	res := make([]*auth.AcceptMyInviteResponse, 2)
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res[i], errs[i] = accept(root, "c2b-other")
		}()
	}
	wg.Wait()
	wins := 0
	var won *auth.AcceptMyInviteResponse
	for i := range 2 {
		if errs[i] == nil {
			wins++
			won = res[i]
			continue
		}
		if c := status.Code(errs[i]); c != codes.FailedPrecondition && c != codes.PermissionDenied && c != codes.Aborted && c != codes.Unavailable {
			t.Fatalf("the losing join = %v", errs[i])
		}
	}
	if wins != 1 {
		t.Fatalf("two joins at once: %d won (%v)", wins, errs)
	}
	if n := j.count(`SELECT COUNT(*) FROM team_member m JOIN platform_user u ON u.id = m.user_id WHERE u.email = ? AND m.team_id = ?`, c2bEve, other); n != 1 {
		t.Fatalf("memberships in the joined team: %d", n)
	}
	if n := j.count(`SELECT COUNT(*) FROM team_invite WHERE id = ? AND accepted_at IS NOT NULL`, inviteID); n != 1 {
		t.Fatalf("newest invite accepted = %d", n)
	}

	// As the letter: the invite's role and rights, active, the welcome screen pending.
	if st, role, ep := j.memberOf(other, c2bEve); st != "active" || role != "member" || ep != 1 {
		t.Fatalf("joined membership = %s %s entry_pending %d", st, role, ep)
	}
	if p := j.teams.ensured["eve"]; len(p) != 1 || p[0].Section != "products" || p[0].Access != "read" {
		t.Fatalf("rights staged = %v", p)
	}
	if won.GetTeam().GetSlug() != "c2b-other" || won.GetCode() == "" || won.GetUrl() == "" {
		t.Fatalf("answer = %v", won)
	}

	// The hand-off opens the team in the browser that asked, and hangs off the root session.
	ex, err := j.svc.ExchangeHandoff(ctxFrom("10.12.0.3", "c2b-other"), &auth.ExchangeHandoffRequest{Code: won.GetCode(), Verifier: hsVerifier})
	if err != nil || ex.GetToken() == "" {
		t.Fatalf("exchange the join's hand-off = %v, %v", ex, err)
	}

	// Listed now as a team, no longer as an invite; a second join is refused.
	lt, err = j.svc.ListMyTeams(ctx, root, &auth.ListMyTeamsRequest{})
	wantInvites(t, lt, err)
	found := false
	for _, tr := range lt.GetTeams() {
		found = found || tr.GetSlug() == "c2b-other"
	}
	if !found {
		t.Fatalf("joined team not listed: %v", lt.GetTeams())
	}
	_, err = accept(root, "c2b-other") // the older invite is still live: the person is a member already
	wantKey(t, err, codes.FailedPrecondition, "already_member", "a second join")
}

func (j *joinTeam) userID(email string) int64 {
	j.t.Helper()
	var id int64
	if err := j.st.DB().Get(&id, `SELECT id FROM platform_user WHERE email = ?`, email); err != nil {
		j.t.Fatal(err)
	}
	return id
}
