package e2e

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/stretchr/testify/require"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/testcontainers/testcontainers-go"
	tcregistry "github.com/testcontainers/testcontainers-go/modules/registry"
)

// configMapDir lays out dir as the kubelet does a mounted ConfigMap:
// packages.yaml is a symlink through ..data, a symlink to a directory
// holding this version's files. Each call swaps ..data atomically to a new
// version, which is how the file changes under a running server.
type configMapDir struct {
	dir     string
	version int
}

func (c *configMapDir) path() string { return filepath.Join(c.dir, "packages.yaml") }

func (c *configMapDir) write(t *testing.T, body string) {
	t.Helper()
	c.version++
	v := filepath.Join(c.dir, "..v"+strconv.Itoa(c.version))
	require.NoError(t, os.Mkdir(v, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(v, "packages.yaml"), []byte(body), 0o644))
	tmp := filepath.Join(c.dir, "..data_tmp")
	require.NoError(t, os.Symlink(filepath.Base(v), tmp))
	require.NoError(t, os.Rename(tmp, filepath.Join(c.dir, "..data")))
	if c.version == 1 {
		require.NoError(t, os.Symlink(filepath.Join("..data", "packages.yaml"), c.path()))
	}
}

func packagesYAML(refs ...string) string {
	if len(refs) == 0 {
		return "packages: []\n"
	}
	s := "packages:\n"
	for _, r := range refs {
		s += "  - ref: " + r + "\n"
	}
	return s
}

// TestPackagesFile serves templates from a packages file mounted as a
// ConfigMap would be: they appear and disappear as the file changes, a
// broken edit keeps the last good set, and a broken file refuses startup.
func TestPackagesFile(t *testing.T) {
	ctx := t.Context()
	reg, err := tcregistry.Run(ctx, tcregistry.DefaultImage)
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(reg) })
	require.NoError(t, err)
	host, err := reg.HostAddress(ctx)
	require.NoError(t, err)
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	refs := map[string]string{}
	for _, name := range []string{"go-service", "python-service"} {
		refs[name] = host + "/feanor/" + name + ":0.1"
		out, err := exec.CommandContext(ctx, feanorBin, "templates", "push",
			filepath.Join(repoRoot, "templates", name), refs[name]).CombinedOutput()
		require.NoError(t, err, "templates push %s:\n%s", name, out)
	}

	cm := &configMapDir{dir: t.TempDir()}
	cm.write(t, "packages:\n  - ref: "+host+"/feanor/no-tag\n")
	out, err := exec.CommandContext(ctx, feanorBin, "serve", "--packages", cm.path(), "--allow-unsigned").CombinedOutput()
	require.Error(t, err, "serve with a broken packages file:\n%s", out)
	require.Contains(t, string(out), "packages[0]", "serve with a broken packages file")

	cm.write(t, packagesYAML(refs["go-service"]))
	cs, log := startStdioLogged(t, newDB(t), t.TempDir(), "--packages", cm.path(), "--allow-unsigned")
	waitForTemplates(t, cs, []string{"go-service"})

	cm.write(t, packagesYAML(refs["go-service"], refs["python-service"]))
	waitForTemplates(t, cs, []string{"go-service", "python-service"})

	// A broken edit is refused whole; what was served stays.
	const refused = "packages file unusable"
	before := log.count(refused)
	cm.write(t, packagesYAML(refs["python-service"])+"  - ref: ''\n")
	waitForLog(t, cs, log, refused, before)
	assert.Equal(t, []string{"go-service", "python-service"}, templateNames(t, cs), "after a broken edit, want both still served")

	cm.write(t, packagesYAML(refs["python-service"]))
	waitForTemplates(t, cs, []string{"python-service"})
	cm.write(t, packagesYAML())
	waitForTemplates(t, cs, []string{})
	// An empty list says why, and a file has no revision to report.
	l := call[listTemplatesOut](t, cs, "list_templates", nil)
	assert.Zero(t, l.PackageListRevision, "list_templates with an empty packages file")
	assert.Contains(t, l.Note, "its packages file, which names none", "list_templates with an empty packages file")
}

func templateNames(t *testing.T, cs *mcp.ClientSession) []string {
	t.Helper()
	res := callRaw(t, cs, "list_templates", nil)
	require.False(t, res.IsError, "list_templates: tool error: %s", text(res))
	return namesOf(t, res)
}

// namesOf decodes the template names from a successful list_templates result.
func namesOf(t *testing.T, res *mcp.CallToolResult) []string {
	t.Helper()
	var out struct {
		Templates []templateOut `json:"templates"`
	}
	b, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(b, &out), "list_templates: decode %s", b)
	names := []string{}
	for _, tpl := range out.Templates {
		names = append(names, tpl.Name)
	}
	return names
}

// waitForTemplates polls list_templates, since the server follows changes
// to the packages file asynchronously.
// waitForLog calls list_templates, which reads the packages file when its
// check is due, until the server has logged a line containing s more than
// before times.
func waitForLog(t *testing.T, cs *mcp.ClientSession, log *serverLog, s string, before int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	for log.count(s) <= before {
		callRaw(t, cs, "list_templates", nil)
		select {
		case <-ctx.Done():
			t.Fatalf("server never logged %q", s)
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func waitForTemplates(t *testing.T, cs *mcp.ClientSession, want []string) {
	t.Helper()
	// The file is checked every 10s, and the package is then fetched.
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	for {
		var got []string
		lastErr := ""
		// A package just listed is reported as still loading until its
		// package has been fetched; that's a normal, transient answer. The
		// names come from this same response: a second call could land in
		// that window and fail.
		if res := callRaw(t, cs, "list_templates", nil); !res.IsError {
			got = namesOf(t, res)
		} else if lastErr = text(res); !strings.Contains(lastErr, "still loading") {
			t.Fatalf("list_templates: %s", lastErr)
		}
		if got != nil && slices.Equal(got, want) {
			return
		}
		select {
		case <-ctx.Done():
			if got == nil {
				t.Fatalf("templates still loading (%s), want %v", lastErr, want)
			}
			t.Fatalf("templates %v, want %v", got, want)
		case <-time.After(200 * time.Millisecond):
		}
	}
}
