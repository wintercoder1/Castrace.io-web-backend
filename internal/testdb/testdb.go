// Package testdb gives tests a fresh, migrated database on a local PostgreSQL (test support only).
package testdb

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	"casttrace.io/api/internal/db"
	_ "casttrace.io/api/internal/pgtest"
)

// New returns an empty, migrated database, or skips the test when CASTTRACE_TEST_PG ("host:port"
// of a trust-auth PostgreSQL) is not set.
func New(t testing.TB) *sql.DB {
	t.Helper()
	addr := os.Getenv("CASTTRACE_TEST_PG")
	if addr == "" {
		t.Skip("set CASTTRACE_TEST_PG=host:port of a trust-auth PostgreSQL to run database tests")
	}
	admin, err := sql.Open("pgtest", addr+"/postgres")
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	name := fmt.Sprintf("ct_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		a, _ := sql.Open("pgtest", addr+"/postgres")
		a.Exec("DROP DATABASE " + name + " WITH (FORCE)")
		a.Close()
	})
	d, err := db.Open(context.Background(), "pgtest", addr+"/"+name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	if _, err := db.Migrate(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	return d
}
