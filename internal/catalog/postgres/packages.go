package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/blakepettersson/feanor/internal/templates/packagelist"
)

// PackageList is the template package list's revisions, in the same
// database as the catalog (migration 9).
type PackageList struct {
	s *Store
}

var _ packagelist.Store = PackageList{}

// PackageList is the store for the template package list.
func (s *Store) PackageList() PackageList { return PackageList{s: s} }

// Write records w as the revision after w.BasedOn, with its entries and a
// packages.changed audit event, in one transaction. The schema enforces the
// chain (packagelist.Next decides the rest): a revision numbered one past
// its base, so a stale or racing write fails on a key and is ErrStale.
func (p PackageList) Write(ctx context.Context, w packagelist.Write) (packagelist.Revision, error) {
	r, err := packagelist.Next(w.BasedOn, w)
	if errors.Is(err, packagelist.ErrNoRevision) {
		// Next took BasedOn for the latest, so a stale rollback's target may
		// well exist: ask again with the real latest, which says ErrStale
		// then, as MemoryStore does.
		latest, lerr := p.LatestNumber(ctx)
		if lerr != nil {
			return packagelist.Revision{}, lerr
		}
		_, err = packagelist.Next(latest, w)
	}
	if err != nil {
		return packagelist.Revision{}, err
	}
	err = pgx.BeginFunc(ctx, p.s.pool, func(tx pgx.Tx) error {
		if r.Kind == packagelist.KindRollback {
			// The revision restored never changes, so reading it here is as
			// good as under a lock.
			restored, err := revisions(ctx, tx, `WHERE revision = $1`, r.RolledBackTo)
			if err != nil {
				return err
			}
			if len(restored) == 0 {
				return fmt.Errorf("revision %d: %w", r.RolledBackTo, packagelist.ErrNoRevision)
			}
			if err := packagelist.CheckRestored(w, restored[0]); err != nil {
				return err
			}
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO package_revisions (revision, created_by, kind, reason, based_on, rolled_back_to)
			VALUES ($1, $2, $3, $4, NULLIF($5, 0::bigint), NULLIF($6, 0::bigint))
			RETURNING created_at`,
			r.Number, r.CreatedBy, string(r.Kind), r.Reason, r.BasedOn, r.RolledBackTo).Scan(&r.CreatedAt); err != nil {
			return err
		}
		n := len(r.Entries)
		templates, versions, refs, digests, defaults := make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]bool, n)
		for i, e := range r.Entries {
			templates[i], versions[i], refs[i], digests[i], defaults[i] = e.Template, e.Version, e.Ref, e.Digest, e.Default
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO package_entries (revision, template, version, ref, digest, is_default)
			SELECT $1, * FROM unnest($2::text[], $3::text[], $4::text[], $5::text[], $6::boolean[])`,
			r.Number, templates, versions, refs, digests, defaults); err != nil {
			return err
		}
		details, err := jsonObject(map[string]any{
			"revision": r.Number, "kind": string(r.Kind), "based_on": r.BasedOn,
			"rolled_back_to": r.RolledBackTo, "reason": r.Reason, "entries": n,
		})
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx,
			`INSERT INTO audit_log (at, principal, action, subject, details) VALUES ($1, $2, 'packages.changed', $3, $4)`,
			r.CreatedAt, r.CreatedBy, fmt.Sprintf("revision %d", r.Number), details)
		return err
	})
	if err != nil {
		return packagelist.Revision{}, writeError(err)
	}
	return r, nil
}

// writeError maps the schema's refusals to the store's errors: a number or
// base another revision already holds, or a base that doesn't exist, means
// the list moved on (or never got there) since it was read.
func writeError(err error) error {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	if !ok {
		return err
	}
	// Only the chain's own keys mean the list moved on; any other constraint
	// failing is a bug a retry wouldn't fix, so it is returned as it is.
	switch pgErr.ConstraintName {
	case "package_revisions_pkey", "package_revisions_based_on_key", "package_revisions_based_on_fkey":
		return packagelist.ErrStale
	case "package_revisions_rolled_back_to_fkey":
		return fmt.Errorf("rolled back to: %w", packagelist.ErrNoRevision)
	}
	return err
}

func (p PackageList) LatestNumber(ctx context.Context) (int64, error) {
	var n int64
	err := pgx.BeginFunc(ctx, p.s.pool, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT COALESCE(max(revision), 0) FROM package_revisions`).Scan(&n)
	})
	return n, err
}

func (p PackageList) Latest(ctx context.Context) (packagelist.Revision, error) {
	var out packagelist.Revision
	err := pgx.BeginFunc(ctx, p.s.pool, func(tx pgx.Tx) error {
		revs, err := revisions(ctx, tx, `ORDER BY revision DESC LIMIT 1`)
		if err != nil {
			return err
		}
		if len(revs) == 0 {
			return packagelist.ErrNoRevision
		}
		out = revs[0]
		return nil
	})
	return out, err
}

func (p PackageList) Revision(ctx context.Context, n int64) (packagelist.Revision, error) {
	var out packagelist.Revision
	err := pgx.BeginFunc(ctx, p.s.pool, func(tx pgx.Tx) error {
		revs, err := revisions(ctx, tx, `WHERE revision = $1`, n)
		if err != nil {
			return err
		}
		if len(revs) == 0 {
			return packagelist.ErrNoRevision
		}
		out = revs[0]
		return nil
	})
	return out, err
}

func (p PackageList) History(ctx context.Context, limit int) ([]packagelist.Revision, error) {
	var out []packagelist.Revision
	err := pgx.BeginFunc(ctx, p.s.pool, func(tx pgx.Tx) error {
		var err error
		out, err = revisions(ctx, tx, `ORDER BY revision DESC LIMIT $1`, packagelist.HistoryLimit(limit))
		return err
	})
	return out, err
}

func (p PackageList) Since(ctx context.Context, n int64) ([]packagelist.Revision, error) {
	var out []packagelist.Revision
	err := pgx.BeginFunc(ctx, p.s.pool, func(tx pgx.Tx) error {
		var err error
		out, err = revisions(ctx, tx, `WHERE revision >= $1 ORDER BY revision LIMIT $2`, n, packagelist.MaxSince+1)
		return err
	})
	return out, err
}

// revisions reads the revisions that where (a WHERE, ORDER BY and LIMIT
// clause over package_revisions) selects, in its order, each with its
// entries: two queries whatever the count.
func revisions(ctx context.Context, tx pgx.Tx, where string, args ...any) ([]packagelist.Revision, error) {
	rows, err := tx.Query(ctx, `
		SELECT revision, created_at, created_by, kind, reason, COALESCE(based_on, 0), COALESCE(rolled_back_to, 0)
		FROM package_revisions `+where, args...)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (packagelist.Revision, error) {
		var r packagelist.Revision
		var kind string
		err := row.Scan(&r.Number, &r.CreatedAt, &r.CreatedBy, &kind, &r.Reason, &r.BasedOn, &r.RolledBackTo)
		r.Kind, r.Entries = packagelist.Kind(kind), []packagelist.Entry{}
		return r, err
	})
	if err != nil {
		return nil, err
	}
	if out == nil {
		return []packagelist.Revision{}, nil
	}
	numbers := make([]int64, len(out))
	index := make(map[int64]int, len(out))
	for i, r := range out {
		numbers[i], index[r.Number] = r.Number, i
	}
	rows, err = tx.Query(ctx, `
		SELECT revision, template, version, ref, digest, is_default
		FROM package_entries WHERE revision = ANY($1)
		ORDER BY revision, template, version`, numbers)
	if err != nil {
		return nil, err
	}
	var n int64
	var e packagelist.Entry
	if _, err := pgx.ForEachRow(rows, []any{&n, &e.Template, &e.Version, &e.Ref, &e.Digest, &e.Default}, func() error {
		i := index[n]
		out[i].Entries = append(out[i].Entries, e)
		return nil
	}); err != nil {
		return nil, err
	}
	for i := range out {
		packagelist.Sort(out[i].Entries)
	}
	return out, nil
}
