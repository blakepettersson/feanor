package postgres

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/blakepettersson/feanor/internal/catalog"
)

// Observe records a page of observed repositories in one transaction, as
// catalog.PlanObserve decides: a fixed number of statements, however long
// the page. Drafts expire by now, the page's time, throughout, as the plan
// reads them.
func (s *Store) Observe(ctx context.Context, page []catalog.Observation, now time.Time) (catalog.ObserveResult, error) {
	var plan catalog.ObservePlan
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// Expired drafts go first, as in PutProject: the plan doesn't count
		// them as holding a name, but the unique name index does, so one
		// left in place would fail the whole page.
		if _, err := tx.Exec(ctx, `DELETE FROM projects WHERE draft_expires_at <= $1`, now); err != nil {
			return err
		}
		var extIDs, urls, names []string
		for _, o := range page {
			extIDs = append(extIDs, o.ExternalID)
			urls = append(urls, strings.ToLower(strings.TrimRight(catalog.ObservedURL(o), "/")))
			names = append(names, strings.ToLower(catalog.ObservedName(o)))
		}
		// The projects these repositories are, and every project holding
		// one of their names (a draft among them may be claimed), locked so
		// a concurrent create or link resolves after this write, not from
		// the same claims. Ordered, so which project a URL matches doesn't
		// depend on the plan the database chose.
		rows, err := tx.Query(ctx, `
			SELECT `+cols+` FROM projects
			WHERE external_id = ANY($1)
			   OR (external_id IS NULL AND state <> $3 AND lower(rtrim(repo_url, '/')) = ANY($2))
			   OR lower(name) = ANY($4)
			ORDER BY id
			FOR UPDATE`, extIDs, urls, catalog.StateClient, names)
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
		if plan, err = catalog.PlanObserve(found, current, page, now, catalog.NewID); err != nil {
			return err
		}

		var confirmIDs, confirmSources []string
		for _, c := range plan.Confirm {
			for _, src := range c.Sources {
				confirmIDs, confirmSources = append(confirmIDs, c.ProjectID), append(confirmSources, src)
			}
		}
		if _, err := tx.Exec(ctx, `
			UPDATE claims c SET confirmed_at = $1
			FROM unnest($2::text[], $3::text[]) AS u(p, s)
			WHERE c.project_id = u.p AND c.source = u.s`, now, confirmIDs, confirmSources); err != nil {
			return err
		}
		if len(plan.Writes) == 0 {
			return nil
		}
		// In the plan's order, so the update that frees a renamed project's
		// name runs before any insert that takes it.
		write := make([]catalog.Project, 0, len(plan.Writes))
		written := map[string]map[string][]catalog.Claim{} // source -> project -> its claims
		for _, w := range plan.Writes {
			write = append(write, w.Project)
			for _, src := range w.Sources {
				if written[src] == nil {
					written[src] = map[string][]catalog.Claim{}
				}
				written[src][w.Project.ID] = w.Claims
			}
		}
		if err := upsertProjects(ctx, tx, write); err != nil {
			return err
		}
		// One delete and insert per source, however many projects.
		for _, src := range slices.Sorted(maps.Keys(written)) {
			if err := replaceClaims(ctx, tx, src, written[src]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return catalog.ObserveResult{}, err
	}
	return plan.Result, nil
}

// CurrentClaims returns, by external ID, the projects' claims of attribute
// from source: what discovery compares a new observation with.
func (s *Store) CurrentClaims(ctx context.Context, externalIDs []string, source, attribute string) (map[string]catalog.Claim, error) {
	out := map[string]catalog.Claim{}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT p.external_id, c.attribute, c.source, c.value, c.confidence, c.observed_at, c.confirmed_at
			FROM claims c JOIN projects p ON p.id = c.project_id
			WHERE p.external_id = ANY($1) AND c.source = $2 AND c.attribute = $3`, externalIDs, source, attribute)
		if err != nil {
			return err
		}
		var ext string
		var c catalog.Claim
		var value []byte
		_, err = pgx.ForEachRow(rows, []any{&ext, &c.Attribute, &c.Source, &value, &c.Confidence, &c.ObservedAt, &c.ConfirmedAt}, func() error {
			c.Value = slices.Clone(value)
			out[ext] = c
			return nil
		})
		return err
	})
	return out, err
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
