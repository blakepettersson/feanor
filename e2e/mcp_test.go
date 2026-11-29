package e2e

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The structs below decode tool outputs by their wire names, so the tests
// catch accidental changes to the public field names.

type templateOut struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Digest  string `json:"digest"`
	Default bool   `json:"default"`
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
	args := append([]string{"serve", "--transport", "stdio", "--out", outDir}, sourceArgs...)
	cmd := exec.CommandContext(t.Context(), feanorBin, args...)
	cmd.Env = append(os.Environ(), "DATABASE_URL="+dbURL, "USER=e2e-user")
	cmd.Stderr = os.Stderr
	return connect(t, &mcp.CommandTransport{Command: cmd})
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
	l, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()

	args := []string{"serve", "--transport", "http", "--addr", addr, "--templates", filepath.Join(repoRoot, "templates"), "--out", outDir}
	if extra != nil {
		args = append(args, extra(addr)...)
	}
	cmd := exec.CommandContext(t.Context(), feanorBin, args...)
	cmd.Env = append(os.Environ(), "DATABASE_URL="+dbURL)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Signal(os.Interrupt)
		_ = cmd.Wait()
	})

	deadline := time.Now().Add(15 * time.Second)
	for {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/healthz", http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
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
	endpoint := "http://" + addr + "/mcp"
	return connect(t, &mcp.StreamableClientTransport{Endpoint: endpoint}), endpoint
}

func connect(t *testing.T, transport mcp.Transport) *mcp.ClientSession {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "feanor-e2e", Version: "test"}, nil)
	cs, err := client.Connect(ctx, transport, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

// call invokes a tool and decodes its structured output into T. It fails the
// test on a protocol error or a tool error.
func call[T any](t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any) T {
	t.Helper()
	res := callRaw(t, cs, tool, args)
	if res.IsError {
		t.Fatalf("%s: tool error: %s", tool, text(res))
	}
	var out T
	b, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("%s: decode %s: %v", tool, b, err)
	}
	return out
}

func callRaw(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	return res
}

// toolError calls a tool that must fail and returns its error text.
func toolError(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any) string {
	t.Helper()
	res := callRaw(t, cs, tool, args)
	if !res.IsError {
		t.Fatalf("%s: want a tool error, got success", tool)
	}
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
	if len(ts) == 0 || ts[0].Name != "go-service" || ts[0].Digest == "" {
		t.Fatalf("list_templates: %+v", ts)
	}
	// A template directory serves no package list.
	if list.PackageListRevision != 0 || list.Note != "" {
		t.Errorf("list_templates from a directory: revision %d, note %q", list.PackageListRevision, list.Note)
	}

	// 2. Invalid inputs: every problem is reported at once.
	msg := toolError(t, cs, "preview_project", map[string]any{
		"template": "go-service", "inputs": map[string]any{"name": "Not Valid"},
	})
	for _, want := range []string{"name:", "owner: required"} {
		if !strings.Contains(msg, want) {
			t.Errorf("preview error %q does not mention %q", msg, want)
		}
	}

	// An unknown digest is refused, not resolved to some other build.
	if msg := toolError(t, cs, "preview_project", map[string]any{
		"template": "go-service@sha256:" + strings.Repeat("0", 64), "inputs": map[string]any{"name": "orders", "owner": "payments"},
	}); !strings.Contains(msg, "template not found") {
		t.Errorf("preview with an unknown digest: %q", msg)
	}

	// 3. Preview, pinned to the listed digest: writes nothing, honours
	// conditions, always adds answers.json.
	inputs := map[string]any{"name": "orders", "owner": "payments", "with_docker": false}
	pv := call[previewOut](t, cs, "preview_project", map[string]any{"template": "go-service@" + ts[0].Digest, "inputs": inputs})
	if pv.Digest != ts[0].Digest {
		t.Errorf("preview digest %s, want the pinned %s", pv.Digest, ts[0].Digest)
	}
	paths := map[string]bool{}
	for _, f := range pv.Files {
		paths[f.Path] = true
	}
	if !paths[".feanor/answers.json"] || paths["Dockerfile"] || pv.KeyFiles["README.md"] == "" {
		t.Errorf("preview files %v, key files %v", paths, pv.KeyFiles)
	}
	// The owner input becomes the team given access, shown before creating.
	if len(pv.Repo.Teams) != 1 || pv.Repo.Teams[0].Name != "payments" || pv.Repo.Teams[0].Permission != "maintain" {
		t.Errorf("preview repo.teams = %+v, want payments with maintain", pv.Repo.Teams)
	}
	if _, err := os.Stat(filepath.Join(outDir, "orders")); !os.IsNotExist(err) {
		t.Fatalf("preview wrote to disk: %v", err)
	}

	// 4. Create.
	createdOut := call[struct {
		Project  projectOut `json:"project"`
		Warnings []string   `json:"warnings"`
	}](t, cs, "create_project", map[string]any{"preview_id": pv.PreviewID})
	created := createdOut.Project
	// The local provider can't give the owner team access, and says so.
	if len(createdOut.Warnings) != 1 || !strings.Contains(createdOut.Warnings[0], "payments:maintain") {
		t.Errorf("create_project warnings = %v", createdOut.Warnings)
	}
	if created.Name != "orders" || created.Owner != "payments" || created.TemplateVersion != "0.4.0" || created.CreatedBy != "e2e-user" {
		t.Errorf("create_project: %+v", created)
	}
	// The local provider makes a repository with one commit, as GitHub does.
	if log, err := exec.CommandContext(t.Context(), "git", "-C", filepath.Join(outDir, "orders"), "log", "--format=%s").Output(); err != nil || strings.TrimSpace(string(log)) != "Initial commit from Feanor" {
		t.Errorf("git log of the created project: %q, %v", log, err)
	}
	answers, err := os.ReadFile(filepath.Join(outDir, "orders", ".feanor", "answers.json"))
	if err != nil || !strings.Contains(string(answers), `"go-service"`) {
		t.Errorf("answers.json: %s %v", answers, err)
	}

	// 5. The same preview can't create a second repo.
	if msg := toolError(t, cs, "create_project", map[string]any{"preview_id": pv.PreviewID}); !strings.Contains(msg, "orders") {
		t.Errorf("duplicate create error: %q", msg)
	}

	// 6. Restart the server on the same database: the catalog persists.
	_ = cs.Close()
	cs = startStdio(t, dbURL, outDir)

	listed := call[struct {
		Projects []projectOut `json:"projects"`
	}](t, cs, "list_projects", map[string]any{"owner": "payments"}).Projects
	if len(listed) != 1 || listed[0].ID != created.ID {
		t.Fatalf("list_projects after restart: %+v", listed)
	}
	got := call[struct {
		Project projectOut `json:"project"`
	}](t, cs, "get_project", map[string]any{"id": created.ID}).Project
	if got.Inputs["name"] != "orders" || got.TemplateName != "go-service" {
		t.Errorf("get_project: %+v", got)
	}
	for _, ref := range []string{"orders", "ORDERS", created.RepoURL} {
		ctxOut := call[struct {
			Found   bool        `json:"found"`
			Project *projectOut `json:"project"`
		}](t, cs, "get_context_for", map[string]any{"ref": ref})
		if !ctxOut.Found || ctxOut.Project.ID != created.ID {
			t.Errorf("get_context_for %q: %+v", ref, ctxOut)
		}
	}
	if msg := toolError(t, cs, "preview_project", map[string]any{"template": "go-service", "inputs": inputs}); !strings.Contains(msg, "orders") {
		t.Errorf("preview of a taken name after restart: %q", msg)
	}
	empty := call[struct {
		Projects []projectOut `json:"projects"`
	}](t, cs, "list_projects", map[string]any{"owner": "nobody"})
	if empty.Projects == nil {
		t.Error("list_projects returned null projects; want an empty list")
	}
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
	if created.Name != "ledger" || !ctxOut.Found {
		t.Errorf("created %+v, found %v", created, ctxOut.Found)
	}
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
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if tc.want != 0 && resp.StatusCode != tc.want {
				t.Errorf("status %d, want %d", resp.StatusCode, tc.want)
			}
			if tc.want == 0 && resp.StatusCode == http.StatusForbidden {
				t.Errorf("non-browser request was refused")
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
	if err != nil || len(list.Prompts) != 1 || list.Prompts[0].Name != "templatise" {
		t.Fatalf("prompts = %+v, %v", list, err)
	}
	got, err := cs.GetPrompt(t.Context(), &mcp.GetPromptParams{Name: "templatise", Arguments: map[string]string{"source": "~/src/ledger", "name": "ledger-svc"}})
	if err != nil || len(got.Messages) != 1 {
		t.Fatalf("get = %+v, %v", got, err)
	}
	text := got.Messages[0].Content.(*mcp.TextContent).Text
	for _, want := range []string{"starting from ~/src/ledger, named ledger-svc", "development build", "feanor templates init SRC OUT"} {
		if !strings.Contains(text, want) {
			t.Errorf("prompt lacks %q:\n%s", want, text)
		}
	}
	// The same text as a tool, for agents, decoded by its wire name.
	tool := call[struct {
		Instructions string `json:"instructions"`
	}](t, cs, "templatise_instructions", map[string]any{"source": "~/src/ledger", "name": "ledger-svc"})
	if tool.Instructions != text {
		t.Errorf("templatise_instructions differs from the prompt:\n%s", tool.Instructions)
	}
}
