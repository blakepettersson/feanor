package e2e

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blakepettersson/feanor/internal/catalog"
	"github.com/blakepettersson/feanor/internal/delivery"
)

// clientCreateOut decodes create_project's output for a client provider by
// its wire names.
type clientCreateOut struct {
	Project struct {
		ID string `json:"id"`
	} `json:"project"`
	Warnings      []string `json:"warnings"`
	Next          string   `json:"next"`
	DownloadURL   string   `json:"download_url"`
	ArchiveDigest string   `json:"archive_digest"`
	Command       string   `json:"command"`
	ExpiresAt     string   `json:"expires_at"`
}

// runAsCaller runs a download command with sh, as the caller's agent would
// on their machine, with git's identity set for the commit.
func runAsCaller(t *testing.T, command string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "sh", "-c", command)
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=Dev", "GIT_AUTHOR_EMAIL=dev@example.com", "GIT_COMMITTER_NAME=Dev", "GIT_COMMITTER_EMAIL=dev@example.com")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// TestClientProvider runs a central-style server whose only provider is the
// client provider, and goes from preview to a git repository on "the
// caller's machine" by running the command create_project returns.
func TestClientProvider(t *testing.T) {
	for _, tool := range []string{"sh", "curl", "tar", "git"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s on this machine", tool)
		}
	}
	cs, endpoint := startHTTPWith(t, newDB(t), t.TempDir(), func(addr string) []string {
		return []string{"--provider", "client", "--public-url", "http://" + addr, "--insecure-public-url"}
	})
	base := strings.TrimSuffix(endpoint, "/mcp")

	ps := call[struct {
		Providers []struct {
			Name    string `json:"name"`
			Kind    string `json:"kind"`
			Default bool   `json:"default"`
		} `json:"providers"`
	}](t, cs, "list_providers", nil).Providers
	if len(ps) != 1 || ps[0].Kind != "client" || !ps[0].Default {
		t.Fatalf("list_providers = %+v", ps)
	}

	inputs := map[string]any{"name": "ledger", "owner": "payments"}
	if msg := toolError(t, cs, "preview_project", map[string]any{"template": "go-service", "inputs": inputs}); !strings.Contains(msg, "pass directory") {
		t.Errorf("no directory: %q", msg)
	}

	dir := filepath.Join(t.TempDir(), "code")
	pv := call[previewOut](t, cs, "preview_project", map[string]any{"template": "go-service", "inputs": inputs, "directory": dir})
	if pv.Destination != dir+"/ledger on your machine" || !strings.HasPrefix(pv.ArchiveDigest, "sha256:") {
		t.Fatalf("preview: destination %q, archive digest %q", pv.Destination, pv.ArchiveDigest)
	}

	c := call[clientCreateOut](t, cs, "create_project", map[string]any{"preview_id": pv.PreviewID})
	if c.ArchiveDigest != pv.ArchiveDigest || !strings.HasPrefix(c.DownloadURL, base+"/deliveries/") || c.Command == "" || c.Project.ID != "" {
		t.Fatalf("create: %+v", c)
	}
	if exp, err := time.Parse(time.RFC3339, c.ExpiresAt); err != nil || time.Until(exp) < 50*time.Minute {
		t.Errorf("expires_at %q (%v), want about an hour away", c.ExpiresAt, err)
	}

	out, err := runAsCaller(t, c.Command)
	if err != nil {
		t.Fatalf("command: %v\n%s", err, out)
	}
	project := filepath.Join(dir, "ledger")
	if _, err := os.Stat(filepath.Join(project, ".feanor", "answers.json")); err != nil {
		t.Errorf("unpacked project: %v\n%s", err, out)
	}
	log, err := exec.CommandContext(t.Context(), "git", "-C", project, "log", "--format=%s").Output()
	if err != nil || strings.TrimSpace(string(log)) != "Initial commit from Feanor" {
		t.Errorf("git log: %q, %v", log, err)
	}

	// The link works once; the error tells the agent what to do.
	if out, err := runAsCaller(t, c.Command); err == nil || !strings.Contains(out, "already used") {
		t.Errorf("second run: %v\n%s", err, out)
	}
	// The completed download registered a draft, which holds the name.
	listed := call[struct {
		Projects []projectOut `json:"projects"`
	}](t, cs, "list_projects", nil).Projects
	if len(listed) != 1 || listed[0].Name != "ledger" || listed[0].State != "client" || listed[0].RepoURL != "" || listed[0].Owner != "payments" {
		t.Fatalf("list_projects = %+v", listed)
	}
	if exp, err := time.Parse(time.RFC3339, listed[0].DraftExpiresAt); err != nil || time.Until(exp) < 29*24*time.Hour {
		t.Errorf("draft_expires_at %q (%v), want about 30 days away", listed[0].DraftExpiresAt, err)
	}
	if msg := toolError(t, cs, "preview_project", map[string]any{"template": "go-service", "inputs": inputs, "directory": dir}); !strings.Contains(msg, "already exists") {
		t.Errorf("preview of a drafted name: %q", msg)
	}

	// Pushed somewhere no provider here can read: claimed, unchecked.
	if msg := toolError(t, cs, "link_repo", map[string]any{"name": "nope", "repo_url": "https://code.example/acme/nope"}); !strings.Contains(msg, "no draft") {
		t.Errorf("link_repo of an unknown name: %q", msg)
	}
	l := call[struct {
		Project  projectOut `json:"project"`
		Verified bool       `json:"verified"`
		Note     string     `json:"note"`
	}](t, cs, "link_repo", map[string]any{"name": "ledger", "repo_url": "https://code.example/acme/ledger"})
	if l.Verified || !strings.Contains(l.Note, "not checked") || l.Project.State != "" || l.Project.RepoURL != "https://code.example/acme/ledger" || l.Project.DraftExpiresAt != "" {
		t.Errorf("link_repo = %+v", l)
	}
	got := call[struct {
		Project projectOut `json:"project"`
	}](t, cs, "get_project", map[string]any{"id": listed[0].ID}).Project
	if got.RepoURL != "https://code.example/acme/ledger" || got.State != "" {
		t.Errorf("get_project after link = %+v", got)
	}
}

func TestPostgresDrafts(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, newDB(t))
	// Postgres expires drafts by its own clock, so these are relative to now.
	future, past := time.Now().Add(24*time.Hour), time.Now().Add(-time.Minute)
	draft := func(id, name string, expires time.Time) catalog.Project {
		p := project(id, name, "payments", "go-service", "0.3.0", 0)
		p.RepoURL, p.State, p.DraftExpiresAt = "", catalog.StateClient, &expires
		return p
	}
	for _, p := range []catalog.Project{draft("prj_live", "ledger", future), draft("prj_old", "billing", past)} {
		if err := s.PutProject(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.GetProject(ctx, "prj_live")
	if err != nil || got.State != catalog.StateClient || got.DraftExpiresAt == nil || !got.DraftExpiresAt.Equal(future.Truncate(time.Microsecond)) {
		t.Fatalf("live draft = %+v, %v", got, err)
	}
	// An expired draft is invisible, and its name is free again.
	if _, err := s.GetProject(ctx, "prj_old"); !errors.Is(err, catalog.ErrNotFound) {
		t.Errorf("expired draft: %v", err)
	}
	if list, _ := s.ListProjects(ctx, catalog.Filter{}); len(list) != 1 || list[0].ID != "prj_live" {
		t.Errorf("list = %+v", list)
	}
	if err := s.PutProject(ctx, project("prj_new", "billing", "payments", "go-service", "0.3.0", 0)); err != nil {
		t.Errorf("the expired draft's name: %v", err)
	}
	// A live draft holds its name.
	if err := s.PutProject(ctx, project("prj_dup", "Ledger", "payments", "go-service", "0.3.0", 0)); !errors.Is(err, catalog.ErrConflict) {
		t.Errorf("a live draft's name: %v", err)
	}
	// Claiming clears the draft fields.
	got.RepoURL, got.State, got.DraftExpiresAt = "https://github.com/acme/ledger", "", nil
	if err := s.PutProject(ctx, got); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetProject(ctx, "prj_live"); got.State != "" || got.DraftExpiresAt != nil || got.RepoURL != "https://github.com/acme/ledger" {
		t.Errorf("claimed = %+v", got)
	}
}

func TestPostgresDeliveries(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, newDB(t))
	put := func(h, preview string, created time.Time) {
		t.Helper()
		d := delivery.Delivery{HandleHash: h, PreviewID: preview, Name: "ledger", Digest: "sha256:" + h, CreatedAt: created, ExpiresAt: created.Add(time.Hour)}
		if err := s.PutDelivery(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	// Preview IDs can be long; they are stored, not indexed.
	long := "pv2_" + strings.Repeat("x", 10_000)
	put("a", long, base)
	put("b", "pv2_b", base)
	got, err := s.GetDelivery(ctx, "a")
	if err != nil || got.PreviewID != long || got.Digest != "sha256:a" || !got.ExpiresAt.Equal(base.Add(time.Hour)) || !got.UsedAt.IsZero() {
		t.Fatalf("get a = %+v, %v", got, err)
	}
	if n, err := s.CountUnexpired(ctx, base); err != nil || n != 2 {
		t.Errorf("unexpired = %d, %v", n, err)
	}

	// The same preview again gets a second link and keeps the first.
	put("c", long, base.Add(time.Minute))
	if _, err := s.GetDelivery(ctx, "a"); err != nil {
		t.Errorf("first link of a preview: %v", err)
	}

	// Used once; a second completion keeps the first time.
	if err := s.MarkUsed(ctx, "b", base.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkUsed(ctx, "b", base.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetDelivery(ctx, "b"); !got.UsedAt.Equal(base.Add(2 * time.Minute)) {
		t.Errorf("used at %v", got.UsedAt)
	}
	if n, _ := s.CountUnexpired(ctx, base.Add(5*time.Minute)); n != 3 {
		t.Errorf("unexpired after use = %d, want 3: a used link is still stored", n)
	}
	if err := s.MarkUsed(ctx, "nope", base); !errors.Is(err, delivery.ErrNotFound) {
		t.Errorf("unknown: %v", err)
	}

	// Expired links are dropped when the next one is stored.
	put("d", "pv2_d", base.Add(2*time.Hour))
	for _, h := range []string{"a", "b", "c"} {
		if _, err := s.GetDelivery(ctx, h); !errors.Is(err, delivery.ErrNotFound) {
			t.Errorf("expired %s kept: %v", h, err)
		}
	}
}
