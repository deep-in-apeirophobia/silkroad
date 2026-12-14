package store

import (
	"context"
	"time"
)

type Share struct {
	ID         string    `json:"id"`
	Page       string    `json:"page"`
	Generation string    `json:"generation"`
	ExpiresAt  time.Time `json:"expires_at"`
}

func (s *Store) AddShare(ctx context.Context, v Share) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO page_shares (id,page,generation,expires_at) VALUES (?,?,?,?)`, v.ID, v.Page, v.Generation, ms(v.ExpiresAt))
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

// Shares returns either the active links for listing or stale ones for cleanup.
func (s *Store) Shares(ctx context.Context, page string, now time.Time, active bool) ([]Share, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT s.id,s.page,s.generation,s.expires_at FROM page_shares s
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
		var v Share
		var expires int64
		if err := rows.Scan(&v.ID, &v.Page, &v.Generation, &expires); err != nil {
			return nil, err
		}
		v.ExpiresAt = fromMS(expires)
		out = append(out, v)
	}
	return out, rows.Err()
}
