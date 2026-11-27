// Package postgres is the Postgres-backed catalog.Store.
package postgres

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"slices"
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

// Open connects and applies any pending migrations. The connection is
// encrypted and the server's certificate checked unless url (or the
// environment) chooses otherwise (WithTLSDefault).
func Open(ctx context.Context, url string) (*Store, error) {
	dsn, err := WithTLSDefault(url, os.Getenv("PGSSLMODE") != "" || os.Getenv("PGSERVICE") != "")
	if err != nil {
		return nil, err
	}
	pool, err := pgxpool.New(ctx, dsn)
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

// WithTLSDefault is dsn with sslmode=verify-full added when nothing else
// chose an sslmode: not dsn, and not the environment (envChose: PGSSLMODE
// or PGSERVICE, whose service file may set it). pgx's own default, prefer,
// falls back to plaintext and checks no certificate, so anyone on the
// network path could read the catalog and its password. A dsn is a URL
// (postgres://...?sslmode=disable) or key=value pairs (sslmode=disable);
// setting sslmode, or naming a service, in either is how a local,
// TLS-less Postgres opts out.
//
// A URL it can't read is an error, never passed on as it is: pgx might
// read it, and connect without the default.
func WithTLSDefault(dsn string, envChose bool) (string, error) {
	if envChose {
		return dsn, nil
	}
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, err := url.Parse(dsn)
		if err != nil {
			// Not err: url's errors quote the URL, password and all.
			return "", errors.New("postgres: DATABASE_URL isn't a valid URL (postgres://user:password@host:port/database?options); percent-encode special characters in the password")
		}
		q := u.Query()
		if q.Has("sslmode") || q.Has("service") {
			return dsn, nil
		}
		q.Set("sslmode", "verify-full")
		u.RawQuery = q.Encode()
		return u.String(), nil
	}
	keys := dsnKeys(dsn)
	if keys["sslmode"] || keys["service"] {
		return dsn, nil
	}
	return strings.TrimSpace(dsn + " sslmode=verify-full"), nil
}

// dsnKeys is the keys of a key=value connection string, read as libpq
// reads one: spaces around "=" allowed, a value quoted in '...' with \
// escapes, so a password holding "sslmode=" is a value, not a key.
func dsnKeys(dsn string) map[string]bool {
	keys := map[string]bool{}
	s := dsn
	for {
		s = strings.TrimLeft(s, " \t\n\r")
		if s == "" {
			return keys
		}
		eq := strings.IndexByte(s, '=')
		if eq < 0 {
			return keys
		}
		keys[strings.TrimSpace(s[:eq])] = true
		s = strings.TrimLeft(s[eq+1:], " \t\n\r")
		quoted := strings.HasPrefix(s, "'")
		if quoted {
			s = s[1:]
		}
		i := 0
		for i < len(s) {
			c := s[i]
			if c == '\\' {
				i += 2
				continue
			}
			if (quoted && c == '\'') || (!quoted && (c == ' ' || c == '\t' || c == '\n' || c == '\r')) {
				break
			}
			i++
		}
		if quoted && i < len(s) {
			i++ // the closing quote
		}
		s = s[min(i, len(s)):]
	}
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

const cols = `id, name, owner, repo_url, template_name, template_version, template_digest, inputs, source, created_by, created_at, state, draft_expires_at, namespace, external_id, description, language, topics`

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
		current, err := claims(ctx, tx, []string{p.ID}, true)
		if err != nil {
			return err
		}
		var extra []catalog.Claim // claims deleted with a holder, written again as p's
		// A project discovery recorded under this name may be p's own
		// repository (catalog.Absorb): p takes it over instead of clashing.
		rows, err := tx.Query(ctx, `SELECT `+cols+` FROM projects WHERE lower(name) = lower($1) AND id <> $2 AND source = $3 FOR UPDATE`,
			p.Name, p.ID, catalog.SourceDiscovered)
		if err != nil {
			return err
		}
		holders, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (catalog.Project, error) { return scan(r) })
		if err != nil {
			return err
		}
		holderIDs := make([]string, 0, len(holders))
		for _, h := range holders {
			holderIDs = append(holderIDs, h.ID)
		}
		hc, err := claims(ctx, tx, holderIDs, true)
		if err != nil {
			return err
		}
		// At most one: names are unique.
		for _, h := range holders {
			absorbed, theirs, ok := catalog.Absorb(p, h, hc[h.ID])
			if !ok {
				continue
			}
			if _, err := tx.Exec(ctx, `DELETE FROM projects WHERE id = $1`, h.ID); err != nil {
				return err
			}
			p, extra = absorbed, theirs
		}
		next, resolved, err := catalog.PutProjectClaims(current[p.ID], p, time.Now())
		if err != nil {
			return err
		}
		next, resolved = catalog.AddClaims(resolved, next, extra)
		if err := upsertProjects(ctx, tx, []catalog.Project{resolved}); err != nil {
			return err
		}
		sources := []string{catalog.FromFeanor}
		for _, c := range extra {
			if !slices.Contains(sources, c.Source) {
				sources = append(sources, c.Source)
			}
		}
		for _, src := range sources {
			if err := replaceClaims(ctx, tx, src, map[string][]catalog.Claim{p.ID: next}); err != nil {
				return err
			}
		}
		return nil
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" { // unique_violation (name)
		return catalog.ErrConflict
	}
	return err
}

// upsertProjects writes ps in one round trip.
func upsertProjects(ctx context.Context, tx pgx.Tx, ps []catalog.Project) error {
	b := &pgx.Batch{}
	for _, p := range ps {
		inputs, err := jsonObject(p.Inputs)
		if err != nil {
			return err
		}
		topics := p.Topics
		if topics == nil {
			topics = []string{}
		}
		var externalID *string // NULL, so the unique index skips projects without one
		if p.ExternalID != "" {
			externalID = &p.ExternalID
		}
		b.Queue(`
			INSERT INTO projects (`+cols+`)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18)
			ON CONFLICT (id) DO UPDATE SET
				name = EXCLUDED.name, owner = EXCLUDED.owner, repo_url = EXCLUDED.repo_url,
				template_name = EXCLUDED.template_name, template_version = EXCLUDED.template_version,
				template_digest = EXCLUDED.template_digest, inputs = EXCLUDED.inputs, source = EXCLUDED.source,
				state = EXCLUDED.state, draft_expires_at = EXCLUDED.draft_expires_at,
				namespace = EXCLUDED.namespace, external_id = EXCLUDED.external_id, description = EXCLUDED.description,
				language = EXCLUDED.language, topics = EXCLUDED.topics`,
			p.ID, p.Name, p.Owner, p.RepoURL, p.TemplateName, p.TemplateVersion, p.TemplateDigest,
			inputs, p.Source, p.CreatedBy, p.CreatedAt, p.State, p.DraftExpiresAt,
			p.Namespace, externalID, p.Description, p.Language, topics)
	}
	return tx.SendBatch(ctx, b).Close()
}

// replaceClaims writes source's claims among each project's (its claims
// after catalog.ReplaceClaims) in place of what source claimed before: one
// delete and one insert, however many projects and claims.
func replaceClaims(ctx context.Context, tx pgx.Tx, source string, byProject map[string][]catalog.Claim) error {
	ids := slices.Collect(maps.Keys(byProject))
	if _, err := tx.Exec(ctx, `DELETE FROM claims WHERE project_id = ANY($1) AND source = $2`, ids, source); err != nil {
		return err
	}
	var projects, attrs, values, confidences []string
	var observed, confirmed []time.Time
	for id, all := range byProject {
		for _, c := range all {
			if c.Source != source {
				continue
			}
			projects, attrs, values, confidences = append(projects, id), append(attrs, c.Attribute), append(values, string(c.Value)), append(confidences, c.Confidence)
			observed, confirmed = append(observed, c.ObservedAt), append(confirmed, c.ConfirmedAt)
		}
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO claims (project_id, attribute, source, value, confidence, observed_at, confirmed_at)
		SELECT p, a, $1, v::jsonb, c, o, f
		FROM unnest($2::text[], $3::text[], $4::text[], $5::text[], $6::timestamptz[], $7::timestamptz[]) AS u(p, a, v, c, o, f)`,
		source, projects, attrs, values, confidences, observed, confirmed)
	return err
}

// claims reads the claims of projects ids, by project; a project's are
// hidden with it when it is an expired draft unless withExpired (visible's
// column is the project's: claims has none).
func claims(ctx context.Context, tx pgx.Tx, ids []string, withExpired bool) (map[string][]catalog.Claim, error) {
	rows, err := tx.Query(ctx, `
		SELECT c.project_id, c.attribute, c.source, c.value, c.confidence, c.observed_at, c.confirmed_at
		FROM claims c JOIN projects p ON p.id = c.project_id
		WHERE c.project_id = ANY($1) AND ($2 OR `+visible+`)`, ids, withExpired)
	if err != nil {
		return nil, err
	}
	out := map[string][]catalog.Claim{}
	var c catalog.Claim
	var id string
	var value []byte
	_, err = pgx.ForEachRow(rows, []any{&id, &c.Attribute, &c.Source, &value, &c.Confidence, &c.ObservedAt, &c.ConfirmedAt}, func() error {
		c.Value = slices.Clone(value)
		out[id] = append(out[id], c)
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, cs := range out {
		catalog.SortClaims(cs)
	}
	return out, nil
}

func (s *Store) Claims(ctx context.Context, projectID string) ([]catalog.Claim, error) {
	var out []catalog.Claim
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var err error
		byProject, err := claims(ctx, tx, []string{projectID}, false)
		out = byProject[projectID]
		return err
	})
	if out == nil && err == nil {
		out = []catalog.Claim{}
	}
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
	// Language and query fold as catalog.FoldASCII does: lower() under
	// COLLATE "C" lowers A to Z only, whatever the database's collation.
	if f.Language != "" {
		add(`lower(language COLLATE "C") = $%d`, catalog.FoldASCII(f.Language))
	}
	for _, t := range f.Terms() {
		add(`(strpos(lower(name COLLATE "C"), $%[1]d) > 0 OR strpos(lower(description COLLATE "C"), $%[1]d) > 0
			OR strpos(lower(language COLLATE "C"), $%[1]d) > 0 OR strpos(lower(owner COLLATE "C"), $%[1]d) > 0
			OR EXISTS (SELECT 1 FROM unnest(topics) AS t WHERE strpos(lower(t COLLATE "C"), $%[1]d) > 0))`, t)
	}
	if !f.IncludeGone {
		add("state <> $%d", catalog.StateGone)
	}
	q := `SELECT ` + cols + ` FROM projects WHERE ` + strings.Join(where, " AND ")
	args = append(args, f.EffectiveLimit())
	q += fmt.Sprintf(" ORDER BY created_at DESC, name LIMIT $%d", len(args))

	var out []catalog.Project
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, q, args...)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (catalog.Project, error) { return scan(r) })
		return err
	})
	return out, err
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
	var externalID *string
	err := row.Scan(&p.ID, &p.Name, &p.Owner, &p.RepoURL, &p.TemplateName, &p.TemplateVersion,
		&p.TemplateDigest, &inputs, &p.Source, &p.CreatedBy, &p.CreatedAt, &p.State, &p.DraftExpiresAt,
		&p.Namespace, &externalID, &p.Description, &p.Language, &p.Topics)
	if err != nil {
		return p, err
	}
	if externalID != nil {
		p.ExternalID = *externalID
	}
	if len(p.Topics) == 0 {
		p.Topics = nil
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
		// A held link is kept until its download ends, so it can be marked.
		if _, err := tx.Exec(ctx, `
			DELETE FROM deliveries WHERE expires_at <= $1 AND (claimed_until IS NULL OR claimed_until <= $1)`, d.CreatedAt); err != nil {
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
	var d delivery.Delivery
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var err error
		d, err = getDelivery(ctx, tx, handleHash, "")
		return err
	})
	return d, err
}

// getDelivery reads one delivery in tx, with lock appended to the query
// (FOR UPDATE, or nothing).
func getDelivery(ctx context.Context, tx pgx.Tx, handleHash, lock string) (delivery.Delivery, error) {
	d := delivery.Delivery{HandleHash: handleHash}
	var used, claimed *time.Time
	err := tx.QueryRow(ctx, `
		SELECT preview_id, name, archive_digest, created_at, expires_at, used_at, created_by, claimed_until, attempts
		FROM deliveries WHERE handle_hash = $1 `+lock, handleHash).
		Scan(&d.PreviewID, &d.Name, &d.Digest, &d.CreatedAt, &d.ExpiresAt, &used, &d.CreatedBy, &claimed, &d.Attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return delivery.Delivery{}, delivery.ErrNotFound
	}
	if used != nil {
		d.UsedAt = *used
	}
	if claimed != nil {
		d.ClaimedUntil = *claimed
	}
	return d, err
}

// ClaimDelivery decides with delivery.Claim on the row locked, so two
// replicas can't both start a download of one link.
func (s *Store) ClaimDelivery(ctx context.Context, handleHash string, now, until time.Time) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		d, err := getDelivery(ctx, tx, handleHash, "FOR UPDATE")
		if err != nil {
			return err
		}
		if err := delivery.Claim(d, now); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE deliveries SET claimed_until = $2, attempts = attempts + 1 WHERE handle_hash = $1`, handleHash, pgTime(until))
		return err
	})
}

// pgTime is t as timestamptz stores it (microseconds), so a hold's until
// compares equal to what was stored.
func pgTime(t time.Time) time.Time { return t.Truncate(time.Microsecond) }

func (s *Store) ReleaseDelivery(ctx context.Context, handleHash string, until time.Time) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var found bool
		err := tx.QueryRow(ctx, `
			WITH upd AS (UPDATE deliveries SET claimed_until = NULL WHERE handle_hash = $1 AND claimed_until = $2)
			SELECT EXISTS (SELECT 1 FROM deliveries WHERE handle_hash = $1)`, handleHash, pgTime(until)).Scan(&found)
		if err == nil && !found {
			return delivery.ErrNotFound
		}
		return err
	})
}

// MarkUsed keeps the first time if two downloads finish together.
func (s *Store) MarkUsed(ctx context.Context, handleHash string, at, until time.Time) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE deliveries SET used_at = coalesce(used_at, $2),
				claimed_until = CASE WHEN claimed_until = $3 THEN NULL ELSE claimed_until END
			WHERE handle_hash = $1`, handleHash, at, pgTime(until))
		if err == nil && tag.RowsAffected() == 0 {
			return delivery.ErrNotFound
		}
		return err
	})
}

func (s *Store) CountUnexpired(ctx context.Context, now time.Time) (int, error) {
	var n int
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM deliveries WHERE expires_at > $1`, now).Scan(&n)
	})
	return n, err
}
