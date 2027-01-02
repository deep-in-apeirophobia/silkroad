package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// PDSUser binds an account on the AT Protocol PDS to the Telegram user who
// receives its sign-in codes (docs/pds-login.md). The DID is what a sign-in
// is matched on: a handle can change hands, a DID cannot.
type PDSUser struct {
	Handle       string
	DID          string // empty until the account exists
	TelegramUser int64
	LinkHash     string     // SHA-256 of the pending link token, empty once used
	LinkExpires  *time.Time // set with LinkHash
	VerifiedAt   *time.Time // when that user opened the link in a private chat
	CreatedAt    time.Time
}

// Active reports whether the account may sign in with a Telegram code.
func (u PDSUser) Active() bool { return u.DID != "" && u.VerifiedAt != nil }

const pdsUserCols = `handle, did, telegram_user, link_hash, link_expires, verified_at, created_at`

func scanPDSUser(row interface{ Scan(...any) error }) (PDSUser, error) {
	var (
		u                 PDSUser
		did, link         sql.NullString
		expires, verified sql.NullInt64
		created           int64
	)
	err := row.Scan(&u.Handle, &did, &u.TelegramUser, &link, &expires, &verified, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return u, ErrNotFound
	}
	if err != nil {
		return u, err
	}
	u.DID, u.LinkHash, u.CreatedAt = did.String, link.String, fromMS(created)
	if expires.Valid {
		t := fromMS(expires.Int64)
		u.LinkExpires = &t
	}
	if verified.Valid {
		t := fromMS(verified.Int64)
		u.VerifiedAt = &t
	}
	return u, nil
}

func (s *Store) PDSUser(ctx context.Context, handle string) (PDSUser, error) {
	return scanPDSUser(s.db.QueryRowContext(ctx, `SELECT `+pdsUserCols+` FROM pds_users WHERE handle = ?`, handle))
}

func (s *Store) PDSUserByDID(ctx context.Context, did string) (PDSUser, error) {
	return scanPDSUser(s.db.QueryRowContext(ctx, `SELECT `+pdsUserCols+` FROM pds_users WHERE did = ?`, did))
}

func (s *Store) PDSUserByLink(ctx context.Context, hash string) (PDSUser, error) {
	return scanPDSUser(s.db.QueryRowContext(ctx, `SELECT `+pdsUserCols+` FROM pds_users WHERE link_hash = ?`, hash))
}

func (s *Store) ListPDSUsers(ctx context.Context) ([]PDSUser, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+pdsUserCols+` FROM pds_users ORDER BY handle`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PDSUser
	for rows.Next() {
		u, err := scanPDSUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// PDSHandles lists the handles of the accounts that telegramUser signs in to,
// oldest first.
func (s *Store) PDSHandles(ctx context.Context, telegramUser int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT handle FROM pds_users
		WHERE telegram_user = ? AND did IS NOT NULL AND verified_at IS NOT NULL ORDER BY verified_at, handle`, telegramUser)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

func nullString(v string) any {
	if v == "" {
		return nil
	}
	return v
}

// PutPendingPDSUser records a binding that waits for its Telegram user, or
// replaces one still waiting. ErrExists if the handle is already verified, or
// another handle holds the DID.
func (s *Store) PutPendingPDSUser(ctx context.Context, u PDSUser) error {
	r, err := s.db.ExecContext(ctx, `INSERT INTO pds_users (handle, did, telegram_user, link_hash, link_expires, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (handle) DO UPDATE SET did = excluded.did, telegram_user = excluded.telegram_user,
			link_hash = excluded.link_hash, link_expires = excluded.link_expires, created_at = excluded.created_at
		WHERE pds_users.verified_at IS NULL`,
		u.Handle, nullString(u.DID), u.TelegramUser, u.LinkHash, ms(*u.LinkExpires), ms(u.CreatedAt))
	if isUnique(err) {
		return ErrExists
	}
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return ErrExists
	}
	return nil
}

// VerifyPDSUser uses up a link: it succeeds once, for the expected Telegram
// user, before the link expires. Otherwise ErrNotFound.
func (s *Store) VerifyPDSUser(ctx context.Context, hash string, telegramUser int64, now time.Time) error {
	r, err := s.db.ExecContext(ctx, `UPDATE pds_users SET verified_at = ?, link_hash = NULL, link_expires = NULL
		WHERE link_hash = ? AND telegram_user = ? AND verified_at IS NULL AND link_expires > ?`,
		ms(now), hash, telegramUser, ms(now))
	return changedOne(r, err)
}

// SetPDSUserDID completes a verified binding that has no account yet.
// ErrNotFound if there is none, ErrExists if another handle holds the DID.
func (s *Store) SetPDSUserDID(ctx context.Context, handle, did string) error {
	r, err := s.db.ExecContext(ctx, `UPDATE pds_users SET did = ?
		WHERE handle = ? AND did IS NULL AND verified_at IS NOT NULL`, did, handle)
	return changedOne(r, err)
}

func (s *Store) DeletePDSUser(ctx context.Context, handle string) error {
	r, err := s.db.ExecContext(ctx, `DELETE FROM pds_users WHERE handle = ?`, handle)
	return changedOne(r, err)
}

func changedOne(r sql.Result, err error) error {
	if isUnique(err) {
		return ErrExists
	}
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}
