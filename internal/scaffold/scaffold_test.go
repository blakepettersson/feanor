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
	ctx := context.Background()
	svc, _, store, out := newService(t)

	pv, err := svc.Preview(ctx, who, "svc", map[string]any{"name": "billing", "owner": "team-pay"}, PreviewOptions{})
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	if pv.KeyFiles["README.md"] != "# billing\n" {
		t.Errorf("key files = %v", pv.KeyFiles)
	}
	if _, err := os.Stat(filepath.Join(out, "billing")); !os.IsNotExist(err) {
		t.Fatal("preview must not write anything")
	}

	created, err := svc.Create(ctx, who, pv.PreviewID)
	p := created.Project
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if p.Owner != "team-pay" || p.TemplateName != "svc" || p.CreatedBy != "dev" || p.Source != catalog.SourceFeanor {
		t.Errorf("project = %+v", p)
	}
	if b, err := os.ReadFile(filepath.Join(out, "billing", "README.md")); err != nil || string(b) != "# billing\n" {
		t.Errorf("README = %q, %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(out, "billing", templates.AnswersPath)); err != nil {
		t.Errorf("answers file missing: %v", err)
	}
	if got, _ := store.ListProjects(ctx, catalog.Filter{TemplateName: "svc"}); len(got) != 1 {
		t.Errorf("catalog has %d projects", len(got))
	}
	if a := store.Audit(); len(a) != 1 || a[0].Action != "project.create" {
		t.Errorf("audit = %+v", a)
	}

	// A second create with the same name is refused at preview time.
	if _, err := svc.Preview(ctx, who, "svc", map[string]any{"name": "billing", "owner": "x"}, PreviewOptions{}); !errors.Is(err, ErrNameTaken) {
		t.Errorf("want ErrNameTaken, got %v", err)
	}
	// So is the name of a project discovery marked gone: it keeps its
	// name in the catalog, so registering a new one would fail after the
	// repository was made.
	if err := store.PutProject(ctx, catalog.Project{ID: "prj_gone", Name: "ledger", Owner: "x", RepoURL: "https://github.com/acme/ledger", State: catalog.StateGone}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Preview(ctx, who, "svc", map[string]any{"name": "ledger", "owner": "x"}, PreviewOptions{}); !errors.Is(err, ErrNameTaken) || !strings.Contains(err.Error(), "no longer finds") {
		t.Errorf("a gone project's name: %v", err)
	}
}

func TestCreateRefusesChangedTemplate(t *testing.T) {
	ctx := context.Background()
	svc, src, _, _ := newService(t)
	pv, err := svc.Preview(ctx, who, "svc", map[string]any{"name": "a", "owner": "o"}, PreviewOptions{})
	if err != nil {
		t.Fatal(err)
	}
	src.builds[0]["files/README.md.tmpl"] = &fstest.MapFile{Data: []byte("changed")}
	if _, err := svc.Create(ctx, who, pv.PreviewID); !errors.Is(err, ErrTemplateChanged) {
		t.Fatalf("want ErrTemplateChanged, got %v", err)
	}
}

// A preview ID is caller-supplied: one whose digest is missing or is really a
// version must not resolve to whatever the source serves for it.
func TestCreateRefusesForgedDigest(t *testing.T) {
	ctx := context.Background()
	svc, _, _, out := newService(t)
	for _, tc := range []struct {
		digest string
		want   error
	}{
		{"", ErrBadPreview},
		{"1.0.0", ErrBadPreview},
		{"sha256:" + strings.Repeat("0", 64), ErrTemplateChanged},
	} {
		id, err := encodePreview(previewToken{V: previewVersion, Provider: "local", Template: "svc", Version: "1.0.0", Digest: tc.digest, Inputs: map[string]any{"name": "forged", "owner": "o"}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Create(ctx, who, id); !errors.Is(err, tc.want) {
			t.Errorf("digest %q: want %v, got %v", tc.digest, tc.want, err)
		}
	}
	if _, err := os.Stat(filepath.Join(out, "forged")); !os.IsNotExist(err) {
		t.Error("a forged preview must not create anything")
	}
}

// A new build of the same version must not stop a preview of the old build
// from being created, as long as the source still has it.
func TestCreateUsesPreviewedBuild(t *testing.T) {
	ctx := context.Background()
	svc, src, _, out := newService(t)
	pv, err := svc.Preview(ctx, who, "svc", map[string]any{"name": "a", "owner": "o"}, PreviewOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rebuilt := newFS()
	rebuilt["files/README.md.tmpl"] = &fstest.MapFile{Data: []byte("rebuilt")}
	src.builds = append(src.builds, rebuilt)

	created, err := svc.Create(ctx, who, pv.PreviewID)
	p := created.Project
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if p.TemplateDigest != pv.Digest {
		t.Errorf("registered digest %s, previewed %s", p.TemplateDigest, pv.Digest)
	}
	if b, err := os.ReadFile(filepath.Join(out, "a", "README.md")); err != nil || string(b) != "# a\n" {
		t.Errorf("README = %q, %v; want the previewed build", b, err)
	}
	// A fresh preview picks up the new build.
	if pv2, err := svc.Preview(ctx, who, "svc", map[string]any{"name": "b", "owner": "o"}, PreviewOptions{}); err != nil || pv2.Digest == pv.Digest {
		t.Errorf("second preview digest %v, %v; want the new build", pv2, err)
	}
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
	ctx := context.Background()
	svc, src, _, out := newService(t)
	svc.Templates = looseSource{src}
	pv, err := svc.Preview(ctx, who, "svc", map[string]any{"name": "a", "owner": "o"}, PreviewOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rebuilt := newFS()
	rebuilt["files/README.md.tmpl"] = &fstest.MapFile{Data: []byte("rebuilt")}
	src.builds = append(src.builds, rebuilt)

	if _, err := svc.Create(ctx, who, pv.PreviewID); !errors.Is(err, ErrTemplateChanged) {
		t.Fatalf("want ErrTemplateChanged, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(out, "a")); !os.IsNotExist(err) {
		t.Error("a mismatched build must not create anything")
	}
}

func TestAllowList(t *testing.T) {
	svc, _, _, _ := newService(t)
	svc.Allowed = []string{"other"}
	if _, err := svc.Preview(context.Background(), who, "svc", nil, PreviewOptions{}); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("want ErrNotAllowed, got %v", err)
	}
	list, _ := svc.ListTemplates(context.Background())
	if len(list) != 0 {
		t.Errorf("allow-list not applied to ListTemplates: %v", list)
	}
}

func TestBadPreviewID(t *testing.T) {
	svc, _, _, _ := newService(t)
	for _, id := range []string{"", "nope", "pv1_!!!", "pv1_e30"} {
		if _, err := svc.Create(context.Background(), who, id); !errors.Is(err, ErrBadPreview) {
			t.Errorf("%q: want ErrBadPreview, got %v", id, err)
		}
	}
}

func TestCreateAuditRecordsThePackage(t *testing.T) {
	ctx := context.Background()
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
			if err != nil {
				t.Fatal(err)
			}
			if _, err := svc.Create(ctx, who, pv.PreviewID); err != nil {
				t.Fatal(err)
			}
			a := store.Audit()
			if len(a) != 1 {
				t.Fatalf("audit = %+v", a)
			}
			for _, k := range []string{"package_repository", "manifest_digest", "signer"} {
				got, ok := a[0].Details[k]
				if want, wantOK := tc.want[k]; ok != wantOK || got != want {
					t.Errorf("details[%q] = %v (present %v), want %v (present %v)", k, got, ok, want, wantOK)
				}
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
	ctx := context.Background()
	svc, _, store, _ := newService(t)
	local, gh := &fakeProvider{kind: "local"}, &fakeProvider{kind: "github"}
	svc.Providers = map[string]gitprovider.Provider{"disk": local, "work": gh}
	svc.DefaultProvider = "work"
	in := func(name string) map[string]any { return map[string]any{"name": name, "owner": "o"} }

	// The default first, then by name.
	if got := svc.ListProviders(); len(got) != 2 || got[0].Name != "work" || !got[0].Default || got[1].Name != "disk" || got[1].Where != "local place" {
		t.Errorf("ListProviders = %+v", got)
	}

	// Chosen at preview, shown there, and used by create with the directory.
	pv, err := svc.Preview(ctx, who, "svc", in("chosen"), PreviewOptions{Provider: "disk", Directory: "/code"})
	if err != nil {
		t.Fatal(err)
	}
	if pv.Provider != "disk" || pv.Destination != "local:/code/chosen" || len(pv.Warnings) != 1 || pv.Warnings[0] != "local warning" {
		t.Errorf("preview = provider %q, destination %q, warnings %v", pv.Provider, pv.Destination, pv.Warnings)
	}
	if _, err := svc.Create(ctx, who, pv.PreviewID); err != nil {
		t.Fatal(err)
	}
	if len(local.created) != 1 || local.created[0].Directory != "/code" || len(gh.created) != 0 {
		t.Errorf("created on disk %v, work %v; want one on disk in /code", local.created, gh.created)
	}
	if a := store.Audit(); a[len(a)-1].Details["provider"] != "disk" {
		t.Errorf("audit = %+v", a[len(a)-1])
	}

	// No provider named: the default.
	pv, err = svc.Preview(ctx, who, "svc", in("defaulted"), PreviewOptions{})
	if err != nil || pv.Provider != "work" {
		t.Fatalf("default preview: %v, %v", pv, err)
	}
	if _, err := svc.Create(ctx, who, pv.PreviewID); err != nil || len(gh.created) != 1 {
		t.Errorf("default create: %v, %v", gh.created, err)
	}

	// A failed create is audited with the provider it went to.
	pv, err = svc.Preview(ctx, who, "svc", in("broken"), PreviewOptions{Provider: "disk"})
	if err != nil {
		t.Fatal(err)
	}
	local.fail = errors.New("disk full")
	if _, err := svc.Create(ctx, who, pv.PreviewID); err == nil {
		t.Fatal("want the provider's error")
	}
	local.fail = nil
	if a := store.Audit(); a[len(a)-1].Action != "project.create_failed" || a[len(a)-1].Details["provider"] != "disk" {
		t.Errorf("failed-create audit = %+v", a[len(a)-1])
	}

	// So is one whose repository was made but couldn't be registered.
	pv, err = svc.Preview(ctx, who, "svc", in("unregistered"), PreviewOptions{Provider: "disk"})
	if err != nil {
		t.Fatal(err)
	}
	svc.Catalog = failPut{store}
	if _, err := svc.Create(ctx, who, pv.PreviewID); err == nil {
		t.Fatal("want the catalog's error")
	}
	svc.Catalog = store
	if a := store.Audit(); a[len(a)-1].Action != "project.register_failed" || a[len(a)-1].Details["provider"] != "disk" || a[len(a)-1].Details["template"] != pv.Template+"@"+pv.Version {
		t.Errorf("failed-register audit = %+v", a[len(a)-1])
	}

	// An unknown provider names the configured ones.
	if _, err := svc.Preview(ctx, who, "svc", in("x"), PreviewOptions{Provider: "nope"}); !errors.Is(err, ErrUnknownProvider) || !strings.Contains(err.Error(), "disk, work") {
		t.Errorf("unknown provider: %v", err)
	}

	// A provider removed between preview and create: refused, not redirected.
	pv, err = svc.Preview(ctx, who, "svc", in("orphan"), PreviewOptions{Provider: "disk"})
	if err != nil {
		t.Fatal(err)
	}
	delete(svc.Providers, "disk")
	if _, err := svc.Create(ctx, who, pv.PreviewID); !errors.Is(err, ErrUnknownProvider) || !strings.Contains(err.Error(), "preview again") {
		t.Errorf("create after the provider went: %v", err)
	}
	if len(gh.created) != 1 {
		t.Errorf("redirected to the default: %v", gh.created)
	}

	// Caller-controlled sizes are bounded.
	if _, err := svc.Preview(ctx, who, "svc", in("x"), PreviewOptions{Directory: "/" + strings.Repeat("a", maxDirectory)}); err == nil {
		t.Error("an oversized directory was accepted")
	}
	// ... including in a pv2_ preview ID the caller made itself, which
	// Preview never saw.
	forged, err := encodePreview(previewToken{
		V: previewVersion, Template: pv.Template, Version: pv.Version, Digest: pv.Digest, Inputs: pv.Inputs,
		Provider: "disk", Directory: "/" + strings.Repeat("b", maxDirectory),
	})
	if err != nil {
		t.Fatal(err)
	}
	svc.Providers["disk"] = gitprovider.Local{Root: t.TempDir()}
	if _, err := svc.Create(ctx, who, forged); !errors.Is(err, ErrBadPreview) {
		t.Errorf("forged oversized directory: %v", err)
	}
}

// Preview IDs from before providers could be chosen are refused: a replica
// reading one can't know where it was meant to go.
func TestOldPreviewIDsAreRefused(t *testing.T) {
	svc, _, _, _ := newService(t)
	old, err := json.Marshal(map[string]any{"v": 1, "t": "svc", "ver": "1.0.0", "d": "sha256:" + strings.Repeat("0", 64), "i": map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"pv1_" + base64.RawURLEncoding.EncodeToString(old), "pv2_" + base64.RawURLEncoding.EncodeToString(old)} {
		if _, err := svc.Create(context.Background(), who, id); !errors.Is(err, ErrBadPreview) {
			t.Errorf("%.8s…: want ErrBadPreview, got %v", id, err)
		}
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
	ctx := context.Background()
	svc, src, store, _ := newService(t)
	src.origin = templates.Origin{Repository: "reg.test/acme/svc", ManifestDigest: "sha256:ccc", Signer: "https://github.com/acme/ci"}
	dp := &downloadProvider{}
	svc.Providers = map[string]gitprovider.Provider{"laptop": dp}
	svc.DefaultProvider = "laptop"

	pv, err := svc.Preview(ctx, who, "svc", map[string]any{"name": "ledger", "owner": "o"}, PreviewOptions{Directory: "/code"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(pv.ArchiveDigest, "-files") || pv.ArchiveDigest == "sha256:0-files" {
		t.Errorf("preview archive digest = %q, want the plan's, from the rendered files", pv.ArchiveDigest)
	}
	c, err := svc.Create(ctx, who, pv.PreviewID)
	if err != nil {
		t.Fatal(err)
	}
	if c.Download == nil || c.Download.Digest != pv.ArchiveDigest || c.Project.ID != "" || c.Warnings == nil {
		t.Fatalf("created = %+v", c)
	}
	// The provider gets the preview ID to render the archive again from.
	if len(dp.created) != 1 || dp.created[0].Preview != pv.PreviewID || dp.created[0].Directory != "/code" {
		t.Errorf("provider options = %+v", dp.created)
	}
	if got, _ := store.ListProjects(ctx, catalog.Filter{}); len(got) != 0 {
		t.Errorf("a download registered %+v", got)
	}
	if a := store.Audit(); len(a) != 1 || a[0].Action != "project.delivery_created" || a[0].Details["archive_digest"] != pv.ArchiveDigest || a[0].Details["provider"] != "laptop" {
		t.Errorf("audit = %+v", a)
	}

	// Deliver renders the same preview again, as the download does, and
	// Register records a draft that holds the name.
	d, err := svc.Deliver(ctx, pv.PreviewID, "dev")
	if err != nil || fmt.Sprintf("sha256:%d-files", len(d.Files)) != pv.ArchiveDigest {
		t.Fatalf("Deliver = %d files, %v", len(d.Files), err)
	}
	if _, err := svc.Deliver(ctx, "pv2_garbage", "dev"); !errors.Is(err, ErrBadPreview) {
		t.Errorf("Deliver(garbage) = %v", err)
	}
	if err := d.Register(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := store.ListProjects(ctx, catalog.Filter{Name: "ledger"})
	if len(got) != 1 || got[0].State != catalog.StateClient || got[0].RepoURL != "" || got[0].CreatedBy != "dev" || got[0].Owner != "o" ||
		got[0].DraftExpiresAt == nil || !got[0].DraftExpiresAt.Equal(svc.now().Add(svc.DraftTTL)) {
		t.Fatalf("draft = %+v", got)
	}
	// The draft's audit event says which package it came from, as a create's does.
	var drafted map[string]any
	for _, e := range store.Audit() {
		if e.Action == "project.draft" {
			drafted = e.Details
		}
	}
	if drafted["manifest_digest"] != "sha256:ccc" || drafted["package_repository"] != "reg.test/acme/svc" || drafted["signer"] != "https://github.com/acme/ci" {
		t.Errorf("draft audit = %v", drafted)
	}
	// The draft holds the name: another preview, create or download of it fails.
	if _, err := svc.Preview(ctx, who, "svc", map[string]any{"name": "ledger", "owner": "o"}, PreviewOptions{Directory: "/code"}); !errors.Is(err, ErrNameTaken) || !strings.Contains(err.Error(), "link_repo") {
		t.Errorf("preview of a drafted name: %v", err)
	}
	if _, err := svc.Deliver(ctx, pv.PreviewID, "dev"); !errors.Is(err, ErrNameTaken) {
		t.Errorf("deliver of a drafted name: %v", err)
	}
	if err := d.Register(ctx); !errors.Is(err, ErrNameTaken) {
		t.Errorf("registering twice: %v", err)
	}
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
	ctx := context.Background()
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
		if err != nil {
			t.Fatal(err)
		}
		d, err := svc.Deliver(ctx, pv.PreviewID, "dev")
		if err != nil {
			t.Fatal(err)
		}
		if err := d.Register(ctx); err != nil {
			t.Fatal(err)
		}
		got, _ := store.ListProjects(ctx, catalog.Filter{Name: "ledger"})
		answers, _ := json.Marshal(templates.Answers{Template: got[0].TemplateName, Version: got[0].TemplateVersion, Digest: got[0].TemplateDigest, Inputs: got[0].Inputs})
		gh.answers = answers
		return svc, store, gh, got[0]
	}

	t.Run("checked through a provider", func(t *testing.T) {
		svc, store, _, draft := draftService(t)
		l, err := svc.LinkRepo(ctx, who, "Ledger", "https://github.com/acme/ledger")
		if err != nil || !l.Verified || !strings.Contains(l.Note, "matches") {
			t.Fatalf("link = %+v, %v", l, err)
		}
		p, err := store.GetProject(ctx, draft.ID)
		if err != nil || p.State != "" || p.DraftExpiresAt != nil || p.RepoURL != "https://github.com/acme/ledger" {
			t.Errorf("project = %+v, %v", p, err)
		}
		// Claimed, it no longer expires.
		store.Now = func() time.Time { return now.Add(365 * 24 * time.Hour) }
		if _, err := store.GetProject(ctx, draft.ID); err != nil {
			t.Errorf("a claimed project expired: %v", err)
		}
		if _, err := svc.LinkRepo(ctx, who, "ledger", "https://github.com/acme/ledger"); !errors.Is(err, ErrNoDraft) {
			t.Errorf("linking twice: %v", err)
		}
	})
	t.Run("answers that don't match", func(t *testing.T) {
		svc, store, gh, draft := draftService(t)
		gh.answers = []byte(`{"template":"svc","version":"1.0.0","digest":"sha256:other","inputs":{"name":"ledger","owner":"o"}}`)
		if _, err := svc.LinkRepo(ctx, who, "ledger", "https://github.com/acme/ledger"); !errors.Is(err, ErrRepoMismatch) {
			t.Errorf("mismatch: %v", err)
		}
		readErr := errors.New("HTTP 502")
		gh.answers, gh.err = nil, readErr
		if _, err := svc.LinkRepo(ctx, who, "ledger", "https://github.com/acme/ledger"); !errors.Is(err, readErr) {
			t.Errorf("read failed: %v", err)
		}
		// The verdicts themselves are TestJudgeRepo; here, that a refused
		// link leaves the draft alone.
		if p, _ := store.GetProject(ctx, draft.ID); p.State != catalog.StateClient {
			t.Errorf("a refused link changed the draft: %+v", p)
		}
	})
	t.Run("a repository the provider can't see", func(t *testing.T) {
		svc, _, gh, _ := draftService(t)
		gh.err = fmt.Errorf("%w: alice/ledger", gitprovider.ErrNotReadable)
		l, err := svc.LinkRepo(ctx, who, "ledger", "https://github.com/alice/ledger")
		if err != nil || l.Verified || !strings.Contains(l.Note, "can't read") || l.Project.RepoURL != "https://github.com/alice/ledger" {
			t.Errorf("link = %+v, %v", l, err)
		}
	})
	t.Run("a host no provider reads", func(t *testing.T) {
		svc, _, _, _ := draftService(t)
		l, err := svc.LinkRepo(ctx, who, "ledger", "https://gitlab.example/acme/ledger")
		if err != nil || l.Verified || !strings.Contains(l.Note, "not checked") || l.Project.RepoURL != "https://gitlab.example/acme/ledger" {
			t.Errorf("link = %+v, %v", l, err)
		}
	})
	// The input checks themselves are TestCheckLinkInput; here, that
	// LinkRepo applies them and looks the name up.
	t.Run("refused inputs", func(t *testing.T) {
		svc, _, _, _ := draftService(t)
		if _, err := svc.LinkRepo(ctx, who, "ledger", "http://github.com/acme/ledger"); err == nil || !strings.Contains(err.Error(), "https URL") {
			t.Errorf("an http URL: %v", err)
		}
		if _, err := svc.LinkRepo(ctx, who, "other", "https://github.com/acme/other"); !errors.Is(err, ErrNoDraft) {
			t.Errorf("an unknown name: %v", err)
		}
		// An empty name would match every project in the lookup, so it must
		// be refused before it.
		if _, err := svc.LinkRepo(ctx, who, " ", "https://github.com/acme/ledger"); err == nil || !strings.Contains(err.Error(), "name is required") {
			t.Errorf("an empty name: %v", err)
		}
	})
	t.Run("a project with a repository isn't a draft", func(t *testing.T) {
		svc, store, _, _ := draftService(t)
		if err := store.PutProject(ctx, catalog.Project{ID: "prj_x", Name: "billing", RepoURL: "https://github.com/acme/billing"}); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.LinkRepo(ctx, who, "billing", "https://github.com/acme/elsewhere"); !errors.Is(err, ErrNoDraft) ||
			!strings.Contains(err.Error(), "already linked to https://github.com/acme/billing") {
			t.Errorf("relinking a real project: %v", err)
		}
	})
	t.Run("an expired draft frees its name", func(t *testing.T) {
		svc, store, _, _ := draftService(t)
		store.Now = func() time.Time { return now.Add(svc.DraftTTL) }
		if _, err := svc.LinkRepo(ctx, who, "ledger", "https://github.com/acme/ledger"); !errors.Is(err, ErrNoDraft) {
			t.Errorf("an expired draft was claimed: %v", err)
		}
		if err := store.PutProject(ctx, catalog.Project{ID: "prj_new", Name: "ledger", RepoURL: "https://github.com/acme/ledger"}); err != nil {
			t.Errorf("the name stayed taken: %v", err)
		}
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

	ctx := context.Background()
	svc, _, store, _ := newService(t)
	svc.Catalog = auditFails{store}
	pv, err := svc.Preview(ctx, who, "svc", map[string]any{"name": "ledger", "owner": "team-pay"}, PreviewOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Create(ctx, who, pv.PreviewID); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if out := logged.String(); !strings.Contains(out, "audit: event not recorded") || !strings.Contains(out, "action=project.create") || !strings.Contains(out, "connection reset") {
		t.Errorf("log = %q", out)
	}
}
