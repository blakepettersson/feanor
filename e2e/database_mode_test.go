package e2e

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/stretchr/testify/require"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/testcontainers/testcontainers-go"
	tcregistry "github.com/testcontainers/testcontainers-go/modules/registry"

	"github.com/blakepettersson/feanor/internal/templates/packagelist"
)

// pushed is a template package pushed to a registry: its version, and the
// reference pinned to its manifest digest.
type pushed struct{ version, ref, digest string }

// pushVersion pushes the bundled go-service template as version to
// repository, tagged with the version.
func pushVersion(t *testing.T, repository, version string) pushed {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "go-service")
	require.NoError(t, os.CopyFS(dir, os.DirFS(filepath.Join(repoRoot, "templates", "go-service"))))
	manifest := filepath.Join(dir, "feanor.yaml")
	b, err := os.ReadFile(manifest)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(manifest, []byte(strings.Replace(string(b), "version: 0.4.0", "version: "+version, 1)), 0o600))
	out, err := exec.CommandContext(t.Context(), feanorBin, "templates", "push", dir, repository+":"+version).CombinedOutput()
	require.NoError(t, err, "templates push:\n%s", out)
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	_, digest, ok := strings.Cut(lines[len(lines)-1], "@")
	require.True(t, ok, "templates push output:\n%s", out)
	return pushed{version: version, ref: repository + ":" + version, digest: digest}
}

func entry(p pushed, def bool) packagelist.Entry {
	return packagelist.Entry{Template: "go-service", Version: p.version, Ref: p.ref, Digest: p.digest, Default: def}
}

// With DATABASE_URL and no source flag, serve reads the package list from
// the database: versions with a default, followed as revisions are written,
// and a remove revoking previews already made.
func TestDatabaseMode(t *testing.T) {
	ctx := t.Context()
	reg, err := tcregistry.Run(ctx, tcregistry.DefaultImage)
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(reg) })
	require.NoError(t, err)
	host, err := reg.HostAddress(ctx)
	require.NoError(t, err)
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	repository := host + "/feanor/go-service"
	older, newer := pushVersion(t, repository, "1.0.0"), pushVersion(t, repository, "2.0.0")

	dbURL, outDir := newDB(t), t.TempDir()
	list := openStore(t, dbURL).PackageList()

	// No revision yet: the server starts and serves nothing, at once, and
	// says the list needs seeding.
	empty := startStdioWith(t, dbURL, outDir, "--allow-unsigned")
	l := call[listTemplatesOut](t, empty, "list_templates", nil)
	require.Empty(t, l.Templates, "with no revision")
	require.Zero(t, l.PackageListRevision, "with no revision")
	require.Contains(t, l.Note, "feanor packages import", "with no revision")

	// Both versions, the older one the default.
	_, err = list.Write(ctx, packagelist.Write{
		Kind: packagelist.KindImport, CreatedBy: "e2e",
		Entries: []packagelist.Entry{entry(older, true), entry(newer, false)},
	})
	require.NoError(t, err)
	// The 1.0.0 tag then moves to another build: the server serves the
	// digest the revision recorded, not what the tag names now.
	moved := filepath.Join(t.TempDir(), "go-service")
	require.NoError(t, os.CopyFS(moved, os.DirFS(filepath.Join(repoRoot, "templates", "go-service"))))
	manifest, err := os.ReadFile(filepath.Join(moved, "feanor.yaml"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(moved, "feanor.yaml"), []byte(strings.Replace(string(manifest), "version: 0.4.0", "version: 1.0.0", 1)), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(moved, "files", "MOVED.md"), []byte("moved\n"), 0o600))
	out, err := exec.CommandContext(ctx, feanorBin, "templates", "push", moved, older.ref, "--force").CombinedOutput()
	require.NoError(t, err, "templates push --force:\n%s", out)

	a := startStdioWith(t, dbURL, outDir, "--allow-unsigned")
	l = call[listTemplatesOut](t, a, "list_templates", nil)
	assert.Equal(t, int64(1), l.PackageListRevision, "list_templates at revision 1")
	assert.Empty(t, l.Note, "list_templates at revision 1")
	ts := l.Templates
	require.Len(t, ts, 2, "list_templates = %+v; want 1.0.0 (the default) then 2.0.0", ts)
	require.Equal(t, "1.0.0", ts[0].Version, "list_templates = %+v; want 1.0.0 (the default) then 2.0.0", ts)
	require.True(t, ts[0].Default, "list_templates = %+v; want 1.0.0 (the default) then 2.0.0", ts)
	require.Equal(t, "2.0.0", ts[1].Version, "list_templates = %+v; want 1.0.0 (the default) then 2.0.0", ts)
	require.False(t, ts[1].Default, "list_templates = %+v; want 1.0.0 (the default) then 2.0.0", ts)
	// 2.0.0 isn't the default, so it loads only when asked for.
	assert.True(t, ts[0].Loaded, "the default is loaded")
	assert.False(t, ts[1].Loaded, "2.0.0 before any request")
	assert.Empty(t, ts[1].Digest, "2.0.0 before any request")
	inputs := map[string]any{"name": "orders", "owner": "payments"}
	bare := call[previewOut](t, a, "preview_project", map[string]any{"template": "go-service", "inputs": inputs})
	for _, f := range bare.Files {
		assert.NotEqual(t, "MOVED.md", f.Path, "served the build the 1.0.0 tag moved to, not the recorded %s", older.digest)
	}
	assert.Equal(t, ts[0].Digest, bare.Digest, "a bare name previews the default")
	// Asking for 2.0.0 loads it, and the preview waits for that.
	kept := call[previewOut](t, a, "preview_project", map[string]any{"template": "go-service@2.0.0", "inputs": map[string]any{"name": "billing", "owner": "payments"}})
	ts = call[listTemplatesOut](t, a, "list_templates", nil).Templates
	require.Len(t, ts, 2, "after the request")
	assert.True(t, ts[1].Loaded, "2.0.0 after the request")
	assert.Equal(t, kept.Digest, ts[1].Digest, "2.0.0 after the request")

	// Revisions 2 and 3 move the default away and back; revision 4 removes
	// 2.0.0, revoking the preview made of it, on every replica.
	_, err = list.Write(ctx, packagelist.Write{
		BasedOn: 1, Kind: packagelist.KindDefault, CreatedBy: "e2e",
		Entries: []packagelist.Entry{entry(older, false), entry(newer, true)},
	})
	require.NoError(t, err)
	_, err = list.Write(ctx, packagelist.Write{
		BasedOn: 2, Kind: packagelist.KindDefault, CreatedBy: "e2e",
		Entries: []packagelist.Entry{entry(older, true), entry(newer, false)},
	})
	require.NoError(t, err)
	_, err = list.Write(ctx, packagelist.Write{
		BasedOn: 3, Kind: packagelist.KindRemove, CreatedBy: "e2e",
		Entries: []packagelist.Entry{entry(older, true)},
	})
	require.NoError(t, err)
	b := startStdioWith(t, dbURL, outDir, "--allow-unsigned")
	assert.Contains(t, toolError(t, b, "create_project", map[string]any{"preview_id": kept.PreviewID}), "removed from the package list", "create from a preview of a removed version")
	// The first server converges on the new revision once its check expires.
	l = waitForRevision(t, a, 4)
	ts = l.Templates
	if assert.Len(t, ts, 1, "first server after the remove: want only 1.0.0") {
		assert.Equal(t, "1.0.0", ts[0].Version, "first server after the remove")
	}
	assert.Equal(t, int64(4), l.PackageListRevision, "first server after the remove")
	// A preview of the version still listed creates.
	p := call[struct {
		Project projectOut `json:"project"`
	}](t, a, "create_project", map[string]any{"preview_id": bare.PreviewID}).Project
	assert.Equal(t, "orders", p.Name, "create from a preview of the default: %+v", p)
}

// With DATABASE_URL and no source flag, serve refuses to start without a
// trust flag, saying how to serve a directory instead.
func TestDatabaseModeNeedsATrustFlag(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, feanorBin, "serve")
	cmd.Env = append(os.Environ(), "DATABASE_URL="+newDB(t))
	out, err := cmd.CombinedOutput()
	require.Error(t, err, "serve with DATABASE_URL and no flags:\n%s", out)
	assert.Contains(t, string(out), "package list in the database", "serve with DATABASE_URL and no flags")
	assert.Contains(t, string(out), "--templates DIR", "serve with DATABASE_URL and no flags")
}

// waitForRevision calls list_templates on cs until it serves package list
// revision rev: a server rereads the database's list once its check is due.
func waitForRevision(t *testing.T, cs *mcp.ClientSession, rev int64) listTemplatesOut {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	for {
		l := call[listTemplatesOut](t, cs, "list_templates", nil)
		if l.PackageListRevision == rev {
			return l
		}
		select {
		case <-ctx.Done():
			t.Fatalf("package list revision %d, want %d", l.PackageListRevision, rev)
		case <-time.After(200 * time.Millisecond):
		}
	}
}
