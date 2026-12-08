package platformmail

import (
	"context"
	"testing"
	"time"
)

// A queued team letter goes only while its team is active: the invite of a team deleted or
// suspended after it was queued, or of a wiped team, is never sent (teams-guard, 06.12).
func TestWorkerDropsLettersOfUnavailableTeams(t *testing.T) {
	st := openOutbox(t)
	ctx := context.Background()
	db := st.DB()
	for _, q := range []string{
		`INSERT INTO team (id, slug, name, status) VALUES
 (2, 'live', 'Live', 'active'), (3, 'gone', 'Gone', 'deleted'), (4, 'paused', 'Paused', 'suspended')`,
		`INSERT INTO platform_email (to_email, template, payload, status, created_at, team_id) VALUES
 ('live@x.io', 'invite', '{"link":"https://live.beta.lekalo.studio/join#token=L","team_name":"Live"}', 'pending', UTC_TIMESTAMP(3), 2),
 ('gone@x.io', 'invite', '{"link":"https://gone.beta.lekalo.studio/join#token=G","team_name":"Gone"}', 'pending', UTC_TIMESTAMP(3), 3),
 ('paused@x.io', 'invite', '{"link":"https://paused.beta.lekalo.studio/join#token=P","team_name":"Paused"}', 'pending', UTC_TIMESTAMP(3), 4),
 ('wiped@x.io', 'invite', '{"link":"https://wiped.beta.lekalo.studio/join#token=W","team_name":"Wiped"}', 'pending', UTC_TIMESTAMP(3), 99),
 ('paused-join@x.io', 'join_code', '{"link":"https://paused.beta.lekalo.studio/join","code":"123456","team_name":"Paused"}', 'pending', UTC_TIMESTAMP(3), 4)`,
		// A letter that names no team is untouched by team status.
		`INSERT INTO platform_email (to_email, template, payload, status, created_at) VALUES
 ('plain@x.io', 'reset', '{"link":"https://beta.lekalo.studio/reset#token=R","code":"654321"}', 'pending', UTC_TIMESTAMP(3))`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	fs := &fakeSender{}
	w, err := New(db, fs, Config{Enabled: true, From: "lekalo <no-reply@lekalo.studio>", BaseDomain: "beta.lekalo.studio"})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	w.SetClock(func() time.Time { return now })
	if _, err := w.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	sent := map[string]bool{}
	for _, m := range fs.sent {
		sent[m.To] = true
	}
	for _, to := range []string{"live@x.io", "plain@x.io"} {
		if !sent[to] || rowOf(t, st, to).Status != "sent" {
			t.Errorf("%s not sent (row %+v)", to, rowOf(t, st, to))
		}
	}
	for _, to := range []string{"gone@x.io", "paused@x.io", "wiped@x.io", "paused-join@x.io"} {
		if sent[to] {
			t.Errorf("letter of an unavailable team sent to %s", to)
		}
		if r := rowOf(t, st, to); r.Status != "failed" || r.LastErr.String != TeamUnavailableError || r.Attempts != 0 {
			t.Errorf("%s row = %+v, want failed %q with no attempt", to, r, TeamUnavailableError)
		}
	}
}
