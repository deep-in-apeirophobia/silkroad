package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Page is a published page's metadata. ExpiresAt is nil when pinned.
type Page struct {
	Name        string
	Owner       string
	Generation  string
	Files       int
	Bytes       int64
	TTLDays     int
	PublishedAt time.Time
	ExpiresAt   *time.Time
}

func (p Page) Pinned() bool { return p.ExpiresAt == nil }

// Expired reports whether an unpinned page is past its expiry at now.
func (p Page) Expired(now time.Time) bool {
	return p.ExpiresAt != nil && !now.Before(*p.ExpiresAt)
}

const pageCols = `name, owner, generation, files, bytes, ttl_days, published_at, expires_at`

func scanPage(row interface{ Scan(...any) error }) (Page, error) {
	var p Page
	var published int64
	var expires sql.NullInt64
	err := row.Scan(&p.Name, &p.Owner, &p.Generation, &p.Files, &p.Bytes, &p.TTLDays, &published, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	p.PublishedAt = fromMS(published)
	if expires.Valid {
		t := fromMS(expires.Int64)
		p.ExpiresAt = &t
	}
	return p, err
}

func expiresArg(p Page) any {
	if p.ExpiresAt == nil {
		return nil
	}
	return ms(*p.ExpiresAt)
}

func (s *Store) GetPage(ctx context.Context, name string) (Page, error) {
	return scanPage(s.db.QueryRowContext(ctx, `SELECT `+pageCols+` FROM pages WHERE name = ?`, name))
}

// PutPage inserts or replaces a page's metadata.
func (s *Store) PutPage(ctx context.Context, p Page) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO pages (`+pageCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT (name) DO UPDATE SET owner = excluded.owner, generation = excluded.generation,
			files = excluded.files, bytes = excluded.bytes, ttl_days = excluded.ttl_days,
			published_at = excluded.published_at, expires_at = excluded.expires_at`,
		p.Name, p.Owner, p.Generation, p.Files, p.Bytes, p.TTLDays, ms(p.PublishedAt), expiresArg(p))
	return err
}

// SetPageExpiry sets or clears (nil: pinned) a page's expiry.
func (s *Store) SetPageExpiry(ctx context.Context, name string, expires *time.Time) error {
	var arg any
	if expires != nil {
		arg = ms(*expires)
	}
	r, err := s.db.ExecContext(ctx, `UPDATE pages SET expires_at = ? WHERE name = ?`, arg, name)
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) DeletePage(ctx context.Context, name string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM pages WHERE name = ?`, name)
	return err
}

// ListPages lists pages by name, only owner's if owner is non-empty.
func (s *Store) ListPages(ctx context.Context, owner string) ([]Page, error) {
	q := `SELECT ` + pageCols + ` FROM pages`
	var args []any
	if owner != "" {
		q += ` WHERE owner = ?`
		args = append(args, owner)
	}
	return s.queryPages(ctx, q+` ORDER BY name`, args...)
}

// ExpiredPages lists unpinned pages whose expiry is at or before now.
func (s *Store) ExpiredPages(ctx context.Context, now time.Time) ([]Page, error) {
	return s.queryPages(ctx, `SELECT `+pageCols+` FROM pages
		WHERE expires_at IS NOT NULL AND expires_at <= ? ORDER BY expires_at`, ms(now))
}

func (s *Store) CountPages(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM pages`).Scan(&n)
	return n, err
}

func (s *Store) queryPages(ctx context.Context, q string, args ...any) ([]Page, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Page
	for rows.Next() {
		p, err := scanPage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
