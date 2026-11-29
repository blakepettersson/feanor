package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/stretchr/testify/require"

	"github.com/blakepettersson/feanor/internal/catalog"
	"github.com/blakepettersson/feanor/internal/delivery"
)

// clientCreateOut decodes create_project's output for a client provider by
// its wire names.
type clientCreateOut struct {
	Project       *struct{} `json:"project"`
	Warnings      []string  `json:"warnings"`
	Next          string    `json:"next"`
	DownloadURL   string    `json:"download_url"`
	ArchiveDigest string    `json:"archive_digest"`
	Command       string    `json:"command"`
	ExpiresAt     string    `json:"expires_at"`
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
	require.Len(t, ps, 1, "list_providers")
	require.Equal(t, "client", ps[0].Kind, "list_providers")
	require.True(t, ps[0].Default, "list_providers = %+v", ps)

	inputs := map[string]any{"name": "ledger", "owner": "payments"}
	assert.Contains(t, toolError(t, cs, "preview_project", map[string]any{"template": "go-service", "inputs": inputs}), "pass directory", "no directory")

	dir := filepath.Join(t.TempDir(), "code")
	pv := call[previewOut](t, cs, "preview_project", map[string]any{"template": "go-service", "inputs": inputs, "directory": dir})
	require.Equal(t, dir+"/ledger on your machine", pv.Destination, "preview's destination")
	require.True(t, strings.HasPrefix(pv.ArchiveDigest, "sha256:"), "preview: archive digest %q", pv.ArchiveDigest)

	c := call[clientCreateOut](t, cs, "create_project", map[string]any{"preview_id": pv.PreviewID})
	require.Equal(t, pv.ArchiveDigest, c.ArchiveDigest, "create: %+v", c)
	require.True(t, strings.HasPrefix(c.DownloadURL, base+"/deliveries/"), "create: %+v", c)
	require.NotEmpty(t, c.Command, "create: %+v", c)
	require.Nil(t, c.Project, "create: %+v", c)
	exp, err := time.Parse(time.RFC3339, c.ExpiresAt)
	require.NoError(t, err, "expires_at")
	assert.GreaterOrEqual(t, time.Until(exp), 50*time.Minute, "expires_at %q, want about an hour away", c.ExpiresAt)

	out, err := runAsCaller(t, c.Command)
	require.NoError(t, err, "command:\n%s", out)
	project := filepath.Join(dir, "ledger")
	assert.FileExists(t, filepath.Join(project, ".feanor", "answers.json"), "unpacked project:\n%s", out)
	log, err := exec.CommandContext(t.Context(), "git", "-C", project, "log", "--format=%s").Output()
	require.NoError(t, err, "git log")
	assert.Equal(t, "Initial commit from Feanor", strings.TrimSpace(string(log)), "git log")

	// The link works once; the error tells the agent what to do.
	out, err = runAsCaller(t, c.Command)
	require.Error(t, err, "second run:\n%s", out)
	assert.Contains(t, out, "already used", "second run")
	// The completed download registered a draft, which holds the name.
	listed := call[struct {
		Projects []projectOut `json:"projects"`
	}](t, cs, "list_projects", nil).Projects
	require.Len(t, listed, 1, "list_projects")
	require.Equal(t, "ledger", listed[0].Name, "list_projects")
	require.Equal(t, "client", listed[0].State, "list_projects")
	require.Empty(t, listed[0].RepoURL, "list_projects")
	require.Equal(t, "payments", listed[0].Owner, "list_projects")
	exp, err = time.Parse(time.RFC3339, listed[0].DraftExpiresAt)
	require.NoError(t, err, "draft_expires_at")
	assert.GreaterOrEqual(t, time.Until(exp), 29*24*time.Hour, "draft_expires_at %q, want about 30 days away", listed[0].DraftExpiresAt)
	assert.Contains(t, toolError(t, cs, "preview_project", map[string]any{"template": "go-service", "inputs": inputs, "directory": dir}), "already exists", "preview of a drafted name")

	// Pushed somewhere no provider here can read: claimed, unchecked.
	assert.Contains(t, toolError(t, cs, "link_repo", map[string]any{"name": "nope", "repo_url": "https://code.example/acme/nope"}), "no draft", "link_repo of an unknown name")
	l := call[struct {
		Project  projectOut `json:"project"`
		Verified bool       `json:"verified"`
		Note     string     `json:"note"`
	}](t, cs, "link_repo", map[string]any{"name": "ledger", "repo_url": "https://code.example/acme/ledger"})
	assert.False(t, l.Verified, "link_repo = %+v", l)
	assert.Contains(t, l.Note, "not checked", "link_repo")
	assert.Empty(t, l.Project.State, "link_repo")
	assert.Equal(t, "https://code.example/acme/ledger", l.Project.RepoURL, "link_repo")
	assert.Empty(t, l.Project.DraftExpiresAt, "link_repo")
	got := call[struct {
		Project projectOut `json:"project"`
	}](t, cs, "get_project", map[string]any{"id": listed[0].ID}).Project
	assert.Equal(t, "https://code.example/acme/ledger", got.RepoURL, "get_project after link")
	assert.Empty(t, got.State, "get_project after link")
}

func TestPostgresDrafts(t *testing.T) {
	ctx := t.Context()
	s := openStore(t, newDB(t))
	// Postgres expires drafts by its own clock, so these are relative to now.
	future, past := time.Now().Add(24*time.Hour), time.Now().Add(-time.Minute)
	draft := func(id, name string, expires time.Time) catalog.Project {
		p := project(id, name, "payments", "go-service", "0.3.0", 0)
		p.RepoURL, p.State, p.DraftExpiresAt = "", catalog.StateClient, &expires
		return p
	}
	for _, p := range []catalog.Project{draft("prj_live", "ledger", future), draft("prj_old", "billing", past)} {
		require.NoError(t, s.PutProject(ctx, p))
	}
	got, err := s.GetProject(ctx, "prj_live")
	require.NoError(t, err, "live draft")
	require.Equal(t, catalog.StateClient, got.State, "live draft")
	require.NotNil(t, got.DraftExpiresAt, "live draft")
	require.WithinDuration(t, future.Truncate(time.Microsecond), *got.DraftExpiresAt, 0, "live draft")
	// An expired draft is invisible, and its name is free again.
	_, err = s.GetProject(ctx, "prj_old")
	require.ErrorIs(t, err, catalog.ErrNotFound, "expired draft")
	list, _ := s.ListProjects(ctx, catalog.Filter{})
	if assert.Len(t, list, 1, "list") {
		assert.Equal(t, "prj_live", list[0].ID, "list")
	}
	require.NoError(t, s.PutProject(ctx, project("prj_new", "billing", "payments", "go-service", "0.3.0", 0)), "the expired draft's name")
	// A live draft holds its name.
	require.ErrorIs(t, s.PutProject(ctx, project("prj_dup", "Ledger", "payments", "go-service", "0.3.0", 0)), catalog.ErrConflict, "a live draft's name")
	// Claiming clears the draft fields.
	got.RepoURL, got.State, got.DraftExpiresAt = "https://github.com/acme/ledger", "", nil
	require.NoError(t, s.PutProject(ctx, got))
	got, _ = s.GetProject(ctx, "prj_live")
	assert.Empty(t, got.State, "claimed")
	assert.Nil(t, got.DraftExpiresAt, "claimed")
	assert.Equal(t, "https://github.com/acme/ledger", got.RepoURL, "claimed")
}

func TestPostgresDeliveries(t *testing.T) {
	ctx := t.Context()
	s := openStore(t, newDB(t))
	put := func(h, preview string, created time.Time) {
		t.Helper()
		d := delivery.Delivery{HandleHash: h, PreviewID: preview, Name: "ledger", Digest: "sha256:" + h, CreatedAt: created, ExpiresAt: created.Add(time.Hour)}
		require.NoError(t, s.PutDelivery(ctx, d))
	}
	// Preview IDs can be long; they are stored, not indexed.
	long := "pv2_" + strings.Repeat("x", 10_000)
	put("a", long, base)
	put("b", "pv2_b", base)
	got, err := s.GetDelivery(ctx, "a")
	require.NoError(t, err, "get a")
	require.Equal(t, long, got.PreviewID, "get a")
	require.Equal(t, "sha256:a", got.Digest, "get a")
	require.WithinDuration(t, base.Add(time.Hour), got.ExpiresAt, 0, "get a")
	require.True(t, got.UsedAt.IsZero(), "get a: used at %v", got.UsedAt)
	n, err := s.CountUnexpired(ctx, base)
	require.NoError(t, err, "unexpired")
	assert.Equal(t, 2, n, "unexpired")

	// The same preview again gets a second link and keeps the first.
	put("c", long, base.Add(time.Minute))
	_, err = s.GetDelivery(ctx, "a")
	require.NoError(t, err, "first link of a preview")

	// Used once; a second completion keeps the first time.
	require.NoError(t, s.MarkUsed(ctx, "b", base.Add(2*time.Minute), time.Time{}))
	require.NoError(t, s.MarkUsed(ctx, "b", base.Add(3*time.Minute), time.Time{}))
	got, _ = s.GetDelivery(ctx, "b")
	assert.WithinDuration(t, base.Add(2*time.Minute), got.UsedAt, 0, "used at")
	n, _ = s.CountUnexpired(ctx, base.Add(5*time.Minute))
	assert.Equal(t, 3, n, "unexpired after use: a used link is still stored")
	require.ErrorIs(t, s.MarkUsed(ctx, "nope", base, time.Time{}), delivery.ErrNotFound, "unknown")

	// Expired links are dropped when the next one is stored.
	put("d", "pv2_d", base.Add(2*time.Hour))
	for _, h := range []string{"a", "b", "c"} {
		_, err := s.GetDelivery(ctx, h)
		require.ErrorIs(t, err, delivery.ErrNotFound, "expired %s kept", h)
	}
}

// Both stores decide claims alike, and with Postgres two replicas claiming
// one link at once get it once.
func TestDeliveryClaims(t *testing.T) {
	ctx := t.Context()
	for name, s := range map[string]delivery.Store{"postgres": openStore(t, newDB(t)), "memory": delivery.NewMemoryStore()} {
		put := func(h string) {
			require.NoError(t, s.PutDelivery(ctx, delivery.Delivery{HandleHash: h, PreviewID: "pv2_" + h, Digest: "sha256:" + h, CreatedAt: base, ExpiresAt: base.Add(time.Hour)}))
		}
		put("a")
		claim := func(h string, at time.Time) error { return s.ClaimDelivery(ctx, h, at, at.Add(time.Minute)) }
		require.NoError(t, claim("a", base), "%s: first claim", name)
		require.ErrorIs(t, claim("a", base.Add(30*time.Second)), delivery.ErrBusy, "%s: while held", name)
		require.NoError(t, claim("a", base.Add(time.Minute)), "%s: once the hold passed", name)
		require.NoError(t, s.ReleaseDelivery(ctx, "a", base.Add(2*time.Minute)))
		got, _ := s.GetDelivery(ctx, "a")
		assert.Equal(t, 2, got.Attempts, "%s: after release", name)
		assert.True(t, got.ClaimedUntil.IsZero(), "%s: after release: %+v", name, got)
		for i := 2; i < delivery.MaxAttempts; i++ {
			require.NoError(t, claim("a", base), "%s: attempt %d", name, i+1)
			_ = s.ReleaseDelivery(ctx, "a", base.Add(time.Minute))
		}
		require.ErrorIs(t, claim("a", base), delivery.ErrExhausted, "%s: past MaxAttempts", name)

		put("b")
		require.NoError(t, claim("b", base))
		require.NoError(t, s.MarkUsed(ctx, "b", base, base.Add(time.Minute)))
		got, _ = s.GetDelivery(ctx, "b")
		assert.False(t, got.UsedAt.IsZero(), "%s: used: %+v", name, got)
		assert.True(t, got.ClaimedUntil.IsZero(), "%s: used: %+v", name, got)
		require.ErrorIs(t, claim("b", base), delivery.ErrUsed, "%s: a used link", name)
		put("c")
		require.ErrorIs(t, claim("c", base.Add(time.Hour)), delivery.ErrExpired, "%s: expired", name)
		require.ErrorIs(t, claim("nope", base), delivery.ErrNotFound, "%s: unknown", name)
		require.ErrorIs(t, s.ReleaseDelivery(ctx, "nope", base), delivery.ErrNotFound, "%s: release unknown", name)

		// A download whose hold passed, and was taken by another, releases
		// and finishes without touching the other's hold.
		put("e")
		require.NoError(t, claim("e", base))
		require.NoError(t, claim("e", base.Add(time.Minute))) // the first's hold passed
		require.NoError(t, s.ReleaseDelivery(ctx, "e", base.Add(time.Minute)))
		require.NoError(t, s.MarkUsed(ctx, "e", base.Add(time.Minute), base.Add(time.Minute)))
		got, _ = s.GetDelivery(ctx, "e")
		assert.WithinDuration(t, base.Add(2*time.Minute), got.ClaimedUntil, 0, "%s: the second download's hold", name)
		// A held link outlives its expiry until its download ends.
		put("f")
		require.NoError(t, claim("f", base.Add(59*time.Minute+30*time.Second)))
		require.NoError(t, s.PutDelivery(ctx, delivery.Delivery{HandleHash: "g", PreviewID: "pv2_g", Digest: "sha256:g", CreatedAt: base.Add(time.Hour), ExpiresAt: base.Add(2 * time.Hour)}))
		_, err := s.GetDelivery(ctx, "f")
		require.NoError(t, err, "%s: a held, expired link was dropped", name)
		_, err = s.GetDelivery(ctx, "c")
		require.ErrorIs(t, err, delivery.ErrNotFound, "%s: an expired link nobody holds was kept", name)

		// Many at once: exactly one gets it.
		put("d")
		var wg sync.WaitGroup
		var mu sync.Mutex
		won := 0
		for range 8 {
			wg.Go(func() {
				if claim("d", base) == nil {
					mu.Lock()
					won++
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		assert.Equal(t, 1, won, "%s: concurrent claims won", name)
	}
}
