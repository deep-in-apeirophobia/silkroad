package store

import (
	"context"
	"database/sql"
	"errors"
)

// A name stays with its label for good, even after the user is removed: apps
// that browsers installed from <app>.<name> must never become someone else's.
const appNameSchema = `CREATE TABLE app_names (
		name  TEXT PRIMARY KEY,
		label TEXT NOT NULL UNIQUE -- see share_users
	);`

// AppName returns the name in the addresses of the user label's apps, or "" if
// they have none and the label itself is used.
func (s *Store) AppName(ctx context.Context, label string) (string, error) {
	return s.appNameColumn(ctx, `SELECT name FROM app_names WHERE label = ?`, label)
}

// AppNameLabel returns whose name it is, or "" if it is free.
func (s *Store) AppNameLabel(ctx context.Context, name string) (string, error) {
	return s.appNameColumn(ctx, `SELECT label FROM app_names WHERE name = ?`, name)
}

func (s *Store) appNameColumn(ctx context.Context, q, arg string) (string, error) {
	var v string
	err := s.db.QueryRowContext(ctx, q, arg).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// AddAppName gives name to label. ErrExists if either has another already.
func (s *Store) AddAppName(ctx context.Context, name, label string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO app_names (name, label) VALUES (?, ?)`, name, label)
	if isUnique(err) {
		return ErrExists
	}
	return err
}
