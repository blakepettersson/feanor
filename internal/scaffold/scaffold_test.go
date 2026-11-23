package scaffold

import (
	"context"
	"errors"
	"fmt"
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
	out := t.TempDir()
	return &Service{
		Templates: src,
		Catalog:   store,
		Provider:  gitprovider.Local{Root: out},
		Now:       func() time.Time { return time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC) },
	}, src, store, out
}

var who = principal.Principal{Subject: "dev"}

func TestPreviewThenCreate(t *testing.T) {
	ctx := context.Background()
	svc, _, store, out := newService(t)

	pv, err := svc.Preview(ctx, who, "svc", map[string]any{"name": "billing", "owner": "team-pay"})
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
	if _, err := svc.Preview(ctx, who, "svc", map[string]any{"name": "billing", "owner": "x"}); !errors.Is(err, ErrNameTaken) {
		t.Errorf("want ErrNameTaken, got %v", err)
	}
}

func TestCreateRefusesChangedTemplate(t *testing.T) {
	ctx := context.Background()
	svc, src, _, _ := newService(t)
	pv, err := svc.Preview(ctx, who, "svc", map[string]any{"name": "a", "owner": "o"})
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
		id, err := encodePreview(previewToken{V: 1, Template: "svc", Version: "1.0.0", Digest: tc.digest, Inputs: map[string]any{"name": "forged", "owner": "o"}})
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
	pv, err := svc.Preview(ctx, who, "svc", map[string]any{"name": "a", "owner": "o"})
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
	if pv2, err := svc.Preview(ctx, who, "svc", map[string]any{"name": "b", "owner": "o"}); err != nil || pv2.Digest == pv.Digest {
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
	pv, err := svc.Preview(ctx, who, "svc", map[string]any{"name": "a", "owner": "o"})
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
	if _, err := svc.Preview(context.Background(), who, "svc", nil); !errors.Is(err, ErrNotAllowed) {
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
		{"unsigned package", templates.Origin{Repository: "reg.test/acme/svc", ManifestDigest: "sha256:aaa"},
			map[string]any{"package_repository": "reg.test/acme/svc", "manifest_digest": "sha256:aaa"}},
		{"signed package", templates.Origin{Repository: "reg.test/acme/svc", ManifestDigest: "sha256:bbb", Signer: "https://github.com/acme/ci"},
			map[string]any{"package_repository": "reg.test/acme/svc", "manifest_digest": "sha256:bbb", "signer": "https://github.com/acme/ci"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, src, store, _ := newService(t)
			src.origin = tc.origin
			pv, err := svc.Preview(ctx, who, "svc", map[string]any{"name": "a", "owner": "o"})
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
