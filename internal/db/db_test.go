package db_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"casttrace.io/api/internal/db"
	_ "casttrace.io/api/internal/pgtest"
)

// TestDB returns a fresh, empty database on the test server in CASTTRACE_TEST_PG
// ("host:port"), or skips the test when it is not set.
func freshDB(t *testing.T) *sql.DB {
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
	name := fmt.Sprintf("ct_db_%d", time.Now().UnixNano())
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
	return d
}

func TestStatements(t *testing.T) {
	got := db.Statements("-- c\nCREATE TABLE a (x int);\n\nCREATE INDEX i ON a (x);\n")
	if len(got) != 2 || got[0] != "CREATE TABLE a (x int)" || got[1] != "CREATE INDEX i ON a (x)" {
		t.Fatalf("got %q", got)
	}
}

func TestMigrateOnceAndAgain(t *testing.T) {
	d := freshDB(t)
	ctx := context.Background()
	applied, err := db.Migrate(ctx, d)
	if err != nil || strings.Join(applied, ",") != "0001_init.sql,0002_ingested_files.sql" {
		t.Fatalf("first run: %v %v", applied, err)
	}
	applied, err = db.Migrate(ctx, d)
	if err != nil || len(applied) != 0 {
		t.Fatalf("second run should apply nothing: %v %v", applied, err)
	}
	var n int
	if err := d.QueryRow(`SELECT count(*) FROM information_schema.tables WHERE table_name IN ('podcasts','episodes','transcripts')`).Scan(&n); err != nil || n != 3 {
		t.Fatalf("tables: %d %v", n, err)
	}
}
