package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	authjwt "github.com/jekabolt/grbpwr-manager/internal/auth/jwt"
	mocks "github.com/jekabolt/grbpwr-manager/internal/dependency/mocks"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/internal/rbac"
	pb_auth "github.com/jekabolt/grbpwr-manager/proto/gen/auth"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// planeUser is one platform user of the fake control plane. teamOne=false: a platform user outside
// team #1 that only shares the handle (someone who signed up on the platform).
type planeUser struct {
	hash     string
	gen      int64
	teamOne  bool
	disabled bool
	// member: the team #1 role is member (zero value: owner)
	member bool
	sids   []string
}

// fakeCreds is the control plane as platformstore.Store answers credentialPlane: every credential
// operation finds the user through team #1 membership, never by bare handle.
type fakeCreds struct {
	users   map[string]*planeUser
	revoked map[string]bool
	err     error
	calls   int
	// sets are the TeamOneSet of every guarded set of someone else's password (ResetTeamOneByAdmin,
	// the master-password change); guards the AccountGuard of every ResetTeamOneByAdmin; refuse is
	// what the store's guard answers them (nil = allowed): the creator, a recorded creator no longer
	// live, a membership no longer active, another team, the cap. Nothing changes then.
	sets   []platformstore.TeamOneSet
	guards []platformstore.AccountGuard
	refuse error
}

func newCreds() *fakeCreds {
	return &fakeCreds{users: map[string]*planeUser{}, revoked: map[string]bool{}}
}

func (f *fakeCreds) change(u *planeUser, hash string) platformstore.CredentialChange {
	u.hash = hash
	u.gen++
	sids := u.sids
	for _, sid := range sids {
		f.revoked[sid] = true
	}
	u.sids = nil
	return platformstore.CredentialChange{Gen: u.gen, SIDs: sids}
}

// SetPasswordAndRevokeSessions judges as the store does: Prove on the account's own hash; the own
// password changes it, the master password alone goes as a guarded set (recorded in sets, refused
// by refuse), nothing else changes anything.
func (f *fakeCreds) SetPasswordAndRevokeSessions(_ context.Context, p platformstore.TeamOneChange) (platformstore.TeamOneChanged, error) {
	f.calls++
	if f.err != nil {
		return platformstore.TeamOneChanged{}, f.err
	}
	u := f.users[p.Handle]
	if u == nil || !u.teamOne {
		return platformstore.TeamOneChanged{}, platformstore.ErrUserNotFound
	}
	if p.Prove == nil {
		return platformstore.TeamOneChanged{}, errors.New("a change without the current password")
	}
	switch p.Prove(u.hash) {
	case platformstore.TeamOneProofOwn:
		return platformstore.TeamOneChanged{CredentialChange: f.change(u, p.Hash)}, nil
	case platformstore.TeamOneProofMaster:
		f.sets = append(f.sets, p.Master)
		if f.refuse != nil {
			return platformstore.TeamOneChanged{}, f.refuse
		}
		return platformstore.TeamOneChanged{CredentialChange: f.change(u, p.Hash), Master: true}, nil
	default:
		return platformstore.TeamOneChanged{}, platformstore.ErrPasswordMismatch
	}
}

// ResetTeamOneByAdmin is the store's guarded reset: the guard first (refuse), then the guarded set.
func (f *fakeCreds) ResetTeamOneByAdmin(_ context.Context, g platformstore.AccountGuard, hash string, by platformstore.TeamOneSet, _ time.Time) (platformstore.CredentialChange, error) {
	f.calls++
	f.guards = append(f.guards, g)
	if f.err != nil {
		return platformstore.CredentialChange{}, f.err
	}
	u := f.users[g.Handle]
	if u == nil || !u.teamOne {
		return platformstore.CredentialChange{}, platformstore.ErrUserNotFound
	}
	f.sets = append(f.sets, by)
	if f.refuse != nil {
		return platformstore.CredentialChange{}, f.refuse
	}
	return f.change(u, hash), nil
}

func (f *fakeCreds) TeamOneCredentials(_ context.Context, handle string) (platformstore.TeamOneCred, bool, error) {
	f.calls++
	if f.err != nil {
		return platformstore.TeamOneCred{}, false, f.err
	}
	u := f.users[handle]
	if u == nil || !u.teamOne {
		return platformstore.TeamOneCred{}, false, nil
	}
	return platformstore.TeamOneCred{Hash: u.hash, Gen: u.gen, Disabled: u.disabled, Owner: !u.member}, true, nil
}

func (f *fakeCreds) LinkTeamOneAdmin(_ context.Context, handle, hash string, _ bool, _ time.Time) (platformstore.CredentialChange, error) {
	f.calls++
	if f.err != nil {
		return platformstore.CredentialChange{}, f.err
	}
	// Any existing platform user — outside team #1 or once in it — keeps their password.
	if f.users[handle] != nil {
		return platformstore.CredentialChange{}, platformstore.ErrHandleTaken
	}
	f.users[handle] = &planeUser{hash: hash, teamOne: true}
	return platformstore.CredentialChange{}, nil
}

// gen is what tenantbind's storePlane.LegacyCredGen answers: the generation of a live team #1
// member, else LegacyGenGone (no platform user in team #1, membership or account not active).
func (f *fakeCreds) gen(handle string) int64 {
	if u := f.users[handle]; u != nil && u.teamOne && !u.disabled {
		return u.gen
	}
	return platformstore.LegacyGenGone
}

// credsEdge caches like tenantbind.Binder: a session it saw live and a handle's generation stay as
// they were until invalidated on this instance (or a token carries a newer generation).
type credsEdge struct {
	*fakeEdge
	creds   *fakeCreds
	cached  map[string]int64
	dropped []string
}

func (e *credsEdge) LegacyCredGen(_ context.Context, handle string, atLeast int64) (int64, error) {
	if g, ok := e.cached[handle]; ok && g >= atLeast {
		return g, nil
	}
	g := e.creds.gen(handle)
	e.cached[handle] = g
	return g, nil
}

func (e *credsEdge) InvalidateSession(sid string) {
	e.dropped = append(e.dropped, sid)
	if e.creds.revoked[sid] {
		e.sessions[sid] = false
	}
}

func (e *credsEdge) InvalidateCredentials(handle string) { delete(e.cached, handle) }

// passwordServer: teams mode, team #1 admin "u" whose tenant admins row holds the hash of password
// and who is linked to a platform user with the same hash (generation 0), sessions "live" + "s2".
func passwordServer(t *testing.T) (*Server, *mocks.MockAdmin, *credsEdge, *fakeCreds) {
	t.Helper()
	as := mocks.NewMockAdmin(t)
	srv, err := New(&Config{
		JWTSecret: jwtSecret, MasterPassword: masterPassword,
		PasswordHasherSaltSize: 16, PasswordHasherIterations: 1000, JWTTTL: "60m",
	}, as)
	require.NoError(t, err)
	creds := newCreds()
	e := &credsEdge{fakeEdge: newEdge(), creds: creds, cached: map[string]int64{}}
	e.sessions["s2"] = true
	srv.SetEdge(e)
	srv.creds = creds
	hash, err := srv.pwhash.HashPassword(password)
	require.NoError(t, err)
	creds.users["u"] = &planeUser{hash: hash, teamOne: true, sids: []string{"live", "s2"}}
	as.EXPECT().GetAccountWithPermissions(mock.Anything, "u").Return(account("u", hash, true), nil).Maybe()
	as.EXPECT().GetAdminByUsername(mock.Anything, mock.Anything).Return(&entity.Admin{Id: 1}, nil).Maybe()
	return srv, as, e, creds
}

func changePassword(srv *Server) (string, error) {
	resp, err := srv.ChangePassword(context.Background(), &pb_auth.ChangePasswordRequest{
		Username: "u", CurrentPassword: password, NewPassword: newPassword,
	})
	return resp.GetAuthToken(), err
}

func login(srv *Server, pw string) (string, error) {
	resp, err := srv.Login(context.Background(), &pb_auth.LoginRequest{Username: "u", Password: pw})
	return resp.GetAuthToken(), err
}

func requireLegacyOK(t *testing.T, srv *Server, token, msg string) {
	t.Helper()
	_, err := callAdmin(srv, readMethod, token, legacyOrigin)
	require.NoError(t, err, msg)
}

func requireLegacyRefused(t *testing.T, srv *Server, token, msg string) {
	t.Helper()
	_, err := callAdmin(srv, readMethod, token, legacyOrigin)
	require.Equal(t, codes.Unauthenticated, status.Code(err), msg)
}

// In teams mode the control plane is authoritative for a linked team #1 admin: hash, credential
// generation, session revoke in one tx, then the tenant mirror. The token handed back is minted
// after the commit with the new generation; every older legacy token dies.
func TestChangePasswordTeamsMode(t *testing.T) {
	t.Run("control plane, mirror, sessions dropped, old token dead, new token live", func(t *testing.T) {
		srv, as, e, creds := passwordServer(t)
		old, err := login(srv, password)
		require.NoError(t, err)
		requireLegacyOK(t, srv, old, "token before the change")
		as.EXPECT().ChangePassword(mock.Anything, "u", mock.Anything).Return(nil).Once()
		tok, err := changePassword(srv)
		require.NoError(t, err)
		require.EqualValues(t, 1, creds.users["u"].gen)
		require.Equal(t, []string{"live", "s2"}, e.dropped)
		requireLegacyRefused(t, srv, old, "token of the old generation")
		requireLegacyOK(t, srv, tok, "token handed back by the change")
	})

	t.Run("control plane down: nothing changes, no success", func(t *testing.T) {
		srv, as, _, creds := passwordServer(t)
		creds.err = errors.New("down")
		_, err := changePassword(srv)
		require.Equal(t, codes.Unavailable, status.Code(err))
		as.AssertNotCalled(t, "ChangePassword", mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("tenant mirror retried until it lands", func(t *testing.T) {
		srv, as, _, _ := passwordServer(t)
		as.EXPECT().ChangePassword(mock.Anything, "u", mock.Anything).Return(errors.New("blip")).Twice()
		as.EXPECT().ChangePassword(mock.Anything, "u", mock.Anything).Return(nil).Once()
		_, err := changePassword(srv)
		require.NoError(t, err)
	})

	t.Run("tenant mirror never lands: the old password still opens nothing", func(t *testing.T) {
		srv, as, _, _ := passwordServer(t)
		as.EXPECT().ChangePassword(mock.Anything, "u", mock.Anything).Return(errors.New("down")).Times(passwordMirrorAttempts)
		_, err := changePassword(srv)
		require.NoError(t, err, "the control plane committed: the change happened")
		// admins still holds the old hash (passwordServer's mock), the control plane the new one.
		_, err = login(srv, password)
		require.Equal(t, codes.Unauthenticated, status.Code(err), "old password through /api/auth/login")
		tok, err := login(srv, newPassword)
		require.NoError(t, err)
		requireLegacyOK(t, srv, tok, "new password's token")
	})

	t.Run("mirror lagging: the old password no longer changes the master hash", func(t *testing.T) {
		srv, as, _, creds := passwordServer(t)
		cur, err := srv.pwhash.HashPassword(newPassword)
		require.NoError(t, err)
		creds.users["u"].hash = cur
		_, err = changePassword(srv)
		require.Equal(t, codes.Unauthenticated, status.Code(err))
		require.Equal(t, cur, creds.users["u"].hash, "old password overwrote the control-plane hash")
		as.AssertNotCalled(t, "ChangePassword", mock.Anything, mock.Anything, mock.Anything)

		as.EXPECT().ChangePassword(mock.Anything, "u", mock.Anything).Return(nil).Once()
		_, err = srv.ChangePassword(context.Background(), &pb_auth.ChangePasswordRequest{
			Username: "u", CurrentPassword: newPassword, NewPassword: "third-password-1",
		})
		require.NoError(t, err)
	})

	t.Run("master password: someone else's set, guarded, refusals answered", func(t *testing.T) {
		srv, as, _, creds := passwordServer(t)
		as.EXPECT().ChangePassword(mock.Anything, "u", mock.Anything).Return(nil).Once()
		_, err := srv.ChangePassword(context.Background(), &pb_auth.ChangePasswordRequest{
			Username: "u", CurrentPassword: masterPassword, NewPassword: "third-password-1",
		})
		require.NoError(t, err)
		require.Equal(t, []platformstore.TeamOneSet{{IP: "unknown", Via: viaMasterPassword}}, creds.sets,
			"the master password is a guarded set naming no one")
		require.EqualValues(t, 1, creds.users["u"].gen)

		for _, c := range []struct {
			refuse error
			code   codes.Code
			msg    string
		}{
			{platformstore.ErrMemberElsewhere, codes.FailedPrecondition, "other_team"},
			{platformstore.ErrMemberPasswordCap, codes.ResourceExhausted, "rate_limited"},
		} {
			creds.refuse = c.refuse
			_, err := srv.ChangePassword(context.Background(), &pb_auth.ChangePasswordRequest{
				Username: "u", CurrentPassword: masterPassword, NewPassword: "fourth-password-1",
			})
			require.Equal(t, c.code, status.Code(err))
			require.Equal(t, c.msg, status.Convert(err).Message())
			require.EqualValues(t, 1, creds.users["u"].gen, "a refused set changes nothing")
		}
		as.AssertNotCalled(t, "ChangePassword", mock.Anything, "u", mock.MatchedBy(func(h string) bool {
			return srv.pwhash.Validate("fourth-password-1", h) == nil
		}))
	})

	t.Run("own password that is the master password too: an own change, no guarded set", func(t *testing.T) {
		srv, as, _, creds := passwordServer(t)
		mine, err := srv.pwhash.HashPassword(masterPassword)
		require.NoError(t, err)
		creds.users["u"].hash = mine
		creds.refuse = platformstore.ErrMemberElsewhere
		as.EXPECT().ChangePassword(mock.Anything, "u", mock.Anything).Return(nil).Once()
		_, err = srv.ChangePassword(context.Background(), &pb_auth.ChangePasswordRequest{
			Username: "u", CurrentPassword: masterPassword, NewPassword: "third-password-1",
		})
		require.NoError(t, err)
		require.Empty(t, creds.sets)
		require.EqualValues(t, 1, creds.users["u"].gen)
	})

	t.Run("no linked platform user: refused, no tenant-only change", func(t *testing.T) {
		srv, as, _, creds := passwordServer(t)
		delete(creds.users, "u")
		_, err := changePassword(srv)
		require.Equal(t, codes.FailedPrecondition, status.Code(err))
		as.AssertNotCalled(t, "ChangePassword", mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("handle collision: the stranger's platform account is never touched", func(t *testing.T) {
		srv, as, e, creds := passwordServer(t)
		stranger := &planeUser{hash: "stranger-hash", gen: 4, sids: []string{"theirs"}}
		creds.users["u"] = stranger
		e.sessions["theirs"] = true
		_, err := changePassword(srv)
		require.Equal(t, codes.FailedPrecondition, status.Code(err))
		require.Equal(t, "stranger-hash", stranger.hash)
		require.EqualValues(t, 4, stranger.gen)
		require.Equal(t, []string{"theirs"}, stranger.sids)
		require.Empty(t, e.dropped)
		as.AssertNotCalled(t, "ChangePassword", mock.Anything, mock.Anything, mock.Anything)
	})
}

// The old /api/auth/login in teams mode checks a linked team #1 admin's password against the
// control plane (the tenant admins row is a mirror and may lag) and mints the token with the
// account's credential generation.
func TestLegacyLoginTeamsMode(t *testing.T) {
	t.Run("linked: control-plane hash wins over a lagging mirror", func(t *testing.T) {
		srv, _, _, creds := passwordServer(t)
		cur, err := srv.pwhash.HashPassword(newPassword)
		require.NoError(t, err)
		creds.users["u"].hash, creds.users["u"].gen = cur, 3
		_, err = login(srv, password)
		require.Equal(t, codes.Unauthenticated, status.Code(err), "old password from the stale mirror")
		tok, err := login(srv, newPassword)
		require.NoError(t, err)
		claims, err := authjwt.VerifyTeamToken(srv.JwtAuth, tok, nil)
		require.NoError(t, err)
		require.EqualValues(t, 3, claims.CredGen)
		requireLegacyOK(t, srv, tok, "token of the current generation")
	})

	// Codex on #183, finding 5: a demotion commits on the control plane before the admins row's
	// super flag is mirrored; when the mirror fails the row still says super. The login and the
	// password change re-issue a non-super token: the team #1 role decides.
	t.Run("demoted, mirror failed: not super", func(t *testing.T) {
		srv, as, _, creds := passwordServer(t)
		tok, err := login(srv, password)
		require.NoError(t, err)
		claims, err := authjwt.VerifyTeamToken(srv.JwtAuth, tok, nil)
		require.NoError(t, err)
		require.True(t, claims.Super, "an owner with a super row")
		creds.users["u"].member = true
		tok, err = login(srv, password)
		require.NoError(t, err)
		claims, err = authjwt.VerifyTeamToken(srv.JwtAuth, tok, nil)
		require.NoError(t, err)
		require.False(t, claims.Super, "login after a demotion with a stale super row")
		as.EXPECT().ChangePassword(mock.Anything, "u", mock.Anything).Return(nil).Once()
		tok, err = changePassword(srv)
		require.NoError(t, err)
		claims, err = authjwt.VerifyTeamToken(srv.JwtAuth, tok, nil)
		require.NoError(t, err)
		require.False(t, claims.Super, "password change after a demotion with a stale super row")
	})

	t.Run("disabled on the platform: refused", func(t *testing.T) {
		srv, _, _, creds := passwordServer(t)
		creds.users["u"].disabled = true
		_, err := login(srv, password)
		require.Equal(t, codes.Unauthenticated, status.Code(err))
	})

	t.Run("control plane down: unavailable, not the mirror", func(t *testing.T) {
		srv, _, _, creds := passwordServer(t)
		creds.err = errors.New("down")
		_, err := login(srv, password)
		require.Equal(t, codes.Unavailable, status.Code(err))
	})

	t.Run("handle collision: neither the stranger's password nor the row's own opens anything", func(t *testing.T) {
		srv, _, edge, creds := passwordServer(t)
		tok, err := login(srv, password)
		require.NoError(t, err)
		requireLegacyOK(t, srv, tok, "a live member's token")
		strangerHash, err := srv.pwhash.HashPassword("strangers-password")
		require.NoError(t, err)
		creds.users["u"] = &planeUser{hash: strangerHash, gen: 9}
		delete(edge.cached, "u")
		_, err = login(srv, "strangers-password")
		require.Equal(t, codes.Unauthenticated, status.Code(err))
		_, err = login(srv, password)
		require.Equal(t, codes.Unauthenticated, status.Code(err), "a row with no team #1 member behind it")
		requireLegacyRefused(t, srv, tok, "its old token")
		_, err = changePassword(srv)
		require.Error(t, err, "no token from a password change")
	})

	// Codex on #183, finding 8: removed from team #1, or left it, and the admins row disable failed
	// (the row stays enabled): the removal bumped the generation and the membership is not active, so
	// the old login and the old token are both refused. (A leave is the same store change as a
	// removal: TestLegacyCredGenNeedsLiveMember.)
	{
		t.Run("removed or left, row disable failed: old login and old token refused", func(t *testing.T) {
			srv, _, edge, creds := passwordServer(t)
			tok, err := login(srv, password)
			require.NoError(t, err)
			requireLegacyOK(t, srv, tok, "before")
			u := creds.users["u"]
			u.disabled, u.gen = true, u.gen+1
			delete(edge.cached, "u") // the change's invalidateCredentials on this instance
			_, err = login(srv, password)
			require.Equal(t, codes.Unauthenticated, status.Code(err))
			requireLegacyRefused(t, srv, tok, "old token")
		})
	}
}

// Generations are compared for equality with no clock: a legacy token minted in the same second as
// the change is dead if it carries the old generation, and the one handed back is live at once.
func TestLegacyTokenGeneration(t *testing.T) {
	srv, as, _, creds := passwordServer(t)
	now := time.Now()
	mint := func(gen int64) string {
		tok, err := authjwt.NewAdminTokenAt(srv.JwtAuth, time.Hour, "u", true, nil, &authjwt.IssueOpts{CredGen: gen}, now)
		require.NoError(t, err)
		return tok
	}
	sameSecond := mint(0)
	requireLegacyOK(t, srv, sameSecond, "generation 0 before any change")
	as.EXPECT().ChangePassword(mock.Anything, "u", mock.Anything).Return(nil).Once()
	tok, err := changePassword(srv)
	require.NoError(t, err)
	requireLegacyRefused(t, srv, sameSecond, "same-second token of the old generation")
	requireLegacyOK(t, srv, tok, "token handed back")
	requireLegacyOK(t, srv, mint(1), "generation 1")
	requireLegacyRefused(t, srv, mint(2), "a generation from the future")

	// Another instance changed the password: this edge's cache still says 1, a token of 2 makes
	// it read again instead of refusing a fresh token for the TTL.
	creds.users["u"].gen = 2
	requireLegacyOK(t, srv, mint(2), "fresh token minted elsewhere")
	requireLegacyRefused(t, srv, mint(1), "generation 1 after the cache caught up")
}

// Teams mode off: no control plane is wired, and Login / ChangePassword / Create mint the same
// claims as before (no cg claim), whatever the tenant row says.
func TestCredentialsModeOffNoControlPlane(t *testing.T) {
	as := mocks.NewMockAdmin(t)
	srv, err := New(&Config{
		JWTSecret: jwtSecret, MasterPassword: masterPassword,
		PasswordHasherSaltSize: 16, PasswordHasherIterations: 1000, JWTTTL: "60m",
	}, as)
	require.NoError(t, err)
	require.Nil(t, srv.creds)
	hash, err := srv.pwhash.HashPassword(password)
	require.NoError(t, err)
	as.EXPECT().GetAccountWithPermissions(mock.Anything, "u").Return(account("u", hash, true), nil)
	as.EXPECT().ChangePassword(mock.Anything, "u", mock.Anything).Return(nil).Once()
	as.EXPECT().AddAccount(mock.Anything, "v", mock.Anything, true, mock.Anything).Return(nil).Once()

	tok, err := login(srv, password)
	require.NoError(t, err)
	changed, err := changePassword(srv)
	require.NoError(t, err)
	created, err := srv.Create(context.Background(), &pb_auth.CreateRequest{
		MasterPassword: masterPassword, User: &pb_auth.User{Username: "v", Password: "pw-of-v-1234"},
	})
	require.NoError(t, err)
	for _, tk := range []string{tok, changed, created.GetAuthToken()} {
		require.False(t, hasClaim(srv.JwtAuth, tk, "cg"), "mode off token carries cg")
	}
}

// The master-password bootstrap in teams mode links the control-plane account first and refuses a
// handle any platform user already has — outside team #1, or a person once in it: creating an
// account never sets an existing person's password.
func TestCreateTeamsModeLinks(t *testing.T) {
	srv, as, _, creds := passwordServer(t)
	creds.users["taken"] = &planeUser{hash: "stranger-hash"}
	creds.users["gone"] = &planeUser{hash: "former-hash", teamOne: true, gen: 3}
	_, err := srv.Create(context.Background(), &pb_auth.CreateRequest{
		MasterPassword: masterPassword, User: &pb_auth.User{Username: "taken", Password: "pw-of-v-1234"},
	})
	require.Equal(t, codes.AlreadyExists, status.Code(err))
	require.Equal(t, "stranger-hash", creds.users["taken"].hash)
	_, err = srv.Create(context.Background(), &pb_auth.CreateRequest{
		MasterPassword: masterPassword, User: &pb_auth.User{Username: "gone", Password: "pw-of-v-1234"},
	})
	require.Equal(t, codes.AlreadyExists, status.Code(err))
	require.Equal(t, "former-hash", creds.users["gone"].hash, "a former member's password is not re-keyed")
	require.EqualValues(t, 3, creds.users["gone"].gen)
	as.AssertNotCalled(t, "AddAccount", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)

	as.EXPECT().AddAccount(mock.Anything, "v", mock.Anything, true, mock.Anything).Return(nil).Once()
	_, err = srv.Create(context.Background(), &pb_auth.CreateRequest{
		MasterPassword: masterPassword, User: &pb_auth.User{Username: "v", Password: "pw-of-v-1234"},
	})
	require.NoError(t, err)
	require.True(t, creds.users["v"].teamOne)
}

// The master-password delete is closed in teams mode: no admins row goes without its membership
// (Codex on #183, finding 4). The mock is strict: DeleteAdmin is never called.
func TestDeleteClosedInTeamsMode(t *testing.T) {
	srv, as, _, _ := passwordServer(t)
	for _, pw := range []string{masterPassword, "wrong"} {
		_, err := srv.Delete(context.Background(), &pb_auth.DeleteRequest{MasterPassword: pw, Username: "u"})
		require.Equal(t, codes.FailedPrecondition, status.Code(err))
		require.Equal(t, "teams_mode", status.Convert(err).Message())
	}
	as.AssertNotCalled(t, "DeleteAdmin", mock.Anything, mock.Anything)
}

// The old door that sets someone else's team #1 password (the accounts screen's reset) goes
// through the guarded set with the account guard, says who and which door, and answers its
// refusals as the people screen does. An account created over an existing person's handle (the
// accounts screen, the master-password bootstrap) sets no password: username_taken. A refused set
// changes nothing, mirror included.
func TestTeamOneOldDoorsGuarded(t *testing.T) {
	srv, as, _, creds := passwordServer(t)
	admin := PutAdminUsername(context.Background(), "Boss")
	guard := platformstore.AccountGuard{Handle: "U", Actor: platformstore.Actor{UserID: 7}}

	as.EXPECT().ChangePassword(mock.Anything, "u", "h-reset").Return(nil).Once()
	require.NoError(t, srv.ResetTeamOnePassword(admin, guard, "h-reset"))
	require.Equal(t, "h-reset", creds.users["u"].hash)
	require.Equal(t, platformstore.TeamOneSet{ActorHandle: "boss", IP: "unknown", Via: viaAccountsReset}, creds.sets[0])
	require.Equal(t, "u", creds.guards[0].Handle)
	require.EqualValues(t, 7, creds.guards[0].Actor.UserID)

	for _, c := range []struct {
		refuse error
		code   codes.Code
		msg    string
	}{
		{platformstore.ErrMemberElsewhere, codes.FailedPrecondition, "other_team"},
		{platformstore.ErrMemberPasswordCap, codes.ResourceExhausted, "rate_limited"},
	} {
		creds.refuse = c.refuse
		err := srv.ResetTeamOnePassword(admin, platformstore.AccountGuard{Handle: "u"}, "h-refused")
		require.Equal(t, c.code, status.Code(err))
		require.Equal(t, c.msg, status.Convert(err).Message())
		require.Equal(t, "h-reset", creds.users["u"].hash)
	}
	// A guard refusal comes back as the store's error, for the accounts screen to answer.
	creds.refuse = platformstore.ErrCreatorTarget
	require.ErrorIs(t, srv.ResetTeamOnePassword(admin, platformstore.AccountGuard{Handle: "u"}, "h-refused"), platformstore.ErrCreatorTarget)
	creds.refuse = nil

	_, err := srv.LinkTeamOneAccount(admin, "u", "h-refused", false)
	require.Equal(t, codes.AlreadyExists, status.Code(err))
	require.Equal(t, "username_taken", status.Convert(err).Message())
	_, err = srv.Create(context.Background(), &pb_auth.CreateRequest{
		MasterPassword: masterPassword, User: &pb_auth.User{Username: "u", Password: "pw-of-u-1234"},
	})
	require.Error(t, err)
	require.Equal(t, "h-reset", creds.users["u"].hash)
	as.AssertNotCalled(t, "AddAccount", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	as.AssertNotCalled(t, "ChangePassword", mock.Anything, "u", "h-refused")
}

// Codex on #183, finding 1: the rights read before the change waits are stale. The token a
// password change hands back carries the rights read after the commit, and the generation read
// after those rights: a rights change that bumps it in between is read again.
func TestChangePasswordReissuesFreshRights(t *testing.T) {
	srv, as, _, creds := passwordServer(t)
	keep := as.ExpectedCalls[:0]
	for _, c := range as.ExpectedCalls {
		if c.Method != "GetAccountWithPermissions" {
			keep = append(keep, c)
		}
	}
	as.ExpectedCalls = keep
	hash := creds.users["u"].hash
	cut := entity.AdminPermission{Section: "tasks", Access: entity.AccessRead}
	reads := 0
	as.EXPECT().GetAccountWithPermissions(mock.Anything, "u").RunAndReturn(func(context.Context, string) (*entity.AdminAccount, error) {
		reads++
		switch reads {
		case 1: // before the change: a non-super with products write
			return account("u", hash, false, entity.AdminPermission{Section: "products", Access: entity.AccessWrite}), nil
		case 2: // after it: the admin cut the sections, and that change's bump lands right after this read
			creds.users["u"].gen++
			return account("u", hash, false, cut), nil
		default:
			return account("u", hash, false, cut), nil
		}
	})
	as.EXPECT().ChangePassword(mock.Anything, "u", mock.Anything).Return(nil).Maybe()
	tok, err := changePassword(srv)
	require.NoError(t, err)
	claims, err := authjwt.VerifyTeamToken(srv.JwtAuth, tok, nil)
	require.NoError(t, err)
	require.Equal(t, creds.users["u"].gen, claims.CredGen, "the generation read after the rights")
	require.Equal(t, 3, reads, "a moved generation reads the rights again")
	perms := rbac.ParsePermissions(claims.Perms)
	require.Equal(t, entity.AccessRead, perms["tasks"])
	require.Empty(t, perms["products"], "the right cut while the change waited")
	_, err = callAdmin(srv, readMethod, tok, legacyOrigin)
	require.Equal(t, codes.PermissionDenied, status.Code(err), "a live token, with the cut rights only")

	t.Run("disabled meanwhile: no token", func(t *testing.T) {
		srv, as, _, creds := passwordServer(t)
		as.EXPECT().ChangePassword(mock.Anything, "u", mock.Anything).Return(nil).Maybe()
		srv.creds = &disableOnSet{fakeCreds: creds}
		_, err := changePassword(srv)
		require.Equal(t, codes.Unauthenticated, status.Code(err))
	})
}

// disableOnSet disables the account on the platform right after its password change commits.
type disableOnSet struct{ *fakeCreds }

func (d *disableOnSet) SetPasswordAndRevokeSessions(ctx context.Context, p platformstore.TeamOneChange) (platformstore.TeamOneChanged, error) {
	c, err := d.fakeCreds.SetPasswordAndRevokeSessions(ctx, p)
	d.users[p.Handle].disabled = true
	return c, err
}
