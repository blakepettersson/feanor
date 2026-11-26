package postgres

import (
	"context"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/blakepettersson/feanor/internal/catalog"
)

// Observe records a page of observed repositories from source in one
// transaction: each matched to its project (catalog.ObserveProject) or
// added, and skipped when another live project has its name. A fixed number
// of statements, however long the page.
func (s *Store) Observe(ctx context.Context, source string, page []catalog.Observation, now time.Time) ([]catalog.Skipped, error) {
	skipped := []catalog.Skipped{}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// Expired drafts go first, as in PutProject: the holders query below
		// doesn't see them, but the unique name index does, so one left in
		// place would fail the whole page.
		if _, err := tx.Exec(ctx, `DELETE FROM projects WHERE draft_expires_at <= now()`); err != nil {
			return err
		}
		var extIDs, urls, names []string
		for _, o := range page {
			extIDs = append(extIDs, o.ExternalID)
			urls = append(urls, strings.ToLower(strings.TrimRight(catalog.ObservedURL(o), "/")))
			names = append(names, strings.ToLower(catalog.ObservedName(o)))
		}
		// The projects these repositories are, locked so a concurrent
		// create or link resolves after this write, not from the same claims.
		rows, err := tx.Query(ctx, `
			SELECT `+cols+` FROM projects
			WHERE external_id = ANY($1)
			   OR (external_id IS NULL AND state <> $3 AND lower(rtrim(repo_url, '/')) = ANY($2))
			FOR UPDATE`, extIDs, urls, catalog.StateClient)
		if err != nil {
			return err
		}
		found, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (catalog.Project, error) { return scan(r) })
		if err != nil {
			return err
		}
		ids := make([]string, 0, len(found))
		for _, p := range found {
			ids = append(ids, p.ID)
		}
		current, err := claims(ctx, tx, ids, true)
		if err != nil {
			return err
		}
		// Who holds each name now, to skip a repository whose name another
		// project has instead of failing the page on the unique index.
		holders := map[string]string{}
		rows, err = tx.Query(ctx, `SELECT lower(name), id FROM projects WHERE lower(name) = ANY($1) AND `+visible, names)
		if err != nil {
			return err
		}
		var name, id string
		if _, err := pgx.ForEachRow(rows, []any{&name, &id}, func() error { holders[name] = id; return nil }); err != nil {
			return err
		}

		var write []catalog.Project
		var stillThere []string
		written := map[string][]catalog.Claim{}
		for _, o := range page {
			existing := match(found, o)
			id := catalog.NewID()
			if existing != nil {
				id = existing.ID
			}
			p, cs, err := catalog.ObserveProject(existing, current[id], source, o, id, now)
			if err != nil {
				return err
			}
			if h, ok := holders[strings.ToLower(p.Name)]; ok && h != p.ID {
				skipped = append(skipped, catalog.Skipped{ExternalID: o.ExternalID, Name: p.Name, Reason: catalog.NameTaken(p.Name, h)})
				if existing != nil {
					stillThere = append(stillThere, existing.ID)
				}
				continue
			}
			// A rename frees the old name, as MemoryStore's in-place write
			// does; the batch writes in this order, so the update that frees
			// it runs before any insert that takes it.
			if existing != nil && holders[strings.ToLower(existing.Name)] == existing.ID {
				delete(holders, strings.ToLower(existing.Name))
			}
			holders[strings.ToLower(p.Name)] = p.ID
			write = append(write, p)
			written[p.ID] = cs
		}
		// A recorded repository skipped for its new name is still there:
		// confirm what it said before, so it isn't marked gone.
		if _, err := tx.Exec(ctx, `UPDATE claims SET confirmed_at = $1 WHERE project_id = ANY($2) AND source = $3`, now, stillThere, source); err != nil {
			return err
		}
		if len(write) == 0 {
			return nil
		}
		if err := upsertProjects(ctx, tx, write); err != nil {
			return err
		}
		return replaceClaims(ctx, tx, source, written)
	})
	if err != nil {
		return nil, err
	}
	return skipped, nil
}

// match is MemoryStore.match over the projects a page's query found.
func match(found []catalog.Project, o catalog.Observation) *catalog.Project {
	var byURL *catalog.Project
	for i, p := range found {
		if p.ExternalID == o.ExternalID {
			return &found[i]
		}
		if p.ExternalID == "" && p.State != catalog.StateClient && catalog.SameRepoURL(p.RepoURL, catalog.ObservedURL(o)) {
			byURL = &found[i]
		}
	}
	return byURL
}

// scanHistory is how long finished scans are kept: GoneBefore needs only the
// previous complete one, and the rest are for an operator looking back.
const scanHistory = 30 * 24 * time.Hour

// FinishScan records scan and marks gone the projects in its namespace
// missing from it and from the complete scan before it (catalog.GoneBefore).
func (s *Store) FinishScan(ctx context.Context, scan catalog.Scan) (int, error) {
	var gone int
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT started_at FROM discovery_scans
			WHERE connector = $1 AND namespace = $2 AND complete AND started_at < $3
			ORDER BY started_at DESC LIMIT 1`, scan.Connector, scan.Namespace, scan.StartedAt)
		if err != nil {
			return err
		}
		earlier, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (catalog.Scan, error) {
			e := catalog.Scan{Connector: scan.Connector, Namespace: scan.Namespace, Complete: true}
			return e, r.Scan(&e.StartedAt)
		})
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO discovery_scans (connector, namespace, started_at, finished_at, complete) VALUES ($1,$2,$3,$4,$5)`,
			scan.Connector, scan.Namespace, scan.StartedAt, scan.FinishedAt, scan.Complete); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM discovery_scans WHERE finished_at < $1`, scan.FinishedAt.Add(-scanHistory)); err != nil {
			return err
		}
		cutoff, ok := catalog.GoneBefore(scan, earlier)
		if !ok {
			return nil
		}
		tag, err := tx.Exec(ctx, `
			UPDATE projects SET state = $1
			WHERE namespace = $2 AND state NOT IN ($1, $3) AND starts_with(external_id, $7)
			  AND id IN (SELECT project_id FROM claims WHERE source = $4 AND attribute = $5 AND confirmed_at < $6)`,
			catalog.StateGone, scan.Namespace, catalog.StateClient, scan.Source, catalog.AttrName, cutoff, scan.ExternalIDPrefix)
		gone = int(tag.RowsAffected())
		return err
	})
	return gone, err
}

// LastScans is when connector last scanned namespace, at all and to the end.
func (s *Store) LastScans(ctx context.Context, connector, namespace string) (catalog.ScanTimes, error) {
	var attempted, completed *time.Time
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT max(started_at), max(started_at) FILTER (WHERE complete)
			FROM discovery_scans WHERE connector = $1 AND namespace = $2`,
			connector, namespace).Scan(&attempted, &completed)
	})
	var t catalog.ScanTimes
	if attempted != nil {
		t.Attempted = *attempted
	}
	if completed != nil {
		t.Completed = *completed
	}
	return t, err
}

// scanLockKey is the Postgres advisory lock the scanning replica holds. Any
// constant other than goose's migration lock (lock.DefaultLockID).
const scanLockKey int64 = 0x6665616e6f7231 // "feanor1"

// unlockTimeout bounds releasing the scan lease; past it the connection is
// closed, which frees the lock anyway.
const unlockTimeout = 5 * time.Second

// TryScanLease takes the scan lease if no replica holds it. It is a
// session-level advisory lock, so it can't live in a transaction like the
// other queries: it holds a connection of its own for the whole scan, and a
// replica that dies releases it with its connection.
func (s *Store) TryScanLease(ctx context.Context) (func(), error) {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	var ok bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, scanLockKey).Scan(&ok); err != nil || !ok {
		conn.Release()
		return nil, err
	}
	return func() {
		// Unlock first: the lock is free when it returns, whereas a closed
		// connection frees it only once the server notices. If the unlock
		// fails, closing the session still frees it, and keeps a connection
		// holding it out of the pool.
		ctx, cancel := context.WithTimeout(context.Background(), unlockTimeout)
		defer cancel()
		var unlocked bool
		if err := conn.QueryRow(ctx, `SELECT pg_advisory_unlock($1)`, scanLockKey).Scan(&unlocked); err != nil || !unlocked {
			_ = conn.Conn().Close(ctx)
		}
		conn.Release()
	}, nil
}
