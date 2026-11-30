package scaffold

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	require.NoError(t, err)
	require.True(t, preview.ValidID(pv.PreviewID), "preview ID %q isn't a stored preview's", pv.PreviewID)
	b := &Service{
		Templates: src, Catalog: store, Providers: map[string]gitprovider.Provider{"local": gitprovider.Local{Root: out}},
		DefaultProvider: "local", Now: a.Now, Previews: shared,
	}
	_, err = b.Create(ctx, who, pv.PreviewID)
	require.NoError(t, err, "create on the other replica")
	// A replica with its own store has never seen it.
	c := &Service{Templates: src, Catalog: store, Providers: b.Providers, DefaultProvider: "local", Now: a.Now}
	_, err = c.Create(ctx, who, pv.PreviewID)
	assert.ErrorIs(t, err, ErrBadPreview, "create on a replica without the preview")
}

// A preview is creatable for preview.Lifetime, and a download link made
// from it re-renders it for the link's lifetime, beyond that.
func TestPreviewLifetime(t *testing.T) {
	ctx := t.Context()
	svc, _, _, _ := newService(t)
	clk := &clock{svc.Now()}
	svc.Now = clk.now
	pv, err := svc.Preview(ctx, who, "svc", in2("billing"), PreviewOptions{})
	require.NoError(t, err)
	clk.t = clk.t.Add(preview.Lifetime + time.Second)
	_, err = svc.Create(ctx, who, pv.PreviewID)
	require.ErrorIs(t, err, ErrBadPreview, "create after the lifetime")
	require.ErrorIs(t, err, preview.ErrExpired, "create after the lifetime")
	_, err = svc.Create(ctx, who, preview.NewID())
	assert.ErrorIs(t, err, ErrBadPreview, "create from an unknown preview")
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
	require.NoError(t, err)
	_, err = svc.Create(ctx, who, pv.PreviewID)
	require.NoError(t, err)
	// Past the preview's hour, but within the link's lifetime.
	clk.t = clk.t.Add(5 * time.Hour)
	_, err = svc.Deliver(ctx, pv.PreviewID, "dev")
	require.NoError(t, err, "Deliver within the link's lifetime")
	// The link kept the preview, but create_project still holds it to an hour.
	_, err = svc.Create(ctx, who, pv.PreviewID)
	require.ErrorIs(t, err, preview.ErrExpired, "create from a kept preview past its hour")
	clk.t = dp.expires
	_, err = svc.Deliver(ctx, pv.PreviewID, "dev")
	assert.ErrorIs(t, err, ErrBadPreview, "Deliver once the link expired")
}

func TestPreviewBound(t *testing.T) {
	ctx := t.Context()
	svc, _, _, _ := newService(t)
	svc.MaxPreviews = -1 // not positive: the default bound
	_, err := svc.Preview(ctx, who, "svc", in2("zero"), PreviewOptions{})
	require.NoError(t, err, "with MaxPreviews -1")
	svc.MaxPreviews = 2
	_, err = svc.Preview(ctx, who, "svc", in2("one"), PreviewOptions{})
	require.NoError(t, err)
	_, err = svc.Preview(ctx, who, "svc", in2("two"), PreviewOptions{})
	assert.ErrorIs(t, err, preview.ErrTooMany, "past the bound")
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
	require.NoError(t, err)
	// A new build is published; Get no longer serves the previewed one.
	next := newFS()
	next["files/NEW.md"] = next["files/README.md.tmpl"]
	src.builds = append(src.builds, next)
	_, err = bs.Get(ctx, "svc@"+pv.Digest)
	require.Error(t, err, "the test source still serves the old build")
	_, err = svc.Create(ctx, who, pv.PreviewID)
	require.NoError(t, err)
	require.Equal(t, 1, bs.calls, "GetBuild calls; want the previewed build fetched")

	pv2, err := svc.Preview(ctx, who, "svc", in2("ledger"), PreviewOptions{})
	require.NoError(t, err)
	bs.revoked = true
	_, err = svc.Create(ctx, who, pv2.PreviewID)
	assert.ErrorIs(t, err, ErrTemplateChanged, "create once revoked")
}

// A pv2_ ID from the previous release still works while its build is
// current, and has nothing stored to keep.
func TestPV2PreviewWhileCurrent(t *testing.T) {
	ctx := t.Context()
	svc, src, _, _ := newService(t)
	cur, err := src.Get(ctx, "svc")
	require.NoError(t, err)
	id, err := encodePreview(previewToken{V: previewVersion, Template: "svc", Version: "1.0.0", Digest: cur.Digest, Inputs: in2("billing"), Provider: "local"})
	require.NoError(t, err)
	_, err = svc.Create(ctx, who, id)
	assert.NoError(t, err, "create from a current pv2_ ID")
}

// onRequestSource is a mapSource whose builds load only when asked for by
// version, as oci.Source loads a non-default version: until then, a digest
// finds nothing.
type onRequestSource struct {
	*mapSource
	loaded  bool
	loadErr error // what asking by version answers instead, when set
}

func (o *onRequestSource) Get(ctx context.Context, ref string) (*templates.Template, error) {
	if _, version, _ := strings.Cut(ref, "@"); strings.HasPrefix(version, templates.DigestPrefix) && !o.loaded {
		return nil, fmt.Errorf("%w: %s", templates.ErrTemplateNotFound, ref)
	}
	if ref == "svc@1.0.0" {
		if o.loadErr != nil {
			return nil, o.loadErr
		}
		o.loaded = true
	}
	return o.mapSource.Get(ctx, ref)
}

// A pv2_ ID made on a replica that had loaded its version creates on one
// that loads it only on request, and only for the content it previewed.
func TestPV2PreviewOfAVersionLoadedOnRequest(t *testing.T) {
	ctx := t.Context()
	svc, src, _, _ := newService(t)
	cur, err := src.Get(ctx, "svc")
	require.NoError(t, err)
	id, err := encodePreview(previewToken{V: previewVersion, Template: "svc", Version: "1.0.0", Digest: cur.Digest, Inputs: in2("billing"), Provider: "local"})
	require.NoError(t, err)
	svc.Templates = &onRequestSource{mapSource: src}
	_, err = svc.Create(ctx, who, id)
	require.NoError(t, err, "create from a pv2_ ID of a version loaded on request")

	other, err := encodePreview(previewToken{V: previewVersion, Template: "svc", Version: "1.0.0", Digest: "sha256:" + strings.Repeat("0", 64), Inputs: in2("ledger"), Provider: "local"})
	require.NoError(t, err)
	svc.Templates = &onRequestSource{mapSource: src}
	_, err = svc.Create(ctx, who, other)
	require.ErrorIs(t, err, templates.ErrTemplateNotFound, "the version loaded, but with other content")

	// Still loading: the create says so, rather than to preview again.
	svc.Templates = &onRequestSource{mapSource: src, loadErr: errors.New("svc@1.0.0 is still loading; try again shortly")}
	_, err = svc.Create(ctx, who, id)
	require.ErrorContains(t, err, "still loading")
	require.NotErrorIs(t, err, ErrTemplateChanged, "still loading")

	// Failed: the create says why, rather than to preview again.
	svc.Templates = &onRequestSource{mapSource: src, loadErr: errors.New("svc@1.0.0 failed to load: unauthorized")}
	_, err = svc.Create(ctx, who, id)
	require.ErrorContains(t, err, "unauthorized")
	require.NotErrorIs(t, err, ErrTemplateChanged, "failed")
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
	require.NoError(t, err)
	rec, err := store.GetPreview(ctx, pv.PreviewID, svc.Now())
	require.NoError(t, err)
	require.Equal(t, int64(7), rec.Revision, "stored preview's revision")
	_, err = svc.Create(ctx, who, pv.PreviewID)
	require.NoError(t, err)
	require.Equal(t, pv.PreviewID, seen.ID, "want the preview checked")

	pv2, err := svc.Preview(ctx, who, "svc", in2("ledger"), PreviewOptions{})
	require.NoError(t, err)
	svc.Packages = fakePackages{rev: 8, revoke: func(preview.Record) error {
		return fmt.Errorf("%w: svc@1.0.0 was removed from the package list", templates.ErrTemplateNotFound)
	}}
	_, err = svc.Create(ctx, who, pv2.PreviewID)
	require.ErrorIs(t, err, ErrTemplateChanged, "create once revoked")
	assert.ErrorContains(t, err, "removed", "create once revoked")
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
	require.NoError(t, err)
	list := l.Templates
	require.Len(t, list, 2)
	require.Equal(t, "1.0.0", list[0].Version, "want 1.0.0 first")
	require.True(t, list[0].Default, "want 1.0.0 as the default")
	require.False(t, list[1].Default, "want 0.9.0 not the default")
	svc.Templates = defaultingSource{mapSource: src, def: "0.9.0"}
	l, err = svc.ListTemplates(ctx)
	require.NoError(t, err)
	list = l.Templates
	require.Len(t, list, 2)
	assert.Equal(t, "0.9.0", list[0].Version, "want the source's default first")
	assert.True(t, list[0].Default, "want the source's default first")
	assert.False(t, list[1].Default, "want the source's default first")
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
			require.NoError(t, err)
			assert.Equal(t, tc.revision, l.Revision)
			assert.Len(t, l.Templates, tc.listed)
			if tc.note == "" {
				assert.Empty(t, l.Note)
			}
			assert.Contains(t, l.Note, tc.note)
			if tc.absent != "" {
				assert.NotContains(t, l.Note, tc.absent)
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
			require.NoError(t, err)
			rec, err := store.GetPreview(ctx, pv.PreviewID, svc.Now())
			require.NoError(t, err)
			assert.Equal(t, tc.want, rec.Revision, "stored preview's revision")
		})
	}
}

// unloadingSource is a mapSource that also lists versions it loads only on
// request.
type unloadingSource struct {
	*mapSource
	unloaded []templates.Unloaded
}

func (u unloadingSource) Unloaded() []templates.Unloaded { return u.unloaded }

// list_templates names a version loaded only on request with loaded false
// and no files' details, after the loaded ones, and only when allowed.
func TestListTemplatesUnloadedVersions(t *testing.T) {
	svc, src, _, _ := newService(t)
	svc.Templates = unloadingSource{mapSource: src, unloaded: []templates.Unloaded{{Name: "svc", Version: "2.0.0"}, {Name: "other", Version: "1.0.0"}}}
	svc.Allowed = []string{"svc"}
	l, err := svc.ListTemplates(t.Context())
	require.NoError(t, err)
	require.Len(t, l.Templates, 2, "the loaded svc and its unloaded 2.0.0; other isn't allowed")
	loaded, unloaded := l.Templates[0], l.Templates[1]
	assert.Equal(t, "1.0.0", loaded.Version)
	assert.True(t, loaded.Loaded)
	assert.NotEmpty(t, loaded.Digest)
	assert.Equal(t, TemplateInfo{Name: "svc", Version: "2.0.0", Inputs: []templates.Input{}}, unloaded)
	assert.Empty(t, l.Note, "something is listed")
}
