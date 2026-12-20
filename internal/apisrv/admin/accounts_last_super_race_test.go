package admin

import (
	"context"
	"runtime"
	"sync"
	"testing"
	"time"

	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/feature"
	"github.com/jekabolt/grbpwr-manager/internal/rbac"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// Codex on #183, finding 3: two owners disabling each other at once both passed «another super
// left» before the team lock. The other working owner is now read under the lock, right before the
// admins row write: exactly one disable lands, the other is refused, and the team keeps an owner
// who can work.
func TestDisableEachOtherKeepsOneOwner(t *testing.T) {
	w := newWorkspaceWorld(t)
	for _, q := range []string{
		`INSERT INTO platform_user (id, email, handle, password_hash, status) VALUES (104, 'dave@x.io', 'dave', 'h', 'active')`,
		`INSERT INTO team_member (team_id, user_id, role, status) VALUES (2, 104, 'owner', 'active')`,
	} {
		_, err := w.st.DB().Exec(q)
		require.NoError(t, err)
	}
	acme := tenant.Team{ID: 2, Slug: "acme", Name: "Acme", DBName: "lk_t_acme0001", Status: tenant.StatusActive}
	on := append(feature.DefaultOn(), feature.LocalAccounts)
	as := func(handle string, uid int64) context.Context {
		ctx := authsrv.PutAdminUsername(context.Background(), handle)
		ctx = authsrv.PutAdminAuthz(ctx, authsrv.AdminAuthz{Super: true,
			Perms: map[string]entity.AccessLevel{rbac.SectionAccounts: entity.AccessWrite}})
		ctx = authsrv.PutWorkspace(ctx, authsrv.Workspace{Team: acme, Role: roleOwner, UserID: uid, Features: on})
		return tenant.With(ctx, acme)
	}
	// The team database's admins rows: both owners super and enabled.
	var mu sync.Mutex
	disabled := map[string]bool{}
	var writes int
	w.adm.EXPECT().GetAccountWithPermissions(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, u string) (*entity.AdminAccount, error) {
			mu.Lock()
			defer mu.Unlock()
			return &entity.AdminAccount{Admin: entity.Admin{Username: u, IsSuper: true, Disabled: disabled[u]}}, nil
		}).Maybe()
	w.adm.EXPECT().GetAdminByUsername(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, u string) (*entity.Admin, error) {
			mu.Lock()
			defer mu.Unlock()
			return &entity.Admin{Username: u, IsSuper: true, Disabled: disabled[u]}, nil
		}).Maybe()
	w.adm.EXPECT().SetAccountDisabled(mock.Anything, mock.Anything, true).RunAndReturn(
		func(_ context.Context, u string, d bool) error {
			// Barrier: the first write holds the team lock until the other request is parked on it
			// (a WAITING lock on the team row), so both passed their pre-lock reads.
			waitTeamLockWaiter(t, w)
			mu.Lock()
			defer mu.Unlock()
			disabled[u] = d
			writes++
			return nil
		}).Maybe()

	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for _, c := range []struct {
		ctx    context.Context
		target string
	}{{as("ann", 101), "dave"}, {as("dave", 104), "ann"}} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := w.s.SetAccountDisabled(c.ctx, &pb_admin.SetAccountDisabledRequest{Username: c.target, Disabled: true})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	var ok, refused int
	for err := range errs {
		switch refusal(err) {
		case "":
			ok++
		case "FailedPrecondition cannot remove the last super-admin":
			refused++
		default:
			t.Fatalf("unexpected answer: %v", err)
		}
	}
	require.Equal(t, 1, ok)
	require.Equal(t, 1, refused)
	require.Equal(t, 1, writes, "only one admins row written")
	require.False(t, disabled["ann"] && disabled["dave"], "both owners out of work")
}

// waitTeamLockWaiter returns once some transaction waits on a team row lock in the control plane.
func waitTeamLockWaiter(t *testing.T, w workspaceWorld) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; {
		var n int
		err := w.st.DB().Get(&n, `SELECT COUNT(*) FROM performance_schema.data_locks
WHERE OBJECT_SCHEMA = DATABASE() AND OBJECT_NAME = 'team' AND LOCK_STATUS = 'WAITING'`)
		if err != nil || n > 0 { // not FailNow: this runs under a guarded transaction in another goroutine
			if err != nil {
				t.Error(err)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Error("the other request never reached the team lock")
			return
		}
		runtime.Gosched()
	}
}
