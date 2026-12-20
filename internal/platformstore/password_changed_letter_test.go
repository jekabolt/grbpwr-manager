package platformstore_test

import (
	"context"
	"testing"
	"time"
)

// The «password changed» letter shares the reset letters' outbox and their per-address hourly cap:
// with the cap full of reset letters it is not queued, a letter it queued counts against the next
// reset request's sign-in letter cap, and it never takes a reset letter's own place.
func TestPasswordChangedLetterSharesResetCap(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	now, _ := seedSetTeam(t, st)
	d := resetDoor{t: t, st: st, email: "new@x.io", userID: 104}
	changed := func(at time.Time) bool {
		t.Helper()
		sent, err := st.QueuePasswordChangedLetter(ctx, 104, "https://beta.example/reset#email=new%40x.io", at, resetPerAddress)
		if err != nil {
			t.Fatalf("password changed letter: %v", err)
		}
		return sent
	}
	letters := func() int {
		t.Helper()
		return countRows(t, st, `SELECT COUNT(*) FROM platform_email WHERE to_email = 'new@x.io' AND template = 'password_changed' AND status = 'pending'`)
	}

	if !changed(now.Add(time.Minute)) || letters() != 1 {
		t.Fatal("the first password changed letter was not queued")
	}
	// It does not take a reset letter's place: three resets still go.
	for i := 0; i < resetPerAddress; i++ {
		if !d.forgot(byte('m'+i), now.Add(time.Duration(2+i)*time.Minute)) {
			t.Fatalf("forgot password %d after a password changed letter did not go", i)
		}
	}
	// The hour now holds four letters to the address: over the shared cap.
	if changed(now.Add(6*time.Minute)) || letters() != 1 {
		t.Fatal("a password changed letter went over the shared cap")
	}
	// An hour on, the window is empty again.
	if !changed(now.Add(2*time.Hour)) || letters() != 2 {
		t.Fatal("a password changed letter did not go once the window moved on")
	}
	// No address, no letter.
	if _, err := st.DB().Exec(`UPDATE platform_user SET email = NULL WHERE id = 104`); err != nil {
		t.Fatal(err)
	}
	if changed(now.Add(3 * time.Hour)) {
		t.Fatal("a password changed letter went to an account without an address")
	}
}
