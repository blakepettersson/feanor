package packagelist_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blakepettersson/feanor/internal/preview"
	"github.com/blakepettersson/feanor/internal/templates"
	"github.com/blakepettersson/feanor/internal/templates/oci"
	"github.com/blakepettersson/feanor/internal/templates/packagelist"
	"github.com/blakepettersson/feanor/internal/templates/packagelist/storetest"
)

func rev(n int64, kind packagelist.Kind, es ...packagelist.Entry) packagelist.Revision {
	return packagelist.Revision{Number: n, Kind: kind, Entries: es}
}

func TestRevoked(t *testing.T) {
	v1, v2 := e("web", "1.0.0", false), e("web", "2.0.0", true)
	other := v1
	other.Digest = storetest.Digest('9') // 1.0.0 listed again on another build
	d := v1.Digest
	tests := []struct {
		name string
		revs []packagelist.Revision
		want bool
	}{
		{"nothing since", []packagelist.Revision{rev(5, packagelist.KindAdd, v1, v2)}, false},
		{"another version removed", []packagelist.Revision{rev(5, packagelist.KindAdd, v1, v2, e("api", "1.0.0", true)), rev(6, packagelist.KindRemove, v1, v2)}, false},
		{"removed", []packagelist.Revision{rev(5, packagelist.KindAdd, v1, v2), rev(6, packagelist.KindRemove, v2)}, true},
		{"dropped by an import", []packagelist.Revision{rev(5, packagelist.KindAdd, v1, v2), rev(6, packagelist.KindImport, v2)}, false},
		{"dropped by a rollback", []packagelist.Revision{rev(5, packagelist.KindAdd, v1, v2), rev(6, packagelist.KindRollback, v2)}, false},
		{"removed, then added back on the same build", []packagelist.Revision{rev(5, packagelist.KindAdd, v1, v2), rev(6, packagelist.KindRemove, v2), rev(7, packagelist.KindAdd, v1, v2)}, false},
		{"removed, then added back on another build", []packagelist.Revision{rev(5, packagelist.KindAdd, v1, v2), rev(6, packagelist.KindRemove, v2), rev(7, packagelist.KindAdd, other, v2)}, true},
		{"removed, restored by a rollback, dropped again by one", []packagelist.Revision{rev(5, packagelist.KindAdd, v1, v2), rev(6, packagelist.KindRemove, v2), rev(7, packagelist.KindRollback, v1, v2), rev(8, packagelist.KindRollback, v2)}, false},
		{"removed after an unrelated change", []packagelist.Revision{rev(5, packagelist.KindAdd, v1, v2), rev(6, packagelist.KindDefault, v1, v2), rev(7, packagelist.KindRemove, v2), rev(8, packagelist.KindAdd, v2, e("api", "1.0.0", true))}, true},
		{"a respelt version", []packagelist.Revision{rev(5, packagelist.KindAdd, v1, v2), rev(6, packagelist.KindRemove, v2)}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			version := "1.0.0"
			if tt.name == "a respelt version" {
				version = "v1.0"
			}
			assert.Equal(t, tt.want, packagelist.Revoked(tt.revs, "web", version, d), "Revoked")
		})
	}
}

// fakeSetter records what a Follower sets, and publishes each set at once
// unless lagging.
type fakeSetter struct {
	sets      [][]oci.Package
	published int64
	lagging   bool
}

func (f *fakeSetter) SetPackagesAt(revision int64, pkgs []oci.Package) error {
	f.sets = append(f.sets, pkgs)
	if !f.lagging {
		f.published = revision
	}
	return nil
}

func (f *fakeSetter) PublishedRevision() int64 { return f.published }

// failingStore fails LatestNumber once set.
type failingStore struct {
	packagelist.Store
	fail bool
}

func (s *failingStore) LatestNumber(ctx context.Context) (int64, error) {
	if s.fail {
		return 0, errors.New("database unreachable")
	}
	return s.Store.LatestNumber(ctx)
}

func TestFollower(t *testing.T) {
	ctx := t.Context()
	mem := &packagelist.MemoryStore{}
	store := &failingStore{Store: mem}
	set := &fakeSetter{}
	now := time.Unix(1000, 0)
	f := &packagelist.Follower{Store: store, Source: set, Every: time.Minute, Now: func() time.Time { return now }}

	// No revision yet: the Source is set to nothing, once.
	f.Sync(ctx)
	require.Len(t, set.sets, 1, "with no revision")
	require.Empty(t, set.sets[0], "with no revision")
	require.Zero(t, f.Revision(), "with no revision")
	_, err := mem.Write(ctx, packagelist.Write{Kind: packagelist.KindImport, CreatedBy: "a", Entries: []packagelist.Entry{e("web", "1.0.0", false), e("web", "2.0.0", true)}})
	require.NoError(t, err)
	f.Sync(ctx) // within Every: the last check is reused
	assert.Len(t, set.sets, 1, "synced within Every")
	now = now.Add(time.Minute)
	f.Sync(ctx)
	// Each tag pinned to the digest recorded when it was written, so a tag
	// moved since changes nothing.
	pinned := func(x packagelist.Entry) string { return x.Ref + "@" + x.Digest }
	// The tag listed goes along, held to the trust policy's version rule,
	// and the version recorded, so a version that isn't the default loads
	// only when asked for.
	want := []oci.Package{{Ref: pinned(e("web", "2.0.0", true)), Default: true, Tag: "2.0.0", Version: "2.0.0"}, {Ref: pinned(e("web", "1.0.0", false)), Tag: "1.0.0", Version: "1.0.0"}}
	require.Len(t, set.sets, 2, "after revision 1")
	require.Equal(t, want, set.sets[1], "after revision 1")
	require.Equal(t, int64(1), f.Revision(), "after revision 1")
	require.True(t, f.Readable(), "after revision 1")
	require.Equal(t, 2, f.Packages(), "after revision 1")
	now = now.Add(time.Minute)
	f.Sync(ctx) // unchanged: nothing set
	assert.Len(t, set.sets, 2, "an unchanged revision was set again")
	// A database that can't be read keeps the last good list.
	store.fail = true
	now = now.Add(time.Minute)
	f.Sync(ctx)
	assert.Len(t, set.sets, 2, "with the database down")
	assert.Equal(t, int64(1), f.Revision(), "with the database down: want revision 1 still served")
	assert.False(t, f.Readable(), "with the database down")
	assert.Equal(t, 2, f.Packages(), "with the database down: want revision 1's 2 still served")
	store.fail = false
	now = now.Add(time.Minute)
	f.Sync(ctx)
	assert.True(t, f.Readable(), "with the database back: not readable")
	// import replaces the whole list, so it is offered only for a database
	// never given one; add is the way otherwise.
	where, add := f.Describe()
	assert.Contains(t, where, "database", "Describe")
	assert.True(t, strings.HasPrefix(add, "feanor packages add REF"), "Describe: %q", add)
	assert.Contains(t, add, "never given a list, feanor packages import FILE", "Describe")
}

// deadlineStore records whether LatestNumber was given a deadline.
type deadlineStore struct {
	packagelist.Store
	hadDeadline bool
}

func (s *deadlineStore) LatestNumber(ctx context.Context) (int64, error) {
	_, s.hadDeadline = ctx.Deadline()
	return 0, nil
}

func TestFollowerBoundsTheCheck(t *testing.T) {
	store := &deadlineStore{Store: &packagelist.MemoryStore{}}
	f := &packagelist.Follower{Store: store, Source: &fakeSetter{}}
	f.Sync(t.Context()) // no deadline of its own, as under stdio
	assert.True(t, store.hadDeadline, "the database was read with no deadline; a hung database would hang every request")
}

func TestFollowerCheckPreview(t *testing.T) {
	ctx := t.Context()
	mem := &packagelist.MemoryStore{}
	f := &packagelist.Follower{Store: mem, Source: &fakeSetter{}}
	v1, v2 := e("web", "1.0.0", false), e("web", "2.0.0", true)
	w := packagelist.Write{Kind: packagelist.KindImport, CreatedBy: "a", Entries: []packagelist.Entry{v1, v2}}
	_, err := mem.Write(ctx, w)
	require.NoError(t, err)
	rec := preview.Record{Template: "web", Version: "1.0.0", ManifestDigest: v1.Digest, Revision: 1}
	require.NoError(t, f.CheckPreview(ctx, rec), "before any remove")
	_, err = mem.Write(ctx, packagelist.Write{BasedOn: 1, Kind: packagelist.KindRemove, CreatedBy: "a", Entries: []packagelist.Entry{v2}})
	require.NoError(t, err)
	err = f.CheckPreview(ctx, rec)
	require.ErrorIs(t, err, templates.ErrTemplateNotFound, "after the remove")
	require.ErrorContains(t, err, "removed from the package list", "after the remove")
	// A version still listed, and a preview with no revision, pass.
	kept := preview.Record{Template: "web", Version: "2.0.0", ManifestDigest: v2.Digest, Revision: 2}
	require.NoError(t, f.CheckPreview(ctx, kept), "preview of a version still listed")
	rec.Revision = 0
	assert.NoError(t, f.CheckPreview(ctx, rec), "preview with no revision")
}

// A preview records the revision the Source serves reads from, which lags
// the latest read while a refresh runs: a remove read but not yet served is
// still after the preview, and revokes it.
func TestFollowerRevisionIsWhatIsServed(t *testing.T) {
	ctx := t.Context()
	mem := &packagelist.MemoryStore{}
	set := &fakeSetter{}
	now := time.Unix(1000, 0)
	f := &packagelist.Follower{Store: mem, Source: set, Every: time.Minute, Now: func() time.Time { return now }}
	v1, v2 := e("web", "1.0.0", false), e("web", "2.0.0", true)
	_, err := mem.Write(ctx, packagelist.Write{Kind: packagelist.KindImport, CreatedBy: "a", Entries: []packagelist.Entry{v1, v2}})
	require.NoError(t, err)
	f.Sync(ctx)
	// Revision 2 removes 1.0.0; the Source can't publish it yet.
	_, err = mem.Write(ctx, packagelist.Write{BasedOn: 1, Kind: packagelist.KindRemove, CreatedBy: "a", Entries: []packagelist.Entry{v2}})
	require.NoError(t, err)
	set.lagging = true
	now = now.Add(time.Minute)
	f.Sync(ctx)
	require.Equal(t, int64(1), f.Revision(), "Revision with the Source lagging: want 1, the list still served")
	assert.Equal(t, int64(2), f.Latest(), "Latest with the Source lagging: want 2, the revision read")
	rec := preview.Record{Template: "web", Version: "1.0.0", ManifestDigest: v1.Digest, Revision: f.Revision()}
	assert.ErrorIs(t, f.CheckPreview(ctx, rec), templates.ErrTemplateNotFound, "a preview made from the lagging list: want it revoked by revision 2")
}

// A database unreadable at startup: the Source serves nothing at once, so
// reads don't wait out the first load, and a later request reads it.
func TestFollowerUnreadableAtStartup(t *testing.T) {
	ctx := t.Context()
	mem := &packagelist.MemoryStore{}
	_, err := mem.Write(ctx, packagelist.Write{Kind: packagelist.KindImport, CreatedBy: "a", Entries: []packagelist.Entry{e("web", "1.0.0", true)}})
	require.NoError(t, err)
	store := &failingStore{Store: mem, fail: true}
	set := &fakeSetter{}
	now := time.Unix(1000, 0)
	f := &packagelist.Follower{Store: store, Source: set, Every: time.Minute, Now: func() time.Time { return now }}
	f.Sync(ctx)
	require.Len(t, set.sets, 1, "unreadable at startup")
	require.Empty(t, set.sets[0], "unreadable at startup: want nothing served")
	require.False(t, f.Readable(), "unreadable at startup")
	require.Zero(t, f.Packages(), "unreadable at startup: want nothing served")
	store.fail = false
	f.Sync(ctx) // a failed check is reused for Every too
	assert.Len(t, set.sets, 1, "a failed check wasn't reused")
	now = now.Add(time.Minute)
	f.Sync(ctx)
	if assert.Len(t, set.sets, 2, "once readable") {
		assert.Len(t, set.sets[1], 1, "once readable")
	}
	assert.True(t, f.Readable(), "once readable")
	assert.Equal(t, int64(1), f.Revision(), "once readable")
	assert.Equal(t, 1, f.Packages(), "once readable")
}

// An entry already pinned is served as written, not pinned twice.
func TestFollowerServesPinnedEntriesAsWritten(t *testing.T) {
	ctx := t.Context()
	mem := &packagelist.MemoryStore{}
	x := e("web", "1.0.0", true)
	x.Ref += "@" + x.Digest
	_, err := mem.Write(ctx, packagelist.Write{Kind: packagelist.KindImport, CreatedBy: "a", Entries: []packagelist.Entry{x}})
	require.NoError(t, err)
	set := &fakeSetter{}
	(&packagelist.Follower{Store: mem, Source: set}).Sync(ctx)
	if assert.Len(t, set.sets, 1) {
		assert.Equal(t, []oci.Package{{Ref: x.Ref, Default: true, Version: "1.0.0"}}, set.sets[0], "want %s as written", x.Ref)
	}
}
