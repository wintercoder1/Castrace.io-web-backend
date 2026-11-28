//go:build !pgtest

package main

// The production PostgreSQL driver (TLS, SCRAM authentication). `go mod tidy` adds it to go.mod.
import _ "github.com/jackc/pgx/v5/stdlib"

const driverName = "pgx"
