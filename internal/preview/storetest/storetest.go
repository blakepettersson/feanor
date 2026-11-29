// Package storetest is the behaviour every preview.Store must have, as one
// suite: MemoryStore runs it in unit tests and the Postgres store in e2e.
package storetest

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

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
		if err := s.PutPreview(ctx, r, T0, 10); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetPreview(ctx, r.ID, T0.Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if !got.CreatedAt.Equal(r.CreatedAt) || !got.SweepAfter.Equal(r.SweepAfter) {
			t.Errorf("times read back %v, %v; want %v, %v", got.CreatedAt, got.SweepAfter, r.CreatedAt, r.SweepAfter)
		}
		got.CreatedAt, got.SweepAfter = r.CreatedAt, r.SweepAfter
		if !reflect.DeepEqual(got, r) {
			t.Errorf("read back %+v\nwant      %+v", got, r)
		}
		// What a caller does with what it read doesn't reach the store.
		got.Inputs["name"] = "changed"
		again, _ := s.GetPreview(ctx, r.ID, T0)
		if again.Inputs["name"] != "orders" {
			t.Error("a returned preview shares its inputs with the store")
		}
	})

	t.Run("unknown and swept", func(t *testing.T) {
		s := newStore(t)
		if _, err := s.GetPreview(ctx, preview.NewID(), T0); !errors.Is(err, preview.ErrNotFound) {
			t.Errorf("unknown: %v; want ErrNotFound", err)
		}
		r := Record(T0)
		if err := s.PutPreview(ctx, r, T0, 10); err != nil {
			t.Fatal(err)
		}
		if _, err := s.GetPreview(ctx, r.ID, r.SweepAfter.Add(-time.Second)); err != nil {
			t.Errorf("before SweepAfter: %v", err)
		}
		if _, err := s.GetPreview(ctx, r.ID, r.SweepAfter); !errors.Is(err, preview.ErrNotFound) {
			t.Errorf("at SweepAfter: %v; want ErrNotFound", err)
		}
	})

	t.Run("keep", func(t *testing.T) {
		s := newStore(t)
		r := Record(T0)
		if err := s.PutPreview(ctx, r, T0, 10); err != nil {
			t.Fatal(err)
		}
		link := T0.Add(3 * time.Hour)
		if err := s.KeepPreview(ctx, r.ID, link, T0); err != nil {
			t.Fatal(err)
		}
		// An earlier time never shortens it.
		if err := s.KeepPreview(ctx, r.ID, T0.Add(2*time.Hour), T0); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetPreview(ctx, r.ID, link.Add(-time.Second))
		if err != nil || !got.SweepAfter.Equal(link) {
			t.Errorf("kept preview = %+v, %v; want SweepAfter %v", got, err, link)
		}
		if err := s.KeepPreview(ctx, preview.NewID(), link, T0); !errors.Is(err, preview.ErrNotFound) {
			t.Errorf("keep unknown: %v; want ErrNotFound", err)
		}
		// A preview past its SweepAfter is gone, even before an insert
		// deletes it: keeping it doesn't bring it back.
		late := Record(T0)
		if err := s.PutPreview(ctx, late, T0, 10); err != nil {
			t.Fatal(err)
		}
		if err := s.KeepPreview(ctx, late.ID, link, late.SweepAfter); !errors.Is(err, preview.ErrNotFound) {
			t.Errorf("keep a swept preview: %v; want ErrNotFound", err)
		}
		if _, err := s.GetPreview(ctx, late.ID, late.SweepAfter.Add(time.Second)); !errors.Is(err, preview.ErrNotFound) {
			t.Errorf("a swept preview came back: %v", err)
		}
	})

	t.Run("bound counts only recent previews", func(t *testing.T) {
		s := newStore(t)
		kept := Record(T0)
		if err := s.PutPreview(ctx, kept, T0, 2); err != nil {
			t.Fatal(err)
		}
		if err := s.KeepPreview(ctx, kept.ID, T0.Add(5*time.Hour), T0); err != nil {
			t.Fatal(err)
		}
		later := T0.Add(preview.Lifetime + time.Minute) // kept is no longer recent
		for i := range 2 {
			if err := s.PutPreview(ctx, Record(later), later, 2); err != nil {
				t.Fatalf("recent preview %d: %v", i, err)
			}
		}
		if err := s.PutPreview(ctx, Record(later), later, 2); !errors.Is(err, preview.ErrTooMany) {
			t.Errorf("third recent preview: %v; want ErrTooMany", err)
		}
		if _, err := s.GetPreview(ctx, kept.ID, later); err != nil {
			t.Errorf("the bound dropped a kept preview: %v", err)
		}
	})

	t.Run("insert sweeps", func(t *testing.T) {
		s := newStore(t)
		old := Record(T0)
		if err := s.PutPreview(ctx, old, T0, 1); err != nil {
			t.Fatal(err)
		}
		// Past old's SweepAfter: old is deleted, so it doesn't fill the bound.
		later := old.SweepAfter.Add(time.Second)
		if err := s.PutPreview(ctx, Record(later), later, 1); err != nil {
			t.Fatalf("after sweep: %v", err)
		}
		if _, err := s.GetPreview(ctx, old.ID, T0); !errors.Is(err, preview.ErrNotFound) {
			t.Errorf("swept preview still readable: %v", err)
		}
	})
}
