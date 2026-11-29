package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/stretchr/testify/require"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	tcregistry "github.com/testcontainers/testcontainers-go/modules/registry"
)

// TestOCITemplatePackageFlow publishes a bundled template to a real registry
// with `feanor templates push`, serves it with --template-ref, and creates a
// project from it.
func TestOCITemplatePackageFlow(t *testing.T) {
	ctx := t.Context()
	reg, err := tcregistry.Run(ctx, tcregistry.DefaultImage)
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(reg) })
	require.NoError(t, err)
	host, err := reg.HostAddress(ctx)
	require.NoError(t, err)

	// The registry has no auth; an empty Docker config keeps the
	// developer's credentials out of it.
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	push := exec.CommandContext(ctx, feanorBin, "templates", "push",
		filepath.Join(repoRoot, "templates", "go-service"), host+"/feanor/go-service:0.1")
	out, err := push.CombinedOutput()
	require.NoError(t, err, "templates push:\n%s", out)
	// "pushed go-service@0.4.0  sha256:<content>\n<repo>:0.1@sha256:<manifest>"
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	fields := strings.Fields(lines[0])
	require.Len(t, lines, 2, "templates push output:\n%s", out)
	require.Len(t, fields, 3, "templates push output:\n%s", out)
	require.True(t, strings.HasPrefix(lines[1], host+"/feanor/go-service:0.1@sha256:"), "templates push output:\n%s", out)
	contentDigest, pinned := fields[2], lines[1]

	dbURL, outDir := newDB(t), t.TempDir()
	for _, ref := range []string{host + "/feanor/go-service:0.1", pinned} {
		cs := startStdioWith(t, dbURL, outDir, "--template-ref", ref, "--allow-unsigned")
		ts := call[struct {
			Templates []templateOut `json:"templates"`
		}](t, cs, "list_templates", nil).Templates
		// The content digest is the same as from the directory, so previews
		// and answers.json don't depend on where the template came from.
		require.Len(t, ts, 1, "%s: list_templates", ref)
		require.Equal(t, "go-service", ts[0].Name, "%s: list_templates", ref)
		require.Equal(t, contentDigest, ts[0].Digest, "%s: list_templates", ref)
	}

	cs := startStdioWith(t, dbURL, outDir, "--template-ref", pinned, "--allow-unsigned")
	inputs := map[string]any{"name": "from-oci", "owner": "platform"}
	pv := call[previewOut](t, cs, "preview_project", map[string]any{"template": "go-service", "inputs": inputs})
	created := call[struct {
		Project projectOut `json:"project"`
	}](t, cs, "create_project", map[string]any{"preview_id": pv.PreviewID}).Project
	assert.Equal(t, "from-oci", created.Name, "create_project")
	assert.Equal(t, contentDigest, created.TemplateDigest, "create_project")
	assert.FileExists(t, filepath.Join(outDir, "from-oci", ".feanor", "answers.json"))

	// The audit record names the exact package, which the content digest
	// alone can't: unsigned here, so no signer.
	conn, err := pgx.Connect(ctx, dbURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close(ctx) }()
	var repository, manifestDigest string
	var signer *string
	require.NoError(t, conn.QueryRow(ctx, `SELECT details->>'package_repository', details->>'manifest_digest', details->>'signer'
		FROM audit_log WHERE action = 'project.create'`).Scan(&repository, &manifestDigest, &signer))
	assert.Equal(t, host+"/feanor/go-service", repository, "audit's repository")
	assert.True(t, strings.HasSuffix(pinned, "@"+manifestDigest), "audit's manifest digest %q; pushed %s", manifestDigest, pinned)
	assert.Nil(t, signer, "audit's signer")

	// The disk cache: a server caches what it loads, and one started while
	// the registry is unreachable serves the tag from there.
	cacheDir := t.TempDir()
	tagged := host + "/feanor/go-service:0.1"
	warm := startStdioWith(t, dbURL, outDir, "--template-ref", tagged, "--allow-unsigned", "--cache-dir", cacheDir)
	call[struct {
		Templates []templateOut `json:"templates"`
	}](t, warm, "list_templates", nil)
	entries, err := filepath.Glob(filepath.Join(cacheDir, "feanor", "builds", "sha256-*", "entry.json"))
	require.NoError(t, err)
	require.Len(t, entries, 1, "cache entries: want the one package")
	require.NoError(t, reg.Stop(ctx, nil))
	cold := startStdioWith(t, dbURL, outDir, "--template-ref", tagged, "--allow-unsigned", "--cache-dir", cacheDir)
	ts := call[struct {
		Templates []templateOut `json:"templates"`
	}](t, cold, "list_templates", nil).Templates
	if assert.Len(t, ts, 1, "with the registry down: list_templates, want go-service from the cache") {
		assert.Equal(t, contentDigest, ts[0].Digest, "with the registry down: list_templates, want go-service from the cache")
	}
}

// push --packages sets the entry that serves what it pushed, and a released
// version can't be pushed again with other content.
func TestPushWritesPackagesAndKeepsVersions(t *testing.T) {
	ctx := t.Context()
	reg, err := tcregistry.Run(ctx, tcregistry.DefaultImage)
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(reg) })
	require.NoError(t, err)
	host, err := reg.HostAddress(ctx)
	require.NoError(t, err)
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	repo := host + "/feanor/go-service"
	push := func(dir string, args ...string) (string, error) {
		out, err := exec.CommandContext(ctx, feanorBin, append([]string{"templates", "push", dir, repo}, args...)...).CombinedOutput()
		return string(out), err
	}

	tpl := filepath.Join(t.TempDir(), "go-service")
	require.NoError(t, os.CopyFS(tpl, os.DirFS(filepath.Join(repoRoot, "templates", "go-service"))))
	// In a directory that doesn't exist yet, beside another template's
	// entry and a comment, which are kept.
	pkg := filepath.Join(t.TempDir(), "deploy", "packages.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(pkg), 0o755))
	other := "ghcr.io/acme/feanor-templates/python-service:0.4.0"
	require.NoError(t, os.WriteFile(pkg, []byte("# prod\npackages:\n  - ref: "+other+"\n"), 0o644))
	out, err := push(tpl, "--packages", pkg)
	require.NoError(t, err, "push:\n%s", out)
	pinned := strings.Split(strings.TrimSpace(out), "\n")[1]
	want := "# prod\npackages:\n  - ref: " + other + "\n  - ref: " + pinned + "\n"
	b, err := os.ReadFile(pkg)
	require.NoError(t, err)
	assert.Equal(t, want, string(b), "packages file")

	// The same template again is fine; other content under its version isn't.
	out, err = push(tpl)
	require.NoError(t, err, "same content again:\n%s", out)
	assert.Contains(t, out, pinned, "same content again")
	readme := filepath.Join(tpl, "files", "README.md.tmpl")
	require.NoError(t, os.WriteFile(readme, []byte("# changed\n"), 0o644))
	out, err = push(tpl)
	require.Error(t, err, "other content, same version:\n%s", out)
	assert.Contains(t, out, "a released version is never replaced", "other content, same version")
	out, err = push(tpl, "--force", "--packages", pkg, "--tag-only")
	require.NoError(t, err, "--force:\n%s", out)
	manifest, err := os.ReadFile(filepath.Join(tpl, "feanor.yaml"))
	require.NoError(t, err)
	version := regexp.MustCompile(`(?m)^version:\s*(\S+)`).FindSubmatch(manifest)
	require.NotNil(t, version, "no version in\n%s", manifest)
	// The template's entry is replaced, not added again.
	want = "# prod\npackages:\n  - ref: " + other + "\n  - ref: " + repo + ":" + string(version[1]) + "\n"
	b, _ = os.ReadFile(pkg)
	assert.Equal(t, want, string(b), "--tag-only: packages file")
}

// With a trust policy, an unsigned package is refused, and its reason
// reaches the agent. (Signing needs an OIDC identity, so the accepting path
// is covered by unit tests with a fake Sigstore.)
func TestTrustPolicyRefusesUnsignedPackage(t *testing.T) {
	ctx := t.Context()
	reg, err := tcregistry.Run(ctx, tcregistry.DefaultImage)
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(reg) })
	require.NoError(t, err)
	host, err := reg.HostAddress(ctx)
	require.NoError(t, err)
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	ref := host + "/feanor/go-service:0.1"
	out, err := exec.CommandContext(ctx, feanorBin, "templates", "push",
		filepath.Join(repoRoot, "templates", "go-service"), ref).CombinedOutput()
	require.NoError(t, err, "templates push:\n%s", out)

	// A copy of sigstore-go's public-good trusted root, so the test needs
	// no network for TUF.
	policy := filepath.Join(t.TempDir(), "trust.yaml")
	trustedRoot := filepath.Join(repoRoot, "e2e", "testdata", "sigstore-trusted-root.json")
	require.NoError(t, os.WriteFile(policy, []byte("signers:\n  - issuer: https://token.actions.githubusercontent.com\n    subjectRegExp: ^https://github\\.com/acme/\ntrustedRoot: "+trustedRoot+"\n"), 0o600))
	cs := startStdioWith(t, newDB(t), t.TempDir(), "--template-ref", ref, "--trust-policy", policy)
	msg := toolError(t, cs, "list_templates", nil)
	assert.Contains(t, msg, "unsigned: no Sigstore bundle", "list_templates with an unsigned package")
}

// Without --trust-policy or --allow-unsigned, serve refuses to start rather
// than choose for the operator whether packages are verified.
func TestTemplateRefRequiresAMode(t *testing.T) {
	out, err := exec.CommandContext(t.Context(), feanorBin, "serve", "--template-ref", "localhost:1/feanor/go-service:0.1").CombinedOutput()
	require.Error(t, err, "serve with neither --trust-policy nor --allow-unsigned:\n%s", out)
	assert.Contains(t, string(out), "need one of --trust-policy", "serve with neither --trust-policy nor --allow-unsigned")
}
