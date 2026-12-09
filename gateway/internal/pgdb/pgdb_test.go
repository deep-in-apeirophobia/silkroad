package pgdb

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"strings"
	"testing"
)

type fakeDB struct {
	stmts []string
	fail  func(q string) error
}

func (f *fakeDB) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	f.stmts = append(f.stmts, q)
	if f.fail != nil {
		if err := f.fail(q); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

func (f *fakeDB) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	panic("not used")
}

func newTest(t *testing.T, roles map[string]bool) (*Postgres, *fakeDB) {
	u, _ := url.Parse("postgres://admin:adminpw@postgres.agent-platform.svc.cluster.local:5432/postgres?sslmode=disable")
	db := &fakeDB{}
	p := New(db, u)
	p.SetRoleExists(func(ctx context.Context, role string) (bool, error) { return roles[role], nil })
	return p, db
}

func TestEnsureCreatesOnce(t *testing.T) {
	roles := map[string]bool{}
	p, db := newTest(t, roles)
	ctx := context.Background()
	u, err := p.Ensure(ctx, "svc_thing_two", false)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(u)
	if err != nil {
		t.Fatal(err)
	}
	pw, _ := parsed.User.Password()
	if parsed.User.Username() != "svc_thing_two" || len(pw) != 48 || parsed.Host != "postgres.agent-platform.svc.cluster.local:5432" ||
		parsed.Path != "/svc_thing_two" || parsed.Query().Get("sslmode") != "disable" {
		t.Fatalf("url %s", u)
	}
	want := []string{
		`CREATE ROLE "svc_thing_two" LOGIN PASSWORD '` + pw + `'`,
		`CREATE DATABASE "svc_thing_two" OWNER "svc_thing_two"`,
		`REVOKE ALL ON DATABASE "svc_thing_two" FROM PUBLIC`,
		`GRANT ALL ON DATABASE "svc_thing_two" TO "svc_thing_two"`,
		`REVOKE CONNECT ON DATABASE postgres FROM PUBLIC`,
		`REVOKE CONNECT ON DATABASE template1 FROM PUBLIC`,
	}
	if strings.Join(db.stmts, "\n") != strings.Join(want, "\n") {
		t.Fatalf("statements:\n%s", strings.Join(db.stmts, "\n"))
	}

	// Second time: the role exists, so its password is kept and the
	// existing database is fine.
	roles["svc_thing_two"] = true
	db.stmts = nil
	db.fail = func(q string) error {
		if strings.HasPrefix(q, "CREATE DATABASE") {
			return errors.New(`pq: database "svc_thing_two" already exists`)
		}
		return nil
	}
	u, err = p.Ensure(ctx, "svc_thing_two", false)
	if err != nil || u != "" {
		t.Fatalf("second ensure: %q %v", u, err)
	}
	for _, s := range db.stmts {
		if strings.Contains(s, "PASSWORD") {
			t.Fatalf("password changed on an idempotent ensure: %s", s)
		}
	}

	// reset: a new password, for when the URL was lost.
	db.stmts = nil
	u2, err := p.Ensure(ctx, "svc_thing_two", true)
	if err != nil || u2 == "" || u2 == u || !strings.HasPrefix(db.stmts[0], `ALTER ROLE "svc_thing_two" LOGIN PASSWORD '`) {
		t.Fatalf("reset: %q %v %v", u2, err, db.stmts)
	}
}

func TestErrorsNeverCarryPasswords(t *testing.T) {
	p, db := newTest(t, map[string]bool{})
	db.fail = func(q string) error {
		// A driver error that quotes the statement back.
		return errors.New("pq: syntax error near " + q)
	}
	_, err := p.Ensure(context.Background(), "svc_x", false)
	if err == nil {
		t.Fatal("no error")
	}
	stmt := db.stmts[0]
	pw := stmt[strings.Index(stmt, "'")+1 : len(stmt)-1]
	if len(pw) != 48 || strings.Contains(err.Error(), pw) {
		t.Fatalf("password %q in error %q", pw, err)
	}
	if !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("error %q", err)
	}
}

func TestDropAndNames(t *testing.T) {
	p, db := newTest(t, nil)
	if err := p.Drop(context.Background(), "svc_x"); err != nil {
		t.Fatal(err)
	}
	if strings.Join(db.stmts, ";") != `DROP DATABASE IF EXISTS "svc_x" WITH (FORCE);DROP ROLE IF EXISTS "svc_x"` {
		t.Fatal(db.stmts)
	}
	for _, n := range []string{"x", "svc_", `svc_x"; DROP ROLE admin; --`, "svc_X", "svc_x-y", "postgres"} {
		if _, err := p.Ensure(context.Background(), n, false); err == nil {
			t.Errorf("Ensure(%q) accepted", n)
		}
		if err := p.Drop(context.Background(), n); err == nil {
			t.Errorf("Drop(%q) accepted", n)
		}
	}
}

func TestOpenDoesNotEchoURL(t *testing.T) {
	_, err := Open("mysql://admin:supersecret@host/db")
	if err == nil || strings.Contains(err.Error(), "supersecret") {
		t.Fatalf("Open: %v", err)
	}
	p, err := Open("postgres://admin:pw@db.example:6543/postgres?sslmode=require")
	if err != nil {
		t.Fatal(err)
	}
	if got := p.url("svc_a", "x"); got != "postgres://svc_a:x@db.example:6543/svc_a?sslmode=require" {
		t.Fatal(got)
	}
}
