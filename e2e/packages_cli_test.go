package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/testcontainers/testcontainers-go"
	tcregistry "github.com/testcontainers/testcontainers-go/modules/registry"
)

// versionDir is the bundled go-service template, copied, as version.
func versionDir(t *testing.T, version string) string {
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
	return dir
}

// feanor runs the binary with DATABASE_URL, failing the test unless it
// exits as wantOK says, and returns its combined output.
func feanor(t *testing.T, dbURL string, wantOK bool, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), feanorBin, args...)
	cmd.Env = append(os.Environ(), "DATABASE_URL="+dbURL, "USER=e2e-user")
	out, err := cmd.CombinedOutput()
	if (err == nil) != wantOK {
		t.Fatalf("feanor %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// The package list through the CLI: publish on push, add, default, remove,
// history, rollback, list, export and a seeding import.
func TestPackagesCLI(t *testing.T) {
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
	dbURL := newDB(t)

	// Revision 1: pushed and published at once.
	out := feanor(t, dbURL, true, "templates", "push", versionDir(t, "1.0.0"), repository, "--publish", "--reason", "first release")
	if !strings.Contains(out, "revision 1 (add)") || !strings.Contains(out, "+ go-service@1.0.0") {
		t.Fatalf("push --publish:\n%s", out)
	}
	// Revision 2: pushed, then added by reference.
	feanor(t, dbURL, true, "templates", "push", versionDir(t, "2.0.0"), repository)
	out = feanor(t, dbURL, true, "packages", "add", repository+":2.0.0", "--reason", "second release")
	if !strings.Contains(out, "revision 2 (add)") || !strings.Contains(out, "+ go-service@2.0.0  "+repository+":2.0.0  (the default)") {
		t.Fatalf("packages add:\n%s", out)
	}
	// The default can't be removed while 1.0.0 stays listed.
	if out = feanor(t, dbURL, false, "packages", "remove", "go-service@2.0.0"); !strings.Contains(out, "is go-service's default") {
		t.Errorf("removing the default:\n%s", out)
	}
	feanor(t, dbURL, true, "packages", "default", "go-service", "1.0.0", "--reason", "back out 2.0.0")
	out = feanor(t, dbURL, true, "packages", "remove", "go-service@2.0.0", "--as", "oncall")
	if !strings.Contains(out, "revision 4 (remove)") {
		t.Fatalf("packages remove:\n%s", out)
	}
	out = feanor(t, dbURL, true, "packages", "rollback", "2")
	if !strings.Contains(out, "revision 5 (rollback)") || !strings.Contains(out, "restores go-service@2.0.0") {
		t.Fatalf("packages rollback:\n%s", out)
	}

	out = feanor(t, dbURL, true, "packages", "history")
	for _, want := range []string{"5  ", "rollback to 2", "4  ", "oncall  remove", `"back out 2.0.0"`, "1  ", "e2e-user  add", `"first release"`} {
		if !strings.Contains(out, want) {
			t.Errorf("history doesn't mention %q:\n%s", want, out)
		}
	}
	out = feanor(t, dbURL, true, "packages", "list")
	if !strings.Contains(out, "revision 5") || !strings.Contains(out, "1.0.0") || !strings.Contains(out, "2.0.0") {
		t.Errorf("list:\n%s", out)
	}
	exported := feanor(t, dbURL, true, "packages", "export")
	if !strings.Contains(exported, "packages:") || !strings.Contains(exported, repository+":2.0.0") || strings.Contains(exported, ":1.0.0") {
		t.Errorf("export (rollback to 2 made 2.0.0 the default):\n%s", exported)
	}

	// A seeding import into a database with a list writes nothing.
	file := filepath.Join(t.TempDir(), "packages.yaml")
	if err := os.WriteFile(file, []byte(exported), 0o600); err != nil {
		t.Fatal(err)
	}
	if out = feanor(t, dbURL, true, "packages", "import", file, "--if-empty"); !strings.Contains(out, "already has a package list (revision 5)") {
		t.Errorf("import --if-empty:\n%s", out)
	}
	// Into a fresh one, a file listing nothing (deploy/k8s's ConfigMap before
	// it is filled in) writes nothing, so the real file still seeds revision 1.
	fresh := newDB(t)
	empty := filepath.Join(t.TempDir(), "empty.yaml")
	if err := os.WriteFile(empty, []byte("packages: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out = feanor(t, fresh, true, "packages", "import", empty, "--if-empty"); !strings.Contains(out, "lists no packages; nothing imported") {
		t.Errorf("import --if-empty of an empty file:\n%s", out)
	}
	if out = feanor(t, fresh, true, "packages", "import", file, "--if-empty"); !strings.Contains(out, "revision 1 (import)") {
		t.Errorf("import --if-empty into a fresh database:\n%s", out)
	}
	if out = feanor(t, "", false, "packages", "list"); !strings.Contains(out, "set DATABASE_URL") {
		t.Errorf("without DATABASE_URL:\n%s", out)
	}
}
