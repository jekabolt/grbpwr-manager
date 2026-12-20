package platformstore_test

import (
	"context"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
)

// Codex on #183, finding 8: a legacy team #1 token stands only on a live team #1 membership. An
// admins row with no platform user in team #1 behind it, a person who left or was removed, and a
// disabled account all answer LegacyGenGone; leaving (a removal by oneself) bumps the generation
// exactly as a removal by another owner does.
func TestLegacyCredGenNeedsLiveMember(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	seedConsole(t, st)
	now := time.Now().UTC()
	gen := func(handle string) int64 {
		t.Helper()
		g, err := st.LegacyCredGen(ctx, handle)
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	if g := gen("nobody"); g != platformstore.LegacyGenGone {
		t.Fatalf("no platform user: %d", g)
	}
	// ann has an account but no team #1 membership: a row of her handle is not hers to use.
	if g := gen("ann"); g != platformstore.LegacyGenGone {
		t.Fatalf("not in team #1: %d", g)
	}
	var boss, helper int64
	if err := st.DB().Get(&boss, `SELECT id FROM platform_user WHERE handle = 'boss'`); err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Get(&helper, `SELECT id FROM platform_user WHERE handle = 'helper'`); err != nil {
		t.Fatal(err)
	}
	execAll(t, st, `UPDATE team_member SET role = 'owner' WHERE team_id = 1 AND user_id = `+itoa(helper))
	before := gen("helper")
	if before == platformstore.LegacyGenGone {
		t.Fatal("a live member is gone")
	}
	execAll(t, st, `UPDATE platform_user SET status = 'disabled' WHERE id = `+itoa(helper))
	if g := gen("helper"); g != platformstore.LegacyGenGone {
		t.Fatalf("disabled account: %d", g)
	}
	execAll(t, st, `UPDATE platform_user SET status = 'active' WHERE id = `+itoa(helper))

	// helper leaves team #1 by themself.
	if _, err := st.RemoveMember(ctx, platformstore.MemberChangeParams{TeamID: 1, UserID: helper,
		Actor: platformstore.Actor{UserID: helper}, MirrorOwners: platformstore.Mirror(boss, helper), Now: now}); err != nil {
		t.Fatalf("leave: %v", err)
	}
	var bumped int64
	if err := st.DB().Get(&bumped, `SELECT credential_gen FROM platform_user WHERE id = ?`, helper); err != nil {
		t.Fatal(err)
	}
	if bumped != before+1 {
		t.Fatalf("leave: generation %d → %d, want +1 like a removal", before, bumped)
	}
	if g := gen("helper"); g != platformstore.LegacyGenGone {
		t.Fatalf("left: %d", g)
	}
	if g := gen("boss"); g == platformstore.LegacyGenGone {
		t.Fatal("the owner who stayed lost their tokens")
	}
}
