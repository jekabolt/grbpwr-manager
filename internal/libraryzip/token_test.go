package libraryzip

import (
	"errors"
	"testing"
	"time"
)

func TestTokenSignVerifyAndTeam(t *testing.T) {
	s, err := NewSigner("secret")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0).UTC()
	want := Claims{FolderID: 7, AdminID: 11, TeamID: 9, Branches: 3, FullAccess: true, Expires: now.Add(time.Minute).Unix()}
	token, err := s.Sign(want)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Verify(token, now)
	if err != nil || got != want {
		t.Fatalf("Verify = %+v, %v; want %+v", got, err, want)
	}
	if team, ok := s.TokenTeam(token); !ok || team != 9 {
		t.Fatalf("TokenTeam = %d, %v", team, ok)
	}

	last := byte('A')
	if token[len(token)-1] == 'A' {
		last = 'B'
	}
	tampered := token[:len(token)-1] + string(last)
	if _, err := s.Verify(tampered, now); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("tampered token = %v, want invalid", err)
	}
	if _, err := s.Verify(token, time.Unix(want.Expires, 0)); !errors.Is(err, ErrTokenExpired) {
		t.Fatalf("expiry boundary = %v, want expired", err)
	}
}

func TestTokenRefusesEmptySecretAndInvalidClaims(t *testing.T) {
	if _, err := NewSigner("  "); err == nil {
		t.Fatal("empty secret accepted")
	}
	s, _ := NewSigner("secret")
	if _, err := s.Sign(Claims{FolderID: 1, TeamID: 1, Expires: 1}); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("zero branches = %v, want invalid", err)
	}
}
