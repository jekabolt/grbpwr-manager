// Package pkgdb gives one Go test package a MySQL database of its own on the disposable server
// named by MYSQL_*, so `go test ./internal/store/...` can run packages in parallel: without it
// every package migrated and wiped the same MYSQL_DATABASE, and the run needed -p 1.
package pkgdb

import (
	"database/sql"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"

	_ "github.com/go-sql-driver/mysql"
	"github.com/jekabolt/grbpwr-manager/internal/testdbguard"
)

var packageName = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// Name derives the package database from the shared one: grbpwr_test + library → grbpwr_library_test.
func Name(base, pkg string) (string, error) {
	if !packageName.MatchString(pkg) {
		return "", fmt.Errorf("package name %q must be lowercase letters, digits and _", pkg)
	}
	if !strings.HasSuffix(base, "_test") {
		return "", fmt.Errorf("database %q is not a test database: its name must end with _test", base)
	}
	name := strings.TrimSuffix(base, "_test") + "_" + pkg + "_test"
	if len(name) > 64 {
		return "", fmt.Errorf("database name %q is longer than 64 characters", name)
	}
	return name, nil
}

var (
	mu    sync.Mutex
	ready = map[string]result{}
)

type result struct {
	dsn string
	err error
}

// DSN drops and creates <base>_<pkg>_test once per test binary and returns its DSN
// (parseTime, multiStatements). Both the shared and the package database pass the testdbguard check
// before anything is dropped.
func DSN(pkg string) (string, error) {
	mu.Lock()
	defer mu.Unlock()
	if r, ok := ready[pkg]; ok {
		return r.dsn, r.err
	}
	dsn, err := create(pkg)
	ready[pkg] = result{dsn, err}
	return dsn, err
}

func create(pkg string) (string, error) {
	host, port := os.Getenv("MYSQL_HOST"), os.Getenv("MYSQL_PORT")
	user, pass, base := os.Getenv("MYSQL_USER"), os.Getenv("MYSQL_PASSWORD"), os.Getenv("MYSQL_DATABASE")
	if host == "" || port == "" || user == "" || base == "" {
		return "", fmt.Errorf("MYSQL_HOST, MYSQL_PORT, MYSQL_USER and MYSQL_DATABASE must be set")
	}
	dsnFor := func(db string) string {
		return fmt.Sprintf("%s:%s@tcp(%s:%s)/%s?parseTime=true&multiStatements=true", user, pass, host, port, db)
	}
	if err := testdbguard.CheckMySQLDSN(dsnFor(base)); err != nil {
		return "", err
	}
	name, err := Name(base, pkg)
	if err != nil {
		return "", err
	}
	dsn := dsnFor(name)
	if err := testdbguard.CheckMySQLDSN(dsn); err != nil {
		return "", err
	}
	server, err := sql.Open("mysql", dsnFor(base))
	if err != nil {
		return "", err
	}
	defer server.Close()
	for _, stmt := range []string{
		"DROP DATABASE IF EXISTS `" + name + "`",
		"CREATE DATABASE `" + name + "` CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci",
	} {
		if _, err := server.Exec(stmt); err != nil {
			return "", fmt.Errorf("%s: %w", stmt, err)
		}
	}
	return dsn, nil
}
