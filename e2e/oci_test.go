package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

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
	if err != nil {
		t.Fatal(err)
	}
	host, err := reg.HostAddress(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// The registry has no auth; an empty Docker config keeps the
	// developer's credentials out of it.
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	push := exec.CommandContext(ctx, feanorBin, "templates", "push",
		filepath.Join(repoRoot, "templates", "go-service"), host+"/feanor/go-service:0.1")
	out, err := push.CombinedOutput()
	if err != nil {
		t.Fatalf("templates push: %v\n%s", err, out)
	}
	// "pushed go-service@0.4.0  sha256:<content>\n<repo>:0.1@sha256:<manifest>"
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	fields := strings.Fields(lines[0])
	if len(lines) != 2 || len(fields) != 3 || !strings.HasPrefix(lines[1], host+"/feanor/go-service:0.1@sha256:") {
		t.Fatalf("templates push output:\n%s", out)
	}
	contentDigest, pinned := fields[2], lines[1]

	dbURL, outDir := newDB(t), t.TempDir()
	for _, ref := range []string{host + "/feanor/go-service:0.1", pinned} {
		cs := startStdioWith(t, dbURL, outDir, "--template-ref", ref, "--allow-unsigned")
		ts := call[struct {
			Templates []templateOut `json:"templates"`
		}](t, cs, "list_templates", nil).Templates
		// The content digest is the same as from the directory, so previews
		// and answers.json don't depend on where the template came from.
		if len(ts) != 1 || ts[0].Name != "go-service" || ts[0].Digest != contentDigest {
			t.Fatalf("%s: list_templates = %+v, want go-service at %s", ref, ts, contentDigest)
		}
	}

	cs := startStdioWith(t, dbURL, outDir, "--template-ref", pinned, "--allow-unsigned")
	inputs := map[string]any{"name": "from-oci", "owner": "platform"}
	pv := call[previewOut](t, cs, "preview_project", map[string]any{"template": "go-service", "inputs": inputs})
	created := call[struct {
		Project projectOut `json:"project"`
	}](t, cs, "create_project", map[string]any{"preview_id": pv.PreviewID}).Project
	if created.Name != "from-oci" || created.TemplateDigest != contentDigest {
		t.Errorf("create_project: %+v", created)
	}
	if _, err := os.Stat(filepath.Join(outDir, "from-oci", ".feanor", "answers.json")); err != nil {
		t.Errorf("answers.json: %v", err)
	}

	// The audit record names the exact package, which the content digest
	// alone can't: unsigned here, so no signer.
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	var repository, manifestDigest string
	var signer *string
	if err := conn.QueryRow(ctx, `SELECT details->>'package_repository', details->>'manifest_digest', details->>'signer'
		FROM audit_log WHERE action = 'project.create'`).Scan(&repository, &manifestDigest, &signer); err != nil {
		t.Fatal(err)
	}
	if repository != host+"/feanor/go-service" || !strings.HasSuffix(pinned, "@"+manifestDigest) || signer != nil {
		t.Errorf("audit: repository %q, manifest digest %q, signer %v; pushed %s", repository, manifestDigest, signer, pinned)
	}

	// The disk cache: a server caches what it loads, and one started while
	// the registry is unreachable serves the tag from there.
	cacheDir := t.TempDir()
	tagged := host + "/feanor/go-service:0.1"
	warm := startStdioWith(t, dbURL, outDir, "--template-ref", tagged, "--allow-unsigned", "--cache-dir", cacheDir)
	call[struct {
		Templates []templateOut `json:"templates"`
	}](t, warm, "list_templates", nil)
	if entries, err := filepath.Glob(filepath.Join(cacheDir, "feanor", "builds", "sha256-*", "entry.json")); err != nil || len(entries) != 1 {
		t.Fatalf("cache entries %v, %v; want the one package", entries, err)
	}
	if err := reg.Stop(ctx, nil); err != nil {
		t.Fatal(err)
	}
	cold := startStdioWith(t, dbURL, outDir, "--template-ref", tagged, "--allow-unsigned", "--cache-dir", cacheDir)
	ts := call[struct {
		Templates []templateOut `json:"templates"`
	}](t, cold, "list_templates", nil).Templates
	if len(ts) != 1 || ts[0].Digest != contentDigest {
		t.Errorf("with the registry down: list_templates = %+v; want go-service at %s from the cache", ts, contentDigest)
	}
}

// push --packages sets the entry that serves what it pushed, and a released
// version can't be pushed again with other content.
func TestPushWritesPackagesAndKeepsVersions(t *testing.T) {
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
	repo := host + "/feanor/go-service"
	push := func(dir string, args ...string) (string, error) {
		out, err := exec.CommandContext(ctx, feanorBin, append([]string{"templates", "push", dir, repo}, args...)...).CombinedOutput()
		return string(out), err
	}

	tpl := filepath.Join(t.TempDir(), "go-service")
	if err := os.CopyFS(tpl, os.DirFS(filepath.Join(repoRoot, "templates", "go-service"))); err != nil {
		t.Fatal(err)
	}
	// In a directory that doesn't exist yet, beside another template's
	// entry and a comment, which are kept.
	pkg := filepath.Join(t.TempDir(), "deploy", "packages.yaml")
	if err := os.MkdirAll(filepath.Dir(pkg), 0o755); err != nil {
		t.Fatal(err)
	}
	other := "ghcr.io/acme/feanor-templates/python-service:0.4.0"
	if err := os.WriteFile(pkg, []byte("# prod\npackages:\n  - ref: "+other+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := push(tpl, "--packages", pkg)
	if err != nil {
		t.Fatalf("push: %v\n%s", err, out)
	}
	pinned := strings.Split(strings.TrimSpace(out), "\n")[1]
	want := "# prod\npackages:\n  - ref: " + other + "\n  - ref: " + pinned + "\n"
	if b, err := os.ReadFile(pkg); err != nil || string(b) != want {
		t.Errorf("packages file = %q, %v; want %q", b, err, want)
	}

	// The same template again is fine; other content under its version isn't.
	if out, err := push(tpl); err != nil || !strings.Contains(out, pinned) {
		t.Errorf("same content again: %v\n%s", err, out)
	}
	readme := filepath.Join(tpl, "files", "README.md.tmpl")
	if err := os.WriteFile(readme, []byte("# changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := push(tpl); err == nil || !strings.Contains(out, "a released version is never replaced") {
		t.Errorf("other content, same version: %v\n%s", err, out)
	}
	if out, err := push(tpl, "--force", "--packages", pkg, "--tag-only"); err != nil {
		t.Errorf("--force: %v\n%s", err, out)
	}
	manifest, err := os.ReadFile(filepath.Join(tpl, "feanor.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	version := regexp.MustCompile(`(?m)^version:\s*(\S+)`).FindSubmatch(manifest)
	if version == nil {
		t.Fatalf("no version in\n%s", manifest)
	}
	// The template's entry is replaced, not added again.
	want = "# prod\npackages:\n  - ref: " + other + "\n  - ref: " + repo + ":" + string(version[1]) + "\n"
	if b, _ := os.ReadFile(pkg); string(b) != want {
		t.Errorf("--tag-only: packages file = %q, want %q", b, want)
	}
}

// With a trust policy, an unsigned package is refused, and its reason
// reaches the agent. (Signing needs an OIDC identity, so the accepting path
// is covered by unit tests with a fake Sigstore.)
func TestTrustPolicyRefusesUnsignedPackage(t *testing.T) {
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
	ref := host + "/feanor/go-service:0.1"
	if out, err := exec.CommandContext(ctx, feanorBin, "templates", "push",
		filepath.Join(repoRoot, "templates", "go-service"), ref).CombinedOutput(); err != nil {
		t.Fatalf("templates push: %v\n%s", err, out)
	}

	// A copy of sigstore-go's public-good trusted root, so the test needs
	// no network for TUF.
	policy := filepath.Join(t.TempDir(), "trust.yaml")
	trustedRoot := filepath.Join(repoRoot, "e2e", "testdata", "sigstore-trusted-root.json")
	if err := os.WriteFile(policy, []byte("signers:\n  - issuer: https://token.actions.githubusercontent.com\n    subjectRegExp: ^https://github\\.com/acme/\ntrustedRoot: "+trustedRoot+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cs := startStdioWith(t, newDB(t), t.TempDir(), "--template-ref", ref, "--trust-policy", policy)
	msg := toolError(t, cs, "list_templates", nil)
	if !strings.Contains(msg, "unsigned: no Sigstore bundle") {
		t.Errorf("list_templates with an unsigned package: %q", msg)
	}
}

// Without --trust-policy or --allow-unsigned, serve refuses to start rather
// than choose for the operator whether packages are verified.
func TestTemplateRefRequiresAMode(t *testing.T) {
	out, err := exec.CommandContext(t.Context(), feanorBin, "serve", "--template-ref", "localhost:1/feanor/go-service:0.1").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "need one of --trust-policy") {
		t.Errorf("serve with neither --trust-policy nor --allow-unsigned: %v\n%s", err, out)
	}
}
