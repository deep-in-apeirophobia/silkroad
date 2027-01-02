// Package store keeps the gateway's state in SQLite: identities, grants,
// messages (with idempotency keys), the owner-notice rate limit, page
// metadata and service ownership.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite" // pure-Go driver, keeps the binary cgo-free
)

var (
	ErrNotFound = errors.New("not found")
	ErrExists   = errors.New("already exists")
)

// Message statuses.
const (
	StatusQueued = "queued"
	StatusSent   = "sent"
	StatusFailed = "failed"
)

type Store struct {
	db *sql.DB
}

// Open opens (creating if needed) the SQLite database at path and applies
// migrations. Use ":memory:" for tests.
func Open(path string) (*Store, error) {
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
	if path == ":memory:" {
		dsn = "file::memory:?_pragma=foreign_keys(1)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// One connection: SQLite serialises writers anyway, and a single
	// connection keeps ":memory:" databases coherent and avoids SQLITE_BUSY.
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if err := s.migrate(context.Background()); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

var migrations = []string{
	`CREATE TABLE identities (
		name       TEXT PRIMARY KEY,
		kind       TEXT NOT NULL,
		key_hash   TEXT NOT NULL UNIQUE,
		created_at INTEGER NOT NULL
	);
	CREATE TABLE grants (
		identity   TEXT NOT NULL,
		channel    TEXT NOT NULL,
		recipient  TEXT NOT NULL,
		created_at INTEGER NOT NULL,
		PRIMARY KEY (identity, channel, recipient)
	);
	CREATE TABLE messages (
		id               TEXT PRIMARY KEY,
		identity         TEXT NOT NULL,
		channel          TEXT NOT NULL,
		recipient        TEXT NOT NULL,
		address          TEXT NOT NULL,
		to_owner         INTEGER NOT NULL,
		subject          TEXT NOT NULL,
		body             TEXT NOT NULL,
		thread_url       TEXT NOT NULL,
		status           TEXT NOT NULL,
		error            TEXT NOT NULL DEFAULT '',
		attempts         INTEGER NOT NULL DEFAULT 0,
		next_attempt_at  INTEGER NOT NULL,
		provider_id      TEXT NOT NULL DEFAULT '',
		idempotency_key  TEXT,
		request_hash     TEXT NOT NULL DEFAULT '',
		response_code    INTEGER NOT NULL DEFAULT 0,
		response_body    TEXT NOT NULL DEFAULT '',
		created_at       INTEGER NOT NULL,
		updated_at       INTEGER NOT NULL
	);
	CREATE UNIQUE INDEX messages_idempotency ON messages (identity, idempotency_key)
		WHERE idempotency_key IS NOT NULL;
	CREATE INDEX messages_due ON messages (status, next_attempt_at);
	CREATE TABLE owner_notices (
		identity TEXT NOT NULL,
		command  TEXT NOT NULL,
		sent_at  INTEGER NOT NULL,
		PRIMARY KEY (identity, command)
	);`,
	// Step 2: published pages. expires_at is NULL for a pinned page.
	`CREATE TABLE pages (
		name         TEXT PRIMARY KEY,
		owner        TEXT NOT NULL,
		generation   TEXT NOT NULL,
		files        INTEGER NOT NULL,
		bytes        INTEGER NOT NULL,
		ttl_days     INTEGER NOT NULL,
		published_at INTEGER NOT NULL,
		expires_at   INTEGER
	);
	CREATE INDEX pages_owner ON pages (owner);
	CREATE INDEX pages_expiry ON pages (expires_at) WHERE expires_at IS NOT NULL;`,
	// Step 4: services. Git holds which services exist and their spec; this
	// holds only what Git cannot: the owner, protection and its repository.
	// Step 5 panel: recent messages, newest first.
	`CREATE TABLE services (
		name       TEXT PRIMARY KEY,
		owner      TEXT NOT NULL,
		protected  INTEGER NOT NULL DEFAULT 0,
		repo       TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	);
	CREATE INDEX services_owner ON services (owner);
	CREATE INDEX messages_created ON messages (created_at);`,
	// Retain stale rows until the sweep has removed their bucket records.
	`CREATE TABLE page_shares (
		id TEXT PRIMARY KEY,
		page TEXT NOT NULL,
		generation TEXT NOT NULL,
		expires_at INTEGER NOT NULL
	);`,
	// A slug names a share in the URL instead of a signed token. At most one
	// row holds a slug, stale or not, so its bucket record has one owner.
	`ALTER TABLE page_shares ADD COLUMN slug TEXT;
	CREATE UNIQUE INDEX page_shares_slug ON page_shares (slug) WHERE slug IS NOT NULL;`,
	// Permanent slug shares: expires_at becomes nullable (NULL: permanent)
	// and holds_generation keeps the shared generation's files past the
	// page's republish or expiry.
	`CREATE TABLE page_shares_new (
		id TEXT PRIMARY KEY,
		page TEXT NOT NULL,
		generation TEXT NOT NULL,
		expires_at INTEGER,
		slug TEXT,
		holds_generation INTEGER NOT NULL DEFAULT 0
	);
	INSERT INTO page_shares_new (id,page,generation,expires_at,slug) SELECT id,page,generation,expires_at,slug FROM page_shares;
	DROP TABLE page_shares;
	ALTER TABLE page_shares_new RENAME TO page_shares;
	CREATE UNIQUE INDEX page_shares_slug ON page_shares (slug) WHERE slug IS NOT NULL;`,
	// Public hosts the owner approved. A row may come before the service's
	// first deploy, so it is not part of the services table.
	`CREATE TABLE service_hosts (
		service TEXT PRIMARY KEY,
		host    TEXT NOT NULL UNIQUE,
		repo    TEXT NOT NULL
	);`,
	// A slug share that is its own host rather than a path on the share host.
	`ALTER TABLE page_shares ADD COLUMN subdomain INTEGER NOT NULL DEFAULT 0;`,
	// Whether visitors may download the whole page as a zip.
	`ALTER TABLE page_shares ADD COLUMN download INTEGER NOT NULL DEFAULT 0;`,
	// People with apps of their own, <app>.<label>.<domain>; what agents asked
	// them to approve; and names added to their certificate, for its limit.
	`CREATE TABLE share_users (
		label       TEXT PRIMARY KEY,
		subject     TEXT NOT NULL UNIQUE,
		telegram_id INTEGER NOT NULL,
		created_at  INTEGER NOT NULL
	);
	CREATE TABLE share_requests (
		id         TEXT PRIMARY KEY,
		label      TEXT NOT NULL,
		slug       TEXT NOT NULL,
		page       TEXT NOT NULL,
		generation TEXT NOT NULL,
		days       INTEGER NOT NULL,
		identity   TEXT NOT NULL,
		created_at INTEGER NOT NULL,
		open       INTEGER NOT NULL
	);
	CREATE TABLE share_cert_adds (
		label    TEXT NOT NULL,
		added_at INTEGER NOT NULL
	);
	-- Whose token link it is; an app names its user in the slug.
	ALTER TABLE page_shares ADD COLUMN user_label TEXT NOT NULL DEFAULT '';`,
	inboxSchema,
	// PDS accounts and the Telegram users their sign-in codes go to.
	`CREATE TABLE pds_users (
		handle        TEXT PRIMARY KEY,
		did           TEXT UNIQUE,
		telegram_user INTEGER NOT NULL,
		link_hash     TEXT UNIQUE,
		link_expires  INTEGER,
		verified_at   INTEGER,
		created_at    INTEGER NOT NULL
	);`,
	appSourceSchema,
	appNameSchema,
}

func (s *Store) migrate(ctx context.Context) error {
	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	for i := version; i < len(migrations); i++ {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, migrations[i]); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", i+1)); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func isUnique(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

func ms(t time.Time) int64 { return t.UnixMilli() }

func fromMS(v int64) time.Time { return time.UnixMilli(v).UTC() }

// ---- identities ----

type Identity struct {
	Name      string
	Kind      string
	CreatedAt time.Time
}

func (s *Store) CreateIdentity(ctx context.Context, name, kind, keyHash string, now time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO identities (name, kind, key_hash, created_at) VALUES (?, ?, ?, ?)`,
		name, kind, keyHash, ms(now))
	if isUnique(err) {
		return ErrExists
	}
	return err
}

// IdentityByKeyHash returns the identity whose API key hashes to keyHash.
func (s *Store) IdentityByKeyHash(ctx context.Context, keyHash string) (Identity, error) {
	var id Identity
	var created int64
	err := s.db.QueryRowContext(ctx,
		`SELECT name, kind, created_at FROM identities WHERE key_hash = ?`, keyHash,
	).Scan(&id.Name, &id.Kind, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return id, ErrNotFound
	}
	id.CreatedAt = fromMS(created)
	return id, err
}

func (s *Store) IdentityExists(ctx context.Context, name string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM identities WHERE name = ?`, name).Scan(&n)
	return n > 0, err
}

func (s *Store) ListIdentities(ctx context.Context) ([]Identity, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name, kind, created_at FROM identities ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Identity
	for rows.Next() {
		var id Identity
		var created int64
		if err := rows.Scan(&id.Name, &id.Kind, &created); err != nil {
			return nil, err
		}
		id.CreatedAt = fromMS(created)
		out = append(out, id)
	}
	return out, rows.Err()
}

// DeleteIdentity removes an API-key identity and its grants. Returns
// ErrNotFound if there is no such identity.
func (s *Store) DeleteIdentity(ctx context.Context, name string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	r1, err := tx.ExecContext(ctx, `DELETE FROM identities WHERE name = ?`, name)
	if err != nil {
		return err
	}
	if n, _ := r1.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM grants WHERE identity = ?`, name); err != nil {
		return err
	}
	return tx.Commit()
}

// ---- grants ----

type Grant struct {
	Identity  string
	Channel   string
	Recipient string
}

func (s *Store) AddGrant(ctx context.Context, g Grant, now time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO grants (identity, channel, recipient, created_at) VALUES (?, ?, ?, ?)
		 ON CONFLICT DO NOTHING`,
		g.Identity, g.Channel, g.Recipient, ms(now))
	return err
}

func (s *Store) DeleteGrant(ctx context.Context, g Grant) error {
	r, err := s.db.ExecContext(ctx,
		`DELETE FROM grants WHERE identity = ? AND channel = ? AND recipient = ?`,
		g.Identity, g.Channel, g.Recipient)
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) HasGrant(ctx context.Context, g Grant) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM grants WHERE identity = ? AND channel = ? AND recipient = ?`,
		g.Identity, g.Channel, g.Recipient).Scan(&n)
	return n > 0, err
}

// ListGrants lists grants, for one identity if identity is non-empty.
func (s *Store) ListGrants(ctx context.Context, identity string) ([]Grant, error) {
	q := `SELECT identity, channel, recipient FROM grants`
	var args []any
	if identity != "" {
		q += ` WHERE identity = ?`
		args = append(args, identity)
	}
	q += ` ORDER BY identity, channel, recipient`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Grant
	for rows.Next() {
		var g Grant
		if err := rows.Scan(&g.Identity, &g.Channel, &g.Recipient); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// ---- messages ----

type Message struct {
	ID             string
	Identity       string
	Channel        string
	Recipient      string // "owner" or "<channel>:<address>"
	Address        string // provider-native address
	ToOwner        bool
	Subject        string
	Body           string
	ThreadURL      string
	Status         string
	Error          string
	Attempts       int
	NextAttemptAt  time.Time
	ProviderID     string
	IdempotencyKey string
	RequestHash    string
	ResponseCode   int
	ResponseBody   string
	CreatedAt      time.Time

	// Inbox is set on messages of the Telegram inbox (InboxReply, ...), with
	// the person and conversation they concern.
	Inbox          string
	PersonID       string
	ConversationID string
	// AfterID names a message that must leave the queue before this one is
	// sent, so the parts of a long reply arrive in order.
	AfterID string
}

// queryer and execer are what *sql.DB and *sql.Tx share.
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// InsertMessage stores a new message. If the identity already used the
// message's idempotency key, it returns ErrExists.
func (s *Store) InsertMessage(ctx context.Context, m Message, now time.Time) error {
	return insertMessage(ctx, s.db, m, now)
}

func insertMessage(ctx context.Context, db execer, m Message, now time.Time) error {
	var key any
	if m.IdempotencyKey != "" {
		key = m.IdempotencyKey
	}
	_, err := db.ExecContext(ctx,
		`INSERT INTO messages (id, identity, channel, recipient, address, to_owner, subject, body,
			thread_url, status, next_attempt_at, idempotency_key, request_hash, created_at, updated_at,
			inbox, person_id, conversation_id, after_id)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.ID, m.Identity, m.Channel, m.Recipient, m.Address, m.ToOwner, m.Subject, m.Body,
		m.ThreadURL, m.Status, ms(m.NextAttemptAt), key, m.RequestHash, ms(now), ms(now),
		m.Inbox, m.PersonID, m.ConversationID, m.AfterID)
	if isUnique(err) {
		return ErrExists
	}
	return err
}

const messageCols = `id, identity, channel, recipient, address, to_owner, subject, body, thread_url,
	status, error, attempts, next_attempt_at, provider_id, COALESCE(idempotency_key, ''),
	request_hash, response_code, response_body, created_at, inbox, person_id, conversation_id, after_id`

func scanMessage(row interface{ Scan(...any) error }) (Message, error) {
	var m Message
	var next, created int64
	err := row.Scan(&m.ID, &m.Identity, &m.Channel, &m.Recipient, &m.Address, &m.ToOwner,
		&m.Subject, &m.Body, &m.ThreadURL, &m.Status, &m.Error, &m.Attempts, &next,
		&m.ProviderID, &m.IdempotencyKey, &m.RequestHash, &m.ResponseCode, &m.ResponseBody, &created,
		&m.Inbox, &m.PersonID, &m.ConversationID, &m.AfterID)
	if errors.Is(err, sql.ErrNoRows) {
		return m, ErrNotFound
	}
	m.NextAttemptAt = fromMS(next)
	m.CreatedAt = fromMS(created)
	return m, err
}

func (s *Store) GetMessage(ctx context.Context, id string) (Message, error) {
	return scanMessage(s.db.QueryRowContext(ctx, `SELECT `+messageCols+` FROM messages WHERE id = ?`, id))
}

func (s *Store) MessageByIdempotencyKey(ctx context.Context, identity, key string) (Message, error) {
	return scanMessage(s.db.QueryRowContext(ctx,
		`SELECT `+messageCols+` FROM messages WHERE identity = ? AND idempotency_key = ?`, identity, key))
}

// SetResponse records the HTTP response first returned for a message, so a
// repeated idempotency key can return it verbatim.
func (s *Store) SetResponse(ctx context.Context, id string, code int, body string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE messages SET response_code = ?, response_body = ? WHERE id = ?`, code, body, id)
	return err
}

// ClaimDue returns up to limit queued messages whose next attempt is due and
// pushes their next attempt to leaseUntil, so no other sender picks them up
// while they are in flight.
func (s *Store) ClaimDue(ctx context.Context, now, leaseUntil time.Time, limit int) ([]Message, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+messageCols+` FROM messages WHERE status = ? AND next_attempt_at <= ?
		 AND NOT EXISTS (SELECT 1 FROM messages p WHERE p.id = messages.after_id AND p.status = 'queued')
		 ORDER BY next_attempt_at LIMIT ?`, StatusQueued, ms(now), limit)
	if err != nil {
		return nil, err
	}
	var due []Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		due = append(due, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var claimed []Message
	for _, m := range due {
		r, err := s.db.ExecContext(ctx,
			`UPDATE messages SET next_attempt_at = ? WHERE id = ? AND status = ? AND next_attempt_at = ?`,
			ms(leaseUntil), m.ID, StatusQueued, ms(m.NextAttemptAt))
		if err != nil {
			return nil, err
		}
		if n, _ := r.RowsAffected(); n == 1 {
			m.NextAttemptAt = leaseUntil
			claimed = append(claimed, m)
		}
	}
	return claimed, nil
}

// RecordAttempt stores the outcome of one delivery attempt. For a message
// that stays queued, nextAttempt is when to retry; one that left the queue
// meanwhile (its person was denied) does not return to it.
func (s *Store) RecordAttempt(ctx context.Context, id, status, errMsg, providerID string, nextAttempt, now time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE messages SET status = ?, error = ?, provider_id = ?, attempts = attempts + 1,
			next_attempt_at = ?, updated_at = ? WHERE id = ? AND (status = 'queued' OR ? <> 'queued')`,
		status, errMsg, providerID, ms(nextAttempt), ms(now), id, status)
	return err
}

// ListMessages returns the most recent messages, newest first: all of
// them when identity is empty, else that identity's.
func (s *Store) ListMessages(ctx context.Context, identity string, limit int) ([]Message, error) {
	q := `SELECT ` + messageCols + ` FROM messages`
	var args []any
	if identity != "" {
		q += ` WHERE identity = ?`
		args = append(args, identity)
	}
	q += ` ORDER BY created_at DESC, id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) CountQueued(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM messages WHERE status = ?`, StatusQueued).Scan(&n)
	return n, err
}

// ---- owner notices ----

// QueueOwnerNotice queues m, a notice to the owner about command for
// identity, unless one was queued within window. The rate-limit record and
// the message commit together. It reports whether m was queued.
func (s *Store) QueueOwnerNotice(ctx context.Context, identity, command string, m Message, now time.Time, window time.Duration) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	r, err := tx.ExecContext(ctx,
		`INSERT INTO owner_notices (identity, command, sent_at) VALUES (?, ?, ?)
		 ON CONFLICT (identity, command) DO UPDATE SET sent_at = excluded.sent_at
		 WHERE owner_notices.sent_at <= ?`,
		identity, command, ms(now), ms(now.Add(-window)))
	if err != nil {
		return false, err
	}
	if n, _ := r.RowsAffected(); n != 1 {
		return false, nil
	}
	if err := insertMessage(ctx, tx, m, now); err != nil {
		return false, err
	}
	return true, tx.Commit()
}
