package packagelist_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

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
			if got := packagelist.Revoked(tt.revs, "web", version, d); got != tt.want {
				t.Errorf("Revoked = %v; want %v", got, tt.want)
			}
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
	if len(set.sets) != 1 || len(set.sets[0]) != 0 || f.Revision() != 0 {
		t.Fatalf("with no revision: sets %v, revision %d", set.sets, f.Revision())
	}
	if _, err := mem.Write(ctx, packagelist.Write{Kind: packagelist.KindImport, CreatedBy: "a", Entries: []packagelist.Entry{e("web", "1.0.0", false), e("web", "2.0.0", true)}}); err != nil {
		t.Fatal(err)
	}
	f.Sync(ctx) // within Every: the last check is reused
	if len(set.sets) != 1 {
		t.Errorf("synced within Every: %v", set.sets)
	}
	now = now.Add(time.Minute)
	f.Sync(ctx)
	// Each tag pinned to the digest recorded when it was written, so a tag
	// moved since changes nothing.
	pinned := func(x packagelist.Entry) string { return x.Ref + "@" + x.Digest }
	// The tag listed goes along, held to the trust policy's version rule.
	want := []oci.Package{{Ref: pinned(e("web", "2.0.0", true)), Default: true, Tag: "2.0.0"}, {Ref: pinned(e("web", "1.0.0", false)), Tag: "1.0.0"}}
	if len(set.sets) != 2 || !slices.Equal(set.sets[1], want) || f.Revision() != 1 || !f.Readable() || f.Packages() != 2 {
		t.Fatalf("after revision 1: sets %v, revision %d, readable %v, %d packages; want %v", set.sets, f.Revision(), f.Readable(), f.Packages(), want)
	}
	now = now.Add(time.Minute)
	f.Sync(ctx) // unchanged: nothing set
	if len(set.sets) != 2 {
		t.Errorf("an unchanged revision was set again")
	}
	// A database that can't be read keeps the last good list.
	store.fail = true
	now = now.Add(time.Minute)
	f.Sync(ctx)
	if len(set.sets) != 2 || f.Revision() != 1 || f.Readable() || f.Packages() != 2 {
		t.Errorf("with the database down: sets %v, revision %d, readable %v, %d packages; want revision 1's 2 still served, unreadable", set.sets, f.Revision(), f.Readable(), f.Packages())
	}
	store.fail = false
	now = now.Add(time.Minute)
	f.Sync(ctx)
	if !f.Readable() {
		t.Errorf("with the database back: not readable")
	}
	// import replaces the whole list, so it is offered only for a database
	// never given one; add is the way otherwise.
	if where, add := f.Describe(); !strings.Contains(where, "database") || !strings.HasPrefix(add, "feanor packages add REF") || !strings.Contains(add, "never given a list, feanor packages import FILE") {
		t.Errorf("Describe: %q, %q", where, add)
	}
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
	if !store.hadDeadline {
		t.Error("the database was read with no deadline; a hung database would hang every request")
	}
}

func TestFollowerCheckPreview(t *testing.T) {
	ctx := t.Context()
	mem := &packagelist.MemoryStore{}
	f := &packagelist.Follower{Store: mem, Source: &fakeSetter{}}
	v1, v2 := e("web", "1.0.0", false), e("web", "2.0.0", true)
	w := packagelist.Write{Kind: packagelist.KindImport, CreatedBy: "a", Entries: []packagelist.Entry{v1, v2}}
	if _, err := mem.Write(ctx, w); err != nil {
		t.Fatal(err)
	}
	rec := preview.Record{Template: "web", Version: "1.0.0", ManifestDigest: v1.Digest, Revision: 1}
	if err := f.CheckPreview(ctx, rec); err != nil {
		t.Errorf("before any remove: %v", err)
	}
	if _, err := mem.Write(ctx, packagelist.Write{BasedOn: 1, Kind: packagelist.KindRemove, CreatedBy: "a", Entries: []packagelist.Entry{v2}}); err != nil {
		t.Fatal(err)
	}
	err := f.CheckPreview(ctx, rec)
	if !errors.Is(err, templates.ErrTemplateNotFound) || !strings.Contains(err.Error(), "removed from the package list") {
		t.Errorf("after the remove: %v; want ErrTemplateNotFound saying it was removed", err)
	}
	// A version still listed, and a preview with no revision, pass.
	kept := preview.Record{Template: "web", Version: "2.0.0", ManifestDigest: v2.Digest, Revision: 2}
	if err := f.CheckPreview(ctx, kept); err != nil {
		t.Errorf("preview of a version still listed: %v", err)
	}
	rec.Revision = 0
	if err := f.CheckPreview(ctx, rec); err != nil {
		t.Errorf("preview with no revision: %v", err)
	}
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
	if _, err := mem.Write(ctx, packagelist.Write{Kind: packagelist.KindImport, CreatedBy: "a", Entries: []packagelist.Entry{v1, v2}}); err != nil {
		t.Fatal(err)
	}
	f.Sync(ctx)
	// Revision 2 removes 1.0.0; the Source can't publish it yet.
	if _, err := mem.Write(ctx, packagelist.Write{BasedOn: 1, Kind: packagelist.KindRemove, CreatedBy: "a", Entries: []packagelist.Entry{v2}}); err != nil {
		t.Fatal(err)
	}
	set.lagging = true
	now = now.Add(time.Minute)
	f.Sync(ctx)
	if got := f.Revision(); got != 1 {
		t.Fatalf("Revision with the Source lagging = %d; want 1, the list still served", got)
	}
	if got := f.Latest(); got != 2 {
		t.Errorf("Latest with the Source lagging = %d; want 2, the revision read", got)
	}
	rec := preview.Record{Template: "web", Version: "1.0.0", ManifestDigest: v1.Digest, Revision: f.Revision()}
	if err := f.CheckPreview(ctx, rec); !errors.Is(err, templates.ErrTemplateNotFound) {
		t.Errorf("a preview made from the lagging list: %v; want it revoked by revision 2", err)
	}
}

// A database unreadable at startup: the Source serves nothing at once, so
// reads don't wait out the first load, and a later request reads it.
func TestFollowerUnreadableAtStartup(t *testing.T) {
	ctx := t.Context()
	mem := &packagelist.MemoryStore{}
	if _, err := mem.Write(ctx, packagelist.Write{Kind: packagelist.KindImport, CreatedBy: "a", Entries: []packagelist.Entry{e("web", "1.0.0", true)}}); err != nil {
		t.Fatal(err)
	}
	store := &failingStore{Store: mem, fail: true}
	set := &fakeSetter{}
	now := time.Unix(1000, 0)
	f := &packagelist.Follower{Store: store, Source: set, Every: time.Minute, Now: func() time.Time { return now }}
	f.Sync(ctx)
	if len(set.sets) != 1 || len(set.sets[0]) != 0 || f.Readable() || f.Packages() != 0 {
		t.Fatalf("unreadable at startup: sets %v, readable %v, %d packages; want nothing served, not readable", set.sets, f.Readable(), f.Packages())
	}
	store.fail = false
	f.Sync(ctx) // a failed check is reused for Every too
	if len(set.sets) != 1 {
		t.Errorf("a failed check wasn't reused: sets %v", set.sets)
	}
	now = now.Add(time.Minute)
	f.Sync(ctx)
	if len(set.sets) != 2 || len(set.sets[1]) != 1 || !f.Readable() || f.Revision() != 1 || f.Packages() != 1 {
		t.Errorf("once readable: sets %v, readable %v, revision %d, %d packages", set.sets, f.Readable(), f.Revision(), f.Packages())
	}
}

// An entry already pinned is served as written, not pinned twice.
func TestFollowerServesPinnedEntriesAsWritten(t *testing.T) {
	ctx := t.Context()
	mem := &packagelist.MemoryStore{}
	x := e("web", "1.0.0", true)
	x.Ref += "@" + x.Digest
	if _, err := mem.Write(ctx, packagelist.Write{Kind: packagelist.KindImport, CreatedBy: "a", Entries: []packagelist.Entry{x}}); err != nil {
		t.Fatal(err)
	}
	set := &fakeSetter{}
	(&packagelist.Follower{Store: mem, Source: set}).Sync(ctx)
	if len(set.sets) != 1 || !slices.Equal(set.sets[0], []oci.Package{{Ref: x.Ref, Default: true}}) {
		t.Errorf("sets %v; want %s as written", set.sets, x.Ref)
	}
}
