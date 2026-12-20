package platformauth

import (
	"errors"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/proto/gen/auth"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// joinTeam is an active team with an owner, for the invite-join tests.
type joinTeam struct {
	*flow
	teamID, ownerID int64
}

func newJoinTeam(t *testing.T, slug string) *joinTeam {
	t.Helper()
	f := newFlow(t)
	owner := "delivered+b3" + slug + "-owner@resend.dev"
	ctx := ctxFrom("10.6.0.1", "")
	if _, err := f.svc.SignUp(ctx, &auth.SignUpRequest{Email: owner, Password: "owner-password-1", TeamName: slug, TeamSlug: slug, TermsAccepted: true}); err != nil {
		t.Fatal(err)
	}
	_, _, link := f.lastLetter(owner)
	if _, err := f.svc.VerifyEmail(ctx, &auth.VerifyEmailRequest{Token: link, Challenge: hsChallenge}); err != nil {
		t.Fatal(err)
	}
	j := &joinTeam{flow: f}
	if err := f.st.DB().Get(&j.teamID, `SELECT id FROM team WHERE slug = ?`, slug); err != nil {
		t.Fatal(err)
	}
	if err := f.st.DB().Get(&j.ownerID, `SELECT id FROM platform_user WHERE email = ?`, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.DB().Exec(`UPDATE team SET status = 'active', db_name = 'lkb_t_jointest' WHERE id = ?`, j.teamID); err != nil {
		t.Fatal(err)
	}
	f.st.Directory().Invalidate(j.teamID)
	return j
}

// invite inserts an invite with the given rights and returns its link token and id.
func (j *joinTeam) invite(email, perms string) (string, int64) {
	j.t.Helper()
	tok, hash, err := NewToken()
	if err != nil {
		j.t.Fatal(err)
	}
	r, err := j.st.DB().Exec(`INSERT INTO team_invite (team_id, email, role, permissions, token_hash, invited_by, expires_at)
VALUES (?, ?, 'member', ?, ?, ?, ?)`, j.teamID, email, perms, hash, j.ownerID, j.clock.Add(InviteLetterTTL))
	if err != nil {
		j.t.Fatal(err)
	}
	id, _ := r.LastInsertId()
	return tok, id
}

func (j *joinTeam) membership(email string) string {
	j.t.Helper()
	var st string
	if err := j.st.DB().Get(&st, `SELECT m.status FROM team_member m JOIN platform_user u ON u.id = m.user_id
WHERE m.team_id = ? AND u.email = ?`, j.teamID, email); err != nil {
		j.t.Fatalf("membership of %s: %v", email, err)
	}
	return st
}

func (j *joinTeam) remove(email string) {
	j.t.Helper()
	if _, err := j.st.DB().Exec(`UPDATE team_member m JOIN platform_user u ON u.id = m.user_id SET m.status = 'removed'
WHERE m.team_id = ? AND u.email = ?`, j.teamID, email); err != nil {
		j.t.Fatal(err)
	}
}

func (j *joinTeam) teamSignIn(ip, email, pw string) (*auth.SignInResponse, error) {
	account, err := j.svc.SignIn(ctxFrom(ip, ""), &auth.SignInRequest{Login: email, Password: pw, Target: auth.SignInTarget_SIGN_IN_TARGET_ROOT})
	if err != nil {
		return nil, err
	}
	entry, err := j.svc.EnterWorkspace(ctxFrom(ip, ""), account.GetToken(), &auth.EnterWorkspaceRequest{TeamSlug: j.slug()})
	if err != nil {
		return nil, err
	}
	return &auth.SignInResponse{Token: entry.GetToken()}, nil
}

func (j *joinTeam) slug() string {
	var s string
	if err := j.st.DB().Get(&s, `SELECT slug FROM team WHERE id = ?`, j.teamID); err != nil {
		j.t.Fatal(err)
	}
	return s
}

const writeProducts = `[{"section":"products","access":"write"}]`

// TestInviteCrashAfterActivationHealsOnSignIn: the join stops after the control plane made the
// member active but before the team row was enabled. The row is still disabled and staged, and the
// next platform sign-in to the team finishes it and lets the person in. A join that stops before
// activation (the staging in the accept's commit fails, so nothing is consumed), with an invite that
// then dies, is swept back and no row of it is enabled.
func TestInviteCrashAfterActivationHealsOnSignIn(t *testing.T) {
	j := newJoinTeam(t, "heal-team")
	const eve = "delivered+b3heal-eve@resend.dev"
	tok, _ := j.invite(eve, writeProducts)
	j.teams.onEnable = func(string) error { return errors.New("team database down") }
	ai, err := j.svc.AcceptInvite(ctxFrom("10.6.0.2", ""), &auth.AcceptInviteRequest{Token: tok, Password: "eve-password-1", Handle: "eve", TermsAccepted: true, Challenge: hsChallenge})
	if err != nil || ai.GetHandoffCode() != "" {
		t.Fatalf("accept with a failing enable = %v, %v", ai, err)
	}
	j.teams.onEnable = nil
	if st := j.membership(eve); st != "active" || !j.teams.disabled["eve"] || !j.teams.pending["eve"] {
		t.Fatalf("after a failed enable: membership %s, row disabled %v staged %v", st, j.teams.disabled["eve"], j.teams.pending["eve"])
	}
	si, err := j.teamSignIn("10.6.0.3", eve, "eve-password-1")
	if err != nil || si.GetToken() == "" {
		t.Fatalf("team sign-in after a failed enable = %v, %v", si, err)
	}
	if j.teams.disabled["eve"] || j.teams.pending["eve"] {
		t.Fatalf("after the heal: row disabled %v staged %v", j.teams.disabled["eve"], j.teams.pending["eve"])
	}

	// Stop before activation: the staging inside the accept's commit fails, nothing is consumed and
	// the reservation stays; the invite then dies, the sweep removes the reservation, no row of it is
	// enabled and nothing signs in. (A revoke cannot land during the staging: the accept holds the
	// invite and the membership under lock, the revoke waits for it.)
	const fay = "delivered+b3heal-fay@resend.dev"
	ftok, fid := j.invite(fay, writeProducts)
	j.teams.onEnsure = func(string) error { return errors.New("team database down") }
	_, err = j.svc.AcceptInvite(ctxFrom("10.6.0.5", ""), &auth.AcceptInviteRequest{Token: ftok, Password: "fay-password-1", Handle: "fay", TermsAccepted: true, Challenge: hsChallenge})
	wantCode(t, err, codes.Internal, "join stopped before activation")
	j.teams.onEnsure = nil
	rowOn := func() bool { _, staged := j.teams.ensured["fay"]; return staged && !j.teams.disabled["fay"] }
	if st := j.membership(fay); st != "joining" || rowOn() {
		t.Fatalf("after a stop before activation: membership %s, row enabled %v", st, rowOn())
	}
	if _, err := j.st.DB().Exec(`UPDATE team_invite SET revoked_at = ? WHERE id = ?`, j.clock, fid); err != nil {
		t.Fatal(err)
	}
	n, err := j.st.SweepJoining(ctxFrom("10.6.0.1", ""), j.clock)
	if err != nil || n != 1 {
		t.Fatalf("sweep = %d, %v", n, err)
	}
	var left int
	if err := j.st.DB().Get(&left, `SELECT COUNT(*) FROM team_member m JOIN platform_user u ON u.id = m.user_id WHERE u.email = ?`, fay); err != nil || left != 0 {
		t.Fatalf("reservations of fay after the sweep: %d, %v", left, err)
	}
	_, err = j.teamSignIn("10.6.0.6", fay, "fay-password-1")
	wantKey(t, err, codes.PermissionDenied, "no_access", "team sign-in after the sweep") // the right password, no membership (D3)
	if rowOn() {
		t.Fatal("a swept reservation's row was enabled")
	}
}

// TestInviteForActiveMemberRefused (finding 1): an invite for someone who is already an active
// member is refused after the password check and changes nothing: no reservation, no re-stage of
// their row with the invite's rights, so a later revoke cannot leave those rights behind.
func TestInviteForActiveMemberRefused(t *testing.T) {
	j := newJoinTeam(t, "active-team")
	const gus = "delivered+b3active-gus@resend.dev"
	tok, _ := j.invite(gus, `[{"section":"products","access":"read"}]`)
	if _, err := j.svc.AcceptInvite(ctxFrom("10.7.0.1", ""), &auth.AcceptInviteRequest{Token: tok, Password: "gus-password-1", Handle: "gus", TermsAccepted: true, Challenge: hsChallenge}); err != nil {
		t.Fatal(err)
	}
	before := j.teams.ensured["gus"]
	stages := 0
	j.teams.onEnsure = func(string) error { stages++; return nil }
	wtok, wid := j.invite(gus, `[{"section":"accounts","access":"write"}]`)
	_, err := j.svc.AcceptInvite(ctxFrom("10.7.0.2", ""), &auth.AcceptInviteRequest{Token: wtok, Password: "not-gus-password", Challenge: hsChallenge})
	wantCode(t, err, codes.Unauthenticated, "wrong password on an active member's invite")
	_, err = j.svc.AcceptInvite(ctxFrom("10.7.0.3", ""), &auth.AcceptInviteRequest{Token: wtok, Password: "gus-password-1", Challenge: hsChallenge})
	if status.Code(err) != codes.FailedPrecondition || status.Convert(err).Message() != "already_member" {
		t.Fatalf("invite for an active member = %v", err)
	}
	var accepted int
	if err := j.st.DB().Get(&accepted, `SELECT COUNT(*) FROM team_invite WHERE id = ? AND accepted_at IS NOT NULL`, wid); err != nil || accepted != 0 {
		t.Fatalf("refused invite accepted = %d, %v", accepted, err)
	}
	if after := j.teams.ensured["gus"]; stages != 0 || len(after) != 1 || after[0] != before[0] || j.teams.disabled["gus"] || j.teams.pending["gus"] {
		t.Fatalf("active member's row changed: stages %d, rights %v, disabled %v, staged %v", stages, after, j.teams.disabled["gus"], j.teams.pending["gus"])
	}
	if st := j.membership(gus); st != "active" {
		t.Fatalf("membership after the refused invite = %s", st)
	}
}

// TestInviteRemovalBeforeEnableKeepsRowOff (finding 2): the member is removed (control plane
// removed + team row disabled, which clears the marker) after the finishing path read the active
// membership but before the team-side enable. Neither the join's last step nor the sign-in heal
// re-enables the row, and no team token is issued.
func TestInviteRemovalBeforeEnableKeepsRowOff(t *testing.T) {
	j := newJoinTeam(t, "remove-team")
	removeDuringEnable := func(email, handle string) func(string) error {
		return func(string) error {
			j.remove(email)
			j.teams.adminDisable(handle) // under the fake's lock: the caller holds it
			return nil
		}
	}
	// The join's own step 4.
	const hal = "delivered+b3remove-hal@resend.dev"
	tok, _ := j.invite(hal, writeProducts)
	j.teams.onEnable = removeDuringEnable(hal, "hal")
	if _, err := j.svc.AcceptInvite(ctxFrom("10.8.0.1", ""), &auth.AcceptInviteRequest{Token: tok, Password: "hal-password-1", Handle: "hal", TermsAccepted: true, Challenge: hsChallenge}); err != nil {
		t.Fatalf("accept: %v", err)
	}
	j.teams.onEnable = nil
	if !j.teams.disabled["hal"] {
		t.Fatal("step 4 re-enabled the row of a member removed during it")
	}
	_, err := j.teamSignIn("10.8.0.2", hal, "hal-password-1")
	wantKey(t, err, codes.PermissionDenied, "no_access", "team sign-in of a member removed during step 4") // D3

	// The sign-in heal: step 4 failed, then the removal lands between the membership re-read and
	// the enable.
	const ivy = "delivered+b3remove-ivy@resend.dev"
	itok, _ := j.invite(ivy, writeProducts)
	j.teams.onEnable = func(string) error { return errors.New("team database down") }
	if _, err := j.svc.AcceptInvite(ctxFrom("10.8.0.3", ""), &auth.AcceptInviteRequest{Token: itok, Password: "ivy-password-1", Handle: "ivy", TermsAccepted: true, Challenge: hsChallenge}); err != nil {
		t.Fatalf("accept: %v", err)
	}
	// Entry now holds the membership lock during the heal. A concurrent removal
	// must wait for commit, then invalidate even the freshly issued child.
	var uid int64
	if err := j.st.DB().Get(&uid, "SELECT id FROM platform_user WHERE email = ?", ivy); err != nil {
		t.Fatal(err)
	}
	removed := make(chan error, 1)
	j.teams.onEnable = func(string) error {
		go func() {
			_, err := j.st.DB().Exec("UPDATE team_member SET status = 'removed' WHERE team_id = ? AND user_id = ?", j.teamID, uid)
			removed <- err
		}()
		select {
		case err := <-removed:
			t.Fatalf("removal finished inside entry: %v", err)
		case <-time.After(300 * time.Millisecond):
		}
		return nil
	}
	si, err := j.teamSignIn("10.8.0.4", ivy, "ivy-password-1")
	j.teams.onEnable = nil
	if err != nil || si.GetToken() == "" {
		t.Fatalf("entry before removal: %v", err)
	}
	select {
	case err := <-removed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("membership removal did not finish")
	}
	var sid string
	if err := j.st.DB().Get(&sid, "SELECT sid FROM user_session WHERE user_id = ? AND team_id = ? AND aud = 'team'", uid, j.teamID); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := j.st.TeamSession(t.Context(), sid, uid, j.teamID); err != nil || ok {
		t.Fatalf("session after removal: live=%v err=%v", ok, err)
	}
	_, err = j.teamSignIn("10.8.0.5", ivy, "ivy-password-1")
	wantKey(t, err, codes.PermissionDenied, "no_access", "workspace entry after removal")
}

// TestInviteAdminDisableAfterJoinSticks (finding 3): the join's enable commits in the team database
// but its answer is lost, so the control plane never learns the join finished; an admin then
// disables the row. The next platform sign-in does not reverse the admin's decision: the marker
// went with the enable, and the admin's disable would have cleared it anyway.
func TestInviteAdminDisableAfterJoinSticks(t *testing.T) {
	j := newJoinTeam(t, "disable-team")
	const jon = "delivered+b3disable-jon@resend.dev"
	tok, _ := j.invite(jon, writeProducts)
	j.teams.loseEnableResult = true
	if _, err := j.svc.AcceptInvite(ctxFrom("10.9.0.1", ""), &auth.AcceptInviteRequest{Token: tok, Password: "jon-password-1", Handle: "jon", TermsAccepted: true, Challenge: hsChallenge}); err != nil {
		t.Fatal(err)
	}
	j.teams.loseEnableResult = false
	if j.teams.disabled["jon"] || j.teams.pending["jon"] {
		t.Fatalf("after the join: row disabled %v staged %v", j.teams.disabled["jon"], j.teams.pending["jon"])
	}
	j.teams.mu.Lock()
	j.teams.adminDisable("jon")
	j.teams.mu.Unlock()
	_, err := j.teamSignIn("10.9.0.2", jon, "jon-password-1")
	wantKey(t, err, codes.PermissionDenied, "no_access", "workspace entry after disable")
	if !j.teams.disabled["jon"] {
		t.Fatal("a sign-in reversed the admin's disable")
	}
}
