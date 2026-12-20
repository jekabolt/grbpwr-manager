package platformstore_test

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
)

// handleRule is platformauth's handlePattern (2–63 of [a-z0-9._-], a letter or digit first).
var handleRule = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,62}$`)

func seedHandles(t *testing.T, st *platformstore.Store, base string, upTo int) {
	t.Helper()
	for n := 1; n <= upTo; n++ {
		h := base
		if n > 1 {
			h = fmt.Sprintf("%s-%d", base, n)
		}
		if _, err := st.DB().Exec(`INSERT INTO platform_user (email, handle, password_hash, status) VALUES (?, ?, 'h', 'active')`,
			fmt.Sprintf("seed%d.%s@x.io", n, strings.ReplaceAll(base, "_", "")), h); err != nil {
			t.Fatal(err)
		}
	}
}

func allocHandle(t *testing.T, st *platformstore.Store, email, base string, fixed bool) (string, error) {
	t.Helper()
	return platformstore.InsertUserForTest(context.Background(), st, email, base, fixed, time.Now().UTC())
}

// A derived handle is always found: with base … base-50 all taken (50 «delivered…» on beta), the
// 51st person gets base-<6 random a–z0–9>, a handle by the usual rule; a 52nd gets another one.
// A long base is cut, never the tail. A candidate someone shows as their @username is skipped. A
// chosen (fixed) handle that is taken is still refused.
func TestDerivedHandleAlwaysFound(t *testing.T) {
	st := openFresh(t)

	seedHandles(t, st, "delivered", platformstore.MaxHandleTriesForTest)
	random := regexp.MustCompile(`^delivered-[a-z0-9]{6}$`)
	h51, err := allocHandle(t, st, "delivered+51@resend.dev", "delivered", false)
	if err != nil || !random.MatchString(h51) || !handleRule.MatchString(h51) {
		t.Fatalf("51st delivered: %q, %v", h51, err)
	}
	h52, err := allocHandle(t, st, "delivered+52@resend.dev", "delivered", false)
	if err != nil || !random.MatchString(h52) || h52 == h51 {
		t.Fatalf("52nd delivered: %q (51st %q), %v", h52, h51, err)
	}

	long := strings.Repeat("l", 59) // HandleBase's longest base
	seedHandles(t, st, long, platformstore.MaxHandleTriesForTest)
	hl, err := allocHandle(t, st, "long@x.io", long, false)
	if err != nil || len(hl) > platformstore.HandleMaxLenForTest || !handleRule.MatchString(hl) ||
		!regexp.MustCompile(`^l{56}-[a-z0-9]{6}$`).MatchString(hl) {
		t.Fatalf("long base: %q (%d chars), %v", hl, len(hl), err)
	}

	// The @username namespace: anna is a handle, anna-2 someone's @username → anna-3.
	seedHandles(t, st, "anna", 1)
	if _, err := st.DB().Exec(`INSERT INTO platform_user (email, handle, public_username, password_hash, status)
VALUES ('other@x.io', 'other', 'anna-2', 'h', 'active')`); err != nil {
		t.Fatal(err)
	}
	if h, err := allocHandle(t, st, "anna@y.io", "anna", false); err != nil || h != "anna-3" {
		t.Fatalf("held @username: %q, %v", h, err)
	}
	// LIKE wildcards in the base read only its own names: a_b's candidates are a_b, a_b-2 …
	seedHandles(t, st, "axb", 3)
	seedHandles(t, st, "a_b", 1)
	if h, err := allocHandle(t, st, "a_b@y.io", "a_b", false); err != nil || h != "a_b-2" {
		t.Fatalf("underscore base: %q, %v", h, err)
	}

	// Chosen handles: taken → platformstore.ErrHandleTaken, someone's @username → platformstore.ErrHandleTaken, free → as is.
	if _, err := allocHandle(t, st, "pick1@x.io", "delivered", true); !errors.Is(err, platformstore.ErrHandleTaken) {
		t.Fatalf("fixed taken handle: %v", err)
	}
	if _, err := allocHandle(t, st, "pick2@x.io", "anna-2", true); !errors.Is(err, platformstore.ErrHandleTaken) {
		t.Fatalf("fixed handle held as @username: %v", err)
	}
	if h, err := allocHandle(t, st, "pick3@x.io", "picked.name", true); err != nil || h != "picked.name" {
		t.Fatalf("fixed free handle: %q, %v", h, err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_user WHERE email LIKE 'pick%'`); n != 1 {
		t.Fatalf("refused fixed handles left %d rows", n)
	}
}
