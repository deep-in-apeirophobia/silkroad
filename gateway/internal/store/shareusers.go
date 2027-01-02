package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// ShareUser is someone the owner lets have apps of their own at
// <app>.<Label>.<AP_SHARE_WILDCARD_DOMAIN>, or at their AppName instead of the
// label.
type ShareUser struct {
	// Label is the host label: the Telegram user id, or the last part of a
	// did:plc. The two never look alike.
	Label string `json:"label"`
	// Subject is telegram:<id> or bluesky:did:plc:<id>.
	Subject string `json:"subject"`
	// TelegramID is who approves the user's shares. 0: only the owner can.
	TelegramID int64     `json:"telegram_id,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

const shareUserCols = `label,subject,telegram_id,created_at`

func scanShareUser(r rowScanner) (ShareUser, error) {
	var u ShareUser
	var created int64
	err := r.Scan(&u.Label, &u.Subject, &u.TelegramID, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return u, ErrNotFound
	}
	u.CreatedAt = fromMS(created)
	return u, err
}

// PutShareUser adds u, or changes who approves for it. Open requests went to
// the old approver, so they are closed.
func (s *Store) PutShareUser(ctx context.Context, u ShareUser) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE share_requests SET open=0 WHERE label=?`, u.Label); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO share_users (`+shareUserCols+`) VALUES (?,?,?,?)
	 ON CONFLICT (label) DO UPDATE SET telegram_id=excluded.telegram_id`,
		u.Label, u.Subject, u.TelegramID, ms(u.CreatedAt))
	return err
}

func (s *Store) GetShareUser(ctx context.Context, label string) (ShareUser, error) {
	return scanShareUser(s.db.QueryRowContext(ctx, `SELECT `+shareUserCols+` FROM share_users WHERE label=?`, label))
}

// ShareUsers lists users, only those telegramID approves for if it is not 0.
func (s *Store) ShareUsers(ctx context.Context, telegramID int64) ([]ShareUser, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+shareUserCols+` FROM share_users
	 WHERE ?=0 OR telegram_id=? ORDER BY subject`, telegramID, telegramID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ShareUser{}
	for rows.Next() {
		u, err := scanShareUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// CloseShareRequests ends the user's open requests, so that none can be approved
// any more.
func (s *Store) CloseShareRequests(ctx context.Context, label string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE share_requests SET open=0 WHERE label=?`, label)
	return err
}

// DeleteShareUser removes the user and their open requests. Their shares are
// the caller's to revoke.
func (s *Store) DeleteShareUser(ctx context.Context, label string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM share_requests WHERE label=?`, label); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM share_users WHERE label=?`, label); err != nil {
		return err
	}
	return tx.Commit()
}

// UserShares lists every app and link of the user label, live or not.
func (s *Store) UserShares(ctx context.Context, label string) ([]Share, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+shareCols+` FROM page_shares s
	 WHERE s.user_label=? OR s.slug LIKE '%.'||? ORDER BY s.slug IS NULL,s.slug,s.expires_at`, label, label)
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

// ShareRequest is an agent asking a user to approve one generation of a page
// as one of their apps.
type ShareRequest struct {
	ID         string
	Label      string
	Slug       string // <app>.<Label>; "" for a link
	Page       string
	Generation string
	Days       int // a link for this long; 0: an app
	Identity   string
	CreatedAt  time.Time
}

const shareRequestCols = `id,label,slug,page,generation,days,identity,created_at`

func scanShareRequest(r rowScanner) (ShareRequest, error) {
	var q ShareRequest
	var created int64
	err := r.Scan(&q.ID, &q.Label, &q.Slug, &q.Page, &q.Generation, &q.Days, &q.Identity, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return q, ErrNotFound
	}
	q.CreatedAt = fromMS(created)
	return q, err
}

// AddShareRequest stores q unless the user already got limit requests since
// the given time, answered or not (false), and drops older ones.
func (s *Store) AddShareRequest(ctx context.Context, q ShareRequest, since time.Time, limit int) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM share_requests WHERE created_at<=?`, ms(since)); err != nil {
		return false, err
	}
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM share_requests WHERE label=?`, q.Label).Scan(&n); err != nil {
		return false, err
	}
	if n >= limit {
		return false, tx.Commit()
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO share_requests (`+shareRequestCols+`,open) VALUES (?,?,?,?,?,?,?,?,1)`,
		q.ID, q.Label, q.Slug, q.Page, q.Generation, q.Days, q.Identity, ms(q.CreatedAt)); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// OpenShareRequest finds an unanswered request for the same thing.
func (s *Store) OpenShareRequest(ctx context.Context, q ShareRequest, since time.Time) (ShareRequest, error) {
	return scanShareRequest(s.db.QueryRowContext(ctx, `SELECT `+shareRequestCols+` FROM share_requests
	 WHERE label=? AND slug=? AND page=? AND generation=? AND days=? AND open=1 AND created_at>?`,
		q.Label, q.Slug, q.Page, q.Generation, q.Days, ms(since)))
}

func (s *Store) GetShareRequest(ctx context.Context, id string) (ShareRequest, error) {
	return scanShareRequest(s.db.QueryRowContext(ctx, `SELECT `+shareRequestCols+` FROM share_requests WHERE id=?`, id))
}

// SetShareRequestOpen answers a request (open false) or puts it back. It
// reports whether that changed anything, so only one answer wins.
func (s *Store) SetShareRequestOpen(ctx context.Context, id string, open bool) (bool, error) {
	r, err := s.db.ExecContext(ctx, `UPDATE share_requests SET open=? WHERE id=? AND open<>?`, open, id, open)
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n > 0, err
}

// CertAdds counts names added to the user certificate since a time, by label
// and by anyone, and forgets older ones.
func (s *Store) CertAdds(ctx context.Context, label string, since time.Time) (user, all int, err error) {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM share_cert_adds WHERE added_at<=?`, ms(since)); err != nil {
		return 0, 0, err
	}
	err = s.db.QueryRowContext(ctx, `SELECT count(CASE WHEN label=? THEN 1 END), count(*) FROM share_cert_adds`, label).Scan(&user, &all)
	return user, all, err
}

func (s *Store) NoteCertAdd(ctx context.Context, label string, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO share_cert_adds (label,added_at) VALUES (?,?)`, label, ms(now))
	return err
}
