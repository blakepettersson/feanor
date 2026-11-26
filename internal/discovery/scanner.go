// Package discovery fills the catalog with the repositories organisations
// already have: connectors list a git host's repositories as observations
// (claims from that host), and the scanner records them through the
// catalog's store on a schedule, one replica at a time.
package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/blakepettersson/feanor/internal/catalog"
)

// Store is what the scanner needs of the catalog. Both catalog stores
// implement it: MemoryStore's lease is a mutex, Postgres' an advisory lock.
type Store interface {
	Observe(ctx context.Context, page []catalog.Observation, now time.Time) (catalog.ObserveResult, error)
	// CurrentClaims returns, by external ID, what source claims of
	// attribute about those repositories now.
	CurrentClaims(ctx context.Context, externalIDs []string, source, attribute string) (map[string]catalog.Claim, error)
	AppendAudit(ctx context.Context, e catalog.AuditEvent) error
	FinishScan(ctx context.Context, scan catalog.Scan) (gone int, err error)
	// LastScans is when connector last scanned namespace, at all and to the end.
	LastScans(ctx context.Context, connector, namespace string) (catalog.ScanTimes, error)
	// TryScanLease returns a release func, or nil if another scan holds it.
	TryScanLease(ctx context.Context) (func(), error)
}

// Connector lists one git host's repositories.
type Connector interface {
	Name() string
	// Source is the claim source its observations carry.
	Source() string
	// ExternalIDPrefix is what its observations' external IDs start with.
	ExternalIDPrefix() string
	Namespaces() []string
	// List calls page with each page of namespace's repositories, in
	// order, and returns what listing cost (GraphQL points for GitHub). An
	// error from page stops it.
	List(ctx context.Context, namespace string, page func([]catalog.Observation) error) (cost int, err error)
	// ReadFiles reads the files of repos, observations List made, at their
	// head commits, by external ID, and what that cost. A repository it
	// couldn't read is left out, and its files are read again next scan.
	ReadFiles(ctx context.Context, namespace string, repos []catalog.Observation) (FilesRead, error)
}

// Result is one connector's scan of one namespace.
type Result struct {
	Connector, Namespace string
	Listed, Skipped      int
	// Read is how many repositories' files were read: those whose head
	// moved since the last scan. Linked is how many drafts were claimed.
	Read, Linked int
	Gone         int
	Cost         int
	Complete     bool
	Err          error
}

// ErrBusy means another replica holds the scan lease.
var ErrBusy = errors.New("another scan is running")

type Scanner struct {
	Store      Store
	Connectors []Connector
	Log        *slog.Logger
	// Now is the scanner's clock; nil means time.Now.
	Now func() time.Time
	// MinGap skips a namespace whose last complete scan, by any replica,
	// started less than this long ago. Every replica runs its own timer and
	// the lease only stops scans overlapping, so without it N replicas scan
	// N times an interval, spending N times the API budget.
	MinGap time.Duration
}

func (s Scanner) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s Scanner) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// finishTimeout bounds recording a scan's end, which happens even when the
// scan was cut short, so the record says it was incomplete.
const finishTimeout = 10 * time.Second

// ScanOnce scans every connector's namespaces, if no other scan is running
// (ErrBusy otherwise), the least recently attempted first: a scan cut short
// by its time limit then reaches the namespaces it missed next time, instead
// of starting over at the first. A namespace that fails is recorded as
// incomplete and the others are still scanned; once ctx ends, those not yet
// reached are left unrecorded, so they keep their place at the front.
func (s Scanner) ScanOnce(ctx context.Context) ([]Result, error) {
	release, err := s.Store.TryScanLease(ctx)
	if err != nil {
		return nil, err
	}
	if release == nil {
		return nil, ErrBusy
	}
	defer release()
	type target struct {
		c    Connector
		ns   string
		last catalog.ScanTimes
	}
	var targets []target
	for _, c := range s.Connectors {
		for _, ns := range c.Namespaces() {
			last, err := s.Store.LastScans(ctx, c.Name(), ns)
			if err != nil {
				return nil, err
			}
			targets = append(targets, target{c, ns, last})
		}
	}
	// Least recently attempted first, so a scan cut short at the interval
	// carries on with the namespaces it didn't reach, and one namespace too
	// big for an interval goes to the back rather than blocking the rest.
	// Stable, so namespaces never scanned keep their configured order.
	slices.SortStableFunc(targets, func(a, b target) int { return a.last.Attempted.Compare(b.last.Attempted) })
	var results []Result
	for i, t := range targets {
		// Scanning past ctx's end would fail at once and record an attempt,
		// sending the namespaces this scan never reached to the back.
		if ctx.Err() != nil {
			s.log().Warn("discovery: scan time limit reached; the rest go first next time", "unreached", len(targets)-i)
			break
		}
		if s.MinGap > 0 && s.now().Sub(t.last.Completed) < s.MinGap {
			s.log().Info("discovery: scanned recently by another replica; skipping", "connector", t.c.Name(), "namespace", t.ns, "last", t.last.Completed)
			continue
		}
		results = append(results, s.scan(ctx, t.c, t.ns))
	}
	return results, nil
}

func (s Scanner) scan(ctx context.Context, c Connector, ns string) Result {
	r := Result{Connector: c.Name(), Namespace: ns}
	started := s.now()
	s.log().Info("discovery: scan started", "connector", r.Connector, "namespace", ns)
	var listCost int
	listCost, r.Err = c.List(ctx, ns, func(page []catalog.Observation) error {
		page, err := s.withFiles(ctx, c, ns, page, &r)
		if err != nil {
			return err
		}
		res, err := s.Store.Observe(ctx, page, s.now())
		if err != nil {
			return err
		}
		r.Listed += len(page)
		r.Skipped += len(res.Skipped)
		r.Linked += len(res.Linked)
		for _, sk := range res.Skipped {
			s.log().Warn("discovery: repository skipped", "connector", r.Connector, "namespace", ns, "repository", sk.Name, "reason", sk.Reason)
		}
		for _, p := range res.Linked {
			s.linked(ctx, p)
		}
		return nil
	})
	r.Cost += listCost // after List: its page callback adds the files' cost
	r.Complete = r.Err == nil
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finishTimeout)
	defer cancel()
	gone, err := s.Store.FinishScan(fctx, catalog.Scan{
		Connector: r.Connector, Namespace: ns, Source: c.Source(), ExternalIDPrefix: c.ExternalIDPrefix(),
		StartedAt: started, FinishedAt: s.now(), Complete: r.Complete,
	})
	r.Gone = gone
	r.Err = errors.Join(r.Err, err)
	attrs := []any{"connector", r.Connector, "namespace", ns, "listed", r.Listed, "read", r.Read, "skipped", r.Skipped, "linked", r.Linked, "gone", r.Gone, "cost", r.Cost, "complete", r.Complete}
	if r.Err != nil {
		s.log().Error("discovery: scan ended early; nothing is marked gone on its strength", append(attrs, "err", r.Err)...)
	} else {
		s.log().Info("discovery: scan finished", attrs...)
	}
	return r
}

// Run scans now and then every interval until ctx ends; interval 0 scans
// once. Each scan stops after an interval rather than overlap the next:
// the namespace it was in is incomplete, and those it didn't reach go
// first next time. A namespace another replica scanned within most
// of an interval is left to it.
func (s Scanner) Run(ctx context.Context, interval time.Duration) {
	s.MinGap = interval * 9 / 10 // a little under, so timer drift never skips a whole interval
	for {
		limit := interval
		if limit == 0 {
			limit = OnceLimit
		}
		sctx, cancel := context.WithTimeout(ctx, limit)
		_, err := s.ScanOnce(sctx)
		cancel()
		switch {
		case errors.Is(err, ErrBusy):
			s.log().Info("discovery: another replica is scanning; skipping this interval")
		case err != nil && ctx.Err() == nil:
			s.log().Error("discovery: scan didn't start", "err", err)
		}
		if interval == 0 {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

// OnceLimit bounds a scan that has no interval to stay within (interval 0,
// or feanor discover).
const OnceLimit = 30 * time.Minute

// withFiles adds file claims to page for the repositories whose head moved
// since the last scan; the rest keep the file claims they have. A failed
// read is logged and costs nothing but freshness: those repositories'
// heads aren't recorded, so the next scan reads them again.
func (s Scanner) withFiles(ctx context.Context, c Connector, ns string, page []catalog.Observation, r *Result) ([]catalog.Observation, error) {
	ids := make([]string, 0, len(page))
	for _, o := range page {
		ids = append(ids, o.ExternalID)
	}
	known, err := s.Store.CurrentClaims(ctx, ids, c.Source(), catalog.AttrHead)
	if err != nil {
		return nil, err
	}
	changed := changedHeads(page, known)
	if len(changed) == 0 {
		return page, nil
	}
	read, err := c.ReadFiles(ctx, ns, changed)
	r.Cost += read.Cost
	files := read.Files
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		s.log().Warn("discovery: reading files failed in part; repositories not read are tried again next scan", "connector", c.Name(), "namespace", ns, "repositories", len(changed), "read", len(files), "err", err)
	}
	r.Read += len(files)
	for id, f := range files {
		for _, p := range f.Problems {
			s.log().Warn("discovery: file left out", "connector", c.Name(), "namespace", ns, "repository", id, "problem", p)
		}
	}
	return mergeFiles(page, changed, files), nil
}

// changedHeads is the repositories in page whose head differs from the one
// recorded (known, by external ID): new ones, and ones pushed to since.
func changedHeads(page []catalog.Observation, known map[string]catalog.Claim) []catalog.Observation {
	var out []catalog.Observation
	for _, o := range page {
		head := observedHead(o)
		if head == "" {
			continue // an empty repository: no files to read
		}
		var was string
		if k, ok := known[o.ExternalID]; ok && json.Unmarshal(k.Value, &was) == nil && was == head {
			continue
		}
		out = append(out, o)
	}
	return out
}

// mergeFiles adds each changed repository's file claims to its observation,
// and drops the head of a changed one whose files weren't read, so it
// counts as changed again next scan.
func mergeFiles(page, changed []catalog.Observation, files map[string]Files) []catalog.Observation {
	isChanged := map[string]bool{}
	for _, o := range changed {
		isChanged[o.ExternalID] = true
	}
	out := make([]catalog.Observation, 0, len(page))
	for _, o := range page {
		o.Sources, o.Claims = slices.Clone(o.Sources), slices.Clone(o.Claims)
		if f, ok := files[o.ExternalID]; ok {
			o.Sources = append(o.Sources, f.Sources...)
			o.Claims = append(o.Claims, f.Claims...)
		} else if isChanged[o.ExternalID] {
			o.Claims = slices.DeleteFunc(o.Claims, func(c catalog.Claim) bool { return c.Attribute == catalog.AttrHead })
		}
		out = append(out, o)
	}
	return out
}

// linked records a draft discovery claimed, as link_repo does for one a
// caller claims.
func (s Scanner) linked(ctx context.Context, p catalog.Project) {
	s.log().Info("discovery: draft claimed by its pushed repository", "project", p.ID, "name", p.Name, "repo_url", p.RepoURL)
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finishTimeout)
	defer cancel()
	err := s.Store.AppendAudit(actx, catalog.AuditEvent{
		At: s.now(), Principal: "discovery", Action: "project.linked", Subject: p.ID,
		Details: map[string]any{"name": p.Name, "repo_url": p.RepoURL, "verified": true, "by": "discovery"},
	})
	if err != nil {
		s.log().Error("audit", "action", "project.linked", "err", err)
	}
}
