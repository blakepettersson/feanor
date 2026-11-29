package templates

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Masterminds/sprig/v3"
)

// serverFuncs is what feanor serve renders with, so the bundled templates
// are tested against exactly the functions they get in production.
var serverFuncs = sprig.HermeticTxtFuncMap()

// TestBundledTemplates renders every template shipped in ../../templates.
func TestBundledTemplates(t *testing.T) {
	ts, err := DirSource{Root: "../../templates"}.List(t.Context())
	require.NoError(t, err)
	require.NotEmpty(t, ts, "no bundled templates found")
	for _, tpl := range ts {
		t.Run(tpl.Manifest.Name, func(t *testing.T) {
			r, err := Render(tpl, map[string]any{"name": "demo-svc", "owner": "platform"}, serverFuncs)
			require.NoError(t, err, "render")
			assert.GreaterOrEqual(t, len(r.Files), 2, "files rendered")
		})
	}
}

func TestGoServiceExample(t *testing.T) {
	if _, err := os.Stat("../../templates/go-service"); err != nil {
		t.Skip("example template not present")
	}
	tpl, err := DirSource{Root: "../../templates"}.Get(t.Context(), "go-service")
	require.NoError(t, err)
	r, err := Render(tpl, map[string]any{"name": "demo-svc", "owner": "platform", "with_docker": false}, serverFuncs)
	require.NoError(t, err)
	got := files(r)
	s := string(got["go.mod"].Content)
	assert.True(t, strings.HasPrefix(s, "module github.com/your-org/demo-svc\n"), "go.mod = %q", s)
	assert.Equal(t, "* @your-org/platform\n", string(got[".github/CODEOWNERS"].Content), "CODEOWNERS")
	assert.NotContains(t, keys(got), "Dockerfile", "Dockerfile should be skipped")
	assert.Contains(t, string(got[".github/workflows/ci.yml"].Content), "${{ github.sha }}", "workflow should be copied verbatim")
}

func TestPythonServiceExample(t *testing.T) {
	tpl, err := DirSource{Root: "../../templates"}.Get(t.Context(), "python-service")
	require.NoError(t, err)
	r, err := Render(tpl, map[string]any{"name": "billing-api", "owner": "platform", "with_docker": false, "description": `Bills "usage" \ more`}, serverFuncs)
	require.NoError(t, err)
	got := files(r)
	// billing-api isn't a Python package name; the package is billing_api,
	// and everything that names it agrees.
	for _, p := range []string{"src/billing_api/__init__.py", "src/billing_api/app.py", ".gitignore", ".python-version"} {
		assert.Contains(t, keys(got), p)
	}
	assert.Equal(t, `"billing-api: Bills \"usage\" \\ more"`+"\n", string(got["src/billing_api/__init__.py"].Content), "__init__.py docstring isn't a quoted literal")
	assert.Contains(t, string(got["tests/test_health.py"].Content), "from billing_api.app import app", "test imports the wrong package")
	pyproject := string(got["pyproject.toml"].Content)
	for _, want := range []string{`packages = ["src/billing_api"]`, `name = "billing-api"`, `description = "Bills \"usage\" \\ more"`} {
		assert.Contains(t, pyproject, want, "pyproject.toml")
	}
	assert.NotContains(t, keys(got), "Dockerfile", "Dockerfile should be skipped")
	assert.Contains(t, string(got[".github/workflows/ci.yml"].Content), "${{ github.sha }}", "workflow should be copied verbatim")
	assert.Equal(t, []TeamAccess{{Name: "platform", Permission: "maintain"}}, r.Repo.Teams, "teams")
	// Paths must be valid file names on Windows too.
	for p := range got {
		assert.False(t, strings.ContainsAny(p, `<>:"|?*`), "%s isn't a valid Windows file name", p)
	}
}

// Bundled template sources must check out on Windows: no characters there
// that Windows forbids in file names, which a piped path expression has.
func TestBundledTemplatePathsAreWindowsSafe(t *testing.T) {
	err := filepath.WalkDir("../../templates", func(p string, _ fs.DirEntry, err error) error {
		if err == nil {
			assert.False(t, strings.ContainsAny(p, `<>:"|?*`), "%s has a character Windows forbids in file names", p)
		}
		return err
	})
	require.NoError(t, err)
}
