package catalog

import (
	"context"
	"sort"
	"strings"
	"sync"
)

// MemoryStore is an in-process Store. Data is lost on restart.
type MemoryStore struct {
	mu       sync.RWMutex
	projects map[string]Project
	audit    []AuditEvent
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{projects: map[string]Project{}}
}

func (s *MemoryStore) PutProject(_ context.Context, p Project) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, existing := range s.projects {
		if strings.EqualFold(existing.Name, p.Name) && id != p.ID {
			return ErrConflict
		}
	}
	s.projects[p.ID] = p
	return nil
}

func (s *MemoryStore) GetProject(_ context.Context, id string) (Project, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p, ok := s.projects[id]
	if !ok {
		return Project{}, ErrNotFound
	}
	return p, nil
}

func (s *MemoryStore) ListProjects(_ context.Context, f Filter) ([]Project, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []Project
	for _, p := range s.projects {
		if f.Matches(p) {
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
