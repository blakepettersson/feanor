package e2e

import (
	"context"
	"encoding/json"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/stretchr/testify/require"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The structs below decode tool outputs by their wire names, so the tests
// catch accidental changes to the public field names.

type templateOut struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Digest  string `json:"digest"`
	Default bool   `json:"default"`
	Loaded  bool   `json:"loaded"`
}

type listTemplatesOut struct {
	Templates           []templateOut `json:"templates"`
	PackageListRevision int64         `json:"package_list_revision"`
	Note                string        `json:"note"`
}

type previewOut struct {
	PreviewID   string   `json:"preview_id"`
	Digest      string   `json:"digest"`
	Provider    string   `json:"provider"`
	Destination string   `json:"destination"`
	Warnings    []string `json:"warnings"`
	// ArchiveDigest is set for a client provider only.
	ArchiveDigest string `json:"archive_digest"`
	Repo          struct {
		Name  string `json:"name"`
		Teams []struct {
			Name       string `json:"name"`
			Permission string `json:"permission"`
		} `json:"teams"`
	} `json:"repo"`
	Files []struct {
		Path string `json:"path"`
	} `json:"files"`
	KeyFiles map[string]string `json:"key_files"`
}

type projectOut struct {
	ID              string         `json:"id"`
	Name            string         `json:"name"`
	Owner           string         `json:"owner"`
	RepoURL         string         `json:"repo_url"`
	TemplateName    string         `json:"template_name"`
	TemplateVersion string         `json:"template_version"`
	TemplateDigest  string         `json:"template_digest"`
	Inputs          map[string]any `json:"inputs"`
	CreatedBy       string         `json:"created_by"`
	State           string         `json:"state"`
	DraftExpiresAt  string         `json:"draft_expires_at"`
	Namespace       string         `json:"namespace"`
	ExternalID      string         `json:"external_id"`
	Description     string         `json:"description"`
	Language        string         `json:"language"`
	Topics          []string       `json:"topics"`
}

// startStdio runs the feanor binary as an MCP server over stdio, the way a
// local client (Claude Code, Cursor) does.
func startStdio(t *testing.T, dbURL, outDir string) *mcp.ClientSession {
	t.Helper()
	return startStdioWith(t, dbURL, outDir, "--templates", filepath.Join(repoRoot, "templates"))
}

// startStdioWith runs the feanor binary over stdio with the given template
// source flags and environment additions.
func startStdioWith(t *testing.T, dbURL, outDir string, sourceArgs ...string) *mcp.ClientSession {
	t.Helper()
	cs, _ := startStdioLogged(t, dbURL, outDir, sourceArgs...)
	return cs
}

// startStdioLogged is startStdioWith, also returning the server's log, for
// a test that waits on something only the log shows.
func startStdioLogged(t *testing.T, dbURL, outDir string, sourceArgs ...string) (*mcp.ClientSession, *serverLog) {
	t.Helper()
	args := append([]string{"serve", "--transport", "stdio", "--out", outDir}, sourceArgs...)
	cmd := exec.CommandContext(t.Context(), feanorBin, args...)
	cmd.Env = append(os.Environ(), "DATABASE_URL="+dbURL, "USER=e2e-user")
	log := &serverLog{}
	cmd.Stderr = log
	return connect(t, &mcp.CommandTransport{Command: cmd}), log
}

// serverLog passes a server's log through to stderr and keeps it, so a test
// can count the lines that say something.
type serverLog struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (l *serverLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	l.buf.Write(p)
	l.mu.Unlock()
	return os.Stderr.Write(p)
}

// count is how many log lines contain s.
func (l *serverLog) count(s string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for line := range strings.Lines(l.buf.String()) {
		if strings.Contains(line, s) {
			n++
		}
	}
	return n
}

// startHTTP runs the feanor binary with Streamable HTTP, as deployed in-cluster.
func startHTTP(t *testing.T, dbURL, outDir string) (*mcp.ClientSession, string) {
	t.Helper()
	return startHTTPWith(t, dbURL, outDir, nil)
}

// startHTTPWith is startHTTP with more flags, made from the address the
// server listens on (for --public-url).
func startHTTPWith(t *testing.T, dbURL, outDir string, extra func(addr string) []string) (*mcp.ClientSession, string) {
	t.Helper()
	endpoint := serveHTTP(t, dbURL, outDir, extra)
	return connect(t, &mcp.StreamableClientTransport{Endpoint: endpoint}), endpoint
}

// serveHTTP runs the feanor binary with Streamable HTTP and returns its MCP
// endpoint once it is healthy.
func serveHTTP(t *testing.T, dbURL, outDir string, extra func(addr string) []string) string {
	t.Helper()
	l, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	_ = l.Close()

	args := []string{"serve", "--transport", "http", "--addr", addr, "--templates", filepath.Join(repoRoot, "templates"), "--out", outDir}
	if extra != nil {
		args = append(args, extra(addr)...)
	}
	cmd := exec.CommandContext(t.Context(), feanorBin, args...)
	cmd.Env = append(os.Environ(), "DATABASE_URL="+dbURL)
	cmd.Stderr = os.Stderr
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Signal(os.Interrupt)
		_ = cmd.Wait()
	})

	deadline := time.Now().Add(15 * time.Second)
	for {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/healthz", http.NoBody)
		require.NoError(t, err)
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("feanor did not become healthy on %s: %v", addr, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	return "http://" + addr + "/mcp"
}

func connect(t *testing.T, transport mcp.Transport) *mcp.ClientSession {
	t.Helper()
	return connectWith(t, transport, nil, nil)
}

// connectWith is connect with client options (an elicitation handler, say)
// and session options (a protocol version).
func connectWith(t *testing.T, transport mcp.Transport, copts *mcp.ClientOptions, sopts *mcp.ClientSessionOptions) *mcp.ClientSession {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "feanor-e2e", Version: "test"}, copts)
	cs, err := client.Connect(ctx, transport, sopts)
	require.NoError(t, err, "connect")
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

// call invokes a tool and decodes its structured output into T. It fails the
// test on a protocol error or a tool error.
func call[T any](t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any) T {
	t.Helper()
	res := callRaw(t, cs, tool, args)
	require.False(t, res.IsError, "%s: tool error: %s", tool, text(res))
	var out T
	b, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(b, &out), "%s: decode %s", tool, b)
	return out
}

func callRaw(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	require.NoError(t, err, tool)
	return res
}

// toolError calls a tool that must fail and returns its error text.
func toolError(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any) string {
	t.Helper()
	res := callRaw(t, cs, tool, args)
	require.True(t, res.IsError, "%s: want a tool error, got success", tool)
	return text(res)
}

func text(res *mcp.CallToolResult) string {
	var parts []string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			parts = append(parts, tc.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// TestCreateProjectFlow walks the primary path: from "I need a new service"
// to a repo registered in the catalog, then checks the catalog survives a
// server restart.
func TestCreateProjectFlow(t *testing.T) {
	dbURL, outDir := newDB(t), t.TempDir()
	cs := startStdio(t, dbURL, outDir)

	// 1. Discover templates.
	list := call[listTemplatesOut](t, cs, "list_templates", nil)
	ts := list.Templates
	require.NotEmpty(t, ts, "list_templates")
	require.Equal(t, "go-service", ts[0].Name, "list_templates")
	require.NotEmpty(t, ts[0].Digest, "list_templates")
	// A template directory serves no package list.
	assert.Zero(t, list.PackageListRevision, "list_templates from a directory")
	assert.Empty(t, list.Note, "list_templates from a directory")

	// 2. Invalid inputs: every problem is reported at once.
	msg := toolError(t, cs, "preview_project", map[string]any{
		"template": "go-service", "inputs": map[string]any{"name": "Not Valid"},
	})
	for _, want := range []string{"name:", "owner: required"} {
		assert.Contains(t, msg, want, "preview error")
	}

	// An unknown digest is refused, not resolved to some other build.
	msg = toolError(t, cs, "preview_project", map[string]any{
		"template": "go-service@sha256:" + strings.Repeat("0", 64), "inputs": map[string]any{"name": "orders", "owner": "payments"},
	})
	assert.Contains(t, msg, "template not found", "preview with an unknown digest")

	// 3. Preview, pinned to the listed digest: writes nothing, honours
	// conditions, always adds answers.json.
	inputs := map[string]any{"name": "orders", "owner": "payments", "with_docker": false}
	pv := call[previewOut](t, cs, "preview_project", map[string]any{"template": "go-service@" + ts[0].Digest, "inputs": inputs})
	assert.Equal(t, ts[0].Digest, pv.Digest, "preview digest, want the pinned one")
	paths := map[string]bool{}
	for _, f := range pv.Files {
		paths[f.Path] = true
	}
	assert.True(t, paths[".feanor/answers.json"], "preview files %v", paths)
	assert.False(t, paths["Dockerfile"], "preview files %v", paths)
	assert.NotEmpty(t, pv.KeyFiles["README.md"], "key files %v", pv.KeyFiles)
	// The owner input becomes the team given access, shown before creating.
	if assert.Len(t, pv.Repo.Teams, 1, "preview repo.teams, want payments with maintain") {
		assert.Equal(t, "payments", pv.Repo.Teams[0].Name, "preview repo.teams")
		assert.Equal(t, "maintain", pv.Repo.Teams[0].Permission, "preview repo.teams")
	}
	_, err := os.Stat(filepath.Join(outDir, "orders"))
	require.ErrorIs(t, err, fs.ErrNotExist, "preview wrote to disk")

	// 4. Create.
	createdOut := call[struct {
		Project  projectOut `json:"project"`
		Warnings []string   `json:"warnings"`
	}](t, cs, "create_project", map[string]any{"preview_id": pv.PreviewID})
	created := createdOut.Project
	// The local provider can't give the owner team access, and says so.
	if assert.Len(t, createdOut.Warnings, 1, "create_project warnings") {
		assert.Contains(t, createdOut.Warnings[0], "payments:maintain", "create_project warnings")
	}
	assert.Equal(t, "orders", created.Name, "create_project")
	assert.Equal(t, "payments", created.Owner, "create_project")
	assert.Equal(t, "0.4.0", created.TemplateVersion, "create_project")
	assert.Equal(t, "e2e-user", created.CreatedBy, "create_project")
	// The local provider makes a repository with one commit, as GitHub does.
	log, err := exec.CommandContext(t.Context(), "git", "-C", filepath.Join(outDir, "orders"), "log", "--format=%s").Output()
	require.NoError(t, err, "git log of the created project")
	assert.Equal(t, "Initial commit from Feanor", strings.TrimSpace(string(log)), "git log of the created project")
	answers, err := os.ReadFile(filepath.Join(outDir, "orders", ".feanor", "answers.json"))
	require.NoError(t, err, "answers.json")
	assert.Contains(t, string(answers), `"go-service"`, "answers.json")

	// 5. The same preview can't create a second repo.
	msg = toolError(t, cs, "create_project", map[string]any{"preview_id": pv.PreviewID})
	assert.Contains(t, msg, "orders", "duplicate create error")

	// 6. Restart the server on the same database: the catalog persists.
	_ = cs.Close()
	cs = startStdio(t, dbURL, outDir)

	listed := call[struct {
		Projects []projectOut `json:"projects"`
	}](t, cs, "list_projects", map[string]any{"owner": "payments"}).Projects
	require.Len(t, listed, 1, "list_projects after restart")
	require.Equal(t, created.ID, listed[0].ID, "list_projects after restart")
	got := call[struct {
		Project projectOut `json:"project"`
	}](t, cs, "get_project", map[string]any{"id": created.ID}).Project
	assert.Equal(t, "orders", got.Inputs["name"], "get_project")
	assert.Equal(t, "go-service", got.TemplateName, "get_project")
	for _, ref := range []string{"orders", "ORDERS", created.RepoURL} {
		ctxOut := call[struct {
			Found   bool        `json:"found"`
			Project *projectOut `json:"project"`
		}](t, cs, "get_context_for", map[string]any{"ref": ref})
		if assert.True(t, ctxOut.Found, "get_context_for %q", ref) {
			assert.Equal(t, created.ID, ctxOut.Project.ID, "get_context_for %q", ref)
		}
	}
	msg = toolError(t, cs, "preview_project", map[string]any{"template": "go-service", "inputs": inputs})
	assert.Contains(t, msg, "orders", "preview of a taken name after restart")
	empty := call[struct {
		Projects []projectOut `json:"projects"`
	}](t, cs, "list_projects", map[string]any{"owner": "nobody"})
	assert.NotNil(t, empty.Projects, "list_projects returned null projects; want an empty list")
}

// TestHTTPTransport is a smoke test of the in-cluster setup: Streamable HTTP
// and Postgres.
func TestHTTPTransport(t *testing.T) {
	cs, _ := startHTTP(t, newDB(t), t.TempDir())
	pv := call[previewOut](t, cs, "preview_project", map[string]any{
		"template": "go-service", "inputs": map[string]any{"name": "ledger", "owner": "finance"},
	})
	created := call[struct {
		Project projectOut `json:"project"`
	}](t, cs, "create_project", map[string]any{"preview_id": pv.PreviewID}).Project
	ctxOut := call[struct {
		Found bool `json:"found"`
	}](t, cs, "get_context_for", map[string]any{"ref": "ledger"})
	assert.Equal(t, "ledger", created.Name, "created")
	assert.True(t, ctxOut.Found, "get_context_for the created project")
}

// A web page must not be able to call tools through a browser that can reach
// the server (there is no authentication yet). MCP clients send no Origin.
func TestHTTPRejectsCrossOriginBrowserRequests(t *testing.T) {
	_, endpoint := startHTTP(t, newDB(t), t.TempDir())
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_projects","arguments":{}}}`
	for _, tc := range []struct {
		name    string
		headers map[string]string
		want    int
	}{
		{"cross-site fetch", map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"}, http.StatusForbidden},
		{"cross-origin without fetch metadata", map[string]string{"Origin": "https://evil.example"}, http.StatusForbidden},
		{"no browser headers (an MCP client)", nil, 0}, // anything but 403
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint, strings.NewReader(body))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			_ = resp.Body.Close()
			if tc.want != 0 {
				assert.Equal(t, tc.want, resp.StatusCode, "status")
			} else {
				assert.NotEqual(t, http.StatusForbidden, resp.StatusCode, "non-browser request was refused")
			}
		})
	}
}

// The templatise prompt through the binary: listed, and filled. This build
// isn't stamped with a release version (it reports "dev"), so it offers no
// release binaries.
func TestTemplatisePrompt(t *testing.T) {
	cs := startStdio(t, "", t.TempDir())
	list, err := cs.ListPrompts(t.Context(), nil)
	require.NoError(t, err)
	require.Len(t, list.Prompts, 1, "prompts")
	require.Equal(t, "templatise", list.Prompts[0].Name, "prompts")
	got, err := cs.GetPrompt(t.Context(), &mcp.GetPromptParams{Name: "templatise", Arguments: map[string]string{"source": "~/src/ledger", "name": "ledger-svc"}})
	require.NoError(t, err)
	require.Len(t, got.Messages, 1, "get")
	text := got.Messages[0].Content.(*mcp.TextContent).Text
	for _, want := range []string{"starting from ~/src/ledger, named ledger-svc", "development build", "feanor templates init SRC OUT"} {
		assert.Contains(t, text, want, "prompt")
	}
	// The same text as a tool, for agents, decoded by its wire name.
	tool := call[struct {
		Instructions string `json:"instructions"`
	}](t, cs, "templatise_instructions", map[string]any{"source": "~/src/ledger", "name": "ledger-svc"})
	assert.Equal(t, text, tool.Instructions, "templatise_instructions differs from the prompt")
}
