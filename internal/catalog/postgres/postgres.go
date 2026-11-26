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
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"

	"github.com/blakepettersson/feanor/internal/catalog"
	"github.com/blakepettersson/feanor/internal/delivery"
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

const cols = `id, name, owner, repo_url, template_name, template_version, template_digest, inputs, source, created_by, created_at, state, draft_expires_at`

// visible hides expired drafts from every read; PutProject deletes them.
const visible = `(draft_expires_at IS NULL OR draft_expires_at > now())`

func (s *Store) PutProject(ctx context.Context, p catalog.Project) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// Expired drafts go first, in the same transaction, so their names
		// are free for this insert; their claims go with them.
		if _, err := tx.Exec(ctx, `DELETE FROM projects WHERE draft_expires_at <= now() AND id <> $1`, p.ID); err != nil {
			return err
		}
		// Lock an existing project, so two writes of it don't resolve from
		// the same claims and the later one drop the earlier's.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM projects WHERE id = $1 FOR UPDATE`, p.ID); err != nil {
			return err
		}
		// Every claim, even an expired draft's: this write keeps the draft,
		// so its claims' observed times and other sources carry over.
		current, err := claims(ctx, tx, p.ID, true)
		if err != nil {
			return err
		}
		next, resolved, err := catalog.PutProjectClaims(current, p, time.Now())
		if err != nil {
			return err
		}
		if err := upsertProject(ctx, tx, resolved); err != nil {
			return err
		}
		return replaceClaims(ctx, tx, p.ID, catalog.FromFeanor, next)
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" { // unique_violation (name)
		return catalog.ErrConflict
	}
	return err
}

func upsertProject(ctx context.Context, tx pgx.Tx, p catalog.Project) error {
	inputs, err := jsonObject(p.Inputs)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO projects (`+cols+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
		ON CONFLICT (id) DO UPDATE SET
			name = EXCLUDED.name, owner = EXCLUDED.owner, repo_url = EXCLUDED.repo_url,
			template_name = EXCLUDED.template_name, template_version = EXCLUDED.template_version,
			template_digest = EXCLUDED.template_digest, inputs = EXCLUDED.inputs, source = EXCLUDED.source,
			state = EXCLUDED.state, draft_expires_at = EXCLUDED.draft_expires_at`,
		p.ID, p.Name, p.Owner, p.RepoURL, p.TemplateName, p.TemplateVersion, p.TemplateDigest,
		inputs, p.Source, p.CreatedBy, p.CreatedAt, p.State, p.DraftExpiresAt)
	return err
}

// replaceClaims writes source's claims among all (a project's claims after
// catalog.ReplaceClaims) in place of what it claimed before: one delete and
// one insert, however many claims.
func replaceClaims(ctx context.Context, tx pgx.Tx, projectID, source string, all []catalog.Claim) error {
	if _, err := tx.Exec(ctx, `DELETE FROM claims WHERE project_id = $1 AND source = $2`, projectID, source); err != nil {
		return err
	}
	var attrs, values, confidences []string
	var observed, confirmed []time.Time
	for _, c := range all {
		if c.Source != source {
			continue
		}
		attrs, values, confidences = append(attrs, c.Attribute), append(values, string(c.Value)), append(confidences, c.Confidence)
		observed, confirmed = append(observed, c.ObservedAt), append(confirmed, c.ConfirmedAt)
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO claims (project_id, attribute, source, value, confidence, observed_at, confirmed_at)
		SELECT $1, a, $2, v::jsonb, c, o, f
		FROM unnest($3::text[], $4::text[], $5::text[], $6::timestamptz[], $7::timestamptz[]) AS u(a, v, c, o, f)`,
		projectID, source, attrs, values, confidences, observed, confirmed)
	return err
}

// claims reads a project's claims, hidden with the project when it is an
// expired draft unless withExpired (visible's column is the project's:
// claims has none).
func claims(ctx context.Context, tx pgx.Tx, projectID string, withExpired bool) ([]catalog.Claim, error) {
	rows, err := tx.Query(ctx, `
		SELECT c.attribute, c.source, c.value, c.confidence, c.observed_at, c.confirmed_at
		FROM claims c JOIN projects p ON p.id = c.project_id
		WHERE c.project_id = $1 AND ($2 OR `+visible+`)
`, projectID, withExpired)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (catalog.Claim, error) {
		var c catalog.Claim
		var value []byte
		err := r.Scan(&c.Attribute, &c.Source, &value, &c.Confidence, &c.ObservedAt, &c.ConfirmedAt)
		c.Value = value
		return c, err
	})
	if err != nil {
		return nil, err
	}
	catalog.SortClaims(out)
	return out, nil
}

func (s *Store) Claims(ctx context.Context, projectID string) ([]catalog.Claim, error) {
	var out []catalog.Claim
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var err error
		out, err = claims(ctx, tx, projectID, false)
		return err
	})
	return out, err
}

func (s *Store) GetProject(ctx context.Context, id string) (catalog.Project, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+cols+` FROM projects WHERE id = $1 AND `+visible, id)
	p, err := scan(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return catalog.Project{}, catalog.ErrNotFound
	}
	return p, err
}

func (s *Store) ListProjects(ctx context.Context, f catalog.Filter) ([]catalog.Project, error) {
	where := []string{visible}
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
	q := `SELECT ` + cols + ` FROM projects WHERE ` + strings.Join(where, " AND ")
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
		&p.TemplateDigest, &inputs, &p.Source, &p.CreatedBy, &p.CreatedAt, &p.State, &p.DraftExpiresAt)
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

// Store also implements delivery.Store, so every replica sees every link.
var _ delivery.Store = (*Store)(nil)

// PutDelivery drops expired deliveries and stores d, in one transaction.
func (s *Store) PutDelivery(ctx context.Context, d delivery.Delivery) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM deliveries WHERE expires_at <= $1`, d.CreatedAt); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO deliveries (handle_hash, preview_id, name, archive_digest, created_at, expires_at, created_by)
			VALUES ($1,$2,$3,$4,$5,$6,$7)`,
			d.HandleHash, d.PreviewID, d.Name, d.Digest, d.CreatedAt, d.ExpiresAt, d.CreatedBy)
		return err
	})
}

func (s *Store) GetDelivery(ctx context.Context, handleHash string) (delivery.Delivery, error) {
	d := delivery.Delivery{HandleHash: handleHash}
	var used *time.Time
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT preview_id, name, archive_digest, created_at, expires_at, used_at, created_by
			FROM deliveries WHERE handle_hash = $1`, handleHash).
			Scan(&d.PreviewID, &d.Name, &d.Digest, &d.CreatedAt, &d.ExpiresAt, &used, &d.CreatedBy)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return delivery.Delivery{}, delivery.ErrNotFound
	}
	if used != nil {
		d.UsedAt = *used
	}
	return d, err
}

// MarkUsed keeps the first time if two downloads finish together.
func (s *Store) MarkUsed(ctx context.Context, handleHash string, at time.Time) error {
	var found bool
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			WITH upd AS (UPDATE deliveries SET used_at = $2 WHERE handle_hash = $1 AND used_at IS NULL)
			SELECT EXISTS (SELECT 1 FROM deliveries WHERE handle_hash = $1)`, handleHash, at).Scan(&found)
	})
	if err == nil && !found {
		return delivery.ErrNotFound
	}
	return err
}

func (s *Store) CountUnexpired(ctx context.Context, now time.Time) (int, error) {
	var n int
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM deliveries WHERE expires_at > $1`, now).Scan(&n)
	})
	return n, err
}
