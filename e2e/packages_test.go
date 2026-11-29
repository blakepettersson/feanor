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
	if err := os.Mkdir(v, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(v, "packages.yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(c.dir, "..data_tmp")
	if err := os.Symlink(filepath.Base(v), tmp); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(c.dir, "..data")); err != nil {
		t.Fatal(err)
	}
	if c.version == 1 {
		if err := os.Symlink(filepath.Join("..data", "packages.yaml"), c.path()); err != nil {
			t.Fatal(err)
		}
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
	if err != nil {
		t.Fatal(err)
	}
	host, err := reg.HostAddress(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	refs := map[string]string{}
	for _, name := range []string{"go-service", "python-service"} {
		refs[name] = host + "/feanor/" + name + ":0.1"
		if out, err := exec.CommandContext(ctx, feanorBin, "templates", "push",
			filepath.Join(repoRoot, "templates", name), refs[name]).CombinedOutput(); err != nil {
			t.Fatalf("templates push %s: %v\n%s", name, err, out)
		}
	}

	cm := &configMapDir{dir: t.TempDir()}
	cm.write(t, "packages:\n  - ref: "+host+"/feanor/no-tag\n")
	out, err := exec.CommandContext(ctx, feanorBin, "serve", "--packages", cm.path(), "--allow-unsigned").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "packages[0]") {
		t.Fatalf("serve with a broken packages file: %v\n%s", err, out)
	}

	cm.write(t, packagesYAML(refs["go-service"]))
	cs := startStdioWith(t, newDB(t), t.TempDir(), "--packages", cm.path(), "--allow-unsigned")
	waitForTemplates(t, cs, []string{"go-service"})

	cm.write(t, packagesYAML(refs["go-service"], refs["python-service"]))
	waitForTemplates(t, cs, []string{"go-service", "python-service"})

	// A broken edit is refused whole; what was served stays.
	cm.write(t, packagesYAML(refs["python-service"])+"  - ref: ''\n")
	time.Sleep(12 * time.Second) // past a check of the file
	if got := templateNames(t, cs); !slices.Equal(got, []string{"go-service", "python-service"}) {
		t.Errorf("after a broken edit: %v, want both still served", got)
	}

	cm.write(t, packagesYAML(refs["python-service"]))
	waitForTemplates(t, cs, []string{"python-service"})
	cm.write(t, packagesYAML())
	waitForTemplates(t, cs, []string{})
	// An empty list says why, and a file has no revision to report.
	if l := call[listTemplatesOut](t, cs, "list_templates", nil); l.PackageListRevision != 0 || !strings.Contains(l.Note, "its packages file, which names none") {
		t.Errorf("list_templates with an empty packages file: %+v", l)
	}
}

func templateNames(t *testing.T, cs *mcp.ClientSession) []string {
	t.Helper()
	res := callRaw(t, cs, "list_templates", nil)
	if res.IsError {
		t.Fatalf("list_templates: tool error: %s", text(res))
	}
	return namesOf(t, res)
}

// namesOf decodes the template names from a successful list_templates result.
func namesOf(t *testing.T, res *mcp.CallToolResult) []string {
	t.Helper()
	var out struct {
		Templates []templateOut `json:"templates"`
	}
	b, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("list_templates: decode %s: %v", b, err)
	}
	names := []string{}
	for _, tpl := range out.Templates {
		names = append(names, tpl.Name)
	}
	return names
}

// waitForTemplates polls list_templates, since the server follows changes
// to the packages file asynchronously.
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
