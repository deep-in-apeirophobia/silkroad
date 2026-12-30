package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

type Share struct {
	ID         string `json:"id"`
	Page       string `json:"page"`
	Generation string `json:"generation"`
	// ExpiresAt is nil for a permanent share (slug shares only).
	ExpiresAt *time.Time `json:"expires_at"`
	// Slug is set for a share reached by name rather than by signed token.
	// A user's share is <app>.<user label>, the only slugs with a dot.
	Slug string `json:"slug,omitempty"`
	// HoldsGeneration is set on permanent slug shares, and stays set once a
	// republish gives them an expiry: the share serves its own generation,
	// whose files are kept, rather than the page's current one.
	HoldsGeneration bool `json:"holds_generation,omitempty"`
	// Subdomain (permanent slug shares only): the share is the host
	// <slug>.<AP_SHARE_WILDCARD_DOMAIN> instead of a path on the share host.
	Subdomain bool `json:"subdomain,omitempty"`
	// Download lets visitors fetch the whole page as a zip, which includes
	// files that nothing links to.
	Download bool `json:"download,omitempty"`
	// User is the label of the ShareUser a token link was made for.
	User string `json:"user,omitempty"`
}

// OwnedBy reports whether v is an app or a link of the user label.
func (v Share) OwnedBy(label string) bool {
	return label != "" && (v.User == label || strings.HasSuffix(v.Slug, "."+label))
}

const shareCols = `s.id,s.page,s.generation,s.expires_at,COALESCE(s.slug,''),s.holds_generation,s.subdomain,s.download,s.user_label`

// shareLive is the SQL for "share s still serves", with p LEFT JOINed on the
// share's page and generation and ? bound to now twice. A share that holds
// its generation does not need the page.
const shareLive = `((s.expires_at IS NULL OR s.expires_at>?) AND
 (s.holds_generation=1 OR (p.name IS NOT NULL AND (p.expires_at IS NULL OR p.expires_at>?))))`

func nullable(v string) any {
	if v == "" {
		return nil
	}
	return v
}

func optionalMS(t *time.Time) any {
	if t == nil {
		return nil
	}
	return ms(*t)
}

// AddShare returns ErrExists when another row already holds v.Slug.
func (s *Store) AddShare(ctx context.Context, v Share) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO page_shares (id,page,generation,expires_at,slug,holds_generation,subdomain,download,user_label) VALUES (?,?,?,?,?,?,?,?,?)`,
		v.ID, v.Page, v.Generation, optionalMS(v.ExpiresAt), nullable(v.Slug), v.HoldsGeneration, v.Subdomain, v.Download, v.User)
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
	err := s.db.QueryRowContext(ctx, `SELECT `+shareLive+` FROM page_shares s
 LEFT JOIN pages p ON p.name=s.page AND p.generation=s.generation WHERE s.id=?`, ms(now), ms(now), v.ID).Scan(&ok)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return ok, err
}

type rowScanner interface{ Scan(...any) error }

func scanShare(r rowScanner) (Share, error) {
	var v Share
	var expires sql.NullInt64
	err := r.Scan(&v.ID, &v.Page, &v.Generation, &expires, &v.Slug, &v.HoldsGeneration, &v.Subdomain, &v.Download, &v.User)
	if errors.Is(err, sql.ErrNoRows) {
		return v, ErrNotFound
	}
	if expires.Valid {
		t := fromMS(expires.Int64)
		v.ExpiresAt = &t
	}
	return v, err
}

// Shares returns either the active links for listing or stale ones for cleanup.
func (s *Store) Shares(ctx context.Context, page string, now time.Time, active bool) ([]Share, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+shareCols+` FROM page_shares s
 LEFT JOIN pages p ON p.name=s.page AND p.generation=s.generation
 WHERE (?='' OR s.page=?) AND `+shareLive+`=?
 ORDER BY s.page,s.expires_at IS NULL,s.expires_at,s.id`, page, page, ms(now), ms(now), active)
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

// HoldingShares lists the page's shares that hold their generation, live
// or not.
func (s *Store) HoldingShares(ctx context.Context, page string) ([]Share, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+shareCols+` FROM page_shares s WHERE s.page=? AND s.holds_generation=1 ORDER BY s.id`, page)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Share
	for rows.Next() {
		v, err := scanShare(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// HeldGenerations lists the page's generations whose files live shares
// still need, beyond its current one.
func (s *Store) HeldGenerations(ctx context.Context, page string, now time.Time) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT generation FROM page_shares
 WHERE page=? AND holds_generation=1 AND (expires_at IS NULL OR expires_at>?) ORDER BY generation`, page, ms(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var g string
		if err := rows.Scan(&g); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s *Store) SetShareExpiry(ctx context.Context, id string, t time.Time) error {
	r, err := s.db.ExecContext(ctx, `UPDATE page_shares SET expires_at=? WHERE id=?`, ms(t), id)
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SitemapEntry is a live slug share and, while its generation is still the
// page's current one, when that was published.
type SitemapEntry struct {
	Slug        string
	PublishedAt *time.Time
}

// SitemapEntries lists live slug shares on the share host by slug. A
// subdomain share is another host, which this sitemap cannot speak for.
func (s *Store) SitemapEntries(ctx context.Context, now time.Time) ([]SitemapEntry, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT s.slug,p.published_at FROM page_shares s
 LEFT JOIN pages p ON p.name=s.page AND p.generation=s.generation
 WHERE s.slug IS NOT NULL AND s.subdomain=0 AND `+shareLive+` ORDER BY s.slug`, ms(now), ms(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SitemapEntry
	for rows.Next() {
		var e SitemapEntry
		var published sql.NullInt64
		if err := rows.Scan(&e.Slug, &published); err != nil {
			return nil, err
		}
		if published.Valid {
			t := fromMS(published.Int64)
			e.PublishedAt = &t
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ReplaceShare swaps the row oldID for v in one transaction, so a slug is
// never without a row in between.
func (s *Store) ReplaceShare(ctx context.Context, oldID string, v Share) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM page_shares WHERE id=?`, oldID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO page_shares (id,page,generation,expires_at,slug,holds_generation,subdomain,download,user_label) VALUES (?,?,?,?,?,?,?,?,?)`,
		v.ID, v.Page, v.Generation, optionalMS(v.ExpiresAt), nullable(v.Slug), v.HoldsGeneration, v.Subdomain, v.Download, v.User); err != nil {
		if isUnique(err) {
			return ErrExists
		}
		return err
	}
	return tx.Commit()
}

// PagesWithHeldPermanentShares lists pages whose current generation is not
// the one a permanent share holds: a republish whose expiry hand-off did
// not complete. Users' shares (a dot in the slug) have no hand-off.
func (s *Store) PagesWithHeldPermanentShares(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT s.page FROM page_shares s JOIN pages p ON p.name=s.page
 WHERE s.holds_generation=1 AND s.expires_at IS NULL AND p.generation<>s.generation
	 AND COALESCE(s.slug,'') NOT LIKE '%.%' ORDER BY s.page`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
