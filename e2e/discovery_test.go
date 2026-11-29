package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/stretchr/testify/require"

	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/blakepettersson/feanor/internal/catalog"
	"github.com/blakepettersson/feanor/internal/catalog/postgres"
)

// fakeGitHub answers discovery's GraphQL repository query from orgs, two
// repositories a page; failPage makes that page of that org fail.
type fakeGitHub struct {
	mu       sync.Mutex
	orgs     map[string][]map[string]any
	failOrg  string
	failPage int
	// files are repository files by repository name, then "head:path".
	files map[string]map[string]string
}

func ghRepo(id, org, name string) map[string]any {
	return map[string]any{
		"id": id, "name": name, "url": "https://github.com/" + org + "/" + name, "description": name + " service",
		"isArchived": false, "isFork": false, "visibility": "PUBLIC", "primaryLanguage": map[string]any{"name": "Go"},
		"repositoryTopics": map[string]any{"nodes": []any{}},
		"defaultBranchRef": map[string]any{"target": map[string]any{"oid": "head-" + id}},
	}
}

func (f *fakeGitHub) set(org, id string, change func(r map[string]any) bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.orgs[org] = slices.DeleteFunc(f.orgs[org], func(r map[string]any) bool { return r["id"] == id && !change(r) })
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var req struct {
		Variables map[string]any `json:"variables"`
	}
	b, _ := io.ReadAll(r.Body)
	if r.URL.Path != "/graphql" || r.Header.Get("Authorization") != "Bearer discovery-token" || json.Unmarshal(b, &req) != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if _, list := req.Variables["after"]; !list {
		f.serveFiles(w, req.Variables)
		return
	}
	org, _ := req.Variables["org"].(string)
	start := 0
	if after, _ := req.Variables["after"].(string); after != "" {
		_, _ = fmt.Sscan(after, &start)
	}
	if org == f.failOrg && start/2+1 == f.failPage {
		_, _ = io.WriteString(w, `{"errors":[{"type":"INTERNAL","message":"something went wrong"}]}`)
		return
	}
	repos := f.orgs[org]
	end := min(start+2, len(repos))
	_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
		"rateLimit": map[string]any{"cost": 1, "remaining": 4999},
		"organization": map[string]any{"repositories": map[string]any{
			"pageInfo": map[string]any{"hasNextPage": end < len(repos), "endCursor": fmt.Sprint(end)},
			"nodes":    repos[start:end],
		}},
	}})
}

// serveFiles answers discovery's files query: alias rN reads repository
// vars["rNn"] at the "head:path" expressions in vars["rNa"] (answers.json)
// and vars["rNc0".."rNc2"] (the CODEOWNERS paths).
func (f *fakeGitHub) serveFiles(w http.ResponseWriter, vars map[string]any) {
	data := map[string]any{}
	for k, v := range vars {
		alias, ok := strings.CutSuffix(k, "n")
		if !ok || !strings.HasPrefix(alias, "r") {
			continue
		}
		files := f.files[v.(string)]
		file := func(expr any) any {
			text, ok := files[expr.(string)]
			if !ok {
				return nil
			}
			return map[string]any{"__typename": "Blob", "text": text, "byteSize": len(text), "isBinary": false, "isTruncated": false}
		}
		data[alias] = map[string]any{"answers": file(vars[alias+"a"]), "co0": file(vars[alias+"c0"]), "co1": file(vars[alias+"c1"]), "co2": file(vars[alias+"c2"])}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}

// discover runs `feanor discover` against the fake GitHub at api.
func discover(t *testing.T, dbURL, api string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), feanorBin, "discover", "github,org=acme,org=acme-labs,api="+api)
	cmd.Env = append(os.Environ(), "DATABASE_URL="+dbURL, "FEANOR_DISCOVERY_TOKEN=discovery-token")
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	return string(out), err
}

// byName lists the catalog, gone projects too, by name.
func byName(t *testing.T, s *postgres.Store) map[string]catalog.Project {
	t.Helper()
	ps, err := s.ListProjects(t.Context(), catalog.Filter{IncludeGone: true})
	require.NoError(t, err)
	out := map[string]catalog.Project{}
	for _, p := range ps {
		out[p.Name] = p
	}
	return out
}

// Scans of two orgs through the binary: a project Feanor created is matched
// to its repository, a name taken in another org is skipped until freed, a
// rename keeps the project, an archive shows, and a deleted repository is
// gone only after two complete scans, an incomplete one between them not
// counting.
func TestDiscoverGitHub(t *testing.T) {
	ctx := t.Context()
	dbURL := newDB(t)
	s := openStore(t, dbURL)
	require.NoError(t, s.PutProject(ctx, project("prj_mine", "billing", "payments", "go-service", "1.0.0", time.Hour)))
	fork := ghRepo("R_5", "acme", "billing-fork")
	fork["isFork"] = true
	f := &fakeGitHub{orgs: map[string][]map[string]any{
		"acme":      {ghRepo("R_2", "acme", "api"), ghRepo("R_1", "acme", "billing"), fork, ghRepo("R_3", "acme", "old-svc"), ghRepo("R_4", "acme", "secret")},
		"acme-labs": {ghRepo("R_10", "acme-labs", "api"), ghRepo("R_11", "acme-labs", "tools")},
	}, files: map[string]map[string]string{
		// billing was upgraded in its repository, and CODEOWNERS gives it
		// to another team: both outrank what Feanor recorded at creation.
		"billing": {
			"head-R_1:.feanor/answers.json": `{"template":"go-service","version":"1.1.0","digest":"sha256:y","inputs":{"name":"billing","port":8080}}`,
			"head-R_1:.github/CODEOWNERS":   "* @acme/ledger-team\n/docs/ @alice\n",
		},
	}}
	srv := httptest.NewServer(f)
	defer srv.Close()

	out, err := discover(t, dbURL, srv.URL)
	require.NoError(t, err, "first scan:\n%s", out)
	assert.Contains(t, out, "github/acme: 4 listed, 4 read, 0 skipped, 0 linked, 0 gone, cost 3, complete", "first scan output")
	assert.Contains(t, out, "github/acme-labs: 2 listed, 2 read, 1 skipped, 0 linked, 0 gone, cost 1, complete", "first scan output")
	got := byName(t, s)
	billing := got["billing"]
	assert.Equal(t, "prj_mine", billing.ID, "Feanor's billing after discovery")
	assert.Equal(t, catalog.SourceFeanor, billing.Source, "Feanor's billing after discovery")
	assert.Equal(t, strings.TrimPrefix(srv.URL, "http://")+":R_1", billing.ExternalID, "Feanor's billing after discovery")
	assert.Equal(t, "acme", billing.Namespace, "Feanor's billing after discovery")
	assert.Equal(t, "billing service", billing.Description, "Feanor's billing after discovery")
	assert.Equal(t, "ledger-team", billing.Owner, "Feanor's billing after discovery")
	assert.Equal(t, "1.1.0", billing.TemplateVersion, "Feanor's billing after discovery")
	assert.Equal(t, "sha256:y", billing.TemplateDigest, "Feanor's billing after discovery")
	api := got["api"]
	assert.Equal(t, "acme", api.Namespace, "api")
	assert.Equal(t, catalog.SourceDiscovered, api.Source, "api")
	assert.Equal(t, "Go", api.Language, "api")
	assert.NotContains(t, got, "billing-fork", "projects")
	assert.Len(t, got, 5, "projects = %v", slices.Sorted(maps.Keys(got)))
	cs, _ := s.Claims(ctx, "prj_mine")
	assert.Equal(t, "archived/github.repo description/github.repo head/github.repo language/github.repo name/github.repo name/feanor "+
		"owner/github.codeowners owner/feanor owners_by_path/github.codeowners repo_url/github.repo repo_url/feanor template/github.answers template/feanor", summary(cs), "billing's claims")

	// Renamed, archived and deleted on GitHub.
	apiID := got["api"].ID
	f.set("acme", "R_2", func(r map[string]any) bool {
		r["name"], r["url"] = "api-gateway", "https://github.com/acme/api-gateway"
		return true
	})
	f.set("acme", "R_3", func(r map[string]any) bool { r["isArchived"] = true; return true })
	f.set("acme", "R_4", func(map[string]any) bool { return false })
	// tools is renamed to a name another project has: skipped from now
	// on, but still there, so never marked gone.
	f.set("acme-labs", "R_11", func(r map[string]any) bool {
		r["name"], r["url"] = "billing", "https://github.com/acme-labs/billing"
		return true
	})
	out, err = discover(t, dbURL, srv.URL)
	require.NoError(t, err, "second scan:\n%s", out)
	got = byName(t, s)
	assert.Equal(t, apiID, got["api-gateway"].ID, "renamed api")
	assert.Equal(t, "https://github.com/acme/api-gateway", got["api-gateway"].RepoURL, "renamed api")
	// The rename freed "api", so acme-labs' is recorded now.
	assert.Equal(t, "acme-labs", got["api"].Namespace, "api after the rename = %+v", got["api"])
	assert.Equal(t, catalog.StateArchived, got["old-svc"].State, "old-svc")
	assert.Empty(t, got["secret"].State, "secret")

	// A scan that ends early marks nothing, and says so.
	f.failOrg, f.failPage = "acme", 2
	out, err = discover(t, dbURL, srv.URL)
	require.Error(t, err, "partial scan:\n%s", out)
	assert.Contains(t, out, "github/acme: 2 listed, 0 read, 0 skipped, 0 linked, 0 gone, cost 1, incomplete", "partial scan")
	assert.Empty(t, byName(t, s)["secret"].State, "secret marked gone on an incomplete scan")

	f.failOrg = ""
	out, err = discover(t, dbURL, srv.URL)
	require.NoError(t, err, "fourth scan:\n%s", out)
	assert.Contains(t, out, "github/acme: 3 listed, 0 read, 0 skipped, 0 linked, 1 gone", "fourth scan")
	assert.Equal(t, catalog.StateGone, byName(t, s)["secret"].State, "secret after two complete scans without it")
	list, _ := s.ListProjects(ctx, catalog.Filter{Name: "secret"})
	assert.Empty(t, list, "a gone project is listed by default")
	list, _ = s.ListProjects(ctx, catalog.Filter{Name: "billing"})
	if assert.Len(t, list, 1, "billing") {
		assert.Empty(t, list[0].State, "billing")
	}
	tools := byName(t, s)["tools"]
	assert.Empty(t, tools.State, "tools, renamed to a taken name")
	assert.Equal(t, "acme-labs", tools.Namespace, "tools, renamed to a taken name")
}

// A scan that records a repository between Feanor creating it and
// registering it: the registration absorbs the discovered project.
func TestPostgresAbsorbsOwnRepository(t *testing.T) {
	ctx := t.Context()
	s := openStore(t, newDB(t))
	name, err := catalog.NewClaim(catalog.FromGitHubRepo, catalog.AttrName, "payments")
	require.NoError(t, err)
	url, _ := catalog.NewClaim(catalog.FromGitHubRepo, catalog.AttrRepoURL, "https://github.com/acme/payments")
	desc, _ := catalog.NewClaim(catalog.FromGitHubRepo, catalog.AttrDescription, "Payments")
	_, err = s.Observe(ctx, []catalog.Observation{{ExternalID: "github.com:R_1", Namespace: "acme", Sources: []string{catalog.FromGitHubRepo}, Claims: []catalog.Claim{desc, name, url}}}, time.Now())
	require.NoError(t, err)
	created := project("prj_mine", "payments", "team-pay", "go-service", "1.0.0", 0)
	created.RepoURL = "https://github.com/acme/payments"
	require.NoError(t, s.PutProject(ctx, created), "registering the repository discovery saw first")
	all, _ := s.ListProjects(ctx, catalog.Filter{IncludeGone: true})
	if assert.Len(t, all, 1, "projects") {
		assert.Equal(t, "prj_mine", all[0].ID, "projects")
		assert.Equal(t, "github.com:R_1", all[0].ExternalID, "projects")
		assert.Equal(t, "acme", all[0].Namespace, "projects")
		assert.Equal(t, "Payments", all[0].Description, "projects")
	}
	cs, _ := s.Claims(ctx, "prj_mine")
	assert.Equal(t, "description/github.repo name/github.repo name/feanor owner/feanor repo_url/github.repo repo_url/feanor template/feanor", summary(cs), "claims")
	other := project("prj_other", "payments", "x", "go-service", "1.0.0", 0)
	other.RepoURL = "https://github.com/acme-labs/payments"
	require.ErrorIs(t, s.PutProject(ctx, other), catalog.ErrConflict, "a different repository's name")
}

// A draft expires by the page's time throughout Observe: one expired by
// then, though not yet by the database's clock, is deleted rather than left
// holding the name for the unique index to refuse the page on.
func TestPostgresObserveExpiresDraftsByPageTime(t *testing.T) {
	ctx := t.Context()
	dbURL := newDB(t)
	s := openStore(t, dbURL)
	expires := time.Now().Add(time.Hour)
	require.NoError(t, s.PutProject(ctx, catalog.Project{
		ID: "prj_draft", Name: "ledger", Owner: "payments", Source: catalog.SourceFeanor,
		State: catalog.StateClient, DraftExpiresAt: &expires,
	}))
	name, _ := catalog.NewClaim(catalog.FromGitHubRepo, catalog.AttrName, "ledger")
	url, _ := catalog.NewClaim(catalog.FromGitHubRepo, catalog.AttrRepoURL, "https://github.com/acme/ledger")
	res, err := s.Observe(ctx, []catalog.Observation{{ExternalID: "github.com:R_1", Namespace: "acme", Sources: []string{catalog.FromGitHubRepo}, Claims: []catalog.Claim{name, url}}},
		expires.Add(time.Minute))
	require.NoError(t, err, "observing past the draft's expiry")
	require.Empty(t, res.Skipped, "observing past the draft's expiry")
	ps, err := s.ListProjects(ctx, catalog.Filter{Name: "ledger"})
	require.NoError(t, err)
	if assert.Len(t, ps, 1, "projects") {
		assert.NotEqual(t, "prj_draft", ps[0].ID, "projects")
		assert.Equal(t, "github.com:R_1", ps[0].ExternalID, "projects")
	}
}

// A row written by a release before claims, matched by its repository: its
// owner and template are kept as Feanor's claims, not cleared.
func TestPostgresObservesClaimlessRow(t *testing.T) {
	ctx := t.Context()
	dbURL := newDB(t)
	s := openStore(t, dbURL)
	sqlExec(t, dbURL, `
		INSERT INTO projects (id, name, owner, repo_url, template_name, template_version, template_digest, inputs, source, created_by, created_at)
		VALUES ('prj_old', 'ledger', 'payments', 'https://github.com/acme/ledger', 'go-service', '1.0.0', 'sha256:a', '{}', 'feanor', 'x', now())`)
	name, _ := catalog.NewClaim(catalog.FromGitHubRepo, catalog.AttrName, "ledger")
	url, _ := catalog.NewClaim(catalog.FromGitHubRepo, catalog.AttrRepoURL, "https://github.com/acme/ledger")
	_, err := s.Observe(ctx, []catalog.Observation{{ExternalID: "github.com:R_9", Namespace: "acme", Sources: []string{catalog.FromGitHubRepo}, Claims: []catalog.Claim{name, url}}}, time.Now())
	require.NoError(t, err)
	p, err := s.GetProject(ctx, "prj_old")
	require.NoError(t, err)
	assert.Equal(t, "payments", p.Owner, "project")
	assert.Equal(t, "go-service", p.TemplateName, "project")
	assert.Equal(t, "github.com:R_9", p.ExternalID, "project")
	cs, _ := s.Claims(ctx, "prj_old")
	assert.Equal(t, "name/github.repo name/feanor owner/feanor repo_url/github.repo repo_url/feanor template/feanor", summary(cs), "claims")
}

// A repository pushed from a client provider's draft claims it, through its
// answers.json: link_repo isn't needed.
func TestDiscoverClaimsDraft(t *testing.T) {
	ctx := t.Context()
	dbURL := newDB(t)
	s := openStore(t, dbURL)
	expires := time.Now().Add(time.Hour)
	draft := project("prj_draft", "ledger", "payments", "go-service", "1.0.0", 0)
	draft.RepoURL, draft.State, draft.DraftExpiresAt = "", catalog.StateClient, &expires
	require.NoError(t, s.PutProject(ctx, draft))
	f := &fakeGitHub{
		orgs: map[string][]map[string]any{"acme": {ghRepo("R_7", "acme", "ledger")}, "acme-labs": {}},
		files: map[string]map[string]string{"ledger": {
			"head-R_7:.feanor/answers.json": `{"template":"go-service","version":"1.0.0","digest":"sha256:x","inputs":{"name":"ledger","port":8080}}`,
		}},
	}
	srv := httptest.NewServer(f)
	defer srv.Close()
	out, err := discover(t, dbURL, srv.URL)
	require.NoError(t, err, "scan:\n%s", out)
	require.Contains(t, out, "github/acme: 1 listed, 1 read, 0 skipped, 1 linked, 0 gone", "scan")
	p, err := s.GetProject(ctx, "prj_draft")
	require.NoError(t, err, "claimed draft")
	assert.Empty(t, p.State, "claimed draft")
	assert.Nil(t, p.DraftExpiresAt, "claimed draft")
	assert.Equal(t, "https://github.com/acme/ledger", p.RepoURL, "claimed draft")
	assert.Equal(t, "acme", p.Namespace, "claimed draft")
	assert.Equal(t, "payments", p.Owner, "claimed draft")
	conn, err := pgx.Connect(ctx, dbURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close(ctx) }()
	var n int
	require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action = 'project.linked' AND subject = 'prj_draft' AND principal = 'discovery'`).Scan(&n))
	assert.Equal(t, 1, n, "project.linked audit rows")
}

// Without a database, serve scans into its in-memory catalog, and the tools
// answer from what it found: search, a path's owners by CODEOWNERS, and
// each source's claims.
func TestServeDiscoversInMemory(t *testing.T) {
	ledger := ghRepo("R_1", "acme", "ledger")
	ledger["repositoryTopics"] = map[string]any{"nodes": []any{map[string]any{"topic": map[string]any{"name": "kafka"}}}}
	f := &fakeGitHub{
		orgs:  map[string][]map[string]any{"acme": {ledger, ghRepo("R_2", "acme", "web")}, "acme-labs": {}},
		files: map[string]map[string]string{"ledger": {"head-R_1:.github/CODEOWNERS": "* @acme/ledger-team\n/billing/ @acme/Payments @alice\n"}},
	}
	srv := httptest.NewServer(f)
	defer srv.Close()
	t.Setenv("FEANOR_DISCOVERY_TOKEN", "discovery-token")
	cs := startStdioWith(t, "", t.TempDir(), "--templates", filepath.Join(repoRoot, "templates"),
		"--discover", "github,org=acme,org=acme-labs,api="+srv.URL, "--discover-interval", "once")
	type projects struct {
		Projects []projectOut `json:"projects"`
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		got := call[projects](t, cs, "list_projects", nil).Projects
		if len(got) == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("list_projects = %+v, want the discovered ledger and web", got)
		}
		time.Sleep(200 * time.Millisecond)
	}

	found := call[projects](t, cs, "list_projects", map[string]any{"query": "KAFKA ledger-team", "language": "go"}).Projects
	if assert.Len(t, found, 1, "query = %+v", found) {
		f := found[0]
		assert.Equal(t, "ledger", f.Name, "query")
		assert.Equal(t, "ledger-team", f.Owner, "query")
		assert.Equal(t, "acme", f.Namespace, "query")
		assert.True(t, strings.HasSuffix(f.ExternalID, ":R_1"), "query: external ID %q", f.ExternalID)
		assert.Equal(t, "ledger service", f.Description, "query")
		assert.Equal(t, "Go", f.Language, "query")
		assert.Equal(t, "kafka", strings.Join(f.Topics, ","), "query")
	}
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "list_projects", Arguments: map[string]any{"query": strings.Repeat("w ", 9)}})
	require.NoError(t, err, "a nine-word query")
	assert.True(t, res.IsError, "a nine-word query: %+v", res)
	res, err = cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "get_context_for", Arguments: map[string]any{"ref": "ledger", "path": strings.Repeat("a", 1025)}})
	require.NoError(t, err, "a path over 1 KiB")
	assert.True(t, res.IsError, "a path over 1 KiB: %+v", res)

	ctxOut := call[struct {
		Found      bool `json:"found"`
		PathOwners *struct {
			Path   string   `json:"path"`
			Owners []string `json:"owners"`
			Rule   string   `json:"rule"`
			Source string   `json:"source"`
		} `json:"path_owners"`
	}](t, cs, "get_context_for", map[string]any{"ref": "https://github.com/acme/ledger.git", "path": "billing/api.go"})
	assert.True(t, ctxOut.Found, "get_context_for with a path")
	if po := ctxOut.PathOwners; assert.NotNil(t, po, "get_context_for with a path: path_owners") {
		assert.Equal(t, "billing/api.go", po.Path, "get_context_for with a path")
		assert.Equal(t, "payments,@alice", strings.Join(po.Owners, ","), "get_context_for with a path")
		assert.Equal(t, "/billing/", po.Rule, "get_context_for with a path")
		assert.Equal(t, "github.codeowners", po.Source, "get_context_for with a path")
	}

	got := call[struct {
		Project projectOut `json:"project"`
		Claims  []struct {
			Attribute string `json:"attribute"`
			Source    string `json:"source"`
			Value     any    `json:"value"`
			Rules     int    `json:"rules"`
			Chosen    bool   `json:"chosen"`
		} `json:"claims"`
		Conflicts []any `json:"conflicts"`
	}](t, cs, "get_project", map[string]any{"id": found[0].ID})
	var claims []string
	for _, c := range got.Claims {
		claims = append(claims, fmt.Sprintf("%s/%s=%v,%d,%v", c.Attribute, c.Source, c.Value, c.Rules, c.Chosen))
	}
	slices.Sort(claims)
	want := "archived/github.repo=false,0,true description/github.repo=ledger service,0,true head/github.repo=head-R_1,0,true language/github.repo=Go,0,true " +
		"name/github.repo=ledger,0,true owner/github.codeowners=ledger-team,0,true owners_by_path/github.codeowners=<nil>,2,true " +
		"repo_url/github.repo=https://github.com/acme/ledger,0,true topics/github.repo=[kafka],0,true"
	assert.Equal(t, want, strings.Join(claims, " "), "get_project claims")
	assert.NotNil(t, got.Conflicts, "get_project conflicts")
	assert.Empty(t, got.Conflicts, "get_project conflicts")
}

// One replica scans at a time: the lease is a Postgres advisory lock,
// freed when its holder releases it.
func TestPostgresScanLease(t *testing.T) {
	ctx := t.Context()
	dbURL := newDB(t)
	a, b := openStore(t, dbURL), openStore(t, dbURL)
	release, err := a.TryScanLease(ctx)
	require.NoError(t, err, "first lease")
	require.NotNil(t, release, "first lease")
	held, err := b.TryScanLease(ctx)
	require.NoError(t, err, "second replica, while the lease was held")
	require.Nil(t, held, "second replica got the lease while it was held")
	release()
	again, err := b.TryScanLease(ctx)
	require.NoError(t, err, "lease after release")
	require.NotNil(t, again, "no lease after release")
	again()
}

// LastScans reads the latest scan of a namespace, complete or cut short,
// and the latest complete one, apart; the same as MemoryStore.
func TestPostgresLastScans(t *testing.T) {
	ctx := t.Context()
	t0 := time.Now().UTC().Truncate(time.Microsecond) // Postgres' precision
	stores := map[string]interface {
		FinishScan(context.Context, catalog.Scan) (int, error)
		LastScans(context.Context, string, string) (catalog.ScanTimes, error)
	}{"postgres": openStore(t, newDB(t)), "memory": catalog.NewMemoryStore()}
	for name, s := range stores {
		last, err := s.LastScans(ctx, "github", "acme")
		require.NoError(t, err, "%s: before any scan", name)
		assert.True(t, last.Attempted.IsZero(), "%s: before any scan: %+v", name, last)
		assert.True(t, last.Completed.IsZero(), "%s: before any scan: %+v", name, last)
		for _, sc := range []catalog.Scan{
			{Connector: "github", Namespace: "acme", StartedAt: t0, FinishedAt: t0.Add(time.Minute), Complete: true},
			{Connector: "github", Namespace: "acme", StartedAt: t0.Add(2 * time.Minute), FinishedAt: t0.Add(3 * time.Minute)},
			{Connector: "github", Namespace: "other", StartedAt: t0.Add(4 * time.Minute), FinishedAt: t0.Add(5 * time.Minute), Complete: true},
		} {
			_, err := s.FinishScan(ctx, sc)
			require.NoError(t, err, name)
		}
		last, err = s.LastScans(ctx, "github", "acme")
		require.NoError(t, err, "%s: LastScans", name)
		assert.WithinDuration(t, t0, last.Completed, 0, "%s: LastScans completed", name)
		assert.WithinDuration(t, t0.Add(2*time.Minute), last.Attempted, 0, "%s: LastScans attempted", name)
	}
}

// An expired draft still holds its name in the unique index: a repository
// with that name is recorded, the draft dropped, instead of the page failing.
func TestObserveOverExpiredDraft(t *testing.T) {
	ctx := t.Context()
	s := openStore(t, newDB(t))
	expired := time.Now().Add(-time.Hour)
	draft := project("prj_draft", "ledger", "payments", "go-service", "1.0.0", time.Hour)
	draft.State, draft.DraftExpiresAt = catalog.StateClient, &expired
	require.NoError(t, s.PutProject(ctx, draft))
	var claims []catalog.Claim
	for attr, v := range map[string]any{catalog.AttrName: "ledger", catalog.AttrRepoURL: "https://github.com/acme/ledger", catalog.AttrArchived: false} {
		c, err := catalog.NewClaim(catalog.FromGitHubRepo, attr, v)
		require.NoError(t, err)
		claims = append(claims, c)
	}
	page := []catalog.Observation{{ExternalID: "github.com:R_1", Namespace: "acme", Sources: []string{catalog.FromGitHubRepo}, Claims: claims}}
	res, err := s.Observe(ctx, page, time.Now())
	skipped := res.Skipped
	require.NoError(t, err, "Observe")
	require.Empty(t, skipped, "Observe")
	p := byName(t, s)["ledger"]
	assert.Equal(t, "github.com:R_1", p.ExternalID, "ledger")
	assert.NotEqual(t, "prj_draft", p.ID, "ledger")
}
