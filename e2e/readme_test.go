package e2e

import (
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcregistry "github.com/testcontainers/testcontainers-go/modules/registry"
)

// readmeBlocks are README.md's shell blocks marked `<!-- readme-test: NAME -->`
// on the line before, by name.
func readmeBlocks(t *testing.T) (string, map[string]string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(repoRoot, "README.md"))
	require.NoError(t, err)
	readme := string(b)
	blocks := map[string]string{}
	matches := regexp.MustCompile("(?m)^<!-- readme-test: ([a-z-]+) -->\n```sh\n((?s:.*?))```$").FindAllStringSubmatch(readme, -1)
	for _, m := range matches {
		blocks[m[1]] = m[2]
	}
	// A marker not directly above a sh block (or a name used twice) would
	// otherwise leave its block silently unchecked.
	markers := strings.Count(readme, "<!-- readme-test:")
	require.Len(t, blocks, markers, "README.md has %d readme-test markers but %d distinct marked sh blocks; put each marker on the line just above its ```sh fence, with its own name", markers, len(blocks))
	return readme, blocks
}

// freeAddr is a loopback address nothing listens on.
func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())
	return addr
}

// runBlock runs a README block with bash in home, as a reader whose HOME it
// is would, with this checkout's feanor first on PATH. A block ending in a
// server is started and left running until the test ends; others must
// succeed.
func runBlock(t *testing.T, home, dir, script string, background bool) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "bash", "-euo", "pipefail", "-c", script)
	cmd.Dir = dir
	// Without the runner's own credentials and database, which would change
	// what a block does or hide a variable it forgets to set.
	environ := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		return slices.Contains([]string{"GITHUB_TOKEN", "FEANOR_DISCOVERY_TOKEN", "DATABASE_URL", "PGSERVICE", "PGSSLMODE"}, k)
	})
	cmd.Env = append(environ,
		"HOME="+home, "USER=readme-user", "PATH="+filepath.Dir(feanorBin)+":"+os.Getenv("PATH"),
		"DOCKER_CONFIG="+filepath.Join(home, ".docker"),
	)
	if !background {
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s\n%s", script, out)
		return
	}
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	// Its own process group, so the server bash started stops with it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGINT)
		_ = cmd.Wait()
	})
}

// waitHealthy waits for a server on addr to answer /healthz.
func waitHealthy(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/healthz", http.NoBody)
		require.NoError(t, err)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no server became healthy on %s", addr)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// headerTransport sends one header on every request, as `claude mcp add
// --header` has the client do.
type headerTransport struct{ name, value string }

func (h headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set(h.name, h.value)
	return http.DefaultTransport.RoundTrip(r)
}

// TestReadme runs README.md's quick start: its marked shell blocks as
// written (but for a free port and a local registry in place of the
// examples'), and the agent's part through the MCP calls an agent makes.
// The install block (a download) and the connect block (`claude mcp add`)
// are inspected rather than run: the asset name it downloads, and the URL
// and header the agent connects with. A README edit changes what this runs,
// so the page can't drift from what works.
func TestReadme(t *testing.T) {
	readme, blocks := readmeBlocks(t)
	steps := []string{"install", "serve", "connect", "github", "team"}
	for _, name := range steps {
		require.Contains(t, blocks, name, "README.md has no readme-test %q block", name)
	}
	// A block this test has no step for would pass unchecked.
	require.Len(t, blocks, len(steps), "README.md has readme-test blocks TestReadme doesn't run: %v", slices.Sorted(maps.Keys(blocks)))
	home := t.TempDir()
	workdir := filepath.Join(home, "feanor")
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".docker"), 0o700)) // no registry credentials

	// 1. The download names the asset goreleaser publishes.
	assert.Contains(t, blocks["install"], "releases/download/$v/feanor_${v}_${os}_${arch}")
	// The release named is the one the reference's examples name, which the
	// release steps (docs/development.md) bump together.
	reference, err := os.ReadFile(filepath.Join(repoRoot, "docs", "reference.md"))
	require.NoError(t, err)
	versions := regexp.MustCompile(`(?m)^v=(v[^;\s]+);`)
	readmeVersion := versions.FindStringSubmatch(blocks["install"])
	require.NotNil(t, readmeVersion, "the install block's v=")
	referenceVersions := versions.FindAllStringSubmatch(string(reference), -1)
	require.NotEmpty(t, referenceVersions, "docs/reference.md's install and deploy examples' v=")
	for _, m := range referenceVersions {
		assert.Equal(t, readmeVersion[1], m[1], "docs/reference.md names another release than README.md")
	}
	goreleaser, err := os.ReadFile(filepath.Join(repoRoot, ".goreleaser.yaml"))
	require.NoError(t, err)
	assert.Contains(t, string(goreleaser), `name_template: "{{ .ProjectName }}_{{ .Tag }}_{{ .Os }}_{{ .Arch }}"`)

	// 2. The server, on a free port instead of 8080.
	addr := freeAddr(t)
	serve := blocks["serve"]
	require.Contains(t, serve, "feanor serve --transport http")
	runBlock(t, home, home, strings.Replace(serve, "feanor serve --transport http", "feanor serve --transport http --addr "+addr, 1), true)
	waitHealthy(t, addr)

	// The agent connects as `claude mcp add` says: that URL, that header.
	connectArgs := regexp.MustCompile(`--transport http feanor (\S+) --header "([^:]+): \$USER"`).FindStringSubmatch(blocks["connect"])
	require.NotNil(t, connectArgs, "the connect block's URL and header:\n%s", blocks["connect"])
	endpoint := strings.Replace(connectArgs[1], "127.0.0.1:8080", addr, 1)
	cs := connect(t, &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: &http.Client{Transport: headerTransport{connectArgs[2], "readme-user"}}})

	// 3. What the agent asked to make a template does (the templatise
	// prompt's steps), for the project, name and directory the README names.
	require.Contains(t, readme, "Turn ~/src/billing-api into a Feanor template called go-api, in ~/feanor/templates. The name and the owning team should be inputs.")
	src := filepath.Join(home, "src", "billing-api")
	require.NoError(t, os.MkdirAll(src, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(src, "README.md"), []byte("# billing-api\n\nOwned by payments.\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(src, "main.go"), []byte("package main\n\nfunc main() { println(\"billing-api\") }\n"), 0o644))
	runBlock(t, home, home, "feanor templates init ~/src/billing-api ~/feanor/templates/go-api --name go-api --replace billing-api=name --replace payments=owner", false)

	// 4. What the agent asked to create a project does.
	require.Contains(t, readme, "Create a new go-api called orders owned by checkout.")
	waitForTemplates(t, cs, []string{"go-api"})
	pv := call[previewOut](t, cs, "preview_project", map[string]any{"template": "go-api", "inputs": map[string]any{"name": "orders", "owner": "checkout"}})
	created := call[struct {
		Project projectOut `json:"project"`
	}](t, cs, "create_project", map[string]any{"preview_id": pv.PreviewID})
	require.Contains(t, readme, "`~/feanor/out/orders` as a git repository with one commit")
	log, err := exec.CommandContext(t.Context(), "git", "-C", filepath.Join(workdir, "out", "orders"), "log", "--oneline").CombinedOutput()
	require.NoError(t, err, "%s", log)
	assert.Len(t, strings.Split(strings.TrimSpace(string(log)), "\n"), 1, "one commit:\n%s", log)
	assert.FileExists(t, filepath.Join(workdir, "out", "orders", "README.md"))
	assert.Equal(t, "readme-user", created.Project.CreatedBy, "the header names who created it")

	// 5. With GitHub: the server starts as written (no repository is made).
	githubAddr := freeAddr(t)
	github := blocks["github"]
	require.Contains(t, github, "feanor serve --transport http")
	runBlock(t, home, workdir, strings.Replace(github, "feanor serve --transport http", "feanor serve --transport http --addr "+githubAddr, 1), true)
	waitHealthy(t, githubAddr)

	// A team server: the template pushed to a registry (a local one for
	// ghcr.io/your-org) and served from the packages file push wrote.
	reg, err := tcregistry.Run(t.Context(), tcregistry.DefaultImage)
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(reg) })
	require.NoError(t, err)
	host, err := reg.HostAddress(t.Context())
	require.NoError(t, err)
	team := blocks["team"]
	teamAddr := freeAddr(t)
	_, teamPort, err := net.SplitHostPort(teamAddr)
	require.NoError(t, err)
	require.Contains(t, team, "ghcr.io/your-org")
	require.Contains(t, team, "--addr :8080")
	team = strings.ReplaceAll(team, "ghcr.io/your-org", host+"/your-org")
	team = strings.Replace(team, "--addr :8080", "--addr 127.0.0.1:"+teamPort, 1)
	runBlock(t, home, workdir, team, true)
	waitHealthy(t, teamAddr)
	teamCS := connect(t, &mcp.StreamableClientTransport{Endpoint: "http://" + teamAddr + "/mcp"})
	waitForTemplates(t, teamCS, []string{"go-api"})
}
