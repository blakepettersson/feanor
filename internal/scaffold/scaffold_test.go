package scaffold

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"
	"time"

	"github.com/blakepettersson/forge/internal/catalog"
	"github.com/blakepettersson/forge/internal/gitprovider"
	"github.com/blakepettersson/forge/internal/principal"
	"github.com/blakepettersson/forge/internal/templates"
)

// mapSource serves one in-memory template; swap it to simulate an update.
type mapSource struct{ fsys fstest.MapFS }

func (m *mapSource) List(context.Context) ([]*templates.Template, error) {
	t, err := templates.Load(m.fsys)
	if err != nil {
		return nil, err
	}
	return []*templates.Template{t}, nil
}

func (m *mapSource) Get(ctx context.Context, ref string) (*templates.Template, error) {
	all, err := m.List(ctx)
	if err != nil {
		return nil, err
	}
	return all[0], nil
}

func newFS() fstest.MapFS {
	return fstest.MapFS{
		"forge.json": {Data: []byte(`{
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
	src := &mapSource{fsys: newFS()}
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

	p, err := svc.Create(ctx, who, pv.PreviewID)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if p.Owner != "team-pay" || p.TemplateName != "svc" || p.CreatedBy != "dev" || p.Source != catalog.SourceForge {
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
	src.fsys["files/README.md.tmpl"] = &fstest.MapFile{Data: []byte("changed")}
	if _, err := svc.Create(ctx, who, pv.PreviewID); !errors.Is(err, ErrTemplateChanged) {
		t.Fatalf("want ErrTemplateChanged, got %v", err)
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
