// Package storetest is the behaviour every preview.Store must have, as one
// suite: MemoryStore runs it in unit tests and the Postgres store in e2e.
package storetest

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blakepettersson/feanor/internal/preview"
)

// T0 is the suite's clock, at a whole microsecond so it survives Postgres.
var T0 = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

// Record is a preview made at at, with every field set.
func Record(at time.Time) preview.Record {
	return preview.New(preview.Record{
		ID: preview.NewID(), Template: "go-service", Version: "1.2.0",
		Repository: "ghcr.io/acme/templates/go-service", ManifestDigest: "sha256:aa",
		ContentDigest: "sha256:cc",
		Inputs:        map[string]any{"name": "orders", "port": float64(8080), "tags": []any{"a", "b"}},
		Provider:      "github", Directory: "/code", Revision: 7,
	}, at)
}

// Run checks newStore's stores, each test on a fresh, empty one.
func Run(t *testing.T, newStore func(t *testing.T) preview.Store) {
	t.Helper()
	ctx := context.Background()

	t.Run("round trip", func(t *testing.T) {
		s := newStore(t)
		r := Record(T0)
		require.NoError(t, s.PutPreview(ctx, r, T0, 10))
		got, err := s.GetPreview(ctx, r.ID, T0.Add(time.Minute))
		require.NoError(t, err)
		assert.WithinDuration(t, r.CreatedAt, got.CreatedAt, 0, "CreatedAt read back")
		assert.WithinDuration(t, r.SweepAfter, got.SweepAfter, 0, "SweepAfter read back")
		got.CreatedAt, got.SweepAfter = r.CreatedAt, r.SweepAfter
		assert.Equal(t, r, got, "read back")
		// What a caller does with what it read doesn't reach the store.
		got.Inputs["name"] = "changed"
		again, _ := s.GetPreview(ctx, r.ID, T0)
		assert.Equal(t, "orders", again.Inputs["name"], "a returned preview shares its inputs with the store")
	})

	t.Run("unknown and swept", func(t *testing.T) {
		s := newStore(t)
		_, err := s.GetPreview(ctx, preview.NewID(), T0)
		require.ErrorIs(t, err, preview.ErrNotFound, "unknown")
		r := Record(T0)
		require.NoError(t, s.PutPreview(ctx, r, T0, 10))
		_, err = s.GetPreview(ctx, r.ID, r.SweepAfter.Add(-time.Second))
		require.NoError(t, err, "before SweepAfter")
		_, err = s.GetPreview(ctx, r.ID, r.SweepAfter)
		require.ErrorIs(t, err, preview.ErrNotFound, "at SweepAfter")
	})

	t.Run("keep", func(t *testing.T) {
		s := newStore(t)
		r := Record(T0)
		require.NoError(t, s.PutPreview(ctx, r, T0, 10))
		link := T0.Add(3 * time.Hour)
		require.NoError(t, s.KeepPreview(ctx, r.ID, link, T0))
		// An earlier time never shortens it.
		require.NoError(t, s.KeepPreview(ctx, r.ID, T0.Add(2*time.Hour), T0))
		got, err := s.GetPreview(ctx, r.ID, link.Add(-time.Second))
		require.NoError(t, err, "kept preview")
		assert.WithinDuration(t, link, got.SweepAfter, 0, "kept preview's SweepAfter")
		require.ErrorIs(t, s.KeepPreview(ctx, preview.NewID(), link, T0), preview.ErrNotFound, "keep unknown")
		// A preview past its SweepAfter is gone, even before an insert
		// deletes it: keeping it doesn't bring it back.
		late := Record(T0)
		require.NoError(t, s.PutPreview(ctx, late, T0, 10))
		require.ErrorIs(t, s.KeepPreview(ctx, late.ID, link, late.SweepAfter), preview.ErrNotFound, "keep a swept preview")
		_, err = s.GetPreview(ctx, late.ID, late.SweepAfter.Add(time.Second))
		require.ErrorIs(t, err, preview.ErrNotFound, "a swept preview came back")
	})

	t.Run("bound counts only recent previews", func(t *testing.T) {
		s := newStore(t)
		kept := Record(T0)
		require.NoError(t, s.PutPreview(ctx, kept, T0, 2))
		require.NoError(t, s.KeepPreview(ctx, kept.ID, T0.Add(5*time.Hour), T0))
		later := T0.Add(preview.Lifetime + time.Minute) // kept is no longer recent
		for i := range 2 {
			require.NoError(t, s.PutPreview(ctx, Record(later), later, 2), "recent preview %d", i)
		}
		require.ErrorIs(t, s.PutPreview(ctx, Record(later), later, 2), preview.ErrTooMany, "third recent preview")
		_, err := s.GetPreview(ctx, kept.ID, later)
		require.NoError(t, err, "the bound dropped a kept preview")
	})

	t.Run("insert sweeps", func(t *testing.T) {
		s := newStore(t)
		old := Record(T0)
		require.NoError(t, s.PutPreview(ctx, old, T0, 1))
		// Past old's SweepAfter: old is deleted, so it doesn't fill the bound.
		later := old.SweepAfter.Add(time.Second)
		require.NoError(t, s.PutPreview(ctx, Record(later), later, 1), "after sweep")
		_, err := s.GetPreview(ctx, old.ID, T0)
		require.ErrorIs(t, err, preview.ErrNotFound, "swept preview still readable")
	})
}
