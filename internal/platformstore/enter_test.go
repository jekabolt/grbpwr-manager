package platformstore_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
)

func entryFixture(t *testing.T) (*platformstore.Store, platformstore.WorkspaceEntry) {
	t.Helper()
	st := openFresh(t)
	_, bob, _ := seedConsole(t, st)
	now := time.Now().UTC().Truncate(time.Millisecond)
	opened := now.Add(-time.Hour)
	p := platformstore.WorkspaceEntry{
		UserID: bob, Handle: "bob", RootSID: sid("entryroot"), SID: sid("entrychild"), Slug: "acme", Live: s23Live(now), Now: now,
		AccountKey: strings.Repeat("a", 64), IPKey: strings.Repeat("b", 64),
		IPPolicy:      platformstore.AuthAttemptPolicy{Window: time.Hour, MaxFailures: 600, BlockFor: time.Hour},
		AccountPolicy: platformstore.AuthAttemptPolicy{Window: time.Hour, MaxFailures: 60, BlockFor: time.Hour},
		Mint: func(g platformstore.WorkspaceGrant) (string, error) {
			if g.User.ID != bob || g.Team.ID != 2 || g.Team.Slug != "acme" || g.Role != "member" ||
				g.Head.Aud != platformstore.SessionRoot || !g.Head.CreatedAt.Equal(opened) {
				return "", errors.New("wrong locked entry data")
			}
			return "signed", nil
		},
	}
	if err := st.CreateSession(t.Context(), p.RootSID, bob, 0, platformstore.SessionRoot, 0, opened); err != nil {
		t.Fatal(err)
	}
	return st, p
}

func TestEnterWorkspaceTransaction(t *testing.T) {
	st, p := entryFixture(t)
	ctx := t.Context()
	// Fill the cap with the parent oldest. It must survive eviction, and a
	// refusal even at the last step must roll back every eviction.
	for i := countRows(t, st, "SELECT COUNT(*) FROM user_session WHERE user_id = ?", p.UserID); i < platformstore.MaxSessionsPerUser; i++ {
		s23Exec(t, st, "INSERT INTO user_session (sid, user_id, aud, created_at, cred_gen) VALUES (?, ?, 'root', ?, 0)",
			sid32('f', i), p.UserID, p.Now)
	}
	fail := p
	failure := errors.New("signing failed")
	fail.Mint = func(platformstore.WorkspaceGrant) (string, error) {
		return "never publish", failure
	}
	if m, token, err := st.EnterWorkspace(ctx, fail); !errors.Is(err, failure) || token != "" || m.TeamID != 0 {
		t.Fatalf("mint failure returned a result or wrong error: %v", err)
	}
	if countRows(t, st, "SELECT COUNT(*) FROM auth_attempt") != 0 ||
		countRows(t, st, "SELECT COUNT(*) FROM user_session WHERE sid = ?", p.SID) != 0 ||
		countRows(t, st, "SELECT COUNT(*) FROM user_session WHERE user_id = ?", p.UserID) != platformstore.MaxSessionsPerUser {
		t.Fatal("rolled-back mint changed sessions or budget")
	}
	member, token, err := st.EnterWorkspace(ctx, p)
	if err != nil || token == "" || member.TeamID != 2 || member.Role != "member" {
		t.Fatalf("entry: %v", err)
	}
	if countRows(t, st, "SELECT COUNT(*) FROM auth_attempt WHERE attempt_count = 1") != 2 ||
		countRows(t, st, "SELECT COUNT(*) FROM user_session WHERE user_id = ?", p.UserID) != platformstore.MaxSessionsPerUser ||
		countRows(t, st, `SELECT COUNT(*) FROM user_session WHERE sid = ? AND user_id = ? AND team_id = 2 AND aud = 'team'
AND parent_sid = ? AND cred_gen = 0 AND revoked_at IS NULL AND rights_revoked_at IS NULL`, p.SID, p.UserID, p.RootSID) != 1 {
		t.Fatal("wrong committed budget, cap or child")
	}
	if active, err := st.SessionActive(ctx, p.SID); err != nil || !active {
		t.Fatalf("evicted the new chain: %v", err)
	}
}

func TestEnterWorkspaceRevokedParent(t *testing.T) {
	st, p := entryFixture(t)
	ctx := t.Context()
	if _, _, err := st.EnterWorkspace(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := st.RevokeSession(ctx, p.RootSID, p.Now); err != nil {
		t.Fatal(err)
	}
	if active, err := st.SessionActive(ctx, p.SID); err != nil || active {
		t.Fatalf("child still active: %v", err)
	}
	if err := st.MarkRightsRevoked(ctx, p.SID, p.Now); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := st.RefreshTeamSession(ctx, p.SID, sid("swap"), p.UserID, 2, p.Now); err != nil || ok {
		t.Fatalf("refresh under revoked parent: %v", err)
	}
	p.SID = sid("second")
	if _, _, err := st.EnterWorkspace(ctx, p); !errors.Is(err, platformstore.ErrTokenInvalid) {
		t.Fatalf("entry under revoked parent: %v", err)
	}
}

func TestEnterWorkspaceRaces(t *testing.T) {
	for _, tc := range []struct {
		ending   string
		endFirst bool
	}{
		{"signout", false}, {"password", false}, {"remove", false}, {"delete", false}, {"rights", false},
		{"signout", true}, {"password", true}, {"remove", true},
	} {
		name := "enter-first/" + tc.ending
		if tc.endFirst {
			name = "ending-first/" + tc.ending
		}
		t.Run(name, func(t *testing.T) {
			st, p := entryFixture(t)
			ctx := t.Context()
			enter := func() error { _, _, err := st.EnterWorkspace(ctx, p); return err }
			finish := func() error {
				switch tc.ending {
				case "signout":
					out, err := st.SignOutDevice(ctx, s3RootOut(p.UserID, p.RootSID), p.Now)
					if err == nil && !out.Valid {
						return errors.New("device not signed out")
					}
					return err
				case "password":
					_, err := st.ChangePassword(ctx, platformstore.PasswordChange{
						UserID: p.UserID, KeepChain: "sbob0000000000000000000000000000", SignOutOthers: true,
						Hash: s23Hash, Verify: func(string, bool) error { return nil }, Live: p.Live, Now: p.Now,
					})
					return err
				case "remove":
					_, err := st.RemoveMember(ctx, platformstore.MemberChangeParams{
						TeamID: 2, UserID: p.UserID, Actor: platformstore.Actor{UserID: 101}, Now: p.Now,
					})
					return err
				case "delete":
					_, err := st.DeleteTeam(ctx, 2, p.Now, platformstore.DeleteRetention)
					return err
				default:
					_, err := st.RevokeRightsSessions(ctx, p.UserID, 2, p.Now)
					return err
				}
			}
			want := platformstore.ErrTokenInvalid
			switch tc.ending {
			case "remove", "delete":
				want = platformstore.ErrNotMember
			case "rights":
				want = nil
			}
			// The helper observes both waiters in performance_schema before releasing
			// the account. Deletion only takes the team lock, so it queues second.
			if tc.endFirst {
				first, second := bothBehindAccount(t, st, p.UserID, false, finish, enter)
				if first != nil || !errors.Is(second, want) || st.DeadlockVictims() != 0 {
					t.Fatalf("ending=%v entry=%v victims=%d", first, second, st.DeadlockVictims())
				}
				if countRows(t, st, "SELECT COUNT(*) FROM user_session WHERE sid = ?", p.SID) != 0 ||
					countRows(t, st, "SELECT COUNT(*) FROM auth_attempt") != 0 {
					t.Fatal("entry that waited for an ending left a session or spent a reservation")
				}
				return
			}
			first, second := bothBehindAccount(t, st, p.UserID, false, enter, finish)
			if first != nil || second != nil || st.DeadlockVictims() != 0 {
				t.Fatalf("entry=%v ending=%v victims=%d", first, second, st.DeadlockVictims())
			}
			if countRows(t, st, "SELECT COUNT(*) FROM user_session WHERE sid = ? AND revoked_at IS NOT NULL", p.SID) != 1 {
				t.Fatal("ending missed the newly inserted row")
			}
			_, ok, err := st.RefreshTeamSession(ctx, p.SID, sid("swap"), p.UserID, 2, p.Now)
			if err != nil || ok != (tc.ending == "rights") {
				t.Fatalf("refresh=%v, %v", ok, err)
			}
			p.SID = sid("later")
			if err := enter(); !errors.Is(err, want) {
				t.Fatalf("subsequent entry=%v, want %v", err, want)
			}
		})
	}
}

func TestEnterWorkspaceKeptDevice(t *testing.T) {
	st, p := entryFixture(t)
	ctx := context.Background()
	if _, _, err := st.EnterWorkspace(ctx, p); err != nil {
		t.Fatal(err)
	}
	// A profile change deliberately keeps its own chain, including the new child.
	if _, err := st.ChangePassword(ctx, platformstore.PasswordChange{
		UserID: p.UserID, KeepChain: p.RootSID, SignOutOthers: true, Hash: s23Hash,
		Verify: func(string, bool) error { return nil }, Live: p.Live, Now: p.Now,
	}); err != nil {
		t.Fatal(err)
	}
	if countRows(t, st, "SELECT COUNT(*) FROM user_session WHERE (sid = ? OR parent_sid = ?) AND revoked_at IS NULL AND cred_gen = 1",
		p.RootSID, p.RootSID) != 2 {
		t.Fatal("password change lost the kept chain or its generation")
	}
	p.SID = sid("kept")
	if _, _, err := st.EnterWorkspace(ctx, p); err != nil {
		t.Fatalf("entry on kept device: %v", err)
	}
}

func TestEnterWorkspaceAfterLegacyRightsChange(t *testing.T) {
	st, p := entryFixture(t)
	ctx := t.Context()
	boss := userID(t, st, "boss")
	s23Exec(t, st, "INSERT INTO team_member (team_id,user_id,role,status) VALUES (1,?,'member','active')", p.UserID)
	stale := sid("stale")
	s23Exec(t, st, "INSERT INTO user_session (sid,user_id,aud,cred_gen) VALUES (?,?,'root',NULL)", stale, p.UserID)
	if _, _, err := st.EnterWorkspace(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkRightsRevoked(ctx, p.SID, p.Now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RevokeMemberSessions(ctx, platformstore.MemberChangeParams{TeamID: 1, UserID: p.UserID, Actor: platformstore.Actor{UserID: boss}, Now: p.Now}, nil); err != nil {
		t.Fatal(err)
	}
	if credGen(t, st, p.UserID) != 1 {
		t.Fatal("old legacy token still current")
	}
	if _, ok, err := st.RefreshTeamSession(ctx, p.SID, sid("renew"), p.UserID, 2, p.Now); err != nil || !ok {
		t.Fatalf("pending refresh lost: %v", err)
	}
	p.SID = sid("second")
	if _, _, err := st.EnterWorkspace(ctx, p); err != nil {
		t.Fatalf("account session lost: %v", err)
	}
	p.RootSID, p.SID = stale, sid("third")
	if _, _, err := st.EnterWorkspace(ctx, p); !errors.Is(err, platformstore.ErrTokenInvalid) {
		t.Fatalf("stale generation adopted: %v", err)
	}
}

func TestEnterWorkspaceNonMemberSkipsTeamLock(t *testing.T) {
	st, p := entryFixture(t)
	tx, err := st.DB().Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec("UPDATE team SET name='changing' WHERE id=3"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	p.Slug = "wait"
	if _, _, err := st.EnterWorkspace(ctx, p); !errors.Is(err, platformstore.ErrNotMember) {
		t.Fatalf("refusal waited for another workspace: %v", err)
	}
}
