package platformmail

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
)

// TestLetterTableMatchesTemplateEnum: every kind the queue can hold (the platform_email.template ENUM
// after all migrations) has a row in letterTable and nothing else does. A new kind added to the
// ENUM without saying what it needs to be sent is red here, not «expired before send» on beta.
func TestLetterTableMatchesTemplateEnum(t *testing.T) {
	st := openOutbox(t)
	var colType string
	if err := st.DB().Get(&colType, `SELECT COLUMN_TYPE FROM information_schema.COLUMNS
WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'platform_email' AND COLUMN_NAME = 'template'`); err != nil {
		t.Fatal(err)
	}
	inner := strings.TrimSuffix(strings.TrimPrefix(colType, "enum("), ")")
	var enum []string
	for _, v := range strings.Split(inner, ",") {
		enum = append(enum, strings.Trim(v, "'"))
	}
	sort.Strings(enum)
	if strings.Join(enum, " ") != strings.Join(letterKinds, " ") {
		t.Fatalf("platform_email.template ENUM %v\nletterTable kinds          %v", enum, letterKinds)
	}
	for _, k := range letterKinds {
		if letterTable[k].needs == needNothing && letterTable[k].expiry != 0 {
			t.Fatalf("%s: a letter with no way in has nothing to expire", k)
		}
	}
}

// TestWorkerSendsOperatorLetters (Codex #182 pass 2, no. 3): an operator without an app signs in and
// gets operator_setup with the code only; a console reset sends operator_alert, no link, no code,
// to every operator. Both are queued by the store calls that queue them in production.
func TestWorkerSendsOperatorLetters(t *testing.T) {
	st := openOutbox(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	opA, opB := "delivered+op-a@resend.dev", "delivered+op-b@resend.dev"
	if _, err := st.SyncOperators(ctx, []string{opA, opB}, now,
		func() (string, error) { return "!unusable", nil },
		func(email string) string { return strings.Split(strings.Split(email, "@")[0], "+")[1] }); err != nil {
		t.Fatal(err)
	}
	a, err := st.UserByEmail(ctx, opA)
	if err != nil {
		t.Fatal(err)
	}
	started, err := st.StartOperatorSecondStep(ctx, platformstore.StartSecondStep{
		UserID: a.ID, CredGen: a.CredGen, TicketHash: strings.Repeat("a", 64), MailCodeHash: strings.Repeat("b", 64),
		SetupLetter: platformstore.Letter{Code: "381904"}, Now: now,
	}, platformstore.SecondStepPolicy{TicketTTL: 10 * time.Minute, MaxTicketAttempts: 5, MaxFailures: 10,
		LockFor: 15 * time.Minute, MaxSetupLettersPer: 5})
	if err != nil || !started.LetterQueued {
		t.Fatalf("start second step = %+v, %v", started, err)
	}
	if _, err := st.ResetOperatorSecondStep(ctx, opB, "", now); err != nil {
		t.Fatal(err)
	}

	fs := &fakeSender{}
	w, err := New(st.DB(), fs, Config{Enabled: true, From: "lekalo <no-reply@lekalo.studio>", BaseDomain: "beta.lekalo.studio"})
	if err != nil {
		t.Fatal(err)
	}
	w.SetClock(func() time.Time { return now.Add(time.Minute) })
	for range 3 {
		if _, err := w.Tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	type row struct {
		To       string  `db:"to_email"`
		Template string  `db:"template"`
		Status   string  `db:"status"`
		Err      *string `db:"last_error"`
	}
	var rows []row
	if err := st.DB().Select(&rows, `SELECT to_email, template, status, last_error FROM platform_email
WHERE template IN ('operator_setup','operator_alert') ORDER BY CAST(template AS CHAR), to_email`); err != nil {
		t.Fatal(err)
	}
	want := []string{"operator_alert " + opA, "operator_alert " + opB, "operator_setup " + opA}
	if len(rows) != len(want) {
		t.Fatalf("rows = %+v, want %v", rows, want)
	}
	for i, r := range rows {
		if r.Template+" "+r.To != want[i] || r.Status != "sent" {
			t.Fatalf("row %d = %+v (error %v), want %s sent", i, r, r.Err, want[i])
		}
	}
	var setup *Message
	for i := range fs.sent {
		if fs.sent[i].To == opA && strings.Contains(fs.sent[i].Text, spaced("381904")) {
			setup = &fs.sent[i]
		}
	}
	if setup == nil {
		t.Fatalf("no setup letter with the code among %d sent", len(fs.sent))
	}

	// The setup code lives as long as its ticket (the letter says «valid 10 min»): a letter still
	// queued past it fails instead of mailing a dead code.
	if _, err := st.DB().ExecContext(ctx, `INSERT INTO platform_email (to_email, template, payload, status, created_at)
VALUES (?, 'operator_setup', '{"code":"551200"}', 'pending', ?)`, "delivered+op-late@resend.dev", now.Add(-11*time.Minute)); err != nil {
		t.Fatal(err)
	}
	// No Sweep first (Codex #182 pass 3, no. 1): claim itself refuses the dead code by its age.
	if _, err := w.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if r := rowOf(t, st, "delivered+op-late@resend.dev"); r.Status != "failed" || r.Attempts != 0 ||
		r.LastErr.String != "expired before send" {
		t.Fatalf("late setup letter = %+v", r)
	}
	for _, m := range fs.sent {
		if strings.Contains(m.Text, spaced("551200")) {
			t.Fatal("a dead setup code was mailed")
		}
	}
	// Sweep still blanks it afterwards: no dead secret in plain text.
	if _, err := w.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if r := rowOf(t, st, "delivered+op-late@resend.dev"); strings.Contains(r.Payload, "551200") {
		t.Fatalf("swept setup letter = %+v", r)
	}
}
