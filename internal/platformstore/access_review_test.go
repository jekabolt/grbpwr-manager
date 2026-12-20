package platformstore_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
)

// userID reads the platform user id of a handle.
func userID(t *testing.T, st *platformstore.Store, handle string) int64 {
	t.Helper()
	var id int64
	if err := st.DB().Get(&id, `SELECT id FROM platform_user WHERE handle = ?`, handle); err != nil {
		t.Fatal(err)
	}
	return id
}

// credGen reads a platform user's credential generation.
func credGen(t *testing.T, st *platformstore.Store, uid int64) int64 {
	t.Helper()
	var g int64
	if err := st.DB().Get(&g, `SELECT credential_gen FROM platform_user WHERE id = ?`, uid); err != nil {
		t.Fatal(err)
	}
	return g
}

// TestTeamOneLegacyTokensDieWithEveryChange: a team #1 member's legacy token carries no session, so
// every change of their role, rights or membership advances their credential generation in the same
// transaction (the edge refuses an old one); a same-role call changes nothing, and other teams have
// no legacy tokens to retire. After the removal the old entry is closed: no generation matches, the
// legacy login is disabled, no password is set through it and creating the account again is refused
// without touching the person's password.
func TestTeamOneLegacyTokensDieWithEveryChange(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	_, bob, op := seedConsole(t, st)
	boss, helper := userID(t, st, "boss"), userID(t, st, "helper")
	now := time.Now().UTC()
	by := func(actor platformstore.Actor, team, target int64) platformstore.MemberChangeParams {
		return platformstore.MemberChangeParams{TeamID: team, UserID: target, Actor: actor,
			MirrorOwners: platformstore.Mirror(boss, helper), Now: now}
	}
	bossA, opA := platformstore.Actor{UserID: boss}, platformstore.Actor{UserID: op, Operator: true}
	g := credGen(t, st, helper)
	step := func(what string, want int64) {
		t.Helper()
		if got := credGen(t, st, helper); got != want {
			t.Fatalf("%s: generation %d, want %d", what, got, want)
		}
		if got, err := st.LegacyCredGen(ctx, "helper"); err != nil || got != want {
			t.Fatalf("%s: LegacyCredGen %d %v, want %d", what, got, err, want)
		}
	}

	if _, err := st.RevokeMemberSessions(ctx, by(bossA, tenant.TeamOneID, helper), nil); err != nil {
		t.Fatal(err)
	}
	step("rights cut", g+1)
	if _, err := st.SetMemberRole(ctx, by(bossA, tenant.TeamOneID, helper), "member"); err != nil {
		t.Fatal(err)
	}
	step("same role", g+1)
	if _, err := st.SetMemberRole(ctx, by(bossA, tenant.TeamOneID, helper), "owner"); err != nil {
		t.Fatal(err)
	}
	step("promotion", g+2)
	// Team #1 has no recorded creator: nobody is guarded, an owner demotes another owner.
	if _, err := st.SetMemberRole(ctx, by(bossA, tenant.TeamOneID, helper), "member"); err != nil {
		t.Fatalf("no creator: an owner demotes another owner: %v", err)
	}
	step("demotion", g+3)
	// An operator's change moves it too.
	if _, err := st.SetMemberRole(ctx, by(opA, tenant.TeamOneID, helper), "owner"); err != nil {
		t.Fatal(err)
	}
	step("operator promotion", g+4)

	// Team 2: sessions only, no generation moves.
	bobGen := credGen(t, st, bob)
	if _, err := st.RevokeMemberSessions(ctx, by(opA, 2, bob), nil); err != nil {
		t.Fatal(err)
	}
	if got := credGen(t, st, bob); got != bobGen {
		t.Fatalf("team 2 rights cut moved the generation: %d → %d", bobGen, got)
	}

	// Removed: generation advanced, then no token of any generation is accepted.
	if _, err := st.RemoveMember(ctx, by(bossA, tenant.TeamOneID, helper)); err != nil {
		t.Fatal(err)
	}
	if got := credGen(t, st, helper); got != g+5 {
		t.Fatalf("removal: generation %d, want %d", got, g+5)
	}
	if got, err := st.LegacyCredGen(ctx, "helper"); err != nil || got != platformstore.LegacyGenGone {
		t.Fatalf("removed: LegacyCredGen %d %v", got, err)
	}
	cred, linked, err := st.TeamOneCredentials(ctx, "helper")
	if err != nil || !linked || !cred.Disabled {
		t.Fatalf("removed: legacy login %+v linked=%v %v", cred, linked, err)
	}
	var hash string
	if err := st.DB().Get(&hash, `SELECT password_hash FROM platform_user WHERE id = ?`, helper); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetPasswordAndRevokeSessions(ctx, teamOneChange("helper", "h-new", sameHash(hash), now)); !errors.Is(err, platformstore.ErrNotMember) {
		t.Fatalf("removed: password change through the old entry: %v", err)
	}
	if _, err := st.LinkTeamOneAdmin(ctx, "helper", "h-takeover", false, now); !errors.Is(err, platformstore.ErrHandleTaken) {
		t.Fatalf("removed: account created again: %v", err)
	}
	if _, err := st.ResetTeamOneByAdmin(ctx, platformstore.AccountGuard{TeamID: tenant.TeamOneID, Handle: "helper", Actor: bossA}, "h-reset", platformstore.TeamOneSet{}, now); !errors.Is(err, platformstore.ErrNotMember) {
		t.Fatalf("removed: password reset by an owner: %v", err)
	}
	wrote := false
	letIn := platformstore.AccountGuard{TeamID: tenant.TeamOneID, Handle: "helper", Actor: bossA, LetsIn: true}
	if err := st.GuardAccountWrite(ctx, letIn, func() error { wrote = true; return nil }); !errors.Is(err, platformstore.ErrNotMember) || wrote {
		t.Fatalf("removed: enabled through the old screen: %v wrote=%v", err, wrote)
	}
	letIn.LetsIn = false
	if err := st.GuardAccountWrite(ctx, letIn, func() error { wrote = true; return nil }); err != nil || !wrote {
		t.Fatalf("removed: a disable or delete still runs: %v wrote=%v", err, wrote)
	}
	var after struct {
		Hash string `db:"password_hash"`
		Gen  int64  `db:"credential_gen"`
	}
	if err := st.DB().Get(&after, `SELECT password_hash, credential_gen FROM platform_user WHERE id = ?`, helper); err != nil {
		t.Fatal(err)
	}
	if after.Hash != hash || after.Gen != g+5 {
		t.Fatalf("removed person's password touched: %+v", after)
	}
}

// TestMemberPasswordResetGuarded: an owner's reset of another team #1 member's password passes the
// creator guard under the team lock — with no creator recorded one owner resets another; the
// recorded creator is reset only by themself or an operator — and a reset ends the old entry
// (generation, sessions).
func TestMemberPasswordResetGuarded(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	_, _, op := seedConsole(t, st)
	boss, helper := userID(t, st, "boss"), userID(t, st, "helper")
	if _, err := st.DB().Exec(`INSERT INTO platform_user (id, email, handle, password_hash, status) VALUES (110, 'deputy@x.io', 'deputy', 'h-deputy', 'active')`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`INSERT INTO team_member (team_id, user_id, role, status) VALUES (1, 110, 'owner', 'active')`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`INSERT INTO user_session (sid, user_id, team_id, aud) VALUES ('shel0000000000000000000000000000', ?, 1, 'team')`, helper); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	reset := func(actor platformstore.Actor, handle string) (platformstore.CredentialChange, error) {
		return st.ResetTeamOneByAdmin(ctx, platformstore.AccountGuard{TeamID: tenant.TeamOneID, Handle: handle, Actor: actor}, "h-reset-"+handle, platformstore.TeamOneSet{}, now)
	}
	bossA, deputyA := platformstore.Actor{UserID: boss}, platformstore.Actor{UserID: 110}

	// No creator recorded (team #1): one owner resets another owner's password.
	if _, err := reset(deputyA, "boss"); err != nil {
		t.Fatalf("no creator recorded: an owner resets another owner: %v", err)
	}
	// A member is reset; the old entry dies with it.
	g := credGen(t, st, helper)
	c, err := reset(deputyA, "helper")
	if err != nil || c.Gen != g+1 || len(c.SIDs) != 1 {
		t.Fatalf("owner resets a member: %+v %v", c, err)
	}
	// The operator records boss as the creator: deputy is refused on boss, boss resets deputy.
	if _, _, err := st.SetTeamCreator(ctx, tenant.TeamOneID, "boss"); err != nil {
		t.Fatal(err)
	}
	if _, err := reset(deputyA, "boss"); !errors.Is(err, platformstore.ErrCreatorTarget) {
		t.Fatalf("another owner resets the creator: %v", err)
	}
	if _, err := reset(bossA, "deputy"); err != nil {
		t.Fatalf("the creator resets another owner: %v", err)
	}
	// Themself, and an operator, may.
	if _, err := reset(bossA, "boss"); err != nil {
		t.Fatalf("the creator resets themself: %v", err)
	}
	if _, err := reset(platformstore.Actor{UserID: op, Operator: true}, "boss"); err != nil {
		t.Fatalf("an operator resets the creator: %v", err)
	}
	// A member is no owner: people changes are an owner's.
	if _, err := reset(platformstore.Actor{UserID: helper}, "deputy"); !errors.Is(err, platformstore.ErrNotOwner) {
		t.Fatalf("a member resets an owner: %v", err)
	}
	// An admins row nobody on the platform stands behind is not linked.
	if _, err := reset(bossA, "nobody"); !errors.Is(err, platformstore.ErrUserNotFound) {
		t.Fatalf("unlinked: %v", err)
	}
}

// TestNoLiveCreatorGuardsEveryOwner: a creator record that no longer names an active member with an
// active account — the creator left, was removed, deleted or disabled their account — counts as no
// creator: every owner is guarded from the others (people changes and the people screen's password
// set) until an operator records a new one. An empty record guards nobody.
func TestNoLiveCreatorGuardsEveryOwner(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	ann, _, _ := seedConsole(t, st)
	for _, q := range []string{
		`INSERT INTO platform_user (id, email, handle, password_hash, status) VALUES (104, 'carl@x.io', 'carl', 'h', 'active'), (105, 'dave@x.io', 'dave', 'h', 'active')`,
		`INSERT INTO team_member (team_id, user_id, role, status) VALUES (2, 104, 'owner', 'active'), (2, 105, 'owner', 'active')`,
	} {
		if _, err := st.DB().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	setCreator(t, st, 2, ann)
	const carl, dave = int64(104), int64(105)
	now := time.Now().UTC()
	by := func(actor, target int64) platformstore.MemberChangeParams {
		return platformstore.MemberChangeParams{TeamID: 2, UserID: target, Actor: platformstore.Actor{UserID: actor},
			MirrorOwners: platformstore.Mirror(ann, carl, dave), Now: now}
	}
	guarded := func(handle string) bool {
		t.Helper()
		members, err := st.TeamMembers(ctx, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range members {
			if m.Handle == handle {
				return m.Guarded()
			}
		}
		t.Fatalf("%s not listed", handle)
		return false
	}
	if guarded("carl") {
		t.Fatal("a live creator: another owner is not guarded")
	}
	setPw := func(actor, target int64) error {
		_, err := st.SetMemberPassword(ctx, platformstore.MemberPasswordParams{TeamID: 2, UserID: target,
			Actor: platformstore.Actor{UserID: actor}, Now: now, Hash: "h-set"})
		return err
	}
	if err := setPw(dave, ann); !errors.Is(err, platformstore.ErrCreatorTarget) {
		t.Fatalf("an owner sets the creator's password: %v", err)
	}
	for _, c := range []struct {
		what, gone, back string
	}{
		{"account deleted", `UPDATE platform_user SET status = 'deleted' WHERE id = 101`, `UPDATE platform_user SET status = 'active' WHERE id = 101`},
		{"account disabled", `UPDATE platform_user SET status = 'disabled' WHERE id = 101`, `UPDATE platform_user SET status = 'active' WHERE id = 101`},
		{"membership frozen", `UPDATE team_member SET status = 'frozen' WHERE team_id = 2 AND user_id = 101`, `UPDATE team_member SET status = 'active' WHERE team_id = 2 AND user_id = 101`},
		// A creator who is now a member (demoted themself, or came back by an invite as a member) is not
		// live either (Codex on #183, finding 1).
		{"creator now a member", `UPDATE team_member SET role = 'member' WHERE team_id = 2 AND user_id = 101`, `UPDATE team_member SET role = 'owner' WHERE team_id = 2 AND user_id = 101`},
	} {
		if _, err := st.DB().Exec(c.gone); err != nil {
			t.Fatal(err)
		}
		if !guarded("carl") {
			t.Fatalf("%s: the other owners must be guarded", c.what)
		}
		if _, err := st.SetMemberRole(ctx, by(dave, carl), "member"); !errors.Is(err, platformstore.ErrNoCreator) {
			t.Fatalf("%s: an owner demotes another owner: %v", c.what, err)
		}
		if err := setPw(dave, carl); !errors.Is(err, platformstore.ErrNoCreator) {
			t.Fatalf("%s: an owner sets another owner's password: %v", c.what, err)
		}
		// The recorded creator stays guarded from the other owners, whatever their state.
		if err := setPw(dave, ann); !errors.Is(err, platformstore.ErrCreatorTarget) && !errors.Is(err, platformstore.ErrNotMember) {
			t.Fatalf("%s: an owner sets the recorded creator's password: %v", c.what, err)
		}
		if c.what == "creator now a member" {
			if err := setPw(dave, ann); !errors.Is(err, platformstore.ErrCreatorTarget) {
				t.Fatalf("a demoted creator: an owner sets their password: %v", err)
			}
			if _, err := st.RemoveMember(ctx, by(dave, ann)); !errors.Is(err, platformstore.ErrCreatorTarget) {
				t.Fatalf("a demoted creator: an owner removes them: %v", err)
			}
			if _, err := st.RevokeMemberSessions(ctx, by(dave, ann), nil); !errors.Is(err, platformstore.ErrCreatorTarget) {
				t.Fatalf("a demoted creator: an owner cuts their rights: %v", err)
			}
		}
		if _, err := st.DB().Exec(c.back); err != nil {
			t.Fatal(err)
		}
	}
	// The creator leaves the team themself.
	if _, err := st.RemoveMember(ctx, by(ann, ann)); err != nil {
		t.Fatal(err)
	}
	if !guarded("carl") || !guarded("dave") {
		t.Fatal("the creator left: every owner must be guarded")
	}
	if _, err := st.RemoveMember(ctx, by(dave, carl)); !errors.Is(err, platformstore.ErrNoCreator) {
		t.Fatalf("the creator left: an owner removes another owner: %v", err)
	}
	if _, err := st.RevokeMemberSessions(ctx, by(dave, carl), nil); !errors.Is(err, platformstore.ErrOwnerTarget) {
		t.Fatalf("an owner's rights are not written: %v", err)
	}
	// The operator records a new creator: the normal rule again.
	if _, _, err := st.SetTeamCreator(ctx, 2, "dave"); err != nil {
		t.Fatal(err)
	}
	if guarded("carl") {
		t.Fatal("a new live creator: another owner is not guarded")
	}
	if _, err := st.SetMemberRole(ctx, by(dave, carl), "member"); err != nil {
		t.Fatalf("the new creator demotes an owner: %v", err)
	}
	// No creator recorded at all: owners act on each other as owners.
	if _, err := st.SetMemberRole(ctx, by(dave, carl), "owner"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`UPDATE team SET created_by = NULL WHERE id = 2`); err != nil {
		t.Fatal(err)
	}
	if guarded("carl") || guarded("dave") {
		t.Fatal("no creator recorded: no owner is guarded")
	}
	if err := setPw(carl, dave); err != nil {
		t.Fatalf("no creator recorded: an owner sets another owner's password: %v", err)
	}
	if _, err := st.SetMemberRole(ctx, by(carl, dave), "member"); err != nil {
		t.Fatalf("no creator recorded: an owner demotes another owner: %v", err)
	}
}

// TestAccountWriteSerialisedWithSetTeamCreator: a legacy account write and SetTeamCreator take the
// same team lock, so the guard judges the creator the write commits under: a creator recorded while
// the write is in flight waits for it, and the next write sees the new creator.
func TestAccountWriteSerialisedWithSetTeamCreator(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	ann, _, _ := seedConsole(t, st)
	for _, q := range []string{
		`INSERT INTO platform_user (id, email, handle, password_hash, status) VALUES (104, 'carl@x.io', 'carl', 'h', 'active'), (105, 'dave@x.io', 'dave', 'h', 'active')`,
		`INSERT INTO team_member (team_id, user_id, role, status) VALUES (2, 104, 'owner', 'active'), (2, 105, 'owner', 'active')`,
	} {
		if _, err := st.DB().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	setCreator(t, st, 2, ann)
	g := platformstore.AccountGuard{TeamID: 2, Handle: "dave", Actor: platformstore.Actor{UserID: 104}}
	var recorded atomic.Bool
	done := make(chan error, 1)
	err := st.GuardAccountWrite(ctx, g, func() error {
		go func() {
			_, _, err := st.SetTeamCreator(ctx, 2, "dave")
			recorded.Store(true)
			done <- err
		}()
		time.Sleep(300 * time.Millisecond)
		if recorded.Load() {
			t.Error("the creator was recorded while the guarded write was in flight")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("the write judged under the creator before: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("SetTeamCreator after the write: %v", err)
	}
	if err := st.GuardAccountWrite(ctx, g, func() error { return nil }); !errors.Is(err, platformstore.ErrCreatorTarget) {
		t.Fatalf("the next write on the new creator: %v", err)
	}
}
