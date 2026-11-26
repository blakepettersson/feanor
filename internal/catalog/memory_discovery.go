package catalog

import (
	"context"
	"slices"
	"strings"
	"time"
)

// Observe records a page of observed repositories from source, as the
// Postgres store does: each matched to its project or added as a new one,
// and skipped when another project has its name.
func (s *MemoryStore) Observe(_ context.Context, source string, page []Observation, now time.Time) ([]Skipped, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	skipped := []Skipped{}
	for _, o := range page {
		existing := s.match(o)
		current, id := []Claim(nil), NewID()
		if existing != nil {
			current, id = s.claims[existing.ID], existing.ID
		}
		p, claims, err := ObserveProject(existing, current, source, o, id, now)
		if err != nil {
			return nil, err
		}
		if other := s.holder(p.Name, p.ID, now); other != "" {
			skipped = append(skipped, Skipped{ExternalID: o.ExternalID, Name: p.Name, Reason: NameTaken(p.Name, other)})
			// A recorded repository skipped for its new name is still there:
			// confirm what it said before, so it isn't marked gone.
			if existing != nil {
				for i, c := range s.claims[existing.ID] {
					if c.Source == source {
						s.claims[existing.ID][i].ConfirmedAt = now
					}
				}
			}
			continue
		}
		s.projects[p.ID], s.claims[p.ID] = p, claims
	}
	return skipped, nil
}

// match finds o's project: by external ID, or else the project Feanor
// created at o's URL before discovery saw it.
func (s *MemoryStore) match(o Observation) *Project {
	url := ObservedURL(o)
	var byURL *Project
	for _, p := range s.projects {
		if p.ExternalID == o.ExternalID {
			return &p
		}
		if p.ExternalID == "" && p.State != StateClient && SameRepoURL(p.RepoURL, url) {
			byURL = &p
		}
	}
	return byURL
}

// holder is the ID of a live project other than id named name, or "".
func (s *MemoryStore) holder(name, id string, now time.Time) string {
	for _, p := range s.projects {
		if p.ID != id && !p.Expired(now) && strings.EqualFold(p.Name, name) {
			return p.ID
		}
	}
	return ""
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
		if p.Namespace != scan.Namespace || p.State == StateGone || p.State == StateClient || !strings.HasPrefix(p.ExternalID, scan.ExternalIDPrefix) {
			continue
		}
		for _, c := range s.claims[id] {
			if c.Source == scan.Source && c.Attribute == AttrName && c.ConfirmedAt.Before(cutoff) {
				p.State = StateGone
				s.projects[id] = p
				gone++
				break
			}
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
