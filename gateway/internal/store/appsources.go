package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

const appSourceSchema = `CREATE TABLE app_sources (
		person_id    TEXT NOT NULL,
		app          TEXT NOT NULL,
		-- The repository's name on the knot. The number grows when that name
		-- turns out to be taken.
		name         TEXT NOT NULL UNIQUE,
		attempt      INTEGER NOT NULL DEFAULT 1,
		repo         TEXT NOT NULL DEFAULT '', -- its DID, once made
		saved        TEXT NOT NULL DEFAULT '', -- the version of the archive
		tree         TEXT NOT NULL DEFAULT '',
		head         TEXT NOT NULL DEFAULT '', -- the gateway's last commit
		collaborator TEXT NOT NULL DEFAULT '', -- DID the knot lets in
		created_at   INTEGER NOT NULL,
		PRIMARY KEY (person_id, app)
	);
	-- The account a person wants to reach their repositories with.
	CREATE TABLE app_source_access (
		person_id  TEXT PRIMARY KEY,
		did        TEXT NOT NULL,
		handle     TEXT NOT NULL,
		created_at INTEGER NOT NULL
	);`

// AppSource is the repository that keeps the source of one app
// (docs/app-source.md).
type AppSource struct {
	PersonID, App string
	Name          string
	Attempt       int
	Repo          string
	Saved         string
	Tree, Head    string
	Collaborator  string
	CreatedAt     time.Time
}

const appSourceCols = `s.person_id, s.app, s.name, s.attempt, s.repo, s.saved, s.tree, s.head, s.collaborator, s.created_at`

func scanAppSource(row rowScanner) (AppSource, error) {
	var (
		v       AppSource
		created int64
	)
	err := row.Scan(&v.PersonID, &v.App, &v.Name, &v.Attempt, &v.Repo, &v.Saved, &v.Tree, &v.Head, &v.Collaborator, &created)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	v.CreatedAt = fromMS(created)
	return v, err
}

func (s *Store) GetAppSource(ctx context.Context, personID, app string) (AppSource, error) {
	return scanAppSource(s.db.QueryRowContext(ctx, `SELECT `+appSourceCols+` FROM app_sources s WHERE person_id = ? AND app = ?`, personID, app))
}

func (s *Store) PutAppSource(ctx context.Context, v AppSource) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO app_sources (person_id, app, name, attempt, repo, saved, tree, head, collaborator, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (person_id, app) DO UPDATE SET name = excluded.name, attempt = excluded.attempt, repo = excluded.repo,
			saved = excluded.saved, tree = excluded.tree, head = excluded.head, collaborator = excluded.collaborator`,
		v.PersonID, v.App, v.Name, v.Attempt, v.Repo, v.Saved, v.Tree, v.Head, v.Collaborator, ms(v.CreatedAt))
	return err
}

func (s *Store) queryAppSources(ctx context.Context, q string, extra func() []any, args ...any) ([]AppSource, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AppSource
	for rows.Next() {
		v, err := scanAppSource(withExtra{rows, extra()})
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func noExtra() []any { return nil }

// AppSources returns a person's repositories that exist, by app.
func (s *Store) AppSources(ctx context.Context, personID string) ([]AppSource, error) {
	return s.queryAppSources(ctx, `SELECT `+appSourceCols+` FROM app_sources s WHERE person_id = ? AND repo <> '' ORDER BY app`, noExtra, personID)
}

// AppSourceAccessChange is a repository that lets in another account than it
// should. Want is "" for nobody, as for people who are not allowed any more.
type AppSourceAccessChange struct {
	AppSource
	Want string
}

func (s *Store) AppSourceAccessChanges(ctx context.Context) ([]AppSourceAccessChange, error) {
	var wants []*string
	list, err := s.queryAppSources(ctx, `SELECT * FROM (
			SELECT `+appSourceCols+`, CASE WHEN p.status = 'allowed' THEN COALESCE(a.did, '') ELSE '' END AS want
			FROM app_sources s LEFT JOIN inbox_people p ON p.id = s.person_id LEFT JOIN app_source_access a ON a.person_id = s.person_id
			WHERE s.repo <> '') WHERE want <> collaborator ORDER BY name`,
		func() []any {
			wants = append(wants, new(string))
			return []any{wants[len(wants)-1]}
		})
	out := make([]AppSourceAccessChange, 0, len(list))
	for i, v := range list {
		out = append(out, AppSourceAccessChange{v, *wants[i]})
	}
	return out, err
}

// SetAppSourceAccess names the account that may reach a person's
// repositories; an empty did means none.
func (s *Store) SetAppSourceAccess(ctx context.Context, personID, did, handle string, now time.Time) error {
	if did == "" {
		_, err := s.db.ExecContext(ctx, `DELETE FROM app_source_access WHERE person_id = ?`, personID)
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO app_source_access (person_id, did, handle, created_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (person_id) DO UPDATE SET did = excluded.did, handle = excluded.handle, created_at = excluded.created_at`,
		personID, did, handle, ms(now))
	return err
}

// AppSourceAccess returns what SetAppSourceAccess saved, or ErrNotFound.
func (s *Store) AppSourceAccess(ctx context.Context, personID string) (did, handle string, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT did, handle FROM app_source_access WHERE person_id = ?`, personID).Scan(&did, &handle)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return did, handle, err
}

func (s *Store) InboxPersonByID(ctx context.Context, id string) (InboxPerson, error) {
	return personByID(ctx, s.db, id)
}
