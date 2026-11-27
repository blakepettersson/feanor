package catalog

import (
	"context"
	"slices"
	"strings"
	"time"
)

// Observe records a page of observed repositories as PlanObserve decides,
// as the Postgres store does. The plan is made before anything is written,
// so a page that fails changes nothing.
func (s *MemoryStore) Observe(_ context.Context, page []Observation, now time.Time) (ObserveResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Drafts expired by the page's time are left out of the plan and deleted
	// once it succeeds, as the Postgres store deletes them in its transaction:
	// one left in place would stay listed beside the project that takes its
	// name while the store's clock is behind the page's.
	found := make([]Project, 0, len(s.projects))
	var expired []string
	for id, p := range s.projects {
		if p.Expired(now) {
			expired = append(expired, id)
			continue
		}
		found = append(found, p)
	}
	// Sorted, so which project a URL matches doesn't depend on map order.
	slices.SortFunc(found, func(a, b Project) int { return strings.Compare(a.ID, b.ID) })
	plan, err := PlanObserve(found, s.claims, page, now, NewID)
	if err != nil {
		return ObserveResult{}, err
	}
	for _, id := range expired {
		delete(s.projects, id)
		delete(s.claims, id)
	}
	for _, c := range plan.Confirm {
		for i, cl := range s.claims[c.ProjectID] {
			if slices.Contains(c.Sources, cl.Source) {
				s.claims[c.ProjectID][i].ConfirmedAt = now
			}
		}
	}
	for _, w := range plan.Writes {
		s.projects[w.Project.ID], s.claims[w.Project.ID] = w.Project, w.Claims
	}
	return plan.Result, nil
}

// CurrentClaims returns, by external ID, the projects' claims of attribute
// from source: what discovery compares a new observation with.
func (s *MemoryStore) CurrentClaims(_ context.Context, externalIDs []string, source, attribute string) (map[string]Claim, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := map[string]Claim{}
	for id, p := range s.projects {
		if p.ExternalID == "" || !slices.Contains(externalIDs, p.ExternalID) {
			continue
		}
		for _, c := range s.claims[id] {
			if c.Source == source && c.Attribute == attribute {
				out[p.ExternalID] = c
			}
		}
	}
	return out, nil
}

// FinishScan records scan and, when it completes the second complete scan
// in a row to miss a project, marks that project gone.
func (s *MemoryStore) FinishScan(_ context.Context, scan Scan) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cutoff, ok := GoneBefore(scan, s.scans)
	// Keep only each namespace's latest complete scan and latest attempt,
	// all that GoneBefore and LastScans read, so a long-running server's
	// history stays bounded.
	key := [2]string{scan.Connector, scan.Namespace}
	if s.attempts[key].Before(scan.StartedAt) {
		s.attempts[key] = scan.StartedAt
	}
	if scan.Complete {
		s.scans = slices.DeleteFunc(s.scans, func(e Scan) bool {
			return e.Connector == scan.Connector && e.Namespace == scan.Namespace && e.StartedAt.Before(scan.StartedAt)
		})
		s.scans = append(s.scans, scan)
	}
	if !ok {
		return 0, nil
	}
	gone := 0
	for id, p := range s.projects {
		if MissedScan(p, s.claims[id], scan, cutoff) {
			p.State = StateGone
			s.projects[id] = p
			gone++
		}
	}
	return gone, nil
}

// LastScans is when connector last scanned namespace, at all and to the end.
func (s *MemoryStore) LastScans(_ context.Context, connector, namespace string) (ScanTimes, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	t := ScanTimes{Attempted: s.attempts[[2]string{connector, namespace}]}
	for _, sc := range s.scans {
		if sc.Connector == connector && sc.Namespace == namespace && sc.StartedAt.After(t.Completed) {
			t.Completed = sc.StartedAt
		}
	}
	return t, nil
}

// TryScanLease takes the scan lease if no scan holds it. One process has
// one MemoryStore, so a mutex is the whole lease.
func (s *MemoryStore) TryScanLease(context.Context) (func(), error) {
	if !s.scanning.TryLock() {
		return nil, nil
	}
	return s.scanning.Unlock, nil
}
