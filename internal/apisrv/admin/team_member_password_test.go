package admin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/auth/pwhash"
	mocks "github.com/jekabolt/grbpwr-manager/internal/dependency/mocks"
	"github.com/jekabolt/grbpwr-manager/internal/feature"
	"github.com/jekabolt/grbpwr-manager/internal/platformauth"
	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	"github.com/jekabolt/grbpwr-manager/internal/tenantbind"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/status"
)

type memberPasswordCall struct {
	handle  string
	sids    []string
	teamOne bool
}

type fakeMemberPasswordHooks struct{ calls []memberPasswordCall }

func (f *fakeMemberPasswordHooks) MemberPasswordSet(_ context.Context, handle, _ string, sids []string, teamOne bool) {
	f.calls = append(f.calls, memberPasswordCall{handle, sids, teamOne})
}

func TestUnitMemberPasswordGuard(t *testing.T) {
	var g memberPasswordGuard
	defer g.stop()
	for i := 0; i < memberPasswordCalls; i++ {
		require.True(t, g.allow("2:101"), "call %d", i)
	}
	require.False(t, g.allow("2:101"), "the hourly window is spent")
	require.True(t, g.allow("2:102"), "another caller has its own window")
	require.True(t, g.allow("3:101"), "the same caller in another team has its own window")
	g.stop()
	g.stop() // idempotent
}

// An owner's password actions on a member (accounts-flow S2), on a real control plane.
func TestTeamMemberPasswordFlow(t *testing.T) {
	st := membersStore(t)
	cfg := platformstore.Config{BaseDomain: "beta.lekalo.studio", TokenPepper: strings.Repeat("p", 32)}
	b, err := tenantbind.New(tenant.TeamOne("grbpwr_test"))
	require.NoError(t, err)
	b.UsePlatform(st, cfg)
	adm := mocks.NewMockAdmin(t)
	repo := mocks.NewMockRepository(t)
	repo.EXPECT().Admin().Return(adm).Maybe()
	adm.EXPECT().ListAccounts(mock.Anything).Return(nil, nil).Maybe()
	ph, err := pwhash.New(16, 1000)
	require.NoError(t, err)
	s := &Server{repo: repo, pwhash: ph}
	defer s.StopRateLimiter()
	s.SetSessionInvalidator(b.InvalidateSession)
	s.SetPlatform(st, cfg)
	hooks := &fakeMemberPasswordHooks{}
	s.SetMemberPasswordHooks(hooks)

	acme := tenant.Team{ID: 2, Slug: "acme", Name: "Acme", DBName: "lk_t_acme0001", Status: tenant.StatusActive}
	as := func(team tenant.Team, handle string, uid int64, role string) context.Context {
		ctx := authsrv.PutAdminUsername(context.Background(), handle)
		ctx = authsrv.PutWorkspace(ctx, authsrv.Workspace{Team: team, Role: role, UserID: uid, Features: []feature.Key{feature.Products}})
		return tenant.With(ctx, team)
	}
	ann, bob := as(acme, "ann", 101, "owner"), as(acme, "bob", 102, "member")
	msg := func(err error) string {
		if err == nil {
			return "OK"
		}
		return status.Code(err).String() + " " + status.Convert(err).Message()
	}
	exec := func(q string, args ...any) {
		t.Helper()
		_, err := st.DB().Exec(q, args...)
		require.NoError(t, err)
	}
	count := func(q string, args ...any) int {
		t.Helper()
		var n int
		require.NoError(t, st.DB().Get(&n, q, args...))
		return n
	}
	set := func(ctx context.Context, user, pw string) error {
		_, err := s.SetTeamMemberPassword(ctx, &pb_admin.SetTeamMemberPasswordRequest{Username: user, NewPassword: pw})
		return err
	}
	reset := func(ctx context.Context, user string) error {
		_, err := s.SendTeamMemberPasswordReset(ctx, &pb_admin.SendTeamMemberPasswordResetRequest{Username: user})
		return err
	}
	flags := func(ctx context.Context) map[string][2]bool {
		t.Helper()
		list, err := s.ListTeamMembers(ctx, &pb_admin.ListTeamMembersRequest{})
		require.NoError(t, err)
		out := map[string][2]bool{}
		for _, m := range list.Members {
			out[m.Username] = [2]bool{m.CanResetPassword, m.CanSetPassword}
		}
		return out
	}
	// freshWindow starts the callers' hourly window over (the test makes more calls than one hour
	// allows; TestUnitMemberPasswordGuard covers the window itself).
	freshWindow := func() {
		s.memberPasswordRuns.mu.Lock()
		if h := s.memberPasswordRuns.hourly; h != nil {
			h.Stop()
		}
		s.memberPasswordRuns.hourly = nil
		s.memberPasswordRuns.mu.Unlock()
	}
	linkOf := func(payload string) string {
		t.Helper()
		var l struct {
			Link string `json:"link"`
		}
		require.NoError(t, json.Unmarshal([]byte(payload), &l))
		return l.Link
	}
	hashOf := func(uid int64) string {
		t.Helper()
		var h string
		require.NoError(t, st.DB().Get(&h, `SELECT password_hash FROM platform_user WHERE id = ?`, uid))
		return h
	}

	// The people list: an owner may do both for each other member; nobody for themself; a member
	// sees neither.
	require.Equal(t, map[string][2]bool{"ann": {false, false}, "bob": {true, true}, "carl": {true, true}}, flags(ann))
	require.Equal(t, map[string][2]bool{"ann": {false, false}, "bob": {false, false}, "carl": {false, false}}, flags(bob))

	// Shared refusals, both RPCs.
	for name, call := range map[string]func(context.Context, string) error{
		"set":   func(ctx context.Context, u string) error { return set(ctx, u, "long-enough-pw") },
		"reset": reset,
	} {
		require.Equal(t, "PermissionDenied owner_only", msg(call(bob, "carl")), name)
		require.Equal(t, "FailedPrecondition self", msg(call(ann, "ann")), name)
		require.Equal(t, "NotFound not_member", msg(call(ann, "zed")), name)
		require.Equal(t, "NotFound not_member", msg(call(ann, "boss")), name+": a member of another team only")
	}
	require.Equal(t, "InvalidArgument bad_password", msg(set(ann, "carl", "short")))
	require.Equal(t, "InvalidArgument bad_password", msg(set(ann, "carl", strings.Repeat("x", 257))))
	require.Empty(t, hooks.calls)

	// Set: new hash, credential generation + 1, every session of the member ended, the letter by
	// the owner's name in this team, an audit row.
	gen0 := count(`SELECT credential_gen FROM platform_user WHERE id = 103`)
	exec(`INSERT INTO user_session (sid, user_id, team_id, aud) VALUES ('scarlroot00000000000000000000000', 103, NULL, 'root')`)
	require.Equal(t, "OK", msg(set(ann, "carl", "carl-new-password")))
	require.NoError(t, ph.Validate("carl-new-password", hashOf(103)))
	require.Equal(t, gen0+1, count(`SELECT credential_gen FROM platform_user WHERE id = 103`))
	require.Zero(t, count(`SELECT COUNT(*) FROM user_session WHERE user_id = 103 AND revoked_at IS NULL`))
	require.Equal(t, 1, count(`SELECT COUNT(*) FROM user_session WHERE user_id = 102 AND revoked_at IS NULL`), "bob keeps his session")
	require.Len(t, hooks.calls, 1)
	require.Equal(t, "carl", hooks.calls[0].handle)
	require.ElementsMatch(t, []string{"scarl000000000000000000000000000", "scarlroot00000000000000000000000"}, hooks.calls[0].sids)
	require.False(t, hooks.calls[0].teamOne)
	var payload string
	require.NoError(t, st.DB().Get(&payload, `SELECT payload FROM platform_email WHERE to_email = 'carl@x.io' AND template = 'password_set'`))
	require.Contains(t, payload, `"from": "Acme"`, "no name on the profile: the letter says the team, never a login")
	require.NotContains(t, payload, `"from": "ann"`)
	require.Contains(t, payload, `"team_name": "Acme"`)
	require.Contains(t, payload, `"link": "https://beta.lekalo.studio/acme/"`)
	require.NotContains(t, payload, "carl-new-password")
	require.Equal(t, 1, count(`SELECT COUNT(*) FROM platform_email WHERE to_email = 'carl@x.io' AND template = 'password_set' AND team_id IS NULL`),
		"a letter about the account's own security goes whatever becomes of the team")
	require.Equal(t, 1, count(`SELECT COUNT(*) FROM platform_audit WHERE action = 'member_password_set' AND actor_user_id = 101 AND team_id = 2
 AND JSON_UNQUOTE(JSON_EXTRACT(detail, '$.handle')) = 'carl'`))

	// The member is in another team: the set is refused with one word, nothing changes, the list
	// says so; the reset is still offered. Every state of that other membership but removed counts,
	// whatever that team's status.
	exec(`INSERT INTO team (id, slug, name, db_name, status) VALUES (3, 'other', 'Other', 'lk_t_other0001', 'active')`)
	exec(`INSERT INTO team_member (team_id, user_id, role, status) VALUES (3, 102, 'member', 'active')`)
	bobHash, bobGen := hashOf(102), count(`SELECT credential_gen FROM platform_user WHERE id = 102`)
	for _, state := range []struct{ member, team string }{
		{"active", "active"}, {"joining", "active"}, {"frozen", "active"}, {"active", "suspended"}, {"active", "deleted"}, {"active", "pending"},
	} {
		exec(`UPDATE team_member SET status = ? WHERE team_id = 3 AND user_id = 102`, state.member)
		exec(`UPDATE team SET status = ? WHERE id = 3`, state.team)
		err := set(ann, "bob", "bob-new-password")
		require.Equal(t, "FailedPrecondition other_team", msg(err), "%+v", state)
		require.Empty(t, status.Convert(err).Details(), "the refusal carries nothing about the other team")
		require.Equal(t, [2]bool{true, false}, flags(ann)["bob"], "%+v", state)
	}
	require.Equal(t, bobHash, hashOf(102))
	require.Equal(t, bobGen, count(`SELECT credential_gen FROM platform_user WHERE id = 102`))
	require.Equal(t, 1, count(`SELECT COUNT(*) FROM user_session WHERE user_id = 102 AND revoked_at IS NULL`))
	require.Len(t, hooks.calls, 1)
	// Removed from the other team: allowed again.
	exec(`UPDATE team_member SET status = 'removed' WHERE team_id = 3 AND user_id = 102`)
	require.Equal(t, [2]bool{true, true}, flags(ann)["bob"])
	require.Equal(t, "OK", msg(set(ann, "bob", "bob-new-password")))
	require.NoError(t, ph.Validate("bob-new-password", hashOf(102)))

	// A platform operator is never set by a team owner.
	exec(`UPDATE platform_user SET is_operator = 1 WHERE id = 103`)
	require.Equal(t, [2]bool{true, false}, flags(ann)["carl"])
	require.Equal(t, "FailedPrecondition other_team", msg(set(ann, "carl", "carl-other-password")))
	exec(`UPDATE platform_user SET is_operator = 0 WHERE id = 103`)

	// No email (every team #1 account; no way to add one exists): no reset, but a set works — the
	// only way back in — sends no letter and marks the account as any set does. With no address
	// the mark cannot lift: a known limit, accepted (the account joins no other team anyway,
	// TestEmaillessAccountJoinsNoOtherTeam).
	exec(`INSERT INTO platform_user (id, email, handle, password_hash, status) VALUES (104, NULL, 'dan', 'h', 'active')`)
	exec(`INSERT INTO team_member (team_id, user_id, role, status) VALUES (2, 104, 'member', 'active')`)
	require.Equal(t, [2]bool{false, true}, flags(ann)["dan"])
	require.Equal(t, "FailedPrecondition no_email", msg(reset(ann, "dan")))
	letters := count(`SELECT COUNT(*) FROM platform_email`)
	require.Equal(t, "OK", msg(set(ann, "dan", "dan-new-password")))
	require.NoError(t, ph.Validate("dan-new-password", hashOf(104)))
	require.Equal(t, letters, count(`SELECT COUNT(*) FROM platform_email`))
	require.Equal(t, 1, count(`SELECT COUNT(*) FROM platform_user WHERE id = 104 AND password_set_team = 2 AND password_set_by = 101`))
	require.Equal(t, 1, count(`SELECT COUNT(*) FROM platform_audit WHERE action = 'member_password_set'
 AND JSON_UNQUOTE(JSON_EXTRACT(detail, '$.handle')) = 'dan' AND JSON_UNQUOTE(JSON_EXTRACT(detail, '$.letter')) = 'false'`))

	// Reset: the «forgot password» letter (link and code), nothing else changes; two an hour to
	// one address, one place below the address's own cap.
	freshWindow()
	carlHash := hashOf(103)
	require.Equal(t, "OK", msg(reset(ann, "carl")))
	require.NoError(t, st.DB().Get(&payload, `SELECT payload FROM platform_email WHERE to_email = 'carl@x.io' AND template = 'reset' ORDER BY id DESC LIMIT 1`))
	require.Regexp(t, `^https://beta\.lekalo\.studio/reset#token=[A-Za-z0-9_-]+&team=acme$`, linkOf(payload),
		"the reset page sends the member back to this team's address")
	require.Contains(t, payload, `"code"`)
	require.Zero(t, count(`SELECT COUNT(*) FROM email_token WHERE user_id = 103 AND purpose = 'reset' AND team_id IS NOT NULL`),
		"the token itself carries no team")
	require.Equal(t, 1, count(`SELECT COUNT(*) FROM email_token WHERE user_id = 103 AND purpose = 'reset' AND used_at IS NULL`))
	require.Equal(t, carlHash, hashOf(103))
	require.Equal(t, 1, count(`SELECT COUNT(*) FROM platform_audit WHERE action = 'member_password_reset' AND actor_user_id = 101`))
	require.Equal(t, "OK", msg(reset(ann, "carl")))
	require.Equal(t, "ResourceExhausted letter_cap", msg(reset(ann, "carl")))
	// A set expires every reset link, and the letters before it hold no place in the cap since the
	// last password change (the window's cap, twice it, still counts them): the person's own
	// «forgot password» goes, on the public path's own cap, then the owner's reset once more, then
	// the owner's cap holds.
	require.Equal(t, "OK", msg(set(ann, "carl", "carl-third-password")))
	require.Zero(t, count(`SELECT COUNT(*) FROM email_token WHERE user_id = 103 AND purpose = 'reset' AND used_at IS NULL`),
		"the set expired the reset links")
	own, err := st.RequestPasswordReset(context.Background(), "carl@x.io", time.Now().UTC(), platformauth.MaxLettersPerEmailHr,
		platformauth.ResetLetter(cfg, "carl@x.io", "", "", time.Now().UTC()))
	require.NoError(t, err)
	require.True(t, own, "the person's own reset letter")
	require.Equal(t, "OK", msg(reset(ann, "carl")))
	require.Equal(t, 1, count(`SELECT COUNT(*) FROM email_token WHERE user_id = 103 AND purpose = 'reset' AND used_at IS NULL`))
	require.Equal(t, 4, count(`SELECT COUNT(*) FROM platform_email WHERE to_email = 'carl@x.io' AND template = 'reset'`))
	require.Equal(t, "ResourceExhausted letter_cap", msg(reset(ann, "carl")))
	// The other team does not matter to a reset.
	exec(`UPDATE team_member SET status = 'active' WHERE team_id = 3 AND user_id = 102`)
	exec(`UPDATE team SET status = 'active' WHERE id = 3`)
	require.Equal(t, "OK", msg(reset(ann, "bob")))

	// A suspended team is read-only (the edge refuses first; the store re-checks).
	exec(`UPDATE team SET status = 'suspended' WHERE id = 2`)
	require.Equal(t, "FailedPrecondition team_read_only", msg(set(ann, "dan", "dan-other-password")))
	require.Equal(t, "FailedPrecondition team_read_only", msg(reset(ann, "carl")))
	exec(`UPDATE team SET status = 'active' WHERE id = 2`)

	// A demoted owner is refused under lock (the workspace still says owner).
	exec(`UPDATE team_member SET role = 'member' WHERE team_id = 2 AND user_id = 101`)
	require.Equal(t, "PermissionDenied owner_only", msg(set(ann, "dan", "dan-other-password")))
	exec(`UPDATE team_member SET role = 'owner' WHERE team_id = 2 AND user_id = 101`)

	// Team #1: the hooks are told to mirror the hash onto the admins row.
	var bossID int64
	require.NoError(t, st.DB().Get(&bossID, `SELECT id FROM platform_user WHERE handle = 'boss'`))
	exec(`INSERT INTO platform_user (id, email, handle, password_hash, status) VALUES (105, 'eve@x.io', 'eve', 'h', 'active')`)
	exec(`INSERT INTO team_member (team_id, user_id, role, status) VALUES (1, 105, 'member', 'active')`)
	one := tenant.TeamOne("grbpwr_test")
	boss := as(one, "boss", bossID, "owner")
	require.Equal(t, "OK", msg(set(boss, "eve", "eve-new-password")))
	last := hooks.calls[len(hooks.calls)-1]
	require.Equal(t, "eve", last.handle)
	require.True(t, last.teamOne)
	require.Equal(t, "OK", msg(reset(boss, "eve")))
	require.NoError(t, st.DB().Get(&payload, `SELECT payload FROM platform_email WHERE to_email = 'eve@x.io' AND template = 'reset'`))
	require.Regexp(t, `&team=grbpwr$`, linkOf(payload), "team #1's reserved address still comes back")

	// One caller's hourly window, as the client sees it.
	freshWindow()
	for i := 0; i < memberPasswordCalls; i++ {
		require.Equal(t, "FailedPrecondition no_email", msg(reset(ann, "dan")), "call %d", i)
	}
	require.Equal(t, "ResourceExhausted rate_limited", msg(reset(ann, "dan")))
	require.Equal(t, "ResourceExhausted rate_limited", msg(set(ann, "dan", "dan-other-password")))
	require.Equal(t, "OK", msg(set(boss, "eve", "eve-other-password")), "another caller is not limited")

	// The team's cap on one member, kept in the control plane: a fresh caller window does not
	// reset it.
	freshWindow()
	require.Equal(t, "OK", msg(set(boss, "eve", "eve-third-password")))
	require.Equal(t, "ResourceExhausted rate_limited", msg(set(boss, "eve", "eve-fourth-password")))
}
