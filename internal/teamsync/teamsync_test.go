package teamsync_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/store"
	"github.com/jekabolt/grbpwr-manager/internal/teamsync"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	"github.com/jekabolt/grbpwr-manager/internal/testdbguard"
)

// Team databases of this package only: the store tests own grbpwr_test.
const (
	dbOne    = "teamsync_one_test"
	dbPrefix = "tsyt_"
	dbTwo    = dbPrefix + "b0000001"
)

func dsn(t *testing.T, db string) string {
	t.Helper()
	host := os.Getenv("MYSQL_HOST")
	if host == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("CI set but MYSQL_HOST empty")
		}
		t.Skip("no test MySQL (run through test-db.sh)")
	}
	port := os.Getenv("MYSQL_PORT")
	if port == "" {
		port = "3306"
	}
	return fmt.Sprintf("%s:%s@tcp(%s:%s)/%s?parseTime=true&multiStatements=true",
		os.Getenv("MYSQL_USER"), os.Getenv("MYSQL_PASSWORD"), host, port, db)
}

func TestMain(m *testing.M) {
	os.Exit(serialized(m))
}

// serialized runs the package holding a server-wide lock shared with the tenantdb tests: the
// disposable test MySQL keeps its data in memory, and two packages migrating full team schemas at
// once can exhaust it.
func serialized(m *testing.M) int {
	host := os.Getenv("MYSQL_HOST")
	if host == "" {
		return m.Run()
	}
	port := os.Getenv("MYSQL_PORT")
	if port == "" {
		port = "3306"
	}
	db, err := sql.Open("mysql", fmt.Sprintf("%s:%s@tcp(%s:%s)/", os.Getenv("MYSQL_USER"), os.Getenv("MYSQL_PASSWORD"), host, port))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer db.Close()
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer conn.Close()
	var got sql.NullInt64
	if err := conn.QueryRowContext(ctx, `SELECT GET_LOCK('teams_schema_tests', 900)`).Scan(&got); err != nil || got.Int64 != 1 {
		fmt.Fprintf(os.Stderr, "test schema lock: %v %v\n", got, err)
		return 1
	}
	defer conn.ExecContext(ctx, `SELECT RELEASE_LOCK('teams_schema_tests')`)
	return m.Run()
}

func TestEnsureAndDisable(t *testing.T) {
	d := dsn(t, dbOne)
	if err := testdbguard.CheckMySQLDSN(d); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	root, err := sql.Open("mysql", dsn(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for _, db := range []string{dbOne, dbTwo} {
		for _, q := range []string{"DROP DATABASE IF EXISTS `" + db + "`", "CREATE DATABASE `" + db + "` CHARACTER SET utf8mb4"} {
			if _, err := root.ExecContext(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Cleanup(func() {
		if r, err := sql.Open("mysql", dsn(t, "")); err == nil {
			for _, db := range []string{dbOne, dbTwo} {
				_, _ = r.Exec("DROP DATABASE IF EXISTS `" + db + "`")
			}
			r.Close()
		}
	})
	// Team B gets the real migrations. Team #1 only needs the two admin tables (the test container
	// keeps its data in memory; a second full schema is not worth it).
	if _, err := store.MigrateTeam(ctx, d, dbTwo); err != nil {
		t.Fatalf("migrate %s: %v", dbTwo, err)
	}
	for _, tb := range []string{"admins", "admin_permission"} {
		if _, err := root.ExecContext(ctx, "CREATE TABLE `"+dbOne+"`.`"+tb+"` LIKE `"+dbTwo+"`.`"+tb+"`"); err != nil {
			t.Fatalf("copy %s: %v", tb, err)
		}
	}

	one := tenant.TeamOne(dbOne)
	two := tenant.Team{ID: 2, Slug: "bravo", DBName: dbTwo, Status: tenant.StatusActive}
	cfg := store.Config{DSN: d, MaxOpenConnections: 2, MaxIdleConnections: 2}
	cfg.Tenant.Team1 = one
	cfg.Tenant.DBPrefix = dbPrefix
	cfg.Tenant.Strict = true
	st, err := store.NewForTest(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	admins := st.Admin()
	ctxB := tenant.With(ctx, two)

	// No team: refused before any statement.
	// fb is the new member's grant a step down falls back to.
	fb := []entity.AdminPermission{{Section: "models", Access: entity.AccessWrite}}
	const fbRows = "models:write"
	if err := teamsync.MirrorRole(ctx, admins, "kate", false, fb); !errors.Is(err, tenant.ErrNoTenant) {
		t.Fatalf("no team: %v", err)
	}
	if err := teamsync.DisableAdmin(ctx, admins, "kate"); !errors.Is(err, tenant.ErrNoTenant) {
		t.Fatalf("disable, no team: %v", err)
	}
	if err := teamsync.RestoreOwner(ctx, admins, "kate"); !errors.Is(err, tenant.ErrNoTenant) {
		t.Fatalf("restore, no team: %v", err)
	}

	// A missing member row is created in team B only, enabled, with the new member's grant.
	if err := teamsync.MirrorRole(ctxB, admins, " kate ", false, fb); err != nil {
		t.Fatal(err)
	}
	acc, err := admins.GetAccountWithPermissions(ctxB, "kate")
	if err != nil {
		t.Fatal(err)
	}
	if acc.IsSuper || acc.Disabled || len(acc.Permissions) != 1 || acc.Permissions[0] != fb[0] {
		t.Fatalf("created %+v", acc)
	}
	hash, err := admins.PasswordHashByUsername(ctxB, "kate")
	if err != nil || !strings.HasPrefix(hash, "!unusable$") || len(hash) < 40 {
		t.Fatalf("hash %q %v", hash, err)
	}
	if _, err := admins.GetAdminByUsername(tenant.With(ctx, one), "kate"); err == nil {
		t.Fatal("the member landed in team #1's database")
	}
	if err := teamsync.DisableAdmin(ctxB, admins, "kate"); err != nil {
		t.Fatal(err)
	}
	if err := teamsync.DisableAdmin(ctxB, admins, "kate"); err != nil {
		t.Fatalf("second disable: %v", err)
	}

	type row struct {
		super, disabled, pending bool
		rights                   string
	}
	read := func(handle string) row {
		t.Helper()
		a, err := admins.GetAccountWithPermissions(ctxB, handle)
		if err != nil {
			t.Fatal(err)
		}
		var r []string
		for _, p := range a.Permissions {
			r = append(r, p.Section+":"+string(p.Access))
		}
		sort.Strings(r)
		return row{a.IsSuper, a.Disabled, a.JoinPending, strings.Join(r, ",")}
	}
	mirror := func(handle string, super bool) {
		t.Helper()
		if err := teamsync.MirrorRole(ctxB, admins, handle, super, fb); err != nil {
			t.Fatal(err)
		}
	}
	zones := []entity.AdminPermission{{Section: "orders", Access: entity.AccessRead}, {Section: "tasks", Access: entity.AccessWrite}}
	const zoneRows = "orders:read,tasks:write"
	member := func(handle string, perms []entity.AdminPermission) {
		t.Helper()
		if err := teamsync.StageAdmin(ctxB, admins, handle, perms); err != nil {
			t.Fatal(err)
		}
		if err := teamsync.EnableAdmin(ctxB, admins, handle); err != nil {
			t.Fatal(err)
		}
	}

	// A member with no zones and one with zones: the same role again changes nothing (no fallback on
	// a member written as a member); admin keeps the zones behind the flag, back to member gives them
	// back; no zones before the promotion falls back to the new member's grant.
	member("nora", nil)
	member("zack", zones)
	mirror("nora", false)
	mirror("zack", false)
	if got := read("nora"); got != (row{}) {
		t.Fatalf("no zones, same role again: %+v", got)
	}
	if got := read("zack"); got != (row{rights: zoneRows}) {
		t.Fatalf("zones, same role again: %+v", got)
	}
	for _, c := range []struct{ handle, before, after string }{
		{"nora", "", fbRows},
		{"zack", zoneRows, zoneRows},
	} {
		mirror(c.handle, true)
		if got := read(c.handle); got != (row{super: true, rights: c.before}) {
			t.Fatalf("%s promoted: %+v", c.handle, got)
		}
		acc, err := admins.GetAccountWithPermissions(ctxB, c.handle)
		if err != nil || len(acc.EffectivePermissions()) != 0 {
			t.Fatalf("%s promoted: kept rows reach the account: %v", c.handle, err)
		}
		mirror(c.handle, false)
		if got := read(c.handle); got != (row{rights: c.after}) {
			t.Fatalf("%s back to member: %+v, want %q", c.handle, got, c.after)
		}
		mirror(c.handle, false)
		if got := read(c.handle); got != (row{rights: c.after}) {
			t.Fatalf("%s member again: %+v", c.handle, got)
		}
	}

	// A role write never turns a row on: off by hand, staged by an access write, off by a removal
	// (kate above), held by an unfinished join.
	member("hand", zones)
	if err := admins.SetAccountDisabled(ctxB, "hand", true); err != nil {
		t.Fatal(err)
	}
	member("staged", zones)
	if err := teamsync.StageAdmin(ctxB, admins, "staged", []entity.AdminPermission{{Section: "tasks", Access: entity.AccessRead}}); err != nil {
		t.Fatal(err)
	}
	joins, ok := admins.(interface {
		StageJoin(context.Context, string, string, bool, []entity.AdminPermission) error
	})
	if !ok {
		t.Fatal("the admin store stages joins")
	}
	if err := joins.StageJoin(ctxB, "joining", "!unusable$x", false, zones); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		handle string
		want   row
	}{
		{"hand", row{disabled: true, rights: zoneRows}},
		{"staged", row{disabled: true, rights: "tasks:read"}},
		{"kate", row{disabled: true, rights: fbRows}},
		{"joining", row{disabled: true, pending: true, rights: zoneRows}},
	} {
		mirror(c.handle, false)
		if got := read(c.handle); got != c.want {
			t.Fatalf("%s, same role again: %+v, want %+v", c.handle, got, c.want)
		}
		mirror(c.handle, true)
		mirror(c.handle, false)
		if got := read(c.handle); got != c.want {
			t.Fatalf("%s, admin and back: %+v, want still off with the same zones %+v", c.handle, got, c.want)
		}
	}

	// An access write that lost the race to a promotion: RestoreOwner leaves an owner (super, the
	// staged rights behind the flag, as any owner's) and turns the row on, as the write's own last
	// step would have.
	member("lost", zones)
	mirror("lost", true)
	if err := teamsync.StageAdmin(ctxB, admins, "lost", zones); err != nil {
		t.Fatal(err)
	}
	if err := teamsync.RestoreOwner(ctxB, admins, "lost"); err != nil {
		t.Fatal(err)
	}
	if got := read("lost"); got != (row{super: true, rights: zoneRows}) {
		t.Fatalf("restored owner: %+v", got)
	}
	if err := teamsync.RestoreOwner(ctxB, admins, "fresh-owner"); err != nil {
		t.Fatal(err)
	}
	if got := read("fresh-owner"); got != (row{super: true}) {
		t.Fatalf("restored missing owner: %+v", got)
	}
	// An owner as the seed writes one (super, no rows) stepping down: the new member's grant.
	mirror("fresh-owner", false)
	if got := read("fresh-owner"); got != (row{rights: fbRows}) {
		t.Fatalf("owner stepped down: %+v", got)
	}
	if h2, _ := admins.PasswordHashByUsername(ctxB, "kate"); h2 != hash {
		t.Fatal("a role write replaced the password hash")
	}

	// Disabling someone with no row is not an error.
	if err := teamsync.DisableAdmin(ctxB, admins, "ghost"); err != nil {
		t.Fatalf("disable ghost: %v", err)
	}
	if err := teamsync.MirrorRole(ctxB, admins, "  ", false, fb); err == nil {
		t.Fatal("empty handle accepted")
	}
}
