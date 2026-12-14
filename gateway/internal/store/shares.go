package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type Share struct {
	ID         string    `json:"id"`
	Page       string    `json:"page"`
	Generation string    `json:"generation"`
	ExpiresAt  time.Time `json:"expires_at"`
	// Slug is set for a share reached by name rather than by signed token.
	Slug string `json:"slug,omitempty"`
}

const shareCols = `s.id,s.page,s.generation,s.expires_at,COALESCE(s.slug,'')`

func nullable(v string) any {
	if v == "" {
		return nil
	}
	return v
}

// AddShare returns ErrExists when another row already holds v.Slug.
func (s *Store) AddShare(ctx context.Context, v Share) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO page_shares (id,page,generation,expires_at,slug) VALUES (?,?,?,?,?)`,
		v.ID, v.Page, v.Generation, ms(v.ExpiresAt), nullable(v.Slug))
	if isUnique(err) {
		return ErrExists
	}
	return err
}

func (s *Store) DeleteShare(ctx context.Context, id string) error {
	r, err := s.db.ExecContext(ctx, `DELETE FROM page_shares WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) GetShare(ctx context.Context, id string) (Share, error) {
	return scanShare(s.db.QueryRowContext(ctx, `SELECT `+shareCols+` FROM page_shares s WHERE s.id=?`, id))
}

// ShareBySlug returns the row holding slug, whether or not it is still active.
func (s *Store) ShareBySlug(ctx context.Context, slug string) (Share, error) {
	return scanShare(s.db.QueryRowContext(ctx, `SELECT `+shareCols+` FROM page_shares s WHERE s.slug=?`, slug))
}

// ShareActive reports whether v still points at its page's live generation.
func (s *Store) ShareActive(ctx context.Context, v Share, now time.Time) (bool, error) {
	var ok bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pages WHERE name=? AND generation=?
 AND (expires_at IS NULL OR expires_at>?)) AND ?>?`, v.Page, v.Generation, ms(now), ms(v.ExpiresAt), ms(now)).Scan(&ok)
	return ok, err
}

type rowScanner interface{ Scan(...any) error }

func scanShare(r rowScanner) (Share, error) {
	var v Share
	var expires int64
	err := r.Scan(&v.ID, &v.Page, &v.Generation, &expires, &v.Slug)
	if errors.Is(err, sql.ErrNoRows) {
		return v, ErrNotFound
	}
	v.ExpiresAt = fromMS(expires)
	return v, err
}

// Shares returns either the active links for listing or stale ones for cleanup.
func (s *Store) Shares(ctx context.Context, page string, now time.Time, active bool) ([]Share, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+shareCols+` FROM page_shares s
 LEFT JOIN pages p ON p.name=s.page AND p.generation=s.generation
 WHERE (?='' OR s.page=?) AND
 (p.name IS NOT NULL AND (p.expires_at IS NULL OR p.expires_at>?) AND s.expires_at>?)=?
 ORDER BY s.page,s.expires_at,s.id`, page, page, ms(now), ms(now), active)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Share{}
	for rows.Next() {
		v, err := scanShare(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
