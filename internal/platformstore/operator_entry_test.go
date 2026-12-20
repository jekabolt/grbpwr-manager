package platformstore_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
)

type operatorEntryFixture struct {
	st             *platformstore.Store
	now            time.Time
	op             int64
	console, other string
}

func newOperatorEntryFixture(t *testing.T) operatorEntryFixture {
	t.Helper()
	st := openFresh(t)
	_, _, op := seedConsole(t, st)
	now := time.Now().UTC().Truncate(time.Millisecond)
	f := operatorEntryFixture{st: st, now: now, op: op, console: "operator-console-a", other: "operator-console-b"}
	for _, sid := range []string{f.console, f.other} {
		if err := st.CreateSession(context.Background(), sid, op, 0, platformstore.SessionConsole, 0, now); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f operatorEntryFixture) issue(t *testing.T, c byte, teamID int64, parent string) string {
	t.Helper()
	hash := strings.Repeat(string(c), 64)
	if err := f.st.IssueOperatorEntry(context.Background(), f.op, parent, platformstore.NewToken{
		CodeHash: hsChallenge, TeamID: teamID, TokenHash: hash, ExpiresAt: f.now.Add(time.Minute),
	}, f.now); err != nil {
		t.Fatal(err)
	}
	return hash
}

func (f operatorEntryFixture) params(hash, slug, sid, verifier string) platformstore.OperatorEntry {
	return platformstore.OperatorEntry{
		TokenHash: hash, TeamSlug: slug, Verifier: verifier, SID: sid, Now: f.now,
	}
}

func assertOperatorCodeSpent(t *testing.T, f operatorEntryFixture, hash string) {
	t.Helper()
	if n := countRows(t, f.st, `SELECT COUNT(*) FROM email_token WHERE token_hash = ? AND used_at IS NULL`, hash); n != 0 {
		t.Fatalf("operator code %q remains usable", hash)
	}
}

func TestOperatorEntryFailureSpendsCode(t *testing.T) {
	t.Run("wrong verifier", func(t *testing.T) {
		f := newOperatorEntryFixture(t)
		hash := f.issue(t, 'a', 2, f.console)
		p := f.params(hash, "acme", "operator-child-a", strings.Repeat("x", 43))
		if _, err := f.st.ExchangeOperatorEntry(context.Background(), p); !errors.Is(err, platformstore.ErrTokenInvalid) {
			t.Fatalf("wrong verifier = %v", err)
		}
		assertOperatorCodeSpent(t, f, hash)
		p.Verifier = hsVerifier
		if _, err := f.st.ExchangeOperatorEntry(context.Background(), p); !errors.Is(err, platformstore.ErrTokenInvalid) {
			t.Fatalf("right verifier after refusal = %v", err)
		}
	})

	t.Run("wrong workspace", func(t *testing.T) {
		f := newOperatorEntryFixture(t)
		hash := f.issue(t, 'b', 2, f.console)
		p := f.params(hash, "other-workspace", "operator-child-b", hsVerifier)
		if _, err := f.st.ExchangeOperatorEntry(context.Background(), p); !errors.Is(err, platformstore.ErrTokenInvalid) {
			t.Fatalf("wrong workspace = %v", err)
		}
		assertOperatorCodeSpent(t, f, hash)
		p.TeamSlug = "acme"
		if _, err := f.st.ExchangeOperatorEntry(context.Background(), p); !errors.Is(err, platformstore.ErrTokenInvalid) {
			t.Fatalf("right workspace after refusal = %v", err)
		}
	})
}

func TestOperatorEntryRefusesRenamedWorkspaceAndSpendsCode(t *testing.T) {
	f := newOperatorEntryFixture(t)
	hash := f.issue(t, 'c', 2, f.console)
	if err := f.st.RenameTeam(context.Background(), 2, "acme-two", "", f.now); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.ExchangeOperatorEntry(context.Background(), f.params(hash, "acme", "operator-child-c", hsVerifier)); !errors.Is(err, platformstore.ErrTokenInvalid) {
		t.Fatalf("old workspace name = %v", err)
	}
	assertOperatorCodeSpent(t, f, hash)
}

func TestOperatorEntryRechecksIssuingConsole(t *testing.T) {
	f := newOperatorEntryFixture(t)
	f.st.DB().SetMaxOpenConns(8)
	hash := f.issue(t, 'd', 2, f.console)
	holder, err := f.st.DB().Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	var id int64
	if err := holder.Get(&id, `SELECT id FROM team WHERE id = 2 FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := f.st.ExchangeOperatorEntry(context.Background(), f.params(hash, "acme", "operator-child-d", hsVerifier))
		done <- err
	}()
	waitLockWaiters(t, f.st, "team", 1)
	if _, err := f.st.DB().Exec(`UPDATE email_token SET parent_sid = ? WHERE token_hash = ?`, f.other, hash); err != nil {
		t.Fatal(err)
	}
	if err := holder.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := recv(t, "operator entry", done); !errors.Is(err, platformstore.ErrTokenInvalid) {
		t.Fatalf("code moved to another console = %v", err)
	}
	assertOperatorCodeSpent(t, f, hash)
}

func TestOperatorEntryWorkspaceStateLeavesCodeRetryable(t *testing.T) {
	t.Run("updating", func(t *testing.T) {
		f := newOperatorEntryFixture(t)
		hash := f.issue(t, 'e', 2, f.console)
		p := f.params(hash, "acme", "operator-child-e", hsVerifier)
		p.SchemaBehind = func(tenant.Team) bool { return true }
		if _, err := f.st.ExchangeOperatorEntry(context.Background(), p); !errors.Is(err, platformstore.ErrTeamUpdating) {
			t.Fatalf("updating workspace = %v", err)
		}
		if n := countRows(t, f.st, `SELECT COUNT(*) FROM email_token WHERE token_hash = ? AND used_at IS NULL`, hash); n != 1 {
			t.Fatal("updating workspace spent the code")
		}
		p.SchemaBehind = nil
		if _, err := f.st.ExchangeOperatorEntry(context.Background(), p); err != nil {
			t.Fatalf("retry after updating = %v", err)
		}
	})

	t.Run("not ready", func(t *testing.T) {
		f := newOperatorEntryFixture(t)
		hash := f.issue(t, 'f', 4, f.console)
		p := f.params(hash, "prov", "operator-child-f", hsVerifier)
		if _, err := f.st.ExchangeOperatorEntry(context.Background(), p); !errors.Is(err, platformstore.ErrTeamNotReady) {
			t.Fatalf("not-ready workspace = %v", err)
		}
		if n := countRows(t, f.st, `SELECT COUNT(*) FROM email_token WHERE token_hash = ? AND used_at IS NULL`, hash); n != 1 {
			t.Fatal("not-ready workspace spent the code")
		}
		if _, err := f.st.DB().Exec(`UPDATE team SET status = 'active' WHERE id = 4`); err != nil {
			t.Fatal(err)
		}
		if _, err := f.st.ExchangeOperatorEntry(context.Background(), p); err != nil {
			t.Fatalf("retry after ready = %v", err)
		}
	})

	t.Run("invalid before not ready", func(t *testing.T) {
		f := newOperatorEntryFixture(t)
		hash := f.issue(t, '1', 4, f.console)
		p := f.params(hash, "prov", "operator-child-g", strings.Repeat("x", 43))
		if _, err := f.st.ExchangeOperatorEntry(context.Background(), p); !errors.Is(err, platformstore.ErrTokenInvalid) {
			t.Fatalf("wrong verifier into not-ready workspace = %v", err)
		}
		assertOperatorCodeSpent(t, f, hash)
	})
}
