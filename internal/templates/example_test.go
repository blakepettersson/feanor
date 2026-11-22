package templates

import (
	"os"
	"strings"
	"testing"
	"text/template"
)

// sprigSubset mirrors the Sprig functions the bundled example uses, so this
// package's tests stay free of third-party imports. Sprig puts the
// argument first so it can be piped: {{ .x | trimSuffix "/" }}.
var sprigSubset = template.FuncMap{
	"trimSuffix": func(a, s string) string { return strings.TrimSuffix(s, a) },
	"trimPrefix": func(a, s string) string { return strings.TrimPrefix(s, a) },
}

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
			r, err := Render(tpl, map[string]any{"name": "demo-svc", "owner": "platform"}, sprigSubset)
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
	r, err := Render(tpl, map[string]any{"name": "demo-svc", "owner": "platform", "with_docker": false}, sprigSubset)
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
