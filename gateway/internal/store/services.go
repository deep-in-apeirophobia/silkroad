package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Service is what the gateway records about a service beyond its spec,
// which lives in the services repository.
type Service struct {
	Name      string
	Owner     string
	Protected bool
	Repo      string // owner/name on GitHub, for protected deploys
	CreatedAt time.Time
	UpdatedAt time.Time
}

const serviceCols = `name, owner, protected, repo, created_at, updated_at`

func scanService(row interface{ Scan(...any) error }) (Service, error) {
	var v Service
	var created, updated int64
	err := row.Scan(&v.Name, &v.Owner, &v.Protected, &v.Repo, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return v, ErrNotFound
	}
	v.CreatedAt, v.UpdatedAt = fromMS(created), fromMS(updated)
	return v, err
}

func (s *Store) GetService(ctx context.Context, name string) (Service, error) {
	return scanService(s.db.QueryRowContext(ctx, `SELECT `+serviceCols+` FROM services WHERE name = ?`, name))
}

// CreateService records the first deployer of a name. ErrExists if the
// name is taken.
func (s *Store) CreateService(ctx context.Context, name, owner string, now time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO services (name, owner, created_at, updated_at) VALUES (?, ?, ?, ?)`,
		name, owner, ms(now), ms(now))
	if isUnique(err) {
		return ErrExists
	}
	return err
}

// TouchService sets updated_at.
func (s *Store) TouchService(ctx context.Context, name string, now time.Time) error {
	return s.updateService(ctx, `UPDATE services SET updated_at = ? WHERE name = ?`, ms(now), name)
}

func (s *Store) SetServiceProtected(ctx context.Context, name string, protected bool) error {
	return s.updateService(ctx, `UPDATE services SET protected = ? WHERE name = ?`, protected, name)
}

func (s *Store) SetServiceRepo(ctx context.Context, name, repo string) error {
	return s.updateService(ctx, `UPDATE services SET repo = ? WHERE name = ?`, repo, name)
}

func (s *Store) updateService(ctx context.Context, q string, args ...any) error {
	r, err := s.db.ExecContext(ctx, q, args...)
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteService forgets a service, releasing its name. No error if absent.
func (s *Store) DeleteService(ctx context.Context, name string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM services WHERE name = ?`, name)
	return err
}

// ListServices returns every recorded service by name.
func (s *Store) ListServices(ctx context.Context) ([]Service, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+serviceCols+` FROM services ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Service
	for rows.Next() {
		v, err := scanService(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// ServiceHost is the owner's approval for one service to be public: at which
// host, and the repository whose default branch its images must come from.
type ServiceHost struct{ Service, Host, Repo string }

func (s *Store) GetServiceHost(ctx context.Context, name string) (ServiceHost, error) {
	v := ServiceHost{Service: name}
	err := s.db.QueryRowContext(ctx, `SELECT host, repo FROM service_hosts WHERE service = ?`, name).Scan(&v.Host, &v.Repo)
	if errors.Is(err, sql.ErrNoRows) {
		return v, ErrNotFound
	}
	return v, err
}

// SetServiceHost records or replaces a service's approval. ErrExists if
// another service has the host.
func (s *Store) SetServiceHost(ctx context.Context, v ServiceHost) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO service_hosts (service, host, repo) VALUES (?, ?, ?)
		ON CONFLICT (service) DO UPDATE SET host = excluded.host, repo = excluded.repo`, v.Service, v.Host, v.Repo)
	if isUnique(err) {
		return ErrExists
	}
	return err
}

// DeleteServiceHost withdraws an approval. No error if absent.
func (s *Store) DeleteServiceHost(ctx context.Context, name string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM service_hosts WHERE service = ?`, name)
	return err
}
