// Package delivery hands a project to the caller to unpack on their own
// machine, for a Feanor that runs centrally. The client provider records a
// single-use download instead of creating a repository, and Handler serves
// it: the archive is rendered again from the preview (internal/bundle makes
// that reproducible), so nothing but the record is stored.
package delivery

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"sync"
	"time"
)

// ErrNotFound is returned for a handle no delivery has.
var ErrNotFound = errors.New("no such delivery")

// Delivery is one download link. The handle itself is never stored, only
// its hash, so reading the store doesn't give anyone a live link.
type Delivery struct {
	HandleHash string
	// PreviewID is what the archive is rendered again from.
	PreviewID string
	// Name is the project's name, for the audit log.
	Name string
	// CreatedBy is who asked for the link; the draft it registers says so.
	CreatedBy string
	// Digest is "sha256:<hex>" of the archive, as shown at preview.
	Digest    string
	CreatedAt time.Time
	ExpiresAt time.Time
	// UsedAt is when the archive was fully sent; zero until then, so a
	// download that drops halfway can be retried.
	UsedAt time.Time
}

// Store keeps deliveries. Implementations: MemoryStore, and postgres.Store
// so that every replica sees every link.
type Store interface {
	// PutDelivery stores d and drops expired deliveries. Two creates of
	// one preview get a link each: a preview ID holds no caller, so two
	// people previewing the same project share it, and one must not cancel
	// the other's link.
	PutDelivery(ctx context.Context, d Delivery) error
	// GetDelivery returns ErrNotFound for an unknown handle hash.
	GetDelivery(ctx context.Context, handleHash string) (Delivery, error)
	// MarkUsed records a completed download; a link already used keeps its
	// first time.
	MarkUsed(ctx context.Context, handleHash string, at time.Time) error
	// CountUnexpired counts the deliveries not expired at now, used or
	// not: they are what the store holds, so this is what a cap bounds.
	CountUnexpired(ctx context.Context, now time.Time) (int, error)
}

// handleBytes is the entropy of a handle: 256 bits, so links can't be
// guessed.
const handleBytes = 32

// handleLen is the length of an encoded handle.
var handleLen = base64.RawURLEncoding.EncodedLen(handleBytes)

func newHandle() string {
	b := make([]byte, handleBytes)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand doesn't fail on supported platforms
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// HashHandle is the key a delivery is stored under.
func HashHandle(handle string) string {
	sum := sha256.Sum256([]byte(handle))
	return hex.EncodeToString(sum[:])
}

// MemoryStore keeps deliveries in memory, for one replica (local runs and
// tests).
type MemoryStore struct {
	mu sync.Mutex
	m  map[string]Delivery
}

func NewMemoryStore() *MemoryStore { return &MemoryStore{m: map[string]Delivery{}} }

func (s *MemoryStore) PutDelivery(_ context.Context, d Delivery) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for h, o := range s.m {
		if !o.ExpiresAt.After(d.CreatedAt) {
			delete(s.m, h)
		}
	}
	s.m[d.HandleHash] = d
	return nil
}

func (s *MemoryStore) GetDelivery(_ context.Context, handleHash string) (Delivery, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.m[handleHash]
	if !ok {
		return Delivery{}, ErrNotFound
	}
	return d, nil
}

func (s *MemoryStore) MarkUsed(_ context.Context, handleHash string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.m[handleHash]
	if !ok {
		return ErrNotFound
	}
	if d.UsedAt.IsZero() {
		d.UsedAt = at
		s.m[handleHash] = d
	}
	return nil
}

func (s *MemoryStore) CountUnexpired(_ context.Context, now time.Time) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, d := range s.m {
		if now.Before(d.ExpiresAt) {
			n++
		}
	}
	return n, nil
}
