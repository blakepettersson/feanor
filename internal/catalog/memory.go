package catalog

import (
	"bytes"
	"context"
	"sort"
	"strings"
	"sync"
	"time"
)

// MemoryStore is an in-process Store. Data is lost on restart.
type MemoryStore struct {
	// Now is the clock drafts expire by; nil means time.Now.
	Now      func() time.Time
	mu       sync.RWMutex
	projects map[string]Project
	claims   map[string][]Claim // by project ID
	audit    []AuditEvent
	scans    []Scan                  // the latest complete scan of each namespace
	attempts map[[2]string]time.Time // the latest scan of each (connector, namespace)
	// scanning is held by whoever has the scan lease.
	scanning sync.Mutex
}

func (s *MemoryStore) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{projects: map[string]Project{}, claims: map[string][]Claim{}, attempts: map[[2]string]time.Time{}}
}

func (s *MemoryStore) PutProject(_ context.Context, p Project) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for id, existing := range s.projects {
		if existing.Expired(now) && id != p.ID {
			delete(s.projects, id)
			delete(s.claims, id)
		}
	}
	var extra []Claim
	absorbedID := "" // removed only once p is written, so a failed put keeps it
	for id, holder := range s.projects {
		if id == p.ID || !strings.EqualFold(holder.Name, p.Name) {
			continue
		}
		if absorbed, theirs, ok := Absorb(p, holder, s.claims[id]); ok {
			p, extra, absorbedID = absorbed, theirs, id
		}
	}
	claims, p, err := PutProjectClaims(s.claims[p.ID], p, now)
	if err != nil {
		return err
	}
	claims, p = AddClaims(p, claims, extra)
	for id, existing := range s.projects {
		if strings.EqualFold(existing.Name, p.Name) && id != p.ID && id != absorbedID {
			return ErrConflict
		}
	}
	if absorbedID != "" {
		delete(s.projects, absorbedID)
		delete(s.claims, absorbedID)
	}
	s.projects[p.ID], s.claims[p.ID] = p, claims
	return nil
}

func (s *MemoryStore) GetProject(_ context.Context, id string) (Project, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p, ok := s.projects[id]
	if !ok || p.Expired(s.now()) {
		return Project{}, ErrNotFound
	}
	return p, nil
}

func (s *MemoryStore) Claims(_ context.Context, projectID string) ([]Claim, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if p, ok := s.projects[projectID]; !ok || p.Expired(s.now()) {
		return []Claim{}, nil
	}
	// Values are byte slices: copy them too, so a caller can't edit the store.
	out := make([]Claim, 0, len(s.claims[projectID]))
	for _, c := range s.claims[projectID] {
		c.Value = bytes.Clone(c.Value)
		out = append(out, c)
	}
	return out, nil
}

func (s *MemoryStore) ListProjects(_ context.Context, f Filter) ([]Project, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []Project
	now := s.now()
	for _, p := range s.projects {
		if f.Matches(p) && !p.Expired(now) {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].Name < out[j].Name
	})
	if n := f.EffectiveLimit(); len(out) > n {
		out = out[:n]
	}
	return out, nil
}

func (s *MemoryStore) AppendAudit(_ context.Context, e AuditEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.audit = append(s.audit, e)
	return nil
}

// Audit returns a copy of the audit log (for tests).
func (s *MemoryStore) Audit() []AuditEvent {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]AuditEvent(nil), s.audit...)
}
