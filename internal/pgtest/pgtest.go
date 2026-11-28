// Package pgtest is a tiny database/sql driver for TESTS ONLY: it speaks PostgreSQL's simple query
// protocol to a local server with "trust" authentication and fills $1..$n parameters in client-side.
//
// Production builds use github.com/jackc/pgx/v5/stdlib (TLS, SCRAM authentication, server-side
// parameters). This exists so the real SQL can be tested where Go modules cannot be downloaded.
// Register it by importing the package; the driver name is "pgtest" and the DSN is
// "host:port/database?user=name".
package pgtest

import (
	"bufio"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func init() { sql.Register("pgtest", Driver{}) }

// Driver implements database/sql/driver.Driver.
type Driver struct{}

// Open connects to "host:port/database?user=name" or "postgres://user@host:port/database".
func (Driver) Open(dsn string) (driver.Conn, error) {
	if !strings.Contains(dsn, "://") {
		dsn = "pg://" + dsn
	}
	u, err := url.Parse(dsn)
	if err != nil {
		return nil, err
	}
	user := u.Query().Get("user")
	if u.User != nil && u.User.Username() != "" {
		user = u.User.Username()
	}
	if user == "" {
		user = "postgres"
	}
	nc, err := net.DialTimeout("tcp", u.Host, 5*time.Second)
	if err != nil {
		return nil, err
	}
	c := &conn{nc: nc, r: bufio.NewReader(nc)}
	params := []string{"user", user, "database", strings.TrimPrefix(u.Path, "/"), "client_encoding", "UTF8", "TimeZone", "UTC"}
	var body []byte
	body = binary.BigEndian.AppendUint32(body, 196608) // protocol 3.0
	for _, p := range params {
		body = append(append(body, p...), 0)
	}
	body = append(body, 0)
	msg := binary.BigEndian.AppendUint32(nil, uint32(len(body)+4))
	if _, err := nc.Write(append(msg, body...)); err != nil {
		nc.Close()
		return nil, err
	}
	for {
		t, payload, err := c.read()
		if err != nil {
			nc.Close()
			return nil, err
		}
		switch t {
		case 'R':
			if binary.BigEndian.Uint32(payload) != 0 {
				nc.Close()
				return nil, errors.New("pgtest: only trust authentication is supported")
			}
		case 'E':
			nc.Close()
			return nil, pgError(payload)
		case 'Z':
			return c, nil
		}
	}
}

type conn struct {
	nc net.Conn
	r  *bufio.Reader
}

func (c *conn) read() (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(c.r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := int(binary.BigEndian.Uint32(hdr[1:])) - 4
	p := make([]byte, n)
	_, err := io.ReadFull(c.r, p)
	return hdr[0], p, err
}

func pgError(p []byte) error {
	fields := map[byte]string{}
	for len(p) > 1 {
		k := p[0]
		end := 1
		for end < len(p) && p[end] != 0 {
			end++
		}
		fields[k] = string(p[1:end])
		p = p[end+1:]
	}
	return fmt.Errorf("pgtest: %s: %s (SQLSTATE %s)", fields['S'], fields['M'], fields['C'])
}

type result struct {
	cols     []string
	rows     [][]driver.Value
	affected int64
}

// simple runs one query string (possibly several statements) and returns the last result set.
func (c *conn) simple(q string) (*result, error) {
	body := append([]byte(q), 0)
	msg := append([]byte{'Q'}, binary.BigEndian.AppendUint32(nil, uint32(len(body)+4))...)
	if _, err := c.nc.Write(append(msg, body...)); err != nil {
		return nil, driver.ErrBadConn
	}
	res := &result{}
	var qerr error
	for {
		t, p, err := c.read()
		if err != nil {
			return nil, driver.ErrBadConn
		}
		switch t {
		case 'T':
			n := int(binary.BigEndian.Uint16(p))
			p = p[2:]
			res.cols, res.rows = nil, nil
			for i := 0; i < n; i++ {
				end := 0
				for p[end] != 0 {
					end++
				}
				res.cols = append(res.cols, string(p[:end]))
				p = p[end+1+18:]
			}
		case 'D':
			n := int(binary.BigEndian.Uint16(p))
			p = p[2:]
			row := make([]driver.Value, n)
			for i := 0; i < n; i++ {
				l := int32(binary.BigEndian.Uint32(p))
				p = p[4:]
				if l < 0 {
					continue
				}
				row[i] = string(p[:l])
				p = p[l:]
			}
			res.rows = append(res.rows, row)
		case 'C':
			tag := strings.Fields(string(p[:len(p)-1]))
			if len(tag) > 0 {
				res.affected, _ = strconv.ParseInt(tag[len(tag)-1], 10, 64)
			}
		case 'E':
			qerr = pgError(p)
		case 'Z':
			if qerr != nil {
				return nil, qerr
			}
			return res, nil
		}
	}
}

func (c *conn) Prepare(q string) (driver.Stmt, error) { return &stmt{c: c, q: q}, nil }
func (c *conn) Close() error                          { return c.nc.Close() }
func (c *conn) Begin() (driver.Tx, error) {
	if _, err := c.simple("BEGIN"); err != nil {
		return nil, err
	}
	return tx{c}, nil
}

type tx struct{ c *conn }

func (t tx) Commit() error   { _, err := t.c.simple("COMMIT"); return err }
func (t tx) Rollback() error { _, err := t.c.simple("ROLLBACK"); return err }

type stmt struct {
	c *conn
	q string
}

func (s *stmt) Close() error  { return nil }
func (s *stmt) NumInput() int { return -1 }
func (s *stmt) Exec(args []driver.Value) (driver.Result, error) {
	q, err := Interpolate(s.q, args)
	if err != nil {
		return nil, err
	}
	r, err := s.c.simple(q)
	if err != nil {
		return nil, err
	}
	return driver.RowsAffected(r.affected), nil
}
func (s *stmt) Query(args []driver.Value) (driver.Rows, error) {
	q, err := Interpolate(s.q, args)
	if err != nil {
		return nil, err
	}
	r, err := s.c.simple(q)
	if err != nil {
		return nil, err
	}
	return &rows{r: r}, nil
}

// ExecContext/QueryContext keep database/sql from wrapping calls in extra prepare steps.
func (s *stmt) ExecContext(_ context.Context, args []driver.NamedValue) (driver.Result, error) {
	return s.Exec(values(args))
}
func (s *stmt) QueryContext(_ context.Context, args []driver.NamedValue) (driver.Rows, error) {
	return s.Query(values(args))
}

func values(nv []driver.NamedValue) []driver.Value {
	out := make([]driver.Value, len(nv))
	for i, v := range nv {
		out[i] = v.Value
	}
	return out
}

type rows struct {
	r *result
	i int
}

func (r *rows) Columns() []string { return r.r.cols }
func (r *rows) Close() error      { return nil }
func (r *rows) Next(dest []driver.Value) error {
	if r.i >= len(r.r.rows) {
		return io.EOF
	}
	copy(dest, r.r.rows[r.i])
	r.i++
	return nil
}

// Interpolate replaces $1..$n outside quotes with SQL literals.
func Interpolate(q string, args []driver.Value) (string, error) {
	var b strings.Builder
	inQuote := false
	for i := 0; i < len(q); i++ {
		ch := q[i]
		if ch == '\'' {
			inQuote = !inQuote
		}
		if ch != '$' || inQuote || i+1 >= len(q) || q[i+1] < '0' || q[i+1] > '9' {
			b.WriteByte(ch)
			continue
		}
		j := i + 1
		for j < len(q) && q[j] >= '0' && q[j] <= '9' {
			j++
		}
		n, _ := strconv.Atoi(q[i+1 : j])
		if n < 1 || n > len(args) {
			return "", fmt.Errorf("pgtest: no argument for $%d", n)
		}
		lit, err := literal(args[n-1])
		if err != nil {
			return "", err
		}
		b.WriteString(lit)
		i = j - 1
	}
	return b.String(), nil
}

func literal(v driver.Value) (string, error) {
	switch x := v.(type) {
	case nil:
		return "NULL", nil
	case int64:
		return strconv.FormatInt(x, 10), nil
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return "", errors.New("pgtest: non-finite float")
		}
		return strconv.FormatFloat(x, 'g', -1, 64), nil
	case bool:
		return strconv.FormatBool(x), nil
	case string:
		return quote(x), nil
	case []byte:
		return quote(string(x)), nil
	case time.Time:
		return quote(x.UTC().Format(time.RFC3339Nano)), nil
	}
	return "", fmt.Errorf("pgtest: unsupported argument type %T", v)
}

func quote(s string) string {
	if strings.ContainsRune(s, 0) {
		s = strings.ReplaceAll(s, "\x00", "")
	}
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}
