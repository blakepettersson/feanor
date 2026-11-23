package e2e

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/testcontainers/testcontainers-go"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
	"github.com/testcontainers/testcontainers-go/modules/k3s"
	tcregistry "github.com/testcontainers/testcontainers-go/modules/registry"
)

// k3sImage is a real Kubernetes API server, small enough for a test.
const k3sImage = "rancher/k3s:v1.34.1-k3s1"

// kubectl runs kubectl inside the k3s container; a manifest is copied in
// first and passed with -f.
func kubectl(t *testing.T, c *k3s.K3sContainer, manifest string, args ...string) string {
	t.Helper()
	ctx := t.Context()
	if manifest != "" {
		if err := c.CopyToContainer(ctx, []byte(manifest), "/tmp/manifest.yaml", 0o644); err != nil {
			t.Fatal(err)
		}
		args = append(args, "-f", "/tmp/manifest.yaml")
	}
	code, out, err := c.Exec(ctx, append([]string{"kubectl"}, args...), tcexec.Multiplexed())
	b, _ := io.ReadAll(out)
	if err != nil || code != 0 {
		t.Fatalf("kubectl %v: exit %d, %v\n%s", args, code, err, b)
	}
	return string(b)
}

// waitForStatus polls a Package's status (a jsonpath under .status) until
// it equals want, as the leader writes it asynchronously.
func waitForStatus(t *testing.T, c *k3s.K3sContainer, name, jsonpath, want string) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	var got string
	for time.Now().Before(deadline) {
		got = strings.TrimSpace(kubectl(t, c, "", "get", "package", name, "-n", "default", "-o", "jsonpath={.status"+jsonpath+"}"))
		if got == want {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("package %s status%s = %q, want %q", name, jsonpath, got, want)
}

// TestWatchPackages serves templates from Package resources in a real
// cluster: they appear and disappear as Packages are applied and deleted.
func TestWatchPackages(t *testing.T) {
	ctx := t.Context()
	cluster, err := k3s.Run(ctx, k3sImage)
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(cluster) })
	if err != nil {
		t.Fatal(err)
	}
	kubeconfig, err := cluster.GetKubeConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	kcPath := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(kcPath, kubeconfig, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", kcPath)
	t.Setenv("DOCKER_CONFIG", t.TempDir())

	// Without the CRD, the server refuses to start instead of waiting forever.
	out, err := exec.CommandContext(ctx, feanorBin, "serve", "--watch-packages", "--packages-namespace", "default", "--allow-unsigned").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "crd-package.yaml") {
		t.Fatalf("serve without the CRD: %v\n%s", err, out)
	}

	crd, err := os.ReadFile(filepath.Join(repoRoot, "deploy", "k8s", "crd-package.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	kubectl(t, cluster, string(crd), "apply")
	kubectl(t, cluster, "", "wait", "--for=condition=established", "--timeout=60s", "crd/packages.feanor.blakepettersson.github.io")
	checkRBAC(t, cluster)

	reg, err := tcregistry.Run(ctx, tcregistry.DefaultImage)
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(reg) })
	if err != nil {
		t.Fatal(err)
	}
	host, err := reg.HostAddress(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ref := host + "/feanor/go-service:0.1"
	if out, err := exec.CommandContext(ctx, feanorBin, "templates", "push",
		filepath.Join(repoRoot, "templates", "go-service"), ref).CombinedOutput(); err != nil {
		t.Fatalf("templates push: %v\n%s", err, out)
	}

	cs := startStdioWith(t, newDB(t), t.TempDir(), "--watch-packages", "--packages-namespace", "default", "--allow-unsigned")
	if got := templateNames(t, cs); len(got) != 0 {
		t.Errorf("before any Package: %v", got)
	}

	pkg := "apiVersion: feanor.blakepettersson.github.io/v1alpha1\nkind: Package\nmetadata:\n  name: go-service\n  namespace: default\nspec:\n  type: template\n  ref: " + ref + "\n"
	kubectl(t, cluster, pkg, "apply")
	waitForTemplates(t, cs, []string{"go-service"})

	// The replica holding the Lease (this one) reports what it resolved.
	waitForStatus(t, cluster, "go-service", `.conditions[?(@.type=="Ready")].reason`, "Loaded")
	waitForStatus(t, cluster, "go-service", ".version", "0.2.0")
	waitForStatus(t, cluster, "go-service", ".observedGeneration", "1")
	digest := strings.TrimSpace(kubectl(t, cluster, "", "get", "package", "go-service", "-n", "default", "-o", "jsonpath={.status.manifestDigest}"))
	if !strings.HasPrefix(digest, "sha256:") {
		t.Errorf("status.manifestDigest = %q", digest)
	}
	// A Package whose package can't be loaded says why.
	broken := "apiVersion: feanor.blakepettersson.github.io/v1alpha1\nkind: Package\nmetadata:\n  name: broken\n  namespace: default\nspec:\n  type: template\n  ref: " + host + "/feanor/missing:1\n"
	kubectl(t, cluster, broken, "apply")
	waitForStatus(t, cluster, "broken", `.conditions[?(@.type=="Ready")].status`, "False")
	kubectl(t, cluster, "", "delete", "package", "broken", "-n", "default")

	kubectl(t, cluster, "", "delete", "package", "go-service", "-n", "default")
	waitForTemplates(t, cs, []string{})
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

// waitForTemplates polls list_templates, since the server follows Package
// changes asynchronously.
func waitForTemplates(t *testing.T, cs *mcp.ClientSession, want []string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	for {
		var got []string
		lastErr := ""
		// A Package just applied is reported as still loading until its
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

// checkRBAC applies deploy/k8s/feanor.yaml in its own namespace and asks the
// API server whether its service account may do what the server does: the
// rest of this test runs as cluster admin, which would hide a missing verb.
func checkRBAC(t *testing.T, c *k3s.K3sContainer) {
	t.Helper()
	manifest, err := os.ReadFile(filepath.Join(repoRoot, "deploy", "k8s", "feanor.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	// Only the RBAC documents: the Deployment would start a pod nobody uses.
	var rbac []string
	for doc := range strings.SplitSeq(string(manifest), "\n---\n") {
		for _, kind := range []string{"kind: ServiceAccount", "kind: Role\n", "kind: RoleBinding"} {
			if strings.Contains(doc, kind) {
				rbac = append(rbac, doc)
				break
			}
		}
	}
	if len(rbac) != 3 {
		t.Fatalf("found %d of the 3 RBAC documents in feanor.yaml", len(rbac))
	}
	kubectl(t, c, "", "create", "namespace", "rbac-check")
	kubectl(t, c, strings.Join(rbac, "\n---\n"), "apply", "-n", "rbac-check")
	as := "--as=system:serviceaccount:rbac-check:feanor"
	for _, verb := range [][]string{
		{"get", "packages.feanor.blakepettersson.github.io"},
		{"list", "packages.feanor.blakepettersson.github.io"},
		{"watch", "packages.feanor.blakepettersson.github.io"},
		{"patch", "packages.feanor.blakepettersson.github.io", "--subresource=status"},
		{"get", "leases.coordination.k8s.io"},
		{"create", "leases.coordination.k8s.io"},
		{"update", "leases.coordination.k8s.io"},
	} {
		args := append([]string{"auth", "can-i", "-n", "rbac-check", as}, verb...)
		if got := strings.TrimSpace(kubectl(t, c, "", args...)); got != "yes" {
			t.Errorf("service account can't %v: %s", verb, got)
		}
	}
	// And nothing in another namespace.
	// can-i exits 1 for "no"; any other failure must not pass as a denial.
	code, out, err := c.Exec(t.Context(), []string{"kubectl", "auth", "can-i", "-n", "default", as, "list", "packages.feanor.blakepettersson.github.io"}, tcexec.Multiplexed())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(out)
	if got := strings.TrimSpace(string(b)); code == 0 || got != "no" {
		t.Errorf("service account outside its namespace: can-i = %q (exit %d), want no", got, code)
	}
}
