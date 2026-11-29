// Package storetest is the behaviour every packagelist.Store must have, as
// one suite: MemoryStore runs it in unit tests and the Postgres store in
// e2e, so the two can't drift apart.
package storetest

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/blakepettersson/feanor/internal/templates/packagelist"
)

// Digest is a well-formed manifest digest whose hex is c repeated.
func Digest(c byte) string { return "sha256:" + strings.Repeat(string(c), 64) }

// Entry is a listed version of template under ghcr.io/acme/templates.
func Entry(template, version string, def bool) packagelist.Entry {
	return packagelist.Entry{
		Template: template, Version: version, Default: def,
		Ref:    "ghcr.io/acme/templates/" + template + ":" + version,
		Digest: Digest(version[0]),
	}
}

// Run checks newStore's stores, each test on a fresh, empty one.
func Run(t *testing.T, newStore func(t *testing.T) packagelist.Store) {
	t.Helper()
	ctx := context.Background()
	first := packagelist.Write{
		Kind: packagelist.KindImport, CreatedBy: "alice", Reason: "seed",
		// Out of order, to check stores return Sort order.
		Entries: []packagelist.Entry{Entry("web", "1.0.0", true), Entry("api", "2.0.0", true)},
	}

	t.Run("empty", func(t *testing.T) {
		s := newStore(t)
		if n, err := s.LatestNumber(ctx); err != nil || n != 0 {
			t.Errorf("LatestNumber = %d, %v; want 0, nil", n, err)
		}
		if _, err := s.Latest(ctx); !errors.Is(err, packagelist.ErrNoRevision) {
			t.Errorf("Latest err = %v; want ErrNoRevision", err)
		}
		if _, err := s.Revision(ctx, 1); !errors.Is(err, packagelist.ErrNoRevision) {
			t.Errorf("Revision(1) err = %v; want ErrNoRevision", err)
		}
		h, err := s.History(ctx, 10)
		if err != nil || h == nil || len(h) != 0 {
			t.Errorf("History = %v, %v; want an empty, non-nil slice", h, err)
		}
	})

	t.Run("round trip", func(t *testing.T) {
		s := newStore(t)
		r, err := s.Write(ctx, first)
		if err != nil {
			t.Fatal(err)
		}
		if r.Number != 1 || r.BasedOn != 0 || r.Kind != packagelist.KindImport || r.CreatedBy != "alice" || r.Reason != "seed" || r.CreatedAt.IsZero() {
			t.Errorf("Write = %+v", r)
		}
		got, err := s.Latest(ctx)
		if err != nil {
			t.Fatal(err)
		}
		want := []packagelist.Entry{Entry("api", "2.0.0", true), Entry("web", "1.0.0", true)}
		if !slices.Equal(got.Entries, want) {
			t.Errorf("Latest entries = %+v; want %+v (Sort order)", got.Entries, want)
		}
		if !got.CreatedAt.Equal(r.CreatedAt) {
			t.Errorf("CreatedAt read %v; written %v", got.CreatedAt, r.CreatedAt)
		}
		// What a caller does with a returned list doesn't reach the store.
		got.Entries[0].Ref = "changed"
		again, _ := s.Revision(ctx, 1)
		if again.Entries[0].Ref == "changed" {
			t.Error("a returned revision shares its entries with the store")
		}
	})

	t.Run("an empty list is a list", func(t *testing.T) {
		s := newStore(t)
		w, err := s.Write(ctx, packagelist.Write{Kind: packagelist.KindImport, CreatedBy: "alice"})
		if err != nil {
			t.Fatal(err)
		}
		if w.Entries == nil {
			t.Error("Write returned a nil list; want an empty one")
		}
		r, err := s.Latest(ctx)
		if err != nil || r.Entries == nil || len(r.Entries) != 0 {
			t.Errorf("Latest = %+v, %v; want revision 1 with an empty, non-nil list", r, err)
		}
	})

	t.Run("stale writes are refused", func(t *testing.T) {
		s := newStore(t)
		if _, err := s.Write(ctx, first); err != nil {
			t.Fatal(err)
		}
		second := first
		second.BasedOn, second.Kind = 1, packagelist.KindAdd
		if _, err := s.Write(ctx, second); err != nil {
			t.Fatal(err)
		}
		for _, basedOn := range []int64{0, 1, 3, 99} {
			w := second
			w.BasedOn = basedOn
			if _, err := s.Write(ctx, w); !errors.Is(err, packagelist.ErrStale) {
				t.Errorf("based on %d: err = %v; want ErrStale", basedOn, err)
			}
		}
		if n, _ := s.LatestNumber(ctx); n != 2 {
			t.Errorf("LatestNumber = %d after refused writes; want 2", n)
		}
	})

	t.Run("an invalid write writes nothing", func(t *testing.T) {
		s := newStore(t)
		bad := first
		bad.Entries = []packagelist.Entry{Entry("web", "1.0.0", false)} // no default
		_, err := s.Write(ctx, bad)
		if err == nil || errors.Is(err, packagelist.ErrStale) {
			t.Errorf("err = %v; want a validation error", err)
		}
		if n, _ := s.LatestNumber(ctx); n != 0 {
			t.Errorf("LatestNumber = %d; want 0", n)
		}
	})

	t.Run("rollback", func(t *testing.T) {
		s := newStore(t)
		if _, err := s.Write(ctx, first); err != nil {
			t.Fatal(err)
		}
		missing := packagelist.Write{BasedOn: 1, Kind: packagelist.KindRollback, CreatedBy: "bob", RolledBackTo: 5, Entries: first.Entries}
		if _, err := s.Write(ctx, missing); !errors.Is(err, packagelist.ErrNoRevision) {
			t.Errorf("rollback to 5: err = %v; want ErrNoRevision", err)
		}
		// A stale rollback is stale, whether or not its target exists by now.
		if _, err := s.Write(ctx, packagelist.Write{BasedOn: 1, Kind: packagelist.KindAdd, CreatedBy: "carol", Entries: first.Entries}); err != nil {
			t.Fatal(err)
		}
		stale := missing
		stale.RolledBackTo = 2
		if _, err := s.Write(ctx, stale); !errors.Is(err, packagelist.ErrStale) {
			t.Errorf("stale rollback to 2: err = %v; want ErrStale", err)
		}
		// History can't claim a restore that never happened.
		wrong := missing
		wrong.BasedOn, wrong.RolledBackTo = 2, 1
		wrong.Entries = []packagelist.Entry{Entry("web", "1.0.0", true)}
		if _, err := s.Write(ctx, wrong); !errors.Is(err, packagelist.ErrNotRestored) {
			t.Errorf("rollback to 1 with another list: err = %v; want ErrNotRestored", err)
		}
		ok := missing
		ok.BasedOn, ok.RolledBackTo = 2, 1
		r, err := s.Write(ctx, ok)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := s.Revision(ctx, r.Number)
		if got.Kind != packagelist.KindRollback || got.RolledBackTo != 1 || got.BasedOn != 2 {
			t.Errorf("rollback read back as %+v", got)
		}
	})

	t.Run("history", func(t *testing.T) {
		s := newStore(t)
		w := first
		for i := range int64(3) {
			w.BasedOn = i
			if i > 0 {
				w.Kind = packagelist.KindAdd
			}
			if _, err := s.Write(ctx, w); err != nil {
				t.Fatal(err)
			}
		}
		h, err := s.History(ctx, 2)
		if err != nil {
			t.Fatal(err)
		}
		if len(h) != 2 || h[0].Number != 3 || h[1].Number != 2 || len(h[0].Entries) != 2 {
			t.Errorf("History(2) = %+v; want revisions 3 and 2 with their entries", h)
		}
		if all, _ := s.History(ctx, 0); len(all) != 3 {
			t.Errorf("History(0) has %d revisions; want all 3", len(all))
		}
	})

	t.Run("since", func(t *testing.T) {
		s := newStore(t)
		w := first
		for i := range int64(3) {
			w.BasedOn = i
			if i > 0 {
				w.Kind = packagelist.KindAdd
			}
			if _, err := s.Write(ctx, w); err != nil {
				t.Fatal(err)
			}
		}
		got, err := s.Since(ctx, 2)
		if err != nil || len(got) != 2 || got[0].Number != 2 || got[1].Number != 3 || len(got[0].Entries) != 2 {
			t.Errorf("Since(2) = %+v, %v; want revisions 2 and 3, oldest first, with entries", got, err)
		}
		if got, _ := s.Since(ctx, 4); len(got) != 0 || got == nil {
			t.Errorf("Since(4) = %+v; want an empty, non-nil slice", got)
		}
	})

	t.Run("racing writers: one wins", func(t *testing.T) {
		s := newStore(t)
		const writers = 8
		var wg sync.WaitGroup
		errs := make([]error, writers)
		for i := range writers {
			wg.Go(func() { _, errs[i] = s.Write(ctx, first) })
		}
		wg.Wait()
		won := 0
		for _, err := range errs {
			switch {
			case err == nil:
				won++
			case !errors.Is(err, packagelist.ErrStale):
				t.Errorf("a losing writer got %v; want ErrStale", err)
			}
		}
		if won != 1 {
			t.Errorf("%d writers won; want exactly 1", won)
		}
	})
}
