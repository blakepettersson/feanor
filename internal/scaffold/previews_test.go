package scaffold

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/blakepettersson/feanor/internal/gitprovider"
	"github.com/blakepettersson/feanor/internal/preview"
	"github.com/blakepettersson/feanor/internal/templates"
)

var in2 = func(name string) map[string]any { return map[string]any{"name": name, "owner": "o"} }

// clock is a settable test clock.
type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

// A preview is stored: its ID is opaque, and a second replica sharing the
// store and catalog creates what the first previewed.
func TestStoredPreviewOnAnotherReplica(t *testing.T) {
	ctx := t.Context()
	a, src, store, out := newService(t)
	shared := preview.NewMemoryStore()
	a.Previews = shared
	pv, err := a.Preview(ctx, who, "svc", in2("billing"), PreviewOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !preview.ValidID(pv.PreviewID) {
		t.Fatalf("preview ID %q isn't a stored preview's", pv.PreviewID)
	}
	b := &Service{
		Templates: src, Catalog: store, Providers: map[string]gitprovider.Provider{"local": gitprovider.Local{Root: out}},
		DefaultProvider: "local", Now: a.Now, Previews: shared,
	}
	if _, err := b.Create(ctx, who, pv.PreviewID); err != nil {
		t.Fatalf("create on the other replica: %v", err)
	}
	// A replica with its own store has never seen it.
	c := &Service{Templates: src, Catalog: store, Providers: b.Providers, DefaultProvider: "local", Now: a.Now}
	if _, err := c.Create(ctx, who, pv.PreviewID); !errors.Is(err, ErrBadPreview) {
		t.Errorf("create on a replica without the preview: %v; want ErrBadPreview", err)
	}
}

// A preview is creatable for preview.Lifetime, and a download link made
// from it re-renders it for the link's lifetime, beyond that.
func TestPreviewLifetime(t *testing.T) {
	ctx := t.Context()
	svc, _, _, _ := newService(t)
	clk := &clock{svc.Now()}
	svc.Now = clk.now
	pv, err := svc.Preview(ctx, who, "svc", in2("billing"), PreviewOptions{})
	if err != nil {
		t.Fatal(err)
	}
	clk.t = clk.t.Add(preview.Lifetime + time.Second)
	if _, err := svc.Create(ctx, who, pv.PreviewID); !errors.Is(err, ErrBadPreview) || !errors.Is(err, preview.ErrExpired) {
		t.Errorf("create after the lifetime: %v; want ErrBadPreview saying it expired", err)
	}
	if _, err := svc.Create(ctx, who, preview.NewID()); !errors.Is(err, ErrBadPreview) {
		t.Errorf("create from an unknown preview: %v; want ErrBadPreview", err)
	}
}

func TestDownloadLinkKeepsItsPreview(t *testing.T) {
	ctx := t.Context()
	svc, _, _, _ := newService(t)
	clk := &clock{svc.Now()}
	svc.Now = clk.now
	dp := &downloadProvider{expires: clk.t.Add(6 * time.Hour)}
	svc.Providers = map[string]gitprovider.Provider{"laptop": dp}
	svc.DefaultProvider = "laptop"
	pv, err := svc.Preview(ctx, who, "svc", in2("ledger"), PreviewOptions{Directory: "/code"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Create(ctx, who, pv.PreviewID); err != nil {
		t.Fatal(err)
	}
	// Past the preview's hour, but within the link's lifetime.
	clk.t = clk.t.Add(5 * time.Hour)
	if _, err := svc.Deliver(ctx, pv.PreviewID, "dev"); err != nil {
		t.Errorf("Deliver within the link's lifetime: %v", err)
	}
	// The link kept the preview, but create_project still holds it to an hour.
	if _, err := svc.Create(ctx, who, pv.PreviewID); !errors.Is(err, preview.ErrExpired) {
		t.Errorf("create from a kept preview past its hour: %v; want ErrExpired", err)
	}
	clk.t = dp.expires
	if _, err := svc.Deliver(ctx, pv.PreviewID, "dev"); !errors.Is(err, ErrBadPreview) {
		t.Errorf("Deliver once the link expired: %v; want ErrBadPreview", err)
	}
}

func TestPreviewBound(t *testing.T) {
	ctx := t.Context()
	svc, _, _, _ := newService(t)
	svc.MaxPreviews = -1 // not positive: the default bound
	if _, err := svc.Preview(ctx, who, "svc", in2("zero"), PreviewOptions{}); err != nil {
		t.Fatalf("with MaxPreviews -1: %v", err)
	}
	svc.MaxPreviews = 2
	if _, err := svc.Preview(ctx, who, "svc", in2("one"), PreviewOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Preview(ctx, who, "svc", in2("two"), PreviewOptions{}); !errors.Is(err, preview.ErrTooMany) {
		t.Errorf("past the bound: %v; want ErrTooMany", err)
	}
}

// buildMapSource is a mapSource whose Get serves only its newest build, as
// oci.Source serves only what references point at, and which fetches any
// build it ever served by origin, as oci.Source.GetBuild does.
type buildMapSource struct {
	*mapSource
	byDigest map[string]*templates.Template
	revoked  bool
	calls    int
}

func (b *buildMapSource) Get(ctx context.Context, ref string) (*templates.Template, error) {
	all, err := b.List(ctx)
	if err != nil {
		return nil, err
	}
	return templates.Find(all[:1], ref, nil)
}

func (b *buildMapSource) List(ctx context.Context) ([]*templates.Template, error) {
	all, err := b.mapSource.List(ctx)
	if err != nil {
		return nil, err
	}
	for i, t := range all {
		t.Origin = templates.Origin{Repository: "reg.test/acme/svc", ManifestDigest: "sha256:m" + t.Digest}
		if old, ok := b.byDigest[t.Origin.ManifestDigest]; ok {
			all[i] = old
		} else {
			b.byDigest[t.Origin.ManifestDigest] = t
		}
	}
	return all, nil
}

func (b *buildMapSource) GetBuild(_ context.Context, o templates.Origin) (*templates.Template, error) {
	b.calls++
	if t, ok := b.byDigest[o.ManifestDigest]; ok && !b.revoked {
		return t, nil
	}
	return nil, fmt.Errorf("%w: %s", templates.ErrTemplateNotFound, o.ManifestDigest)
}

// Create fetches the exact build a preview recorded, even once the source
// has moved on to another, and not once the template is revoked.
func TestCreateUsesThePreviewedBuild(t *testing.T) {
	ctx := t.Context()
	svc, src, _, _ := newService(t)
	bs := &buildMapSource{mapSource: src, byDigest: map[string]*templates.Template{}}
	svc.Templates = bs
	pv, err := svc.Preview(ctx, who, "svc", in2("billing"), PreviewOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// A new build is published; Get no longer serves the previewed one.
	next := newFS()
	next["files/NEW.md"] = next["files/README.md.tmpl"]
	src.builds = append(src.builds, next)
	if _, err := bs.Get(ctx, "svc@"+pv.Digest); err == nil {
		t.Fatal("the test source still serves the old build")
	}
	if _, err := svc.Create(ctx, who, pv.PreviewID); err != nil || bs.calls != 1 {
		t.Fatalf("create = %v after %d GetBuild calls; want the previewed build fetched", err, bs.calls)
	}

	pv2, err := svc.Preview(ctx, who, "svc", in2("ledger"), PreviewOptions{})
	if err != nil {
		t.Fatal(err)
	}
	bs.revoked = true
	if _, err := svc.Create(ctx, who, pv2.PreviewID); !errors.Is(err, ErrTemplateChanged) {
		t.Errorf("create once revoked: %v; want ErrTemplateChanged", err)
	}
}

// A pv2_ ID from the previous release still works while its build is
// current, and has nothing stored to keep.
func TestPV2PreviewWhileCurrent(t *testing.T) {
	ctx := t.Context()
	svc, src, _, _ := newService(t)
	cur, err := src.Get(ctx, "svc")
	if err != nil {
		t.Fatal(err)
	}
	id, err := encodePreview(previewToken{V: previewVersion, Template: "svc", Version: "1.0.0", Digest: cur.Digest, Inputs: in2("billing"), Provider: "local"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Create(ctx, who, id); err != nil {
		t.Errorf("create from a current pv2_ ID: %v", err)
	}
}

// fakePackages is a database follower serving revision rev, having read
// latest (rev when 0) naming pkgs packages, refusing previews revoke says;
// unreadable when the last check failed.
type fakePackages struct {
	rev        int64
	latest     int64
	pkgs       int
	unreadable bool
	revoke     func(preview.Record) error
}

func (f fakePackages) Revision() int64 { return f.rev }

func (f fakePackages) Readable() bool { return !f.unreadable }

func (f fakePackages) Packages() int { return f.pkgs }

func (fakePackages) Describe() (where, add string) {
	// As packagelist.Follower says it.
	return "the package list in its database", "feanor packages add REF (or, into a database never given a list, feanor packages import FILE)"
}

func (f fakePackages) Latest() int64 {
	if f.latest != 0 {
		return f.latest
	}
	return f.rev
}

func (f fakePackages) CheckPreview(_ context.Context, rec preview.Record) error {
	if f.revoke != nil {
		return f.revoke(rec)
	}
	return nil
}

// In database mode a preview records the revision served, and create asks
// the package list whether a remove revoked it since.
func TestPreviewsInDatabaseMode(t *testing.T) {
	ctx := t.Context()
	svc, _, _, _ := newService(t)
	store := preview.NewMemoryStore()
	svc.Previews = store
	var seen preview.Record
	svc.Packages = fakePackages{rev: 7, revoke: func(r preview.Record) error { seen = r; return nil }}
	pv, err := svc.Preview(ctx, who, "svc", in2("billing"), PreviewOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rec, err := store.GetPreview(ctx, pv.PreviewID, svc.Now()); err != nil || rec.Revision != 7 {
		t.Fatalf("stored preview = %+v, %v; want revision 7", rec, err)
	}
	if _, err := svc.Create(ctx, who, pv.PreviewID); err != nil || seen.ID != pv.PreviewID {
		t.Fatalf("create = %v, checked %+v; want the preview checked", err, seen)
	}

	pv2, err := svc.Preview(ctx, who, "svc", in2("ledger"), PreviewOptions{})
	if err != nil {
		t.Fatal(err)
	}
	svc.Packages = fakePackages{rev: 8, revoke: func(preview.Record) error {
		return fmt.Errorf("%w: svc@1.0.0 was removed from the package list", templates.ErrTemplateNotFound)
	}}
	if _, err := svc.Create(ctx, who, pv2.PreviewID); !errors.Is(err, ErrTemplateChanged) || !strings.Contains(err.Error(), "removed") {
		t.Errorf("create once revoked: %v; want ErrTemplateChanged saying it was removed", err)
	}
}

// list_templates marks each template's default and lists it first: as the
// source says when it lists one, else the latest stable version.
func TestListTemplatesDefaults(t *testing.T) {
	ctx := t.Context()
	svc, src, _, _ := newService(t)
	older := newFS()
	older["feanor.json"] = &fstest.MapFile{Data: []byte(strings.Replace(string(older["feanor.json"].Data), `"version": "1.0.0"`, `"version": "0.9.0"`, 1))}
	src.builds = append([]fstest.MapFS{older}, src.builds...)
	l, err := svc.ListTemplates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	list := l.Templates
	if len(list) != 2 || list[0].Version != "1.0.0" || !list[0].Default || list[1].Default {
		t.Fatalf("list = %+v; want 1.0.0 first as the default, 0.9.0 after", list)
	}
	svc.Templates = defaultingSource{mapSource: src, def: "0.9.0"}
	l, err = svc.ListTemplates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if list = l.Templates; len(list) != 2 || list[0].Version != "0.9.0" || !list[0].Default || list[1].Default {
		t.Errorf("list = %+v; want the source's default 0.9.0 first", list)
	}
}

// fileList is a packages file follower naming pkgs packages; unreadable
// when the last read failed.
type fileList struct {
	pkgs       int
	unreadable bool
}

func (fileList) Revision() int64 { return 0 }

func (fileList) Latest() int64 { return 0 }

func (f fileList) Readable() bool { return !f.unreadable }

func (f fileList) Packages() int { return f.pkgs }

func (fileList) Describe() (where, add string) {
	// As oci.FileFollower says it.
	return "its packages file", "a reference added to the packages file (or the ConfigMap it is mounted from)"
}

func (fileList) CheckPreview(context.Context, preview.Record) error { return nil }

// list_templates reports the package list revision served, and says why an
// empty list is empty, whichever follower keeps the list.
func TestListTemplatesRevision(t *testing.T) {
	ctx := t.Context()
	nothing := []string{"other"}
	for _, tc := range []struct {
		name     string
		packages PackageList
		allowed  []string
		revision int64
		listed   int
		note     string // a substring; "" wants no note
		absent   string // a substring the note must not contain
	}{
		{name: "no package list", listed: 1},
		{name: "no package list, nothing allowed", allowed: nothing},
		{name: "database", packages: fakePackages{rev: 7, pkgs: 1}, revision: 7, listed: 1},
		{name: "database with no list yet", packages: fakePackages{}, allowed: nothing, note: "come from the package list in its database, which names none. Tell the user an administrator must add one: feanor packages add REF (or, into a database never given a list, feanor packages import FILE)."},
		{name: "database revision naming none", packages: fakePackages{rev: 4}, allowed: nothing, revision: 4, note: "which names none"},
		{name: "database unreadable", packages: fakePackages{unreadable: true}, allowed: nothing, note: "come from the package list in its database, which it can't use right now"},
		{name: "database unreadable, something listed", packages: fakePackages{unreadable: true, pkgs: 1}, listed: 1},
		{name: "database revision, nothing available", packages: fakePackages{rev: 3, pkgs: 2}, allowed: nothing, revision: 3, note: "come from the package list in its database (revision 3), which names 2 packages, but none of their templates is available here: still loading"},
		{name: "one package, nothing available", packages: fakePackages{rev: 3, pkgs: 1}, allowed: nothing, revision: 3, note: "which names 1 package, but its template is not available here"},
		{name: "latest names none, an older revision served", packages: fakePackages{rev: 3, latest: 4}, allowed: nothing, revision: 3, note: "serves package list revision 3 and is taking up revision 4", absent: "names none"},
		{name: "first list not yet published", packages: fakePackages{latest: 5, pkgs: 2}, allowed: nothing, note: "serves no package list yet and is taking up revision 5", absent: "feanor packages"},
		{name: "refresh catching up", packages: fakePackages{rev: 3, latest: 6, pkgs: 2}, allowed: nothing, revision: 3, note: "serves package list revision 3 and is taking up revision 6", absent: "feanor packages"},
		{name: "file", packages: fileList{pkgs: 1}, listed: 1},
		{name: "file naming none", packages: fileList{}, allowed: nothing, note: "come from its packages file, which names none. Tell the user an administrator must add one: a reference added to the packages file (or the ConfigMap it is mounted from)."},
		{name: "file unreadable", packages: fileList{unreadable: true, pkgs: 2}, allowed: nothing, note: "come from its packages file, which it can't use right now"},
		{name: "file, nothing available", packages: fileList{pkgs: 2}, allowed: nothing, note: "come from its packages file, which names 2 packages, but none", absent: "revision"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, _, _, _ := newService(t)
			svc.Packages, svc.Allowed = tc.packages, tc.allowed
			l, err := svc.ListTemplates(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if l.Revision != tc.revision || len(l.Templates) != tc.listed {
				t.Errorf("revision %d with %d templates; want %d with %d", l.Revision, len(l.Templates), tc.revision, tc.listed)
			}
			if tc.note == "" && l.Note != "" || !strings.Contains(l.Note, tc.note) {
				t.Errorf("note = %q; want one containing %q", l.Note, tc.note)
			}
			if tc.absent != "" && strings.Contains(l.Note, tc.absent) {
				t.Errorf("note = %q; want one without %q", l.Note, tc.absent)
			}
		})
	}
}

// defaultingSource is a mapSource that names def as each template's default.
type defaultingSource struct {
	*mapSource
	def string
}

func (d defaultingSource) IsDefault(t *templates.Template) bool { return t.Manifest.Version == d.def }

// movingPackages serves a revision that a read through movingSource
// advances, as a list published while a preview renders.
type movingPackages struct{ rev int64 }

func (m *movingPackages) Revision() int64 { return m.rev }

func (m *movingPackages) CheckPreview(context.Context, preview.Record) error { return nil }

func (m *movingPackages) Readable() bool { return true }

func (m *movingPackages) Packages() int { return 1 }

func (m *movingPackages) Describe() (where, add string) { return "", "" }

func (m *movingPackages) Latest() int64 { return m.rev }

type movingSource struct {
	*mapSource
	p   *movingPackages
	set int64 // the revision a Get publishes
}

func (m movingSource) Get(ctx context.Context, ref string) (*templates.Template, error) {
	t, err := m.mapSource.Get(ctx, ref)
	m.p.rev = m.set
	return t, err
}

// A preview records the revision served before the template was read, so a
// list published after it (a remove, say) is still in the history checked
// from there; with none served before, the revision the read made current.
func TestPreviewRecordsRevisionBeforeTheTemplate(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name            string
		before, publish int64
		want            int64
	}{
		{"published during the read", 4, 5, 4},
		{"none served before", 0, 3, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, src, _, _ := newService(t)
			store := preview.NewMemoryStore()
			svc.Previews = store
			p := &movingPackages{rev: tc.before}
			svc.Packages = p
			svc.Templates = movingSource{mapSource: src, p: p, set: tc.publish}
			pv, err := svc.Preview(ctx, who, "svc", in2("billing"), PreviewOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if rec, err := store.GetPreview(ctx, pv.PreviewID, svc.Now()); err != nil || rec.Revision != tc.want {
				t.Errorf("stored preview = %+v, %v; want revision %d", rec, err, tc.want)
			}
		})
	}
}
