package e2e

import (
	"context"
	"encoding/json"
	"errors"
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
	ps, err := s.ListProjects(context.Background(), catalog.Filter{IncludeGone: true})
	if err != nil {
		t.Fatal(err)
	}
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
	ctx := context.Background()
	dbURL := newDB(t)
	s := openStore(t, dbURL)
	if err := s.PutProject(ctx, project("prj_mine", "billing", "payments", "go-service", "1.0.0", time.Hour)); err != nil {
		t.Fatal(err)
	}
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
	if err != nil {
		t.Fatalf("first scan: %v\n%s", err, out)
	}
	if !strings.Contains(out, "github/acme: 4 listed, 4 read, 0 skipped, 0 linked, 0 gone, cost 3, complete") ||
		!strings.Contains(out, "github/acme-labs: 2 listed, 2 read, 1 skipped, 0 linked, 0 gone, cost 1, complete") {
		t.Errorf("first scan output:\n%s", out)
	}
	got := byName(t, s)
	if p := got["billing"]; p.ID != "prj_mine" || p.Source != catalog.SourceFeanor || p.ExternalID != strings.TrimPrefix(srv.URL, "http://")+":R_1" ||
		p.Namespace != "acme" || p.Description != "billing service" || p.Owner != "ledger-team" || p.TemplateVersion != "1.1.0" || p.TemplateDigest != "sha256:y" {
		t.Errorf("Feanor's billing after discovery = %+v", p)
	}
	if p := got["api"]; p.Namespace != "acme" || p.Source != catalog.SourceDiscovered || p.Language != "Go" {
		t.Errorf("api = %+v", p)
	}
	if _, ok := got["billing-fork"]; ok || len(got) != 5 {
		t.Errorf("projects = %v", slices.Sorted(maps.Keys(got)))
	}
	cs, _ := s.Claims(ctx, "prj_mine")
	if summary(cs) != "archived/github.repo description/github.repo head/github.repo language/github.repo name/github.repo name/feanor "+
		"owner/github.codeowners owner/feanor owners_by_path/github.codeowners repo_url/github.repo repo_url/feanor template/github.answers template/feanor" {
		t.Errorf("billing's claims = %s", summary(cs))
	}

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
	if out, err := discover(t, dbURL, srv.URL); err != nil {
		t.Fatalf("second scan: %v\n%s", err, out)
	}
	got = byName(t, s)
	if p := got["api-gateway"]; p.ID != apiID || p.RepoURL != "https://github.com/acme/api-gateway" {
		t.Errorf("renamed api = %+v", p)
	}
	// The rename freed "api", so acme-labs' is recorded now.
	if p := got["api"]; p.Namespace != "acme-labs" {
		t.Errorf("api after the rename = %+v", p)
	}
	if got["old-svc"].State != catalog.StateArchived || got["secret"].State != "" {
		t.Errorf("old-svc %q, secret %q", got["old-svc"].State, got["secret"].State)
	}

	// A scan that ends early marks nothing, and says so.
	f.failOrg, f.failPage = "acme", 2
	out, err = discover(t, dbURL, srv.URL)
	if err == nil || !strings.Contains(out, "github/acme: 2 listed, 0 read, 0 skipped, 0 linked, 0 gone, cost 1, incomplete") {
		t.Errorf("partial scan: %v\n%s", err, out)
	}
	if byName(t, s)["secret"].State != "" {
		t.Error("secret marked gone on an incomplete scan")
	}

	f.failOrg = ""
	if out, err := discover(t, dbURL, srv.URL); err != nil || !strings.Contains(out, "github/acme: 3 listed, 0 read, 0 skipped, 0 linked, 1 gone") {
		t.Errorf("fourth scan: %v\n%s", err, out)
	}
	if p := byName(t, s)["secret"]; p.State != catalog.StateGone {
		t.Errorf("secret after two complete scans without it = %+v", p)
	}
	if list, _ := s.ListProjects(ctx, catalog.Filter{Name: "secret"}); len(list) != 0 {
		t.Errorf("a gone project is listed by default: %+v", list)
	}
	if list, _ := s.ListProjects(ctx, catalog.Filter{Name: "billing"}); len(list) != 1 || list[0].State != "" {
		t.Errorf("billing = %+v", list)
	}
	if p := byName(t, s)["tools"]; p.State != "" || p.Namespace != "acme-labs" {
		t.Errorf("tools, renamed to a taken name = %+v", p)
	}
}

// A scan that records a repository between Feanor creating it and
// registering it: the registration absorbs the discovered project.
func TestPostgresAbsorbsOwnRepository(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, newDB(t))
	name, err := catalog.NewClaim(catalog.FromGitHubRepo, catalog.AttrName, "payments")
	if err != nil {
		t.Fatal(err)
	}
	url, _ := catalog.NewClaim(catalog.FromGitHubRepo, catalog.AttrRepoURL, "https://github.com/acme/payments")
	desc, _ := catalog.NewClaim(catalog.FromGitHubRepo, catalog.AttrDescription, "Payments")
	if _, err := s.Observe(ctx, []catalog.Observation{{ExternalID: "github.com:R_1", Namespace: "acme", Sources: []string{catalog.FromGitHubRepo}, Claims: []catalog.Claim{desc, name, url}}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	created := project("prj_mine", "payments", "team-pay", "go-service", "1.0.0", 0)
	created.RepoURL = "https://github.com/acme/payments"
	if err := s.PutProject(ctx, created); err != nil {
		t.Fatalf("registering the repository discovery saw first: %v", err)
	}
	all, _ := s.ListProjects(ctx, catalog.Filter{IncludeGone: true})
	if len(all) != 1 || all[0].ID != "prj_mine" || all[0].ExternalID != "github.com:R_1" || all[0].Namespace != "acme" || all[0].Description != "Payments" {
		t.Errorf("projects = %+v", all)
	}
	if cs, _ := s.Claims(ctx, "prj_mine"); summary(cs) != "description/github.repo name/github.repo name/feanor owner/feanor repo_url/github.repo repo_url/feanor template/feanor" {
		t.Errorf("claims = %s", summary(cs))
	}
	other := project("prj_other", "payments", "x", "go-service", "1.0.0", 0)
	other.RepoURL = "https://github.com/acme-labs/payments"
	if err := s.PutProject(ctx, other); !errors.Is(err, catalog.ErrConflict) {
		t.Errorf("a different repository's name: %v", err)
	}
}

// A draft expires by the page's time throughout Observe: one expired by
// then, though not yet by the database's clock, is deleted rather than left
// holding the name for the unique index to refuse the page on.
func TestPostgresObserveExpiresDraftsByPageTime(t *testing.T) {
	ctx := context.Background()
	dbURL := newDB(t)
	s := openStore(t, dbURL)
	expires := time.Now().Add(time.Hour)
	if err := s.PutProject(ctx, catalog.Project{
		ID: "prj_draft", Name: "ledger", Owner: "payments", Source: catalog.SourceFeanor,
		State: catalog.StateClient, DraftExpiresAt: &expires,
	}); err != nil {
		t.Fatal(err)
	}
	name, _ := catalog.NewClaim(catalog.FromGitHubRepo, catalog.AttrName, "ledger")
	url, _ := catalog.NewClaim(catalog.FromGitHubRepo, catalog.AttrRepoURL, "https://github.com/acme/ledger")
	res, err := s.Observe(ctx, []catalog.Observation{{ExternalID: "github.com:R_1", Namespace: "acme", Sources: []string{catalog.FromGitHubRepo}, Claims: []catalog.Claim{name, url}}},
		expires.Add(time.Minute))
	if err != nil || len(res.Skipped) != 0 {
		t.Fatalf("observing past the draft's expiry: %+v, %v", res, err)
	}
	ps, err := s.ListProjects(ctx, catalog.Filter{Name: "ledger"})
	if err != nil || len(ps) != 1 || ps[0].ID == "prj_draft" || ps[0].ExternalID != "github.com:R_1" {
		t.Errorf("projects = %+v, %v", ps, err)
	}
}

// A row written by a release before claims, matched by its repository: its
// owner and template are kept as Feanor's claims, not cleared.
func TestPostgresObservesClaimlessRow(t *testing.T) {
	ctx := context.Background()
	dbURL := newDB(t)
	s := openStore(t, dbURL)
	sqlExec(t, dbURL, `
		INSERT INTO projects (id, name, owner, repo_url, template_name, template_version, template_digest, inputs, source, created_by, created_at)
		VALUES ('prj_old', 'ledger', 'payments', 'https://github.com/acme/ledger', 'go-service', '1.0.0', 'sha256:a', '{}', 'feanor', 'x', now())`)
	name, _ := catalog.NewClaim(catalog.FromGitHubRepo, catalog.AttrName, "ledger")
	url, _ := catalog.NewClaim(catalog.FromGitHubRepo, catalog.AttrRepoURL, "https://github.com/acme/ledger")
	if _, err := s.Observe(ctx, []catalog.Observation{{ExternalID: "github.com:R_9", Namespace: "acme", Sources: []string{catalog.FromGitHubRepo}, Claims: []catalog.Claim{name, url}}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	p, err := s.GetProject(ctx, "prj_old")
	if err != nil || p.Owner != "payments" || p.TemplateName != "go-service" || p.ExternalID != "github.com:R_9" {
		t.Errorf("project = %+v, %v", p, err)
	}
	if cs, _ := s.Claims(ctx, "prj_old"); summary(cs) != "name/github.repo name/feanor owner/feanor repo_url/github.repo repo_url/feanor template/feanor" {
		t.Errorf("claims = %s", summary(cs))
	}
}

// A repository pushed from a client provider's draft claims it, through its
// answers.json: link_repo isn't needed.
func TestDiscoverClaimsDraft(t *testing.T) {
	ctx := context.Background()
	dbURL := newDB(t)
	s := openStore(t, dbURL)
	expires := time.Now().Add(time.Hour)
	draft := project("prj_draft", "ledger", "payments", "go-service", "1.0.0", 0)
	draft.RepoURL, draft.State, draft.DraftExpiresAt = "", catalog.StateClient, &expires
	if err := s.PutProject(ctx, draft); err != nil {
		t.Fatal(err)
	}
	f := &fakeGitHub{
		orgs: map[string][]map[string]any{"acme": {ghRepo("R_7", "acme", "ledger")}, "acme-labs": {}},
		files: map[string]map[string]string{"ledger": {
			"head-R_7:.feanor/answers.json": `{"template":"go-service","version":"1.0.0","digest":"sha256:x","inputs":{"name":"ledger","port":8080}}`,
		}},
	}
	srv := httptest.NewServer(f)
	defer srv.Close()
	if out, err := discover(t, dbURL, srv.URL); err != nil || !strings.Contains(out, "github/acme: 1 listed, 1 read, 0 skipped, 1 linked, 0 gone") {
		t.Fatalf("scan: %v\n%s", err, out)
	}
	p, err := s.GetProject(ctx, "prj_draft")
	if err != nil || p.State != "" || p.DraftExpiresAt != nil || p.RepoURL != "https://github.com/acme/ledger" || p.Namespace != "acme" || p.Owner != "payments" {
		t.Errorf("claimed draft = %+v, %v", p, err)
	}
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	var n int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action = 'project.linked' AND subject = 'prj_draft' AND principal = 'discovery'`).Scan(&n); err != nil || n != 1 {
		t.Errorf("project.linked audit rows = %d, %v", n, err)
	}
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
	if len(found) != 1 || found[0].Name != "ledger" || found[0].Owner != "ledger-team" || found[0].Namespace != "acme" ||
		!strings.HasSuffix(found[0].ExternalID, ":R_1") || found[0].Description != "ledger service" || found[0].Language != "Go" || strings.Join(found[0].Topics, ",") != "kafka" {
		t.Errorf("query = %+v", found)
	}
	if res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "list_projects", Arguments: map[string]any{"query": strings.Repeat("w ", 9)}}); err != nil || !res.IsError {
		t.Errorf("a nine-word query: %+v, %v", res, err)
	}
	if res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "get_context_for", Arguments: map[string]any{"ref": "ledger", "path": strings.Repeat("a", 1025)}}); err != nil || !res.IsError {
		t.Errorf("a path over 1 KiB: %+v, %v", res, err)
	}

	ctxOut := call[struct {
		Found      bool `json:"found"`
		PathOwners *struct {
			Path   string   `json:"path"`
			Owners []string `json:"owners"`
			Rule   string   `json:"rule"`
			Source string   `json:"source"`
		} `json:"path_owners"`
	}](t, cs, "get_context_for", map[string]any{"ref": "https://github.com/acme/ledger.git", "path": "billing/api.go"})
	if po := ctxOut.PathOwners; !ctxOut.Found || po == nil || po.Path != "billing/api.go" || strings.Join(po.Owners, ",") != "payments,@alice" || po.Rule != "/billing/" || po.Source != "github.codeowners" {
		t.Errorf("get_context_for with a path = %+v", ctxOut)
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
	if strings.Join(claims, " ") != want || got.Conflicts == nil || len(got.Conflicts) != 0 {
		t.Errorf("get_project claims:\n got %s\nwant %s\nconflicts %v", strings.Join(claims, " "), want, got.Conflicts)
	}
}

// One replica scans at a time: the lease is a Postgres advisory lock,
// freed when its holder releases it.
func TestPostgresScanLease(t *testing.T) {
	ctx := context.Background()
	dbURL := newDB(t)
	a, b := openStore(t, dbURL), openStore(t, dbURL)
	release, err := a.TryScanLease(ctx)
	if err != nil || release == nil {
		t.Fatalf("first lease: %v", err)
	}
	if again, err := b.TryScanLease(ctx); err != nil || again != nil {
		t.Fatalf("second replica got the lease while it was held: %v", err)
	}
	release()
	again, err := b.TryScanLease(ctx)
	if err != nil || again == nil {
		t.Fatalf("no lease after release: %v", err)
	}
	again()
}

// LastScans reads the latest scan of a namespace, complete or cut short,
// and the latest complete one, apart; the same as MemoryStore.
func TestPostgresLastScans(t *testing.T) {
	ctx := context.Background()
	t0 := time.Now().UTC().Truncate(time.Microsecond) // Postgres' precision
	stores := map[string]interface {
		FinishScan(context.Context, catalog.Scan) (int, error)
		LastScans(context.Context, string, string) (catalog.ScanTimes, error)
	}{"postgres": openStore(t, newDB(t)), "memory": catalog.NewMemoryStore()}
	for name, s := range stores {
		if last, err := s.LastScans(ctx, "github", "acme"); err != nil || !last.Attempted.IsZero() || !last.Completed.IsZero() {
			t.Errorf("%s: before any scan: %+v, %v", name, last, err)
		}
		for _, sc := range []catalog.Scan{
			{Connector: "github", Namespace: "acme", StartedAt: t0, FinishedAt: t0.Add(time.Minute), Complete: true},
			{Connector: "github", Namespace: "acme", StartedAt: t0.Add(2 * time.Minute), FinishedAt: t0.Add(3 * time.Minute)},
			{Connector: "github", Namespace: "other", StartedAt: t0.Add(4 * time.Minute), FinishedAt: t0.Add(5 * time.Minute), Complete: true},
		} {
			if _, err := s.FinishScan(ctx, sc); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		}
		last, err := s.LastScans(ctx, "github", "acme")
		if err != nil || !last.Completed.Equal(t0) || !last.Attempted.Equal(t0.Add(2*time.Minute)) {
			t.Errorf("%s: LastScans = %+v, %v; want completed %v, attempted %v", name, last, err, t0, t0.Add(2*time.Minute))
		}
	}
}

// An expired draft still holds its name in the unique index: a repository
// with that name is recorded, the draft dropped, instead of the page failing.
func TestObserveOverExpiredDraft(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, newDB(t))
	expired := time.Now().Add(-time.Hour)
	draft := project("prj_draft", "ledger", "payments", "go-service", "1.0.0", time.Hour)
	draft.State, draft.DraftExpiresAt = catalog.StateClient, &expired
	if err := s.PutProject(ctx, draft); err != nil {
		t.Fatal(err)
	}
	var claims []catalog.Claim
	for attr, v := range map[string]any{catalog.AttrName: "ledger", catalog.AttrRepoURL: "https://github.com/acme/ledger", catalog.AttrArchived: false} {
		c, err := catalog.NewClaim(catalog.FromGitHubRepo, attr, v)
		if err != nil {
			t.Fatal(err)
		}
		claims = append(claims, c)
	}
	page := []catalog.Observation{{ExternalID: "github.com:R_1", Namespace: "acme", Sources: []string{catalog.FromGitHubRepo}, Claims: claims}}
	res, err := s.Observe(ctx, page, time.Now())
	skipped := res.Skipped
	if err != nil || len(skipped) != 0 {
		t.Fatalf("Observe = %+v, %v", skipped, err)
	}
	if p := byName(t, s)["ledger"]; p.ExternalID != "github.com:R_1" || p.ID == "prj_draft" {
		t.Errorf("ledger = %+v", p)
	}
}
