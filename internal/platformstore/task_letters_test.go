package platformstore_test

import (
	"context"
	"testing"
)

// lekalo board item 2: task letters reach only a team's active members with a confirmed address.
func TestTaskLetters(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	for _, q := range []string{
		`INSERT INTO platform_user (id, email, handle, password_hash, status, email_verified_at) VALUES (201, 'ya@x.io', 'ya', 'h', 'active', UTC_TIMESTAMP(3))`,
		`INSERT INTO platform_user (id, email, handle, password_hash, status) VALUES (202, 'vi@x.io', 'vi', 'h', 'active')`,
		`INSERT INTO platform_user (id, email, handle, password_hash, status, email_verified_at) VALUES (203, 'ka@x.io', 'ka', 'h', 'active', UTC_TIMESTAMP(3))`,
		`INSERT INTO team_member (team_id, user_id, role, status) VALUES (1, 201, 'member', 'active')`,
		`INSERT INTO team_member (team_id, user_id, role, status) VALUES (1, 202, 'member', 'active')`,
		`INSERT INTO team_member (team_id, user_id, role, status) VALUES (1, 203, 'member', 'removed')`,
	} {
		if _, err := st.DB().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	got, err := st.MemberEmails(ctx, 1, []string{"ya", "vi", "ka", "nobody"})
	if err != nil || len(got) != 1 || got["ya"] != "ya@x.io" {
		t.Fatalf("emails = %v, %v", got, err)
	}
	if err := st.EnqueueTaskLetter(ctx, 1, "ya@x.io", "task_digest", []byte(`{"link":"https://x"}`)); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := st.DB().Get(&n, `SELECT COUNT(*) FROM platform_email WHERE template = 'task_digest' AND team_id = 1 AND status = 'pending'`); err != nil || n != 1 {
		t.Fatalf("queued = %d, %v", n, err)
	}
	if err := st.EnqueueTaskLetter(ctx, 1, "ya@x.io", "invite", []byte(`{}`)); err == nil {
		t.Fatal("a non-task template was queued")
	}
}
