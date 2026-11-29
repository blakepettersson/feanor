package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/stretchr/testify/require"

	"github.com/testcontainers/testcontainers-go"
	tcregistry "github.com/testcontainers/testcontainers-go/modules/registry"
)

// versionDir is the bundled go-service template, copied, as version.
func versionDir(t *testing.T, version string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "go-service")
	require.NoError(t, os.CopyFS(dir, os.DirFS(filepath.Join(repoRoot, "templates", "go-service"))))
	manifest := filepath.Join(dir, "feanor.yaml")
	b, err := os.ReadFile(manifest)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(manifest, []byte(strings.Replace(string(b), "version: 0.4.0", "version: "+version, 1)), 0o600))
	return dir
}

// feanor runs the binary with DATABASE_URL, failing the test unless it
// exits as wantOK says, and returns its combined output.
func feanor(t *testing.T, dbURL string, wantOK bool, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), feanorBin, args...)
	cmd.Env = append(os.Environ(), "DATABASE_URL="+dbURL, "USER=e2e-user")
	out, err := cmd.CombinedOutput()
	if wantOK {
		require.NoError(t, err, "feanor %s:\n%s", strings.Join(args, " "), out)
	} else {
		require.Error(t, err, "feanor %s:\n%s", strings.Join(args, " "), out)
	}
	return string(out)
}

// The package list through the CLI: publish on push, add, default, remove,
// history, rollback, list, export and a seeding import.
func TestPackagesCLI(t *testing.T) {
	ctx := t.Context()
	reg, err := tcregistry.Run(ctx, tcregistry.DefaultImage)
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(reg) })
	require.NoError(t, err)
	host, err := reg.HostAddress(ctx)
	require.NoError(t, err)
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	repository := host + "/feanor/go-service"
	dbURL := newDB(t)

	// Revision 1: pushed and published at once.
	out := feanor(t, dbURL, true, "templates", "push", versionDir(t, "1.0.0"), repository, "--publish", "--reason", "first release")
	require.Contains(t, out, "revision 1 (add)", "push --publish")
	require.Contains(t, out, "+ go-service@1.0.0", "push --publish")
	// Revision 2: pushed, then added by reference.
	feanor(t, dbURL, true, "templates", "push", versionDir(t, "2.0.0"), repository)
	out = feanor(t, dbURL, true, "packages", "add", repository+":2.0.0", "--reason", "second release")
	require.Contains(t, out, "revision 2 (add)", "packages add")
	require.Contains(t, out, "+ go-service@2.0.0  "+repository+":2.0.0  (the default)", "packages add")
	// The default can't be removed while 1.0.0 stays listed.
	out = feanor(t, dbURL, false, "packages", "remove", "go-service@2.0.0")
	assert.Contains(t, out, "is go-service's default", "removing the default")
	feanor(t, dbURL, true, "packages", "default", "go-service", "1.0.0", "--reason", "back out 2.0.0")
	out = feanor(t, dbURL, true, "packages", "remove", "go-service@2.0.0", "--as", "oncall")
	require.Contains(t, out, "revision 4 (remove)", "packages remove")
	out = feanor(t, dbURL, true, "packages", "rollback", "2")
	require.Contains(t, out, "revision 5 (rollback)", "packages rollback")
	require.Contains(t, out, "restores go-service@2.0.0", "packages rollback")

	out = feanor(t, dbURL, true, "packages", "history")
	for _, want := range []string{"5  ", "rollback to 2", "4  ", "oncall  remove", `"back out 2.0.0"`, "1  ", "e2e-user  add", `"first release"`} {
		assert.Contains(t, out, want, "history")
	}
	out = feanor(t, dbURL, true, "packages", "list")
	assert.Contains(t, out, "revision 5", "list")
	assert.Contains(t, out, "1.0.0", "list")
	assert.Contains(t, out, "2.0.0", "list")
	exported := feanor(t, dbURL, true, "packages", "export")
	assert.Contains(t, exported, "packages:", "export")
	assert.Contains(t, exported, repository+":2.0.0", "export")
	assert.NotContains(t, exported, ":1.0.0", "export (rollback to 2 made 2.0.0 the default)")

	// A seeding import into a database with a list writes nothing.
	file := filepath.Join(t.TempDir(), "packages.yaml")
	require.NoError(t, os.WriteFile(file, []byte(exported), 0o600))
	out = feanor(t, dbURL, true, "packages", "import", file, "--if-empty")
	assert.Contains(t, out, "already has a package list (revision 5)", "import --if-empty")
	// Into a fresh one, a file listing nothing (deploy/k8s's ConfigMap before
	// it is filled in) writes nothing, so the real file still seeds revision 1.
	fresh := newDB(t)
	empty := filepath.Join(t.TempDir(), "empty.yaml")
	require.NoError(t, os.WriteFile(empty, []byte("packages: []\n"), 0o600))
	out = feanor(t, fresh, true, "packages", "import", empty, "--if-empty")
	assert.Contains(t, out, "lists no packages; nothing imported", "import --if-empty of an empty file")
	out = feanor(t, fresh, true, "packages", "import", file, "--if-empty")
	assert.Contains(t, out, "revision 1 (import)", "import --if-empty into a fresh database")
	out = feanor(t, "", false, "packages", "list")
	assert.Contains(t, out, "set DATABASE_URL", "without DATABASE_URL")
}
