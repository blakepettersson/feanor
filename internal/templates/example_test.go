package templates

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Masterminds/sprig/v3"
)

// serverFuncs is what feanor serve renders with, so the bundled templates
// are tested against exactly the functions they get in production.
var serverFuncs = sprig.HermeticTxtFuncMap()

// TestBundledTemplates renders every template shipped in ../../templates.
func TestBundledTemplates(t *testing.T) {
	ts, err := DirSource{Root: "../../templates"}.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(ts) == 0 {
		t.Fatal("no bundled templates found")
	}
	for _, tpl := range ts {
		t.Run(tpl.Manifest.Name, func(t *testing.T) {
			r, err := Render(tpl, map[string]any{"name": "demo-svc", "owner": "platform"}, serverFuncs)
			if err != nil {
				t.Fatalf("render: %v", err)
			}
			if len(r.Files) < 2 {
				t.Errorf("only %d files rendered", len(r.Files))
			}
		})
	}
}

func TestGoServiceExample(t *testing.T) {
	if _, err := os.Stat("../../templates/go-service"); err != nil {
		t.Skip("example template not present")
	}
	tpl, err := DirSource{Root: "../../templates"}.Get(t.Context(), "go-service")
	if err != nil {
		t.Fatal(err)
	}
	r, err := Render(tpl, map[string]any{"name": "demo-svc", "owner": "platform", "with_docker": false}, serverFuncs)
	if err != nil {
		t.Fatal(err)
	}
	got := files(r)
	if s := string(got["go.mod"].Content); !strings.HasPrefix(s, "module github.com/your-org/demo-svc\n") {
		t.Errorf("go.mod = %q", s)
	}
	if s := string(got[".github/CODEOWNERS"].Content); s != "* @your-org/platform\n" {
		t.Errorf("CODEOWNERS = %q", s)
	}
	if _, ok := got["Dockerfile"]; ok {
		t.Error("Dockerfile should be skipped")
	}
	if s := string(got[".github/workflows/ci.yml"].Content); !strings.Contains(s, "${{ github.sha }}") {
		t.Error("workflow should be copied verbatim")
	}
}

func TestPythonServiceExample(t *testing.T) {
	tpl, err := DirSource{Root: "../../templates"}.Get(t.Context(), "python-service")
	if err != nil {
		t.Fatal(err)
	}
	r, err := Render(tpl, map[string]any{"name": "billing-api", "owner": "platform", "with_docker": false, "description": `Bills "usage" \ more`}, serverFuncs)
	if err != nil {
		t.Fatal(err)
	}
	got := files(r)
	// billing-api isn't a Python package name; the package is billing_api,
	// and everything that names it agrees.
	for _, p := range []string{"src/billing_api/__init__.py", "src/billing_api/app.py", ".gitignore", ".python-version"} {
		if _, ok := got[p]; !ok {
			t.Errorf("%s missing", p)
		}
	}
	if s := string(got["src/billing_api/__init__.py"].Content); s != `"billing-api: Bills \"usage\" \\ more"`+"\n" {
		t.Errorf("__init__.py docstring isn't a quoted literal:\n%s", s)
	}
	if s := string(got["tests/test_health.py"].Content); !strings.Contains(s, "from billing_api.app import app") {
		t.Errorf("test imports the wrong package:\n%s", s)
	}
	if s := string(got["pyproject.toml"].Content); !strings.Contains(s, `packages = ["src/billing_api"]`) || !strings.Contains(s, `name = "billing-api"`) || !strings.Contains(s, `description = "Bills \"usage\" \\ more"`) {
		t.Errorf("pyproject.toml:\n%s", s)
	}
	if _, ok := got["Dockerfile"]; ok {
		t.Error("Dockerfile should be skipped")
	}
	if s := string(got[".github/workflows/ci.yml"].Content); !strings.Contains(s, "${{ github.sha }}") {
		t.Error("workflow should be copied verbatim")
	}
	if len(r.Repo.Teams) != 1 || r.Repo.Teams[0] != (TeamAccess{Name: "platform", Permission: "maintain"}) {
		t.Errorf("teams = %v", r.Repo.Teams)
	}
	// Paths must be valid file names on Windows too.
	for p := range got {
		if strings.ContainsAny(p, `<>:"|?*`) {
			t.Errorf("%s isn't a valid Windows file name", p)
		}
	}
}

// Bundled template sources must check out on Windows: no characters there
// that Windows forbids in file names, which a piped path expression has.
func TestBundledTemplatePathsAreWindowsSafe(t *testing.T) {
	err := filepath.WalkDir("../../templates", func(p string, _ fs.DirEntry, err error) error {
		if err == nil && strings.ContainsAny(p, `<>:"|?*`) {
			t.Errorf("%s has a character Windows forbids in file names", p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
