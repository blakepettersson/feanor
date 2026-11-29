package scaffold

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blakepettersson/feanor/internal/catalog"
	"github.com/blakepettersson/feanor/internal/gitprovider"
	"github.com/blakepettersson/feanor/internal/principal"
	"github.com/blakepettersson/feanor/internal/templates"
)

// mapSource serves in-memory builds of one template, newest last. Editing a
// build simulates changing a template in place; appending one simulates
// publishing a new build while the source still holds the old one.
type mapSource struct {
	builds []fstest.MapFS
	origin templates.Origin // set on every template, as a registry source would
}

func (m *mapSource) List(context.Context) ([]*templates.Template, error) {
	var out []*templates.Template
	for _, b := range slices.Backward(m.builds) {
		t, err := templates.Load(b)
		if err != nil {
			return nil, err
		}
		t.Origin = m.origin
		out = append(out, t)
	}
	return out, nil
}

func (m *mapSource) Get(ctx context.Context, ref string) (*templates.Template, error) {
	name, v, _ := strings.Cut(ref, "@")
	all, err := m.List(ctx)
	if err != nil {
		return nil, err
	}
	for _, t := range all {
		if t.Manifest.Name == name && (v == "" || v == t.Digest || v == t.Manifest.Version) {
			return t, nil
		}
	}
	return nil, fmt.Errorf("%w: %s", templates.ErrTemplateNotFound, ref)
}

func newFS() fstest.MapFS {
	return fstest.MapFS{
		"feanor.json": {Data: []byte(`{
			"name": "svc", "version": "1.0.0",
			"inputs": [
				{"name": "name", "type": "string", "required": true},
				{"name": "owner", "type": "string", "required": true}
			],
			"repo": {"name": "{{ .name }}"}
		}`)},
		"files/README.md.tmpl": {Data: []byte("# {{ .name }}\n")},
	}
}

func newService(t *testing.T) (*Service, *mapSource, *catalog.MemoryStore, string) {
	t.Helper()
	src := &mapSource{builds: []fstest.MapFS{newFS()}}
	store := catalog.NewMemoryStore()
	// The catalog's clock is the service's, so drafts expire by test time.
	store.Now = func() time.Time { return time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC) }
	out := t.TempDir()
	return &Service{
		Templates:       src,
		Catalog:         store,
		Providers:       map[string]gitprovider.Provider{"local": gitprovider.Local{Root: out}},
		DefaultProvider: "local",
		DraftTTL:        30 * 24 * time.Hour,
		Now:             func() time.Time { return time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC) },
	}, src, store, out
}

var who = principal.Principal{Subject: "dev"}

func TestPreviewThenCreate(t *testing.T) {
	ctx := t.Context()
	svc, _, store, out := newService(t)

	pv, err := svc.Preview(ctx, who, "svc", map[string]any{"name": "billing", "owner": "team-pay"}, PreviewOptions{})
	require.NoError(t, err, "Preview")
	assert.Equal(t, "# billing\n", pv.KeyFiles["README.md"], "key files = %v", pv.KeyFiles)
	_, err = os.Stat(filepath.Join(out, "billing"))
	require.ErrorIs(t, err, os.ErrNotExist, "preview must not write anything")

	created, err := svc.Create(ctx, who, pv.PreviewID)
	p := created.Project
	require.NoError(t, err, "Create")
	assert.Equal(t, "team-pay", p.Owner)
	assert.Equal(t, "svc", p.TemplateName)
	assert.Equal(t, "dev", p.CreatedBy)
	assert.Equal(t, catalog.SourceFeanor, p.Source)
	b, err := os.ReadFile(filepath.Join(out, "billing", "README.md"))
	require.NoError(t, err)
	assert.Equal(t, "# billing\n", string(b), "README")
	_, err = os.Stat(filepath.Join(out, "billing", templates.AnswersPath))
	require.NoError(t, err, "answers file missing")
	got, _ := store.ListProjects(ctx, catalog.Filter{TemplateName: "svc"})
	assert.Len(t, got, 1, "projects in the catalog")
	a := store.Audit()
	require.Len(t, a, 1)
	assert.Equal(t, "project.create", a[0].Action)

	// A second create with the same name is refused at preview time.
	_, err = svc.Preview(ctx, who, "svc", map[string]any{"name": "billing", "owner": "x"}, PreviewOptions{})
	require.ErrorIs(t, err, ErrNameTaken)
	// So is the name of a project discovery marked gone: it keeps its
	// name in the catalog, so registering a new one would fail after the
	// repository was made.
	require.NoError(t, store.PutProject(ctx, catalog.Project{ID: "prj_gone", Name: "ledger", Owner: "x", RepoURL: "https://github.com/acme/ledger", State: catalog.StateGone}))
	_, err = svc.Preview(ctx, who, "svc", map[string]any{"name": "ledger", "owner": "x"}, PreviewOptions{})
	require.ErrorIs(t, err, ErrNameTaken, "a gone project's name")
	assert.ErrorContains(t, err, "no longer finds", "a gone project's name")
}

func TestCreateRefusesChangedTemplate(t *testing.T) {
	ctx := t.Context()
	svc, src, _, _ := newService(t)
	pv, err := svc.Preview(ctx, who, "svc", map[string]any{"name": "a", "owner": "o"}, PreviewOptions{})
	require.NoError(t, err)
	src.builds[0]["files/README.md.tmpl"] = &fstest.MapFile{Data: []byte("changed")}
	_, err = svc.Create(ctx, who, pv.PreviewID)
	require.ErrorIs(t, err, ErrTemplateChanged)
}

// A preview ID is caller-supplied: one whose digest is missing or is really a
// version must not resolve to whatever the source serves for it.
func TestCreateRefusesForgedDigest(t *testing.T) {
	ctx := t.Context()
	svc, _, _, out := newService(t)
	for _, tc := range []struct {
		name   string
		digest string
		want   error
	}{
		{"no digest", "", ErrBadPreview},
		{"a version", "1.0.0", ErrBadPreview},
		{"another digest", "sha256:" + strings.Repeat("0", 64), ErrTemplateChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, err := encodePreview(previewToken{V: previewVersion, Provider: "local", Template: "svc", Version: "1.0.0", Digest: tc.digest, Inputs: map[string]any{"name": "forged", "owner": "o"}})
			require.NoError(t, err)
			_, err = svc.Create(ctx, who, id)
			require.ErrorIs(t, err, tc.want, "digest %q", tc.digest)
		})
	}
	_, err := os.Stat(filepath.Join(out, "forged"))
	assert.ErrorIs(t, err, os.ErrNotExist, "a forged preview must not create anything")
}

// A new build of the same version must not stop a preview of the old build
// from being created, as long as the source still has it.
func TestCreateUsesPreviewedBuild(t *testing.T) {
	ctx := t.Context()
	svc, src, _, out := newService(t)
	pv, err := svc.Preview(ctx, who, "svc", map[string]any{"name": "a", "owner": "o"}, PreviewOptions{})
	require.NoError(t, err)
	rebuilt := newFS()
	rebuilt["files/README.md.tmpl"] = &fstest.MapFile{Data: []byte("rebuilt")}
	src.builds = append(src.builds, rebuilt)

	created, err := svc.Create(ctx, who, pv.PreviewID)
	p := created.Project
	require.NoError(t, err, "Create")
	assert.Equal(t, pv.Digest, p.TemplateDigest, "registered digest")
	b, err := os.ReadFile(filepath.Join(out, "a", "README.md"))
	require.NoError(t, err)
	assert.Equal(t, "# a\n", string(b), "README; want the previewed build")
	// A fresh preview picks up the new build.
	pv2, err := svc.Preview(ctx, who, "svc", map[string]any{"name": "b", "owner": "o"}, PreviewOptions{})
	require.NoError(t, err)
	assert.NotEqual(t, pv.Digest, pv2.Digest, "second preview digest; want the new build")
}

// looseSource ignores the part of a ref after "@", like a Source that
// resolves digests by tag would, and serves the newest build.
type looseSource struct{ *mapSource }

func (l looseSource) Get(ctx context.Context, ref string) (*templates.Template, error) {
	name, _, _ := strings.Cut(ref, "@")
	return l.mapSource.Get(ctx, name)
}

// Create checks the digest itself, so a Source that hands back a different
// build for a digest ref cannot get it created.
func TestCreateRefusesLooselyResolvedDigest(t *testing.T) {
	ctx := t.Context()
	svc, src, _, out := newService(t)
	svc.Templates = looseSource{src}
	pv, err := svc.Preview(ctx, who, "svc", map[string]any{"name": "a", "owner": "o"}, PreviewOptions{})
	require.NoError(t, err)
	rebuilt := newFS()
	rebuilt["files/README.md.tmpl"] = &fstest.MapFile{Data: []byte("rebuilt")}
	src.builds = append(src.builds, rebuilt)

	_, err = svc.Create(ctx, who, pv.PreviewID)
	require.ErrorIs(t, err, ErrTemplateChanged)
	_, err = os.Stat(filepath.Join(out, "a"))
	assert.ErrorIs(t, err, os.ErrNotExist, "a mismatched build must not create anything")
}

func TestAllowList(t *testing.T) {
	svc, _, _, _ := newService(t)
	svc.Allowed = []string{"other"}
	_, err := svc.Preview(t.Context(), who, "svc", nil, PreviewOptions{})
	require.ErrorIs(t, err, ErrNotAllowed)
	list, err := svc.ListTemplates(t.Context())
	require.NoError(t, err)
	assert.Empty(t, list.Templates, "allow-list not applied to ListTemplates")
	assert.Empty(t, list.Note, "a note with no package list")
}

func TestBadPreviewID(t *testing.T) {
	svc, _, _, _ := newService(t)
	for _, id := range []string{"", "nope", "pv1_!!!", "pv1_e30"} {
		_, err := svc.Create(t.Context(), who, id)
		assert.ErrorIs(t, err, ErrBadPreview, "%q", id)
	}
}

func TestCreateAuditRecordsThePackage(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name   string
		origin templates.Origin
		want   map[string]any // keys absent from want must be absent
	}{
		{"directory", templates.Origin{}, map[string]any{}},
		{
			"unsigned package",
			templates.Origin{Repository: "reg.test/acme/svc", ManifestDigest: "sha256:aaa"},
			map[string]any{"package_repository": "reg.test/acme/svc", "manifest_digest": "sha256:aaa"},
		},
		{
			"signed package",
			templates.Origin{Repository: "reg.test/acme/svc", ManifestDigest: "sha256:bbb", Signer: "https://github.com/acme/ci"},
			map[string]any{"package_repository": "reg.test/acme/svc", "manifest_digest": "sha256:bbb", "signer": "https://github.com/acme/ci"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, src, store, _ := newService(t)
			src.origin = tc.origin
			pv, err := svc.Preview(ctx, who, "svc", map[string]any{"name": "a", "owner": "o"}, PreviewOptions{})
			require.NoError(t, err)
			_, err = svc.Create(ctx, who, pv.PreviewID)
			require.NoError(t, err)
			a := store.Audit()
			require.Len(t, a, 1)
			for _, k := range []string{"package_repository", "manifest_digest", "signer"} {
				got, ok := a[0].Details[k]
				want, wantOK := tc.want[k]
				assert.Equal(t, wantOK, ok, "details[%q] present", k)
				assert.Equal(t, want, got, "details[%q]", k)
			}
		})
	}
}

// fakeProvider records where it was asked to create, and plans a fixed
// destination with one warning.
type fakeProvider struct {
	kind    string
	created []gitprovider.Options
	fail    error // returned by CreateRepository when set
}

func (f *fakeProvider) Plan(_ context.Context, spec templates.RepoSpec, _ []templates.File, opts gitprovider.Options) (gitprovider.Destination, error) {
	return gitprovider.Destination{Location: f.kind + ":" + opts.Directory + "/" + spec.Name, Warnings: []string{f.kind + " warning"}}, nil
}

func (f *fakeProvider) CreateRepository(_ context.Context, spec templates.RepoSpec, _ []templates.File, opts gitprovider.Options) (gitprovider.Repository, error) {
	f.created = append(f.created, opts)
	if f.fail != nil {
		return gitprovider.Repository{}, f.fail
	}
	return gitprovider.Repository{FullName: spec.Name, URL: f.kind + "://" + spec.Name}, nil
}

func (f *fakeProvider) Describe() gitprovider.Description {
	return gitprovider.Description{Kind: f.kind, Where: f.kind + " place"}
}

// failPut is a catalog whose PutProject always fails.
type failPut struct{ catalog.Store }

func (failPut) PutProject(context.Context, catalog.Project) error { return errors.New("catalog down") }

func TestProviders(t *testing.T) {
	ctx := t.Context()
	svc, _, store, _ := newService(t)
	local, gh := &fakeProvider{kind: "local"}, &fakeProvider{kind: "github"}
	svc.Providers = map[string]gitprovider.Provider{"disk": local, "work": gh}
	svc.DefaultProvider = "work"
	in := func(name string) map[string]any { return map[string]any{"name": name, "owner": "o"} }

	// The default first, then by name.
	providers := svc.ListProviders()
	require.Len(t, providers, 2)
	assert.Equal(t, "work", providers[0].Name)
	assert.True(t, providers[0].Default, "work is the default")
	assert.Equal(t, "disk", providers[1].Name)
	assert.Equal(t, "local place", providers[1].Where)

	// Chosen at preview, shown there, and used by create with the directory.
	pv, err := svc.Preview(ctx, who, "svc", in("chosen"), PreviewOptions{Provider: "disk", Directory: "/code"})
	require.NoError(t, err)
	assert.Equal(t, "disk", pv.Provider)
	assert.Equal(t, "local:/code/chosen", pv.Destination)
	assert.Equal(t, []string{"local warning"}, pv.Warnings)
	_, err = svc.Create(ctx, who, pv.PreviewID)
	require.NoError(t, err)
	require.Len(t, local.created, 1, "want one created on disk")
	assert.Equal(t, "/code", local.created[0].Directory)
	assert.Empty(t, gh.created, "created on work")
	a := store.Audit()
	assert.Equal(t, "disk", a[len(a)-1].Details["provider"], "audit")

	// No provider named: the default.
	pv, err = svc.Preview(ctx, who, "svc", in("defaulted"), PreviewOptions{})
	require.NoError(t, err, "default preview")
	require.Equal(t, "work", pv.Provider, "default preview")
	_, err = svc.Create(ctx, who, pv.PreviewID)
	require.NoError(t, err, "default create")
	assert.Len(t, gh.created, 1, "default create")

	// A failed create is audited with the provider it went to.
	pv, err = svc.Preview(ctx, who, "svc", in("broken"), PreviewOptions{Provider: "disk"})
	require.NoError(t, err)
	local.fail = errors.New("disk full")
	_, err = svc.Create(ctx, who, pv.PreviewID)
	require.Error(t, err, "want the provider's error")
	local.fail = nil
	a = store.Audit()
	assert.Equal(t, "project.create_failed", a[len(a)-1].Action, "failed-create audit")
	assert.Equal(t, "disk", a[len(a)-1].Details["provider"], "failed-create audit")

	// So is one whose repository was made but couldn't be registered.
	pv, err = svc.Preview(ctx, who, "svc", in("unregistered"), PreviewOptions{Provider: "disk"})
	require.NoError(t, err)
	svc.Catalog = failPut{store}
	_, err = svc.Create(ctx, who, pv.PreviewID)
	require.Error(t, err, "want the catalog's error")
	svc.Catalog = store
	a = store.Audit()
	assert.Equal(t, "project.register_failed", a[len(a)-1].Action, "failed-register audit")
	assert.Equal(t, "disk", a[len(a)-1].Details["provider"], "failed-register audit")
	assert.Equal(t, pv.Template+"@"+pv.Version, a[len(a)-1].Details["template"], "failed-register audit")

	// An unknown provider names the configured ones.
	_, err = svc.Preview(ctx, who, "svc", in("x"), PreviewOptions{Provider: "nope"})
	require.ErrorIs(t, err, ErrUnknownProvider, "unknown provider")
	require.ErrorContains(t, err, "disk, work", "unknown provider")

	// A provider removed between preview and create: refused, not redirected.
	pv, err = svc.Preview(ctx, who, "svc", in("orphan"), PreviewOptions{Provider: "disk"})
	require.NoError(t, err)
	delete(svc.Providers, "disk")
	_, err = svc.Create(ctx, who, pv.PreviewID)
	require.ErrorIs(t, err, ErrUnknownProvider, "create after the provider went")
	require.ErrorContains(t, err, "preview again", "create after the provider went")
	assert.Len(t, gh.created, 1, "redirected to the default")

	// Caller-controlled sizes are bounded.
	_, err = svc.Preview(ctx, who, "svc", in("x"), PreviewOptions{Directory: "/" + strings.Repeat("a", maxDirectory)})
	require.Error(t, err, "an oversized directory was accepted")
	// ... including in a pv2_ preview ID the caller made itself, which
	// Preview never saw.
	forged, err := encodePreview(previewToken{
		V: previewVersion, Template: pv.Template, Version: pv.Version, Digest: pv.Digest, Inputs: pv.Inputs,
		Provider: "disk", Directory: "/" + strings.Repeat("b", maxDirectory),
	})
	require.NoError(t, err)
	svc.Providers["disk"] = gitprovider.Local{Root: t.TempDir()}
	_, err = svc.Create(ctx, who, forged)
	assert.ErrorIs(t, err, ErrBadPreview, "forged oversized directory")
}

// Preview IDs from before providers could be chosen are refused: a replica
// reading one can't know where it was meant to go.
func TestOldPreviewIDsAreRefused(t *testing.T) {
	svc, _, _, _ := newService(t)
	old, err := json.Marshal(map[string]any{"v": 1, "t": "svc", "ver": "1.0.0", "d": "sha256:" + strings.Repeat("0", 64), "i": map[string]any{}})
	require.NoError(t, err)
	for _, id := range []string{"pv1_" + base64.RawURLEncoding.EncodeToString(old), "pv2_" + base64.RawURLEncoding.EncodeToString(old)} {
		_, err := svc.Create(t.Context(), who, id)
		assert.ErrorIs(t, err, ErrBadPreview, "%.8s…", id)
	}
}

// downloadProvider stands in for the client provider: it creates nothing
// and returns a download, and its plan carries an archive digest.
type downloadProvider struct {
	created []gitprovider.Options
	expires time.Time // when links expire; zero means an hour after the test clock's start
}

func (*downloadProvider) Plan(_ context.Context, spec templates.RepoSpec, files []templates.File, _ gitprovider.Options) (gitprovider.Destination, error) {
	return gitprovider.Destination{Location: spec.Name + " on your machine", ArchiveDigest: fmt.Sprintf("sha256:%d-files", len(files))}, nil
}

func (d *downloadProvider) CreateRepository(_ context.Context, _ templates.RepoSpec, files []templates.File, opts gitprovider.Options) (gitprovider.Repository, error) {
	d.created = append(d.created, opts)
	return gitprovider.Repository{Download: &gitprovider.Download{
		URL: "https://feanor.example/deliveries/x", Digest: fmt.Sprintf("sha256:%d-files", len(files)),
		Command: "( true )", ExpiresAt: cmp.Or(d.expires, time.Date(2026, 11, 22, 1, 0, 0, 0, time.UTC)),
	}}, nil
}

func (*downloadProvider) Describe() gitprovider.Description {
	return gitprovider.Description{Kind: "client", Where: "your machine"}
}

func TestCreateHandsBackADownload(t *testing.T) {
	ctx := t.Context()
	svc, src, store, _ := newService(t)
	src.origin = templates.Origin{Repository: "reg.test/acme/svc", ManifestDigest: "sha256:ccc", Signer: "https://github.com/acme/ci"}
	dp := &downloadProvider{}
	svc.Providers = map[string]gitprovider.Provider{"laptop": dp}
	svc.DefaultProvider = "laptop"

	pv, err := svc.Preview(ctx, who, "svc", map[string]any{"name": "ledger", "owner": "o"}, PreviewOptions{Directory: "/code"})
	require.NoError(t, err)
	assert.True(t, strings.HasSuffix(pv.ArchiveDigest, "-files"), "preview archive digest = %q, want the plan's", pv.ArchiveDigest)
	assert.NotEqual(t, "sha256:0-files", pv.ArchiveDigest, "want the plan's, from the rendered files")
	c, err := svc.Create(ctx, who, pv.PreviewID)
	require.NoError(t, err)
	require.NotNil(t, c.Download, "created = %+v", c)
	require.Equal(t, pv.ArchiveDigest, c.Download.Digest)
	require.Empty(t, c.Project.ID)
	require.NotNil(t, c.Warnings)
	// The provider gets the preview ID to render the archive again from.
	require.Len(t, dp.created, 1, "provider options")
	assert.Equal(t, pv.PreviewID, dp.created[0].Preview, "provider options")
	assert.Equal(t, "/code", dp.created[0].Directory, "provider options")
	registered, _ := store.ListProjects(ctx, catalog.Filter{})
	assert.Empty(t, registered, "a download registered a project")
	a := store.Audit()
	require.Len(t, a, 1)
	assert.Equal(t, "project.delivery_created", a[0].Action)
	assert.Equal(t, pv.ArchiveDigest, a[0].Details["archive_digest"])
	assert.Equal(t, "laptop", a[0].Details["provider"])

	// Deliver renders the same preview again, as the download does, and
	// Register records a draft that holds the name.
	d, err := svc.Deliver(ctx, pv.PreviewID, "dev")
	require.NoError(t, err, "Deliver")
	require.Equal(t, pv.ArchiveDigest, fmt.Sprintf("sha256:%d-files", len(d.Files)), "Deliver's files")
	_, err = svc.Deliver(ctx, "pv2_garbage", "dev")
	require.ErrorIs(t, err, ErrBadPreview, "Deliver(garbage)")
	require.NoError(t, d.Register(ctx))
	got, _ := store.ListProjects(ctx, catalog.Filter{Name: "ledger"})
	require.Len(t, got, 1)
	require.Equal(t, catalog.StateClient, got[0].State)
	require.Empty(t, got[0].RepoURL)
	require.Equal(t, "dev", got[0].CreatedBy)
	require.Equal(t, "o", got[0].Owner)
	require.NotNil(t, got[0].DraftExpiresAt)
	require.WithinDuration(t, svc.now().Add(svc.DraftTTL), *got[0].DraftExpiresAt, 0)
	// The draft's audit event says which package it came from, as a create's does.
	var drafted map[string]any
	for _, e := range store.Audit() {
		if e.Action == "project.draft" {
			drafted = e.Details
		}
	}
	assert.Equal(t, "sha256:ccc", drafted["manifest_digest"], "draft audit")
	assert.Equal(t, "reg.test/acme/svc", drafted["package_repository"], "draft audit")
	assert.Equal(t, "https://github.com/acme/ci", drafted["signer"], "draft audit")
	// The draft holds the name: another preview, create or download of it fails.
	_, err = svc.Preview(ctx, who, "svc", map[string]any{"name": "ledger", "owner": "o"}, PreviewOptions{Directory: "/code"})
	require.ErrorIs(t, err, ErrNameTaken, "preview of a drafted name")
	require.ErrorContains(t, err, "link_repo", "preview of a drafted name")
	_, err = svc.Deliver(ctx, pv.PreviewID, "dev")
	require.ErrorIs(t, err, ErrNameTaken, "deliver of a drafted name")
	assert.ErrorIs(t, d.Register(ctx), ErrNameTaken, "registering twice")
}

// readerProvider is a provider that can read one repository's answers.
type readerProvider struct {
	fakeProvider
	host    string
	answers []byte
	err     error
}

func (r *readerProvider) Owns(repoURL string) bool {
	return strings.HasPrefix(repoURL, "https://"+r.host+"/")
}

func (r *readerProvider) ReadFile(_ context.Context, _, path string) ([]byte, error) {
	if path != templates.AnswersPath {
		return nil, fmt.Errorf("unexpected path %s", path)
	}
	return r.answers, r.err
}

func TestLinkRepo(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC)
	draftService := func(t *testing.T) (*Service, *catalog.MemoryStore, *readerProvider, catalog.Project) {
		t.Helper()
		svc, _, store, _ := newService(t)
		store.Now = func() time.Time { return now }
		svc.DraftTTL = 30 * 24 * time.Hour
		gh := &readerProvider{host: "github.com"}
		gh.kind = "github"
		svc.Providers = map[string]gitprovider.Provider{"laptop": &downloadProvider{}, "work": gh}
		svc.DefaultProvider = "laptop"
		pv, err := svc.Preview(ctx, who, "svc", map[string]any{"name": "ledger", "owner": "o"}, PreviewOptions{Directory: "/code"})
		require.NoError(t, err)
		d, err := svc.Deliver(ctx, pv.PreviewID, "dev")
		require.NoError(t, err)
		require.NoError(t, d.Register(ctx))
		got, _ := store.ListProjects(ctx, catalog.Filter{Name: "ledger"})
		answers, _ := json.Marshal(templates.Answers{Template: got[0].TemplateName, Version: got[0].TemplateVersion, Digest: got[0].TemplateDigest, Inputs: got[0].Inputs})
		gh.answers = answers
		return svc, store, gh, got[0]
	}

	t.Run("checked through a provider", func(t *testing.T) {
		svc, store, _, draft := draftService(t)
		l, err := svc.LinkRepo(ctx, who, "Ledger", "https://github.com/acme/ledger")
		require.NoError(t, err)
		require.True(t, l.Verified, "link = %+v", l)
		require.Contains(t, l.Note, "matches")
		p, err := store.GetProject(ctx, draft.ID)
		require.NoError(t, err)
		assert.Empty(t, p.State)
		assert.Nil(t, p.DraftExpiresAt)
		assert.Equal(t, "https://github.com/acme/ledger", p.RepoURL)
		// Claimed, it no longer expires.
		store.Now = func() time.Time { return now.Add(365 * 24 * time.Hour) }
		_, err = store.GetProject(ctx, draft.ID)
		require.NoError(t, err, "a claimed project expired")
		_, err = svc.LinkRepo(ctx, who, "ledger", "https://github.com/acme/ledger")
		assert.ErrorIs(t, err, ErrNoDraft, "linking twice")
	})
	t.Run("answers that don't match", func(t *testing.T) {
		svc, store, gh, draft := draftService(t)
		gh.answers = []byte(`{"template":"svc","version":"1.0.0","digest":"sha256:other","inputs":{"name":"ledger","owner":"o"}}`)
		_, err := svc.LinkRepo(ctx, who, "ledger", "https://github.com/acme/ledger")
		require.ErrorIs(t, err, ErrRepoMismatch, "mismatch")
		readErr := errors.New("HTTP 502")
		gh.answers, gh.err = nil, readErr
		_, err = svc.LinkRepo(ctx, who, "ledger", "https://github.com/acme/ledger")
		require.ErrorIs(t, err, readErr, "read failed")
		// The verdicts themselves are TestJudgeRepo; here, that a refused
		// link leaves the draft alone.
		p, _ := store.GetProject(ctx, draft.ID)
		assert.Equal(t, catalog.StateClient, p.State, "a refused link changed the draft: %+v", p)
	})
	t.Run("a repository the provider can't see", func(t *testing.T) {
		svc, _, gh, _ := draftService(t)
		gh.err = fmt.Errorf("%w: alice/ledger", gitprovider.ErrNotReadable)
		l, err := svc.LinkRepo(ctx, who, "ledger", "https://github.com/alice/ledger")
		require.NoError(t, err)
		assert.False(t, l.Verified)
		assert.Contains(t, l.Note, "can't read")
		assert.Equal(t, "https://github.com/alice/ledger", l.Project.RepoURL)
	})
	t.Run("a host no provider reads", func(t *testing.T) {
		svc, _, _, _ := draftService(t)
		l, err := svc.LinkRepo(ctx, who, "ledger", "https://gitlab.example/acme/ledger")
		require.NoError(t, err)
		assert.False(t, l.Verified)
		assert.Contains(t, l.Note, "not checked")
		assert.Equal(t, "https://gitlab.example/acme/ledger", l.Project.RepoURL)
	})
	// The input checks themselves are TestCheckLinkInput; here, that
	// LinkRepo applies them and looks the name up.
	t.Run("refused inputs", func(t *testing.T) {
		svc, _, _, _ := draftService(t)
		_, err := svc.LinkRepo(ctx, who, "ledger", "http://github.com/acme/ledger")
		require.ErrorContains(t, err, "https URL", "an http URL")
		_, err = svc.LinkRepo(ctx, who, "other", "https://github.com/acme/other")
		require.ErrorIs(t, err, ErrNoDraft, "an unknown name")
		// An empty name would match every project in the lookup, so it must
		// be refused before it.
		_, err = svc.LinkRepo(ctx, who, " ", "https://github.com/acme/ledger")
		assert.ErrorContains(t, err, "name is required", "an empty name")
	})
	t.Run("a project with a repository isn't a draft", func(t *testing.T) {
		svc, store, _, _ := draftService(t)
		require.NoError(t, store.PutProject(ctx, catalog.Project{ID: "prj_x", Name: "billing", RepoURL: "https://github.com/acme/billing"}))
		_, err := svc.LinkRepo(ctx, who, "billing", "https://github.com/acme/elsewhere")
		require.ErrorIs(t, err, ErrNoDraft, "relinking a real project")
		assert.ErrorContains(t, err, "already linked to https://github.com/acme/billing", "relinking a real project")
	})
	t.Run("an expired draft frees its name", func(t *testing.T) {
		svc, store, _, _ := draftService(t)
		store.Now = func() time.Time { return now.Add(svc.DraftTTL) }
		_, err := svc.LinkRepo(ctx, who, "ledger", "https://github.com/acme/ledger")
		require.ErrorIs(t, err, ErrNoDraft, "an expired draft was claimed")
		assert.NoError(t, store.PutProject(ctx, catalog.Project{ID: "prj_new", Name: "ledger", RepoURL: "https://github.com/acme/ledger"}), "the name stayed taken")
	})
}

// auditFails is a catalog whose audit log can't be written.
type auditFails struct{ *catalog.MemoryStore }

func (auditFails) AppendAudit(context.Context, catalog.AuditEvent) error {
	return errors.New("postgres: connection reset")
}

// A create whose audit event can't be recorded still succeeds (the
// repository exists), and says so in the log rather than nowhere.
func TestCreateLogsAnUnrecordedAudit(t *testing.T) {
	var logged bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	ctx := t.Context()
	svc, _, store, _ := newService(t)
	svc.Catalog = auditFails{store}
	pv, err := svc.Preview(ctx, who, "svc", map[string]any{"name": "ledger", "owner": "team-pay"}, PreviewOptions{})
	require.NoError(t, err)
	_, err = svc.Create(ctx, who, pv.PreviewID)
	require.NoError(t, err, "Create")
	out := logged.String()
	assert.Contains(t, out, "audit: event not recorded")
	assert.Contains(t, out, "action=project.create")
	assert.Contains(t, out, "connection reset")
}
