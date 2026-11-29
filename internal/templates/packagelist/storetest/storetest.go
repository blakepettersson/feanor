// Package storetest is the behaviour every packagelist.Store must have, as
// one suite: MemoryStore runs it in unit tests and the Postgres store in
// e2e, so the two can't drift apart.
package storetest

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
		n, err := s.LatestNumber(ctx)
		require.NoError(t, err, "LatestNumber")
		assert.Zero(t, n, "LatestNumber")
		_, err = s.Latest(ctx)
		require.ErrorIs(t, err, packagelist.ErrNoRevision, "Latest")
		_, err = s.Revision(ctx, 1)
		require.ErrorIs(t, err, packagelist.ErrNoRevision, "Revision(1)")
		h, err := s.History(ctx, 10)
		require.NoError(t, err, "History")
		assert.NotNil(t, h, "History: want an empty, non-nil slice")
		assert.Empty(t, h, "History: want an empty, non-nil slice")
	})

	t.Run("round trip", func(t *testing.T) {
		s := newStore(t)
		r, err := s.Write(ctx, first)
		require.NoError(t, err)
		assert.Equal(t, int64(1), r.Number, "Write")
		assert.Zero(t, r.BasedOn, "Write")
		assert.Equal(t, packagelist.KindImport, r.Kind, "Write")
		assert.Equal(t, "alice", r.CreatedBy, "Write")
		assert.Equal(t, "seed", r.Reason, "Write")
		assert.False(t, r.CreatedAt.IsZero(), "Write: CreatedAt unset")
		got, err := s.Latest(ctx)
		require.NoError(t, err)
		want := []packagelist.Entry{Entry("api", "2.0.0", true), Entry("web", "1.0.0", true)}
		assert.Equal(t, want, got.Entries, "Latest entries: want Sort order")
		assert.WithinDuration(t, r.CreatedAt, got.CreatedAt, 0, "CreatedAt read back")
		// What a caller does with a returned list doesn't reach the store.
		got.Entries[0].Ref = "changed"
		again, _ := s.Revision(ctx, 1)
		assert.NotEqual(t, "changed", again.Entries[0].Ref, "a returned revision shares its entries with the store")
	})

	t.Run("an empty list is a list", func(t *testing.T) {
		s := newStore(t)
		w, err := s.Write(ctx, packagelist.Write{Kind: packagelist.KindImport, CreatedBy: "alice"})
		require.NoError(t, err)
		assert.NotNil(t, w.Entries, "Write returned a nil list; want an empty one")
		r, err := s.Latest(ctx)
		require.NoError(t, err, "Latest")
		assert.NotNil(t, r.Entries, "Latest: want revision 1 with an empty, non-nil list")
		assert.Empty(t, r.Entries, "Latest: want revision 1 with an empty, non-nil list")
	})

	t.Run("stale writes are refused", func(t *testing.T) {
		s := newStore(t)
		_, err := s.Write(ctx, first)
		require.NoError(t, err)
		second := first
		second.BasedOn, second.Kind = 1, packagelist.KindAdd
		_, err = s.Write(ctx, second)
		require.NoError(t, err)
		for _, basedOn := range []int64{0, 1, 3, 99} {
			w := second
			w.BasedOn = basedOn
			_, err := s.Write(ctx, w)
			require.ErrorIs(t, err, packagelist.ErrStale, "based on %d", basedOn)
		}
		n, _ := s.LatestNumber(ctx)
		assert.Equal(t, int64(2), n, "LatestNumber after refused writes")
	})

	t.Run("an invalid write writes nothing", func(t *testing.T) {
		s := newStore(t)
		bad := first
		bad.Entries = []packagelist.Entry{Entry("web", "1.0.0", false)} // no default
		_, err := s.Write(ctx, bad)
		require.Error(t, err, "want a validation error")
		require.NotErrorIs(t, err, packagelist.ErrStale, "want a validation error")
		n, _ := s.LatestNumber(ctx)
		assert.Zero(t, n, "LatestNumber")
	})

	t.Run("rollback", func(t *testing.T) {
		s := newStore(t)
		_, err := s.Write(ctx, first)
		require.NoError(t, err)
		missing := packagelist.Write{BasedOn: 1, Kind: packagelist.KindRollback, CreatedBy: "bob", RolledBackTo: 5, Entries: first.Entries}
		_, err = s.Write(ctx, missing)
		require.ErrorIs(t, err, packagelist.ErrNoRevision, "rollback to 5")
		// A stale rollback is stale, whether or not its target exists by now.
		_, err = s.Write(ctx, packagelist.Write{BasedOn: 1, Kind: packagelist.KindAdd, CreatedBy: "carol", Entries: first.Entries})
		require.NoError(t, err)
		stale := missing
		stale.RolledBackTo = 2
		_, err = s.Write(ctx, stale)
		require.ErrorIs(t, err, packagelist.ErrStale, "stale rollback to 2")
		// History can't claim a restore that never happened.
		wrong := missing
		wrong.BasedOn, wrong.RolledBackTo = 2, 1
		wrong.Entries = []packagelist.Entry{Entry("web", "1.0.0", true)}
		_, err = s.Write(ctx, wrong)
		require.ErrorIs(t, err, packagelist.ErrNotRestored, "rollback to 1 with another list")
		ok := missing
		ok.BasedOn, ok.RolledBackTo = 2, 1
		r, err := s.Write(ctx, ok)
		require.NoError(t, err)
		got, _ := s.Revision(ctx, r.Number)
		assert.Equal(t, packagelist.KindRollback, got.Kind, "rollback read back")
		assert.Equal(t, int64(1), got.RolledBackTo, "rollback read back")
		assert.Equal(t, int64(2), got.BasedOn, "rollback read back")
	})

	t.Run("history", func(t *testing.T) {
		s := newStore(t)
		w := first
		for i := range int64(3) {
			w.BasedOn = i
			if i > 0 {
				w.Kind = packagelist.KindAdd
			}
			_, err := s.Write(ctx, w)
			require.NoError(t, err)
		}
		h, err := s.History(ctx, 2)
		require.NoError(t, err)
		if assert.Len(t, h, 2, "History(2): want revisions 3 and 2") {
			assert.Equal(t, int64(3), h[0].Number, "History(2)")
			assert.Equal(t, int64(2), h[1].Number, "History(2)")
			assert.Len(t, h[0].Entries, 2, "History(2): want revisions with their entries")
		}
		all, _ := s.History(ctx, 0)
		assert.Len(t, all, 3, "History(0): want all 3")
	})

	t.Run("since", func(t *testing.T) {
		s := newStore(t)
		w := first
		for i := range int64(3) {
			w.BasedOn = i
			if i > 0 {
				w.Kind = packagelist.KindAdd
			}
			_, err := s.Write(ctx, w)
			require.NoError(t, err)
		}
		got, err := s.Since(ctx, 2)
		require.NoError(t, err, "Since(2)")
		if assert.Len(t, got, 2, "Since(2): want revisions 2 and 3") {
			assert.Equal(t, int64(2), got[0].Number, "Since(2): want oldest first")
			assert.Equal(t, int64(3), got[1].Number, "Since(2): want oldest first")
			assert.Len(t, got[0].Entries, 2, "Since(2): want revisions with entries")
		}
		got, _ = s.Since(ctx, 4)
		assert.NotNil(t, got, "Since(4): want an empty, non-nil slice")
		assert.Empty(t, got, "Since(4): want an empty, non-nil slice")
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
			if err == nil {
				won++
			} else {
				require.ErrorIs(t, err, packagelist.ErrStale, "a losing writer")
			}
		}
		assert.Equal(t, 1, won, "writers won; want exactly 1")
	})
}
