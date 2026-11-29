// Package preview stores previews: what preview_project rendered, kept so
// create_project can name it by an opaque ID and any replica can create it.
//
// A preview is written once by the replica that made it and never changed,
// except that a download link keeps it for the link's lifetime (Keep): so a
// caller can only name a preview that exists, never alter what it says. It
// records the exact build (repository and manifest digest), so a replica
// that hasn't loaded that build can fetch it.
//
// This file is the pure core: IDs, how long a preview lasts, and the bound.
// Stores (MemoryStore here, the Postgres one in catalog/postgres) apply it.
package preview

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// IDPrefix starts every stored preview's ID. The number is the preview
	// ID format's version: pv1_ and pv2_ IDs encoded the preview itself.
	IDPrefix = "pv3_"
	// idBytes of randomness make an ID unguessable.
	idBytes = 16
	// Lifetime is how long a preview stays creatable. A download link made
	// from it keeps it longer, for the link's lifetime.
	Lifetime = time.Hour
	// sweepSlack keeps a preview stored a little past Lifetime, so a create
	// that began within Lifetime can still keep it for its download link
	// once the link is made, rather than finding it swept.
	sweepSlack = 10 * time.Minute
	// DefaultMax bounds the previews made within the last Lifetime. Callers
	// aren't authenticated yet, so one could otherwise fill the store; at
	// the bound new previews are refused, never others dropped.
	DefaultMax = 10000
)

var (
	// ErrNotFound is returned for an ID no stored preview has, including one
	// swept since.
	ErrNotFound = errors.New("no such preview")
	// ErrExpired is returned when creating from a preview older than
	// Lifetime.
	ErrExpired = errors.New("the preview has expired")
	// ErrTooMany is returned at the bound (DefaultMax, or a store's own).
	ErrTooMany = errors.New("too many previews made recently; try again in a few minutes")
)

// Record is one stored preview.
type Record struct {
	ID       string
	Template string
	Version  string
	// Repository and ManifestDigest are the exact package the preview
	// rendered; empty for a directory source, which has none.
	Repository     string
	ManifestDigest string
	// ContentDigest is the rendered files' digest (templates.Template's
	// Digest), which create checks after rendering again.
	ContentDigest string
	Inputs        map[string]any
	Provider      string
	Directory     string
	// Revision is the package list revision the replica served when it made
	// the preview; 0 when the list isn't in a database.
	Revision  int64
	CreatedAt time.Time
	// SweepAfter is when the preview may be deleted: a little more than
	// Lifetime after it was made, raised to a download link's expiry by Keep.
	SweepAfter time.Time
}

// Store keeps previews.
type Store interface {
	// PutPreview records r, first deleting previews whose SweepAfter has
	// passed at now. It refuses with ErrTooMany when limit previews were
	// already made within Lifetime of now.
	PutPreview(ctx context.Context, r Record, now time.Time, limit int) error
	// GetPreview is the preview id names, or ErrNotFound, including once its
	// SweepAfter has passed at now.
	GetPreview(ctx context.Context, id string, now time.Time) (Record, error)
	// KeepPreview raises id's SweepAfter to until, if that is later: a
	// download link made from it re-renders it until then. A preview swept
	// at now is ErrNotFound, never brought back.
	KeepPreview(ctx context.Context, id string, until, now time.Time) error
}

// NewID is a fresh, unguessable preview ID.
func NewID() string {
	b := make([]byte, idBytes)
	_, _ = rand.Read(b) // never fails (crypto/rand)
	return IDPrefix + hex.EncodeToString(b)
}

// ValidID reports whether id is spelt as NewID spells one, so a lookup never
// reaches a store with anything else a caller sent.
func ValidID(id string) bool {
	h, ok := strings.CutPrefix(id, IDPrefix)
	if !ok || len(h) != 2*idBytes {
		return false
	}
	_, err := hex.DecodeString(h)
	return err == nil && strings.ToLower(h) == h
}

// New is a record made at now, creatable for Lifetime.
func New(r Record, now time.Time) Record {
	r.CreatedAt, r.SweepAfter = now, now.Add(Lifetime+sweepSlack)
	return r
}

// Creatable is whether create_project may use r at now: within Lifetime of
// when it was made. A download link's re-render doesn't ask: the link's own
// expiry bounds it, and Keep kept the preview for it.
func Creatable(r Record, now time.Time) error {
	if now.Sub(r.CreatedAt) > Lifetime {
		return fmt.Errorf("%w (previews last %s)", ErrExpired, Lifetime)
	}
	return nil
}

// Swept is whether r may be deleted at now.
func Swept(r Record, now time.Time) bool { return !now.Before(r.SweepAfter) }

// Recent is whether r counts toward the bound at now: only previews still
// creatable do, so one kept for a link doesn't block new ones.
func Recent(r Record, now time.Time) bool { return now.Sub(r.CreatedAt) < Lifetime }

// Kept is r with SweepAfter raised to until, if that is later.
func Kept(r Record, until time.Time) Record {
	if until.After(r.SweepAfter) {
		r.SweepAfter = until
	}
	return r
}
