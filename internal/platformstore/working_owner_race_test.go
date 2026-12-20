package platformstore_test

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
)

// Codex on #183, finding 3: the working owners an owner's removal or demotion needs are read under
// the team lock, right before the write — never a list taken before it. Here ann's account write
// holds the team lock and takes ann out of work (her admins row disabled, as SetAccountDisabled
// does under the same lock); bob's removal, started meanwhile, waits and then sees no other working
// owner. With a list read before the lock it would have removed bob and left nobody.
func TestWorkingOwnersReadUnderTeamLock(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	ann, bob, _ := seedConsole(t, st)
	st.DB().SetMaxOpenConns(8) // the guard, the removal and the probe at once
	if _, err := st.DB().Exec(`UPDATE team_member SET role = 'owner' WHERE team_id = 2 AND user_id = ?`, bob); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	working := []int64{ann, bob}
	read := func(context.Context) ([]int64, error) {
		mu.Lock()
		defer mu.Unlock()
		return append([]int64(nil), working...), nil
	}
	held, release := make(chan struct{}), make(chan struct{})
	guardDone := make(chan error, 1)
	go func() {
		guardDone <- st.GuardAccountWrite(ctx, platformstore.AccountGuard{TeamID: 2, Handle: "ann", Actor: platformstore.Actor{UserID: ann}},
			func() error {
				close(held)
				<-release
				mu.Lock()
				working = []int64{bob}
				mu.Unlock()
				return nil
			})
	}()
	<-held
	removeDone := make(chan error, 1)
	go func() {
		_, err := st.RemoveMember(ctx, platformstore.MemberChangeParams{TeamID: 2, UserID: bob,
			Actor: platformstore.Actor{UserID: ann}, MirrorOwners: read, Now: time.Now().UTC()})
		removeDone <- err
	}()
	// Barrier: the removal is parked on the team row lock (a WAITING lock in performance_schema),
	// not a guess that it got there in time.
	for deadline := time.Now().Add(10 * time.Second); countRows(t, st, `SELECT COUNT(*) FROM performance_schema.data_locks
WHERE OBJECT_SCHEMA = DATABASE() AND OBJECT_NAME = 'team' AND LOCK_STATUS = 'WAITING'`) == 0; {
		select {
		case err := <-removeDone:
			t.Fatalf("removal did not wait for the team lock: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the removal never reached the team lock")
		}
		runtime.Gosched()
	}
	close(release)
	if err := <-guardDone; err != nil {
		t.Fatalf("account write: %v", err)
	}
	if err := <-removeDone; !errors.Is(err, platformstore.ErrLastOwner) {
		t.Fatalf("removal after ann left work = %v, want ErrLastOwner", err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM team_member WHERE team_id = 2 AND user_id = ? AND status = 'active' AND role = 'owner'`, bob); n != 1 {
		t.Fatal("bob removed: the team was left without a working owner")
	}
	// nil reader: no confirmed owner, fail closed
	if _, err := st.RemoveMember(ctx, platformstore.MemberChangeParams{TeamID: 2, UserID: bob,
		Actor: platformstore.Actor{UserID: ann}, Now: time.Now().UTC()}); !errors.Is(err, platformstore.ErrLastOwner) {
		t.Fatalf("removal with no reader = %v, want ErrLastOwner", err)
	}
	// a reader's failure refuses the change
	boom := errors.New("team database down")
	if _, err := st.RemoveMember(ctx, platformstore.MemberChangeParams{TeamID: 2, UserID: bob, Actor: platformstore.Actor{UserID: ann},
		MirrorOwners: func(context.Context) ([]int64, error) { return nil, boom }, Now: time.Now().UTC()}); !errors.Is(err, boom) {
		t.Fatalf("removal with a failing reader = %v", err)
	}
}
