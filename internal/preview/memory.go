package preview

import (
	"context"
	"maps"
	"sync"
	"time"
)

// MemoryStore is a Store in memory: one process's previews, lost on restart
// (which means previewing again). It goes with the in-memory catalog.
type MemoryStore struct {
	mu   sync.Mutex
	recs map[string]Record
}

var _ Store = (*MemoryStore)(nil)

// NewMemoryStore returns an empty store.
func NewMemoryStore() *MemoryStore { return &MemoryStore{recs: map[string]Record{}} }

func (m *MemoryStore) PutPreview(_ context.Context, r Record, now time.Time, limit int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	recent := 0
	for id, x := range m.recs {
		switch {
		case Swept(x, now):
			delete(m.recs, id)
		case Recent(x, now):
			recent++
		}
	}
	if recent >= limit {
		return ErrTooMany
	}
	r.Inputs = maps.Clone(r.Inputs)
	m.recs[r.ID] = r
	return nil
}

func (m *MemoryStore) GetPreview(_ context.Context, id string, now time.Time) (Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.recs[id]
	if !ok || Swept(r, now) {
		return Record{}, ErrNotFound
	}
	r.Inputs = maps.Clone(r.Inputs)
	return r, nil
}

func (m *MemoryStore) KeepPreview(_ context.Context, id string, until, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.recs[id]
	if !ok || Swept(r, now) {
		return ErrNotFound
	}
	m.recs[id] = Kept(r, until)
	return nil
}
