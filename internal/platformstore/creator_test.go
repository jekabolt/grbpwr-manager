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

// TestNoCreatorFailsClosed: a team without a recorded creator (team #1 predates the record) guards
// every owner from the others: another owner neither demotes nor removes an owner, not even with a
// same-role call. A member is changed as before; an owner changes themself; an operator still may.
// Once an operator records the creator (SetTeamCreator), the normal rule applies.
func TestNoCreatorFailsClosed(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	ann, bob, op := seedConsole(t, st)
	const carl = int64(104)
	for _, q := range []string{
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
			MirrorOwners: []int64{ann, carl}, Now: now}
	}
	annA, carlA := platformstore.Actor{UserID: ann}, platformstore.Actor{UserID: carl}
	guarded := func() map[string]bool {
		t.Helper()
		members, err := st.TeamMembers(ctx, 2)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, m := range members {
			out[m.Handle] = m.Guarded()
		}
		return out
	}
	if g := guarded(); !g["ann"] || !g["carl"] || g["bob"] {
		t.Fatalf("no creator: every owner guarded, a member not: %v", g)
	}

	for _, role := range []string{"member", "owner"} {
		if _, err := st.SetMemberRole(ctx, by(carlA, ann), role); !errors.Is(err, platformstore.ErrNoCreator) {
			t.Fatalf("no creator: another owner sets an owner's role to %s: %v", role, err)
		}
	}
	if _, err := st.RemoveMember(ctx, by(carlA, ann)); !errors.Is(err, platformstore.ErrNoCreator) {
		t.Fatalf("no creator: another owner removes an owner: %v", err)
	}
	if _, ok, _ := st.TeamSession(ctx, "sann0000000000000000000000000000", ann, 2); !ok {
		t.Fatal("a refused change revoked the owner's session")
	}
	// A member is changed as before: promoted, then (an owner now) guarded like the rest.
	if _, err := st.SetMemberRole(ctx, by(carlA, bob), "owner"); err != nil {
		t.Fatalf("no creator: an owner promotes a member: %v", err)
	}
	if _, err := st.SetMemberRole(ctx, by(carlA, bob), "member"); !errors.Is(err, platformstore.ErrNoCreator) {
		t.Fatalf("no creator: the promoted owner is guarded too: %v", err)
	}
	// An owner steps down themself; the operator changes anyone.
	if _, err := st.SetMemberRole(ctx, by(platformstore.Actor{UserID: bob}, bob), "member"); err != nil {
		t.Fatalf("no creator: an owner steps down themself: %v", err)
	}
	if _, err := st.SetMemberRole(ctx, by(platformstore.Actor{UserID: op, Operator: true}, carl), "member"); err != nil {
		t.Fatalf("no creator: an operator demotes an owner: %v", err)
	}
	if _, err := st.SetMemberRole(ctx, by(platformstore.Actor{UserID: op, Operator: true}, carl), "owner"); err != nil {
		t.Fatalf("no creator: an operator promotes back: %v", err)
	}

	// The creator must be an active owner of the team.
	if _, _, err := st.SetTeamCreator(ctx, 2, "bob"); !errors.Is(err, platformstore.ErrCreatorNotOwner) {
		t.Fatalf("a member recorded as creator: %v", err)
	}
	if _, _, err := st.SetTeamCreator(ctx, 2, "nobody"); !errors.Is(err, platformstore.ErrCreatorNotOwner) {
		t.Fatalf("a stranger recorded as creator: %v", err)
	}
	if _, _, err := st.SetTeamCreator(ctx, 99, "ann"); !errors.Is(err, platformstore.ErrTeamNotFound) {
		t.Fatalf("an unknown team: %v", err)
	}
	prev, uid, err := st.SetTeamCreator(ctx, 2, "ann")
	if err != nil || prev != "" || uid != ann {
		t.Fatalf("record the creator: prev=%q uid=%d err=%v", prev, uid, err)
	}
	if g := guarded(); !g["ann"] || g["carl"] || g["bob"] {
		t.Fatalf("creator recorded: only the creator guarded: %v", g)
	}
	// The normal rule: the creator is protected, any other owner is not.
	if _, err := st.SetMemberRole(ctx, by(carlA, ann), "member"); !errors.Is(err, platformstore.ErrCreatorTarget) {
		t.Fatalf("creator recorded: another owner demotes the creator: %v", err)
	}
	if _, err := st.SetMemberRole(ctx, by(annA, carl), "member"); err != nil {
		t.Fatalf("creator recorded: the creator demotes another owner: %v", err)
	}
	// Recording again reports the previous creator; the same person is no change.
	if prev, _, err := st.SetTeamCreator(ctx, 2, "ann"); err != nil || prev != "ann" {
		t.Fatalf("record the same creator again: prev=%q err=%v", prev, err)
	}
}
