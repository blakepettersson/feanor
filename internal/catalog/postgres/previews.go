package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/blakepettersson/feanor/internal/preview"
)

var _ preview.Store = (*Store)(nil)

// PutPreview deletes swept previews, checks the bound and stores r, in one
// transaction (migration 10). Two replicas inserting at once may both pass
// the count, so the bound can be exceeded by a few: it guards against a
// flood, not an exact number.
func (s *Store) PutPreview(ctx context.Context, r preview.Record, now time.Time, limit int) error {
	inputs, err := json.Marshal(r.Inputs)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM previews WHERE sweep_after <= $1`, pgTime(now)); err != nil {
			return err
		}
		var recent int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM previews WHERE created_at > $1`, pgTime(now.Add(-preview.Lifetime))).Scan(&recent); err != nil {
			return err
		}
		if recent >= limit {
			return preview.ErrTooMany
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO previews (id, template, version, repository, manifest_digest, content_digest, inputs, provider, directory, revision, created_at, sweep_after)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, NULLIF($10, 0::bigint), $11, $12)`,
			r.ID, r.Template, r.Version, r.Repository, r.ManifestDigest, r.ContentDigest, inputs,
			r.Provider, r.Directory, r.Revision, pgTime(r.CreatedAt), pgTime(r.SweepAfter))
		return err
	})
}

func (s *Store) GetPreview(ctx context.Context, id string, now time.Time) (preview.Record, error) {
	var r preview.Record
	var inputs []byte
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
		SELECT id, template, version, repository, manifest_digest, content_digest, inputs, provider, directory, COALESCE(revision, 0), created_at, sweep_after
		FROM previews WHERE id = $1 AND sweep_after > $2`, id, pgTime(now)).Scan(
			&r.ID, &r.Template, &r.Version, &r.Repository, &r.ManifestDigest, &r.ContentDigest, &inputs,
			&r.Provider, &r.Directory, &r.Revision, &r.CreatedAt, &r.SweepAfter)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return preview.Record{}, preview.ErrNotFound
	}
	if err != nil {
		return preview.Record{}, err
	}
	r.CreatedAt, r.SweepAfter = r.CreatedAt.UTC(), r.SweepAfter.UTC()
	if err := json.Unmarshal(inputs, &r.Inputs); err != nil {
		return preview.Record{}, err
	}
	return r, nil
}

func (s *Store) KeepPreview(ctx context.Context, id string, until, now time.Time) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE previews SET sweep_after = greatest(sweep_after, $2) WHERE id = $1 AND sweep_after > $3`, id, pgTime(until), pgTime(now))
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return preview.ErrNotFound
		}
		return nil
	})
}
