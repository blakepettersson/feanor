package packagelist

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
)

var (
	// ErrStale is returned when a write's BasedOn is no longer the latest
	// revision: someone else wrote first. Read the list again and retry.
	ErrStale = errors.New("the package list changed since it was read; read it again and retry")
	// ErrNoRevision is returned for a revision that doesn't exist, and by
	// Latest before the first write.
	ErrNoRevision = errors.New("no such package list revision")
	// ErrNotRestored is returned for a rollback whose list isn't the one
	// the revision it names held: history would claim a restore that never
	// happened. Build a rollback's list with Rollback.
	ErrNotRestored = errors.New("a rollback must record the list of the revision it restores")
)

// MaxHistory bounds one History read.
const MaxHistory = 100

// MaxSince bounds one Since read: a preview older than this many revisions
// is judged revoked rather than read without end.
const MaxSince = 1000

// Store records revisions. Writes are append-only: a revision, once
// written, never changes.
type Store interface {
	// Write checks w (CheckWrite) and records it as the next revision,
	// refusing it with ErrStale unless w.BasedOn is the latest revision.
	Write(ctx context.Context, w Write) (Revision, error)
	// Latest is the newest revision, or ErrNoRevision before the first.
	Latest(ctx context.Context) (Revision, error)
	// LatestNumber is the newest revision's number, or 0 before the first:
	// what a replica checks to learn whether the list changed.
	LatestNumber(ctx context.Context) (int64, error)
	// Revision is revision n, or ErrNoRevision.
	Revision(ctx context.Context, n int64) (Revision, error)
	// History is up to limit revisions (at most MaxHistory), newest first.
	History(ctx context.Context, limit int) ([]Revision, error)
	// Since is revision n and those after it, oldest first, at most
	// MaxSince+1 of them, so a caller can tell there were more.
	Since(ctx context.Context, n int64) ([]Revision, error)
}

// HistoryLimit is limit within (0, MaxHistory], so a read is bounded
// whatever a caller asks for.
func HistoryLimit(limit int) int {
	if limit <= 0 || limit > MaxHistory {
		return MaxHistory
	}
	return limit
}

// Next is what recording w after latest (0 when there is none) does: the
// revision it becomes, or why it is refused. Both stores apply it, the
// Postgres one through its constraints as well.
func Next(latest int64, w Write) (Revision, error) {
	if err := CheckWrite(w); err != nil {
		return Revision{}, err
	}
	if w.BasedOn != latest {
		return Revision{}, ErrStale
	}
	if w.Kind == KindRollback && w.RolledBackTo > latest {
		return Revision{}, fmt.Errorf("revision %d: %w", w.RolledBackTo, ErrNoRevision)
	}
	es := slices.Clone(w.Entries)
	if es == nil {
		es = []Entry{}
	}
	Sort(es)
	return Revision{
		Number: latest + 1, Kind: w.Kind, CreatedBy: w.CreatedBy, Reason: w.Reason,
		BasedOn: w.BasedOn, RolledBackTo: w.RolledBackTo, Entries: es,
	}, nil
}

// CheckRestored is ErrNotRestored unless w, when a rollback, records exactly
// the list restored (the revision w.RolledBackTo) held. Stores call it with
// the revision they read, in the write's transaction.
func CheckRestored(w Write, restored Revision) error {
	if w.Kind != KindRollback {
		return nil
	}
	es := slices.Clone(w.Entries)
	Sort(es)
	if !slices.Equal(es, Rollback(restored)) {
		return fmt.Errorf("revision %d: %w", restored.Number, ErrNotRestored)
	}
	return nil
}

// MemoryStore is a Store in memory, for tests and the in-memory catalog.
type MemoryStore struct {
	// Now stamps each revision; time.Now when nil.
	Now  func() time.Time
	mu   sync.Mutex
	revs []Revision
}

var _ Store = (*MemoryStore)(nil)

func (m *MemoryStore) Write(_ context.Context, w Write) (Revision, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, err := Next(int64(len(m.revs)), w)
	if err != nil {
		return Revision{}, err
	}
	if w.Kind == KindRollback {
		if err := CheckRestored(w, m.revs[w.RolledBackTo-1]); err != nil {
			return Revision{}, err
		}
	}
	r.CreatedAt = time.Now()
	if m.Now != nil {
		r.CreatedAt = m.Now()
	}
	m.revs = append(m.revs, r)
	return clone(r), nil
}

func (m *MemoryStore) Latest(ctx context.Context) (Revision, error) {
	n, _ := m.LatestNumber(ctx)
	return m.Revision(ctx, n)
}

func (m *MemoryStore) LatestNumber(context.Context) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return int64(len(m.revs)), nil
}

func (m *MemoryStore) Revision(_ context.Context, n int64) (Revision, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if n < 1 || n > int64(len(m.revs)) {
		return Revision{}, ErrNoRevision
	}
	return clone(m.revs[n-1]), nil
}

func (m *MemoryStore) History(_ context.Context, limit int) ([]Revision, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	limit = HistoryLimit(limit)
	out := []Revision{}
	for i := len(m.revs) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, clone(m.revs[i]))
	}
	return out, nil
}

func (m *MemoryStore) Since(_ context.Context, n int64) ([]Revision, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []Revision{}
	for i := max(n, 1); i <= int64(len(m.revs)) && len(out) <= MaxSince; i++ {
		out = append(out, clone(m.revs[i-1]))
	}
	return out, nil
}

// clone copies r's entries, so a caller can't change what was recorded.
func clone(r Revision) Revision {
	r.Entries = slices.Clone(r.Entries)
	if r.Entries == nil {
		r.Entries = []Entry{}
	}
	return r
}
