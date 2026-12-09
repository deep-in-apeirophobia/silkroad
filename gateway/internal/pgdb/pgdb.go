// Package pgdb creates and drops per-service databases in the shared
// Postgres (docs/deploy-api.md, "Databases"): a role and a database both
// named svc_<name>, reachable only by that role.
//
// Passwords never leave this package except inside the DATABASE_URL it
// returns, and errors are scrubbed of them.
package pgdb

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strings"

	_ "github.com/lib/pq" // pure Go; the binary stays static with cgo off
)

// Manager is what the gateway needs from Postgres.
type Manager interface {
	// Ensure creates role and database db if missing, and makes sure the
	// role can log in with a password. When reset is false and the role
	// already exists, its password is left alone and url is "" (the
	// caller already holds it). Otherwise a new password is set and url is
	// the role's connection string.
	Ensure(ctx context.Context, db string, reset bool) (url string, err error)
	// Drop removes database and role db; no error if absent.
	Drop(ctx context.Context, db string) error
}

var dbNameRE = regexp.MustCompile(`^svc_[a-z][a-z0-9_]{0,39}$`)

// Execer is the part of *sql.DB the manager uses; tests replace it.
type Execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Postgres implements Manager over an admin connection.
type Postgres struct {
	db Execer
	// host, port and sslmode of the service URLs: the same server the
	// admin URL names.
	host, port, sslmode string
	// roleExists is overridable in tests (a *sql.Row cannot be faked).
	roleExists func(ctx context.Context, role string) (bool, error)
}

// Open connects with adminURL (AP_POSTGRES_ADMIN_URL). The connection is
// lazy: Open fails only on a malformed URL.
func Open(adminURL string) (*Postgres, error) {
	u, err := url.Parse(adminURL)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Host == "" {
		// Don't echo the URL: it holds the admin password.
		return nil, errors.New("AP_POSTGRES_ADMIN_URL must be a postgres:// URL with a host")
	}
	db, err := sql.Open("postgres", adminURL)
	if err != nil {
		return nil, errors.New("AP_POSTGRES_ADMIN_URL: cannot open")
	}
	db.SetMaxOpenConns(2)
	return New(db, u), nil
}

// New builds a manager on an existing connection; adminURL supplies the
// host, port and sslmode of the URLs it hands out.
func New(db Execer, adminURL *url.URL) *Postgres {
	port := adminURL.Port()
	if port == "" {
		port = "5432"
	}
	ssl := adminURL.Query().Get("sslmode")
	if ssl == "" {
		ssl = "disable"
	}
	p := &Postgres{db: db, host: adminURL.Hostname(), port: port, sslmode: ssl}
	p.roleExists = func(ctx context.Context, role string) (bool, error) {
		var n int
		err := p.db.QueryRowContext(ctx, `SELECT count(*) FROM pg_roles WHERE rolname = $1`, role).Scan(&n)
		return n > 0, err
	}
	return p
}

// SetRoleExists replaces the role lookup; for tests.
func (p *Postgres) SetRoleExists(f func(ctx context.Context, role string) (bool, error)) {
	p.roleExists = f
}

func ident(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

func literal(s string) string { return `'` + strings.ReplaceAll(s, `'`, `''`) + `'` }

func newPassword() string {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// scrub removes secret from err's text.
func scrub(err error, secret string) error {
	if err == nil || secret == "" {
		return err
	}
	if !strings.Contains(err.Error(), secret) {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), secret, "[redacted]"))
}

func (p *Postgres) exec(ctx context.Context, q, secret string) error {
	_, err := p.db.ExecContext(ctx, q)
	if err != nil {
		// Report the statement without its password literal.
		stmt := q
		if secret != "" {
			stmt = strings.ReplaceAll(q, secret, "[redacted]")
		}
		if len(stmt) > 120 {
			stmt = stmt[:120]
		}
		return fmt.Errorf("postgres: %s: %w", stmt, scrub(err, secret))
	}
	return nil
}

// isDuplicate reports a "already exists" error (42P04 duplicate_database,
// 42710 duplicate_object), which a concurrent Ensure can cause.
func isDuplicate(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "already exists"))
}

func (p *Postgres) Ensure(ctx context.Context, db string, reset bool) (string, error) {
	if !dbNameRE.MatchString(db) {
		return "", fmt.Errorf("pgdb: invalid database name %q", db)
	}
	exists, err := p.roleExists(ctx, db)
	if err != nil {
		return "", fmt.Errorf("postgres: look up role: %w", err)
	}
	pw := ""
	switch {
	case !exists:
		pw = newPassword()
		err := p.exec(ctx, "CREATE ROLE "+ident(db)+" LOGIN PASSWORD "+literal(pw), pw)
		if isDuplicate(err) {
			err = p.exec(ctx, "ALTER ROLE "+ident(db)+" LOGIN PASSWORD "+literal(pw), pw)
		}
		if err != nil {
			return "", err
		}
	case reset:
		pw = newPassword()
		if err := p.exec(ctx, "ALTER ROLE "+ident(db)+" LOGIN PASSWORD "+literal(pw), pw); err != nil {
			return "", err
		}
	}
	// CREATE DATABASE has no IF NOT EXISTS; an existing one is fine.
	if err := p.exec(ctx, "CREATE DATABASE "+ident(db)+" OWNER "+ident(db), ""); err != nil && !isDuplicate(err) {
		return "", err
	}
	// Only its own role (and the admin) may connect: PUBLIC has CONNECT on
	// every database by default, including the maintenance database.
	for _, q := range []string{
		"REVOKE ALL ON DATABASE " + ident(db) + " FROM PUBLIC",
		"GRANT ALL ON DATABASE " + ident(db) + " TO " + ident(db),
		"REVOKE CONNECT ON DATABASE postgres FROM PUBLIC",
		"REVOKE CONNECT ON DATABASE template1 FROM PUBLIC",
	} {
		if err := p.exec(ctx, q, ""); err != nil {
			return "", err
		}
	}
	if pw == "" {
		return "", nil
	}
	return p.url(db, pw), nil
}

func (p *Postgres) url(db, pw string) string {
	u := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(db, pw),
		Host:     net.JoinHostPort(p.host, p.port),
		Path:     "/" + db,
		RawQuery: url.Values{"sslmode": {p.sslmode}}.Encode(),
	}
	return u.String()
}

func (p *Postgres) Drop(ctx context.Context, db string) error {
	if !dbNameRE.MatchString(db) {
		return fmt.Errorf("pgdb: invalid database name %q", db)
	}
	// WITH (FORCE) ends the service's open connections (Postgres 13+).
	if err := p.exec(ctx, "DROP DATABASE IF EXISTS "+ident(db)+" WITH (FORCE)", ""); err != nil {
		return err
	}
	return p.exec(ctx, "DROP ROLE IF EXISTS "+ident(db), "")
}
