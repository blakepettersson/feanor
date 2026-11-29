package e2e

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	if err := os.CopyFS(dir, os.DirFS(filepath.Join(repoRoot, "templates", "go-service"))); err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(dir, "feanor.yaml")
	b, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifest, []byte(strings.Replace(string(b), "version: 0.4.0", "version: "+version, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.CommandContext(t.Context(), feanorBin, "templates", "push", dir, repository+":"+version).CombinedOutput()
	if err != nil {
		t.Fatalf("templates push: %v\n%s", err, out)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	_, digest, ok := strings.Cut(lines[len(lines)-1], "@")
	if !ok {
		t.Fatalf("templates push output:\n%s", out)
	}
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
	if err != nil {
		t.Fatal(err)
	}
	host, err := reg.HostAddress(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	repository := host + "/feanor/go-service"
	older, newer := pushVersion(t, repository, "1.0.0"), pushVersion(t, repository, "2.0.0")

	dbURL, outDir := newDB(t), t.TempDir()
	list := openStore(t, dbURL).PackageList()

	// No revision yet: the server starts and serves nothing, at once, and
	// says the list needs seeding.
	empty := startStdioWith(t, dbURL, outDir, "--allow-unsigned")
	if l := call[listTemplatesOut](t, empty, "list_templates", nil); len(l.Templates) != 0 || l.PackageListRevision != 0 || !strings.Contains(l.Note, "feanor packages import") {
		t.Fatalf("with no revision: %+v", l)
	}

	// Both versions, the older one the default.
	if _, err := list.Write(ctx, packagelist.Write{
		Kind: packagelist.KindImport, CreatedBy: "e2e",
		Entries: []packagelist.Entry{entry(older, true), entry(newer, false)},
	}); err != nil {
		t.Fatal(err)
	}
	// The 1.0.0 tag then moves to another build: the server serves the
	// digest the revision recorded, not what the tag names now.
	moved := filepath.Join(t.TempDir(), "go-service")
	if err := os.CopyFS(moved, os.DirFS(filepath.Join(repoRoot, "templates", "go-service"))); err != nil {
		t.Fatal(err)
	}
	manifest, err := os.ReadFile(filepath.Join(moved, "feanor.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(moved, "feanor.yaml"), []byte(strings.Replace(string(manifest), "version: 0.4.0", "version: 1.0.0", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(moved, "files", "MOVED.md"), []byte("moved\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(ctx, feanorBin, "templates", "push", moved, older.ref, "--force").CombinedOutput(); err != nil {
		t.Fatalf("templates push --force: %v\n%s", err, out)
	}

	a := startStdioWith(t, dbURL, outDir, "--allow-unsigned")
	l := call[listTemplatesOut](t, a, "list_templates", nil)
	if l.PackageListRevision != 1 || l.Note != "" {
		t.Errorf("list_templates at revision 1: revision %d, note %q", l.PackageListRevision, l.Note)
	}
	ts := l.Templates
	if len(ts) != 2 || ts[0].Version != "1.0.0" || !ts[0].Default || ts[1].Version != "2.0.0" || ts[1].Default {
		t.Fatalf("list_templates = %+v; want 1.0.0 (the default) then 2.0.0", ts)
	}
	inputs := map[string]any{"name": "orders", "owner": "payments"}
	bare := call[previewOut](t, a, "preview_project", map[string]any{"template": "go-service", "inputs": inputs})
	for _, f := range bare.Files {
		if f.Path == "MOVED.md" {
			t.Errorf("served the build the 1.0.0 tag moved to, not the recorded %s", older.digest)
		}
	}
	if bare.Digest != ts[0].Digest {
		t.Errorf("a bare name previewed %s; want the default's %s", bare.Digest, ts[0].Digest)
	}
	kept := call[previewOut](t, a, "preview_project", map[string]any{"template": "go-service@2.0.0", "inputs": map[string]any{"name": "billing", "owner": "payments"}})

	// Revisions 2 and 3 move the default away and back; revision 4 removes
	// 2.0.0, revoking the preview made of it, on every replica.
	if _, err := list.Write(ctx, packagelist.Write{
		BasedOn: 1, Kind: packagelist.KindDefault, CreatedBy: "e2e",
		Entries: []packagelist.Entry{entry(older, false), entry(newer, true)},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := list.Write(ctx, packagelist.Write{
		BasedOn: 2, Kind: packagelist.KindDefault, CreatedBy: "e2e",
		Entries: []packagelist.Entry{entry(older, true), entry(newer, false)},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := list.Write(ctx, packagelist.Write{
		BasedOn: 3, Kind: packagelist.KindRemove, CreatedBy: "e2e",
		Entries: []packagelist.Entry{entry(older, true)},
	}); err != nil {
		t.Fatal(err)
	}
	b := startStdioWith(t, dbURL, outDir, "--allow-unsigned")
	if msg := toolError(t, b, "create_project", map[string]any{"preview_id": kept.PreviewID}); !strings.Contains(msg, "removed from the package list") {
		t.Errorf("create from a preview of a removed version: %q", msg)
	}
	// The first server converges on the new revision once its check expires.
	time.Sleep(3500 * time.Millisecond)
	l = call[listTemplatesOut](t, a, "list_templates", nil)
	if ts = l.Templates; len(ts) != 1 || ts[0].Version != "1.0.0" || l.PackageListRevision != 4 {
		t.Errorf("first server after the remove: revision %d, %+v; want revision 4, only 1.0.0", l.PackageListRevision, ts)
	}
	// A preview of the version still listed creates.
	if p := call[struct {
		Project projectOut `json:"project"`
	}](t, a, "create_project", map[string]any{"preview_id": bare.PreviewID}).Project; p.Name != "orders" {
		t.Errorf("create from a preview of the default: %+v", p)
	}
}

// With DATABASE_URL and no source flag, serve refuses to start without a
// trust flag, saying how to serve a directory instead.
func TestDatabaseModeNeedsATrustFlag(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, feanorBin, "serve")
	cmd.Env = append(os.Environ(), "DATABASE_URL="+newDB(t))
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "package list in the database") || !strings.Contains(string(out), "--templates DIR") {
		t.Errorf("serve with DATABASE_URL and no flags: %v\n%s", err, out)
	}
}
