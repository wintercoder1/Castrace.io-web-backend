//go:build pgtest

package main

// Test builds only (`go build -tags pgtest`): a tiny driver for a local trust-auth PostgreSQL.
import _ "casttrace.io/api/internal/pgtest"

const driverName = "pgtest"
