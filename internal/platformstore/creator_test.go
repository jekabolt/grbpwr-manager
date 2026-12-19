package platformstore_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
)

// TestCreatorProtected: other owners never change the team's creator, neither the role nor the
// membership, not even a same-role no-op. The creator changes themself; an operator still may.
func TestCreatorProtected(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	ann, bob, op := seedConsole(t, st)
	const carl = int64(104)
	for _, q := range []string{
		`UPDATE team SET created_by = 101 WHERE id = 2`,
		`INSERT INTO platform_user (id, email, handle, password_hash, status, is_operator) VALUES (104, 'carl@x.io', 'carl', 'h', 'active', 0)`,
		`INSERT INTO team_member (team_id, user_id, role, status) VALUES (2, 104, 'owner', 'active')`,
	} {
		if _, err := st.DB().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	by := func(a platformstore.Actor, target int64) platformstore.MemberChangeParams {
		return platformstore.MemberChangeParams{TeamID: 2, UserID: target, Actor: a,
			MirrorOwners: []int64{ann, bob, carl}, Now: now}
	}
	annA, carlA := platformstore.Actor{UserID: ann}, platformstore.Actor{UserID: carl}

	members, err := st.TeamMembers(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	creators := map[string]bool{}
	for _, m := range members {
		creators[m.Handle] = m.Creator
	}
	if !creators["ann"] || creators["bob"] || creators["carl"] {
		t.Fatalf("creator flag: %v", creators)
	}

	if _, err := st.SetMemberRole(ctx, by(carlA, ann), "member"); !errors.Is(err, platformstore.ErrCreatorTarget) {
		t.Fatalf("another owner demotes the creator: %v", err)
	}
	if _, err := st.SetMemberRole(ctx, by(carlA, ann), "owner"); !errors.Is(err, platformstore.ErrCreatorTarget) {
		t.Fatalf("another owner's same-role call on the creator: %v", err)
	}
	if _, err := st.RemoveMember(ctx, by(carlA, ann)); !errors.Is(err, platformstore.ErrCreatorTarget) {
		t.Fatalf("another owner removes the creator: %v", err)
	}
	if _, ok, _ := st.TeamSession(ctx, "sann0000000000000000000000000000", ann, 2); !ok {
		t.Fatal("a refused change revoked the creator's session")
	}
	// Anyone else is changed as before.
	if _, err := st.SetMemberRole(ctx, by(carlA, bob), "owner"); err != nil {
		t.Fatalf("another owner promotes a non-creator: %v", err)
	}
	// The creator steps down themself; the operator may still change them.
	if _, err := st.SetMemberRole(ctx, by(annA, ann), "member"); err != nil {
		t.Fatalf("the creator steps down: %v", err)
	}
	if _, err := st.SetMemberRole(ctx, by(carlA, ann), "owner"); !errors.Is(err, platformstore.ErrCreatorTarget) {
		t.Fatalf("a creator who stepped down is still protected: %v", err)
	}
	if _, err := st.RemoveMember(ctx, by(platformstore.Actor{UserID: op, Operator: true}, ann)); err != nil {
		t.Fatalf("an operator removes the creator: %v", err)
	}
}
