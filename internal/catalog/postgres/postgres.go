// Package postgres is the Postgres-backed catalog.Store.
package postgres

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"

	"github.com/blakepettersson/feanor/internal/catalog"
)

// Migrations are forward-only goose files: never edit one that has been
// applied, add a new one. No "-- +goose Down" sections: code generators that
// replay these files (e.g. bobgen-sql) run each file in full.
//
//go:embed migrations/*.sql
var migrations embed.FS

// Store implements catalog.Store.
type Store struct {
	pool *pgxpool.Pool
}

// Open connects and applies any pending migrations.
func Open(ctx context.Context, url string) (*Store, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("postgres: %w", err)
	}
	if err := migrate(ctx, pool); err != nil {
		pool.Close()
		return nil, fmt.Errorf("postgres: migrate: %w", err)
	}
	return &Store{pool: pool}, nil
}

// migrate runs pending migrations. Every replica does this on start, so a
// Postgres advisory lock makes sure only one applies them at a time.
func migrate(ctx context.Context, pool *pgxpool.Pool) error {
	dir, err := fs.Sub(migrations, "migrations")
	if err != nil {
		return err
	}
	// Waiting replicas poll every second, for up to 5 minutes.
	locker, err := lock.NewPostgresSessionLocker(lock.WithLockTimeout(1, 300))
	if err != nil {
		return err
	}
	db := stdlib.OpenDBFromPool(pool)
	defer func() { _ = db.Close() }()
	p, err := goose.NewProvider(goose.DialectPostgres, db, dir, goose.WithSessionLocker(locker))
	if err != nil {
		return err
	}
	_, err = p.Up(ctx)
	return err
}

func (s *Store) Close() { s.pool.Close() }

func jsonObject(m map[string]any) ([]byte, error) {
	if m == nil {
		return []byte("{}"), nil
	}
	return json.Marshal(m)
}

const cols = `id, name, owner, repo_url, template_name, template_version, template_digest, inputs, source, created_by, created_at`

func (s *Store) PutProject(ctx context.Context, p catalog.Project) error {
	inputs, err := jsonObject(p.Inputs)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO projects (`+cols+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)
		ON CONFLICT (id) DO UPDATE SET
			name = EXCLUDED.name, owner = EXCLUDED.owner, repo_url = EXCLUDED.repo_url,
			template_name = EXCLUDED.template_name, template_version = EXCLUDED.template_version,
			template_digest = EXCLUDED.template_digest, inputs = EXCLUDED.inputs, source = EXCLUDED.source`,
		p.ID, p.Name, p.Owner, p.RepoURL, p.TemplateName, p.TemplateVersion, p.TemplateDigest,
		inputs, p.Source, p.CreatedBy, p.CreatedAt)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" { // unique_violation (name)
		return catalog.ErrConflict
	}
	return err
}

func (s *Store) GetProject(ctx context.Context, id string) (catalog.Project, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+cols+` FROM projects WHERE id = $1`, id)
	p, err := scan(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return catalog.Project{}, catalog.ErrNotFound
	}
	return p, err
}

func (s *Store) ListProjects(ctx context.Context, f catalog.Filter) ([]catalog.Project, error) {
	var where []string
	var args []any
	add := func(cond string, v any) {
		args = append(args, v)
		where = append(where, fmt.Sprintf(cond, len(args)))
	}
	if f.Name != "" {
		add("lower(name) = lower($%d)", f.Name)
	}
	if f.NameContains != "" {
		add("strpos(lower(name), lower($%d)) > 0", f.NameContains)
	}
	if f.Owner != "" {
		add("owner = $%d", f.Owner)
	}
	if f.TemplateName != "" {
		add("template_name = $%d", f.TemplateName)
	}
	if f.TemplateVersion != "" {
		add("template_version = $%d", f.TemplateVersion)
	}
	q := `SELECT ` + cols + ` FROM projects`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	args = append(args, f.EffectiveLimit())
	q += fmt.Sprintf(" ORDER BY created_at DESC, name LIMIT $%d", len(args))

	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []catalog.Project
	for rows.Next() {
		p, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) AppendAudit(ctx context.Context, e catalog.AuditEvent) error {
	details, err := jsonObject(e.Details)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx,
		`INSERT INTO audit_log (at, principal, client, action, subject, details) VALUES ($1,$2,$3,$4,$5,$6)`,
		e.At, e.Principal, e.Client, e.Action, e.Subject, details)
	return err
}

func scan(row pgx.Row) (catalog.Project, error) {
	var p catalog.Project
	var inputs []byte
	err := row.Scan(&p.ID, &p.Name, &p.Owner, &p.RepoURL, &p.TemplateName, &p.TemplateVersion,
		&p.TemplateDigest, &inputs, &p.Source, &p.CreatedBy, &p.CreatedAt)
	if err != nil {
		return p, err
	}
	if len(inputs) > 0 {
		if err := json.Unmarshal(inputs, &p.Inputs); err != nil {
			return p, err
		}
	}
	return p, nil
}
