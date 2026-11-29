package catalog

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// repo is GitHub's observation of one repository.
func repo(t *testing.T, id, name string, archived bool, extra ...Claim) Observation {
	t.Helper()
	const ns = "acme"
	cs := []Claim{
		claim(t, FromGitHubRepo, AttrName, name),
		claim(t, FromGitHubRepo, AttrRepoURL, "https://github.com/"+ns+"/"+name),
		claim(t, FromGitHubRepo, AttrArchived, archived),
	}
	return Observation{ExternalID: "github.com:" + id, Namespace: ns, Sources: []string{FromGitHubRepo}, Claims: append(cs, extra...)}
}

func TestObserveProject(t *testing.T) {
	desc := claim(t, FromGitHubRepo, AttrDescription, "Payments API")
	topics := claim(t, FromGitHubRepo, AttrTopics, []string{"go", "payments"})
	o := repo(t, "R_1", "billing", false, desc, topics)

	p, cs, err := ObserveProject(nil, nil, o, "prj_new", t0)
	require.NoError(t, err)
	assert.Equal(t, "prj_new", p.ID, "new project")
	assert.Equal(t, "billing", p.Name, "new project")
	assert.Equal(t, "acme", p.Namespace, "new project")
	assert.Equal(t, "github.com:R_1", p.ExternalID, "new project")
	assert.Equal(t, SourceDiscovered, p.Source, "new project")
	assert.Equal(t, "Payments API", p.Description, "new project")
	assert.Equal(t, "go,payments", strings.Join(p.Topics, ","), "new project")
	assert.Equal(t, "https://github.com/acme/billing", p.RepoURL, "new project")
	assert.Empty(t, p.State, "new project")
	assert.WithinDuration(t, t0, p.CreatedAt, 0, "new project")
	assert.Len(t, cs, 5, "claims = %s", attributes(cs))

	// A project Feanor created, seen for the first time: its own claims and
	// fields stay, the repository's are added, and a rename wins.
	created := Project{ID: "prj_1", Name: "billing", Owner: "payments", RepoURL: "https://github.com/acme/billing", Source: SourceFeanor, CreatedAt: t0}
	mine, _ := FeanorClaims(created)
	mine, _ = ReplaceClaims(nil, FromFeanor, mine, t0)
	renamed := repo(t, "R_1", "billing-api", true)
	p, cs, err = ObserveProject(&created, mine, renamed, "unused", t1)
	require.NoError(t, err)
	assert.Equal(t, "prj_1", p.ID, "matched project")
	assert.Equal(t, SourceFeanor, p.Source, "matched project")
	assert.Equal(t, "payments", p.Owner, "matched project")
	assert.Equal(t, "billing-api", p.Name, "matched project")
	assert.Equal(t, StateArchived, p.State, "matched project")
	assert.Empty(t, p.Description, "matched project")
	assert.Equal(t, "archived(github.repo) name(github.repo) name owner repo_url(github.repo) repo_url", attributes(cs), "claims")

	// Seen again after being marked gone: back, and unarchived.
	p.State = StateGone
	p, _, err = ObserveProject(&p, cs, repo(t, "R_1", "billing-api", false), "unused", t2)
	require.NoError(t, err, "gone project seen again")
	assert.Empty(t, p.State, "gone project seen again")

	// A row with no claims (written by a release before claims): its fields
	// are Feanor's record, kept rather than cleared, and claimed from now on.
	legacy := Project{
		ID: "prj_2", Name: "ledger", Owner: "payments", TemplateName: "go-service", TemplateVersion: "1.0.0",
		RepoURL: "https://github.com/acme/ledger", Source: SourceFeanor, CreatedAt: t0,
	}
	p, cs, err = ObserveProject(&legacy, nil, repo(t, "R_3", "ledger", false), "unused", t1)
	require.NoError(t, err, "claimless row")
	assert.Equal(t, "payments", p.Owner, "claimless row")
	assert.Equal(t, "go-service", p.TemplateName, "claimless row")
	assert.Equal(t, "1.0.0", p.TemplateVersion, "claimless row")
	assert.Equal(t, "archived(github.repo) name(github.repo) name owner repo_url(github.repo) repo_url template", attributes(cs), "claimless row's claims")

	_, _, err = ObserveProject(nil, nil, Observation{Namespace: "acme", Sources: o.Sources, Claims: o.Claims}, "x", t0)
	require.Error(t, err, "an observation without an external ID was recorded")
	noName := Observation{ExternalID: "github.com:R_2", Sources: []string{FromGitHubRepo}, Claims: []Claim{claim(t, FromGitHubRepo, AttrArchived, false)}}
	_, _, err = ObserveProject(nil, nil, noName, "x", t0)
	require.Error(t, err, "an observation without a name was recorded")
	_, _, err = ObserveProject(nil, nil, Observation{ExternalID: "x", Sources: []string{FromGitHubRepo}, Claims: mine}, "x", t0)
	require.Error(t, err, "Feanor's claims were recorded as GitHub's")
}

func TestGoneBefore(t *testing.T) {
	scan := func(start time.Time, complete bool) Scan {
		return Scan{Connector: "github", Namespace: "acme", StartedAt: start, Complete: complete}
	}
	other := scan(t1, true)
	other.Namespace = "acme-labs"
	for _, tc := range []struct {
		name    string
		this    Scan
		earlier []Scan
		want    time.Time
		ok      bool
	}{
		{"first complete scan", scan(t2, true), nil, time.Time{}, false},
		{"incomplete scan", scan(t2, false), []Scan{scan(t0, true)}, time.Time{}, false},
		{"previous complete scan", scan(t2, true), []Scan{scan(t0, true), scan(t1, true)}, t1, true},
		{"incomplete scans between don't count", scan(t2, true), []Scan{scan(t0, true), scan(t1, false)}, t0, true},
		{"another namespace's scan doesn't count", scan(t2, true), []Scan{other}, time.Time{}, false},
		{"a later scan doesn't count", scan(t1, true), []Scan{scan(t2, true)}, time.Time{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := GoneBefore(tc.this, tc.earlier)
			assert.Equal(t, tc.ok, ok, "GoneBefore ok")
			assert.WithinDuration(t, tc.want, got, 0, "GoneBefore")
		})
	}
}

func TestMemoryStoreObserve(t *testing.T) {
	ctx := t.Context()
	s := NewMemoryStore()
	s.Now = func() time.Time { return t0 }
	require.NoError(t, s.PutProject(ctx, Project{ID: "prj_mine", Name: "billing", Owner: "payments", RepoURL: "https://github.com/acme/Billing/", Source: SourceFeanor}))
	expires := t0.Add(time.Hour)
	require.NoError(t, s.PutProject(ctx, Project{ID: "prj_draft", Name: "ledger", Owner: "payments", State: StateClient, DraftExpiresAt: &expires}))
	scan := func(start time.Time, complete bool, page ...Observation) []Skipped {
		t.Helper()
		res, err := s.Observe(ctx, page, start)
		skipped := res.Skipped
		require.NoError(t, err)
		_, err = s.FinishScan(ctx, Scan{Connector: "github", Namespace: "acme", Source: FromGitHubRepo, StartedAt: start, FinishedAt: start, Complete: complete})
		require.NoError(t, err)
		return skipped
	}
	skipped := scan(t0, true, repo(t, "R_1", "billing", false), repo(t, "R_2", "ledger", false), repo(t, "R_3", "api", false))
	// ledger is a live draft's name: skipped, not renamed or merged.
	if assert.Len(t, skipped, 1, "skipped") {
		assert.Equal(t, "ledger", skipped[0].Name, "skipped")
		assert.Contains(t, skipped[0].Reason, "prj_draft", "skipped")
	}
	p, _ := s.GetProject(ctx, "prj_mine")
	assert.Equal(t, "github.com:R_1", p.ExternalID, "Feanor's project wasn't matched by URL")
	assert.Equal(t, SourceFeanor, p.Source, "Feanor's project wasn't matched by URL")
	all, _ := s.ListProjects(ctx, Filter{})
	assert.Len(t, all, 3, "projects")

	// api is missing from two complete scans, with an incomplete one
	// between that marks nothing.
	scan(t1, true, repo(t, "R_1", "billing", false))
	scan(t1.Add(time.Minute), false)
	list, _ := s.ListProjects(ctx, Filter{Name: "api"})
	require.Len(t, list, 1, "api marked gone after one complete scan")
	scan(t2, true, repo(t, "R_1", "billing", false))
	list, _ = s.ListProjects(ctx, Filter{Name: "api"})
	assert.Empty(t, list, "api listed after two complete scans missed it")
	list, _ = s.ListProjects(ctx, Filter{Name: "api", IncludeGone: true})
	if assert.Len(t, list, 1, "gone api") {
		assert.Equal(t, StateGone, list[0].State, "gone api")
	}
	// Feanor's project, seen every time, stays.
	p, _ = s.GetProject(ctx, "prj_mine")
	assert.Empty(t, p.State, "billing state")
}

// A complete scan marks gone only its own host's repositories, and a
// recorded repository skipped for a taken name is still there.
func TestMemoryStoreGoneScope(t *testing.T) {
	ctx := t.Context()
	s := NewMemoryStore()
	ghe := repo(t, "R_9", "tools", false)
	ghe.ExternalID = "ghe.example:R_9"
	finish := func(start time.Time, prefix string) int {
		t.Helper()
		n, err := s.FinishScan(ctx, Scan{Connector: prefix, Namespace: "acme", Source: FromGitHubRepo, StartedAt: start, FinishedAt: start, Complete: true, ExternalIDPrefix: prefix})
		require.NoError(t, err)
		return n
	}
	_, err := s.Observe(ctx, []Observation{repo(t, "R_1", "api", false), repo(t, "R_2", "web", false), ghe}, t0)
	require.NoError(t, err)
	finish(t0, "github.com:")
	finish(t0, "ghe.example:")
	// web is renamed to api's name: skipped, but seen.
	res, _ := s.Observe(ctx, []Observation{repo(t, "R_1", "api", false), repo(t, "R_2", "api", false)}, t1)
	require.Len(t, res.Skipped, 1, "skipped")
	finish(t1, "github.com:")
	_, err = s.Observe(ctx, []Observation{repo(t, "R_1", "api", false), repo(t, "R_2", "api", false)}, t2)
	require.NoError(t, err)
	assert.Zero(t, finish(t2, "github.com:"), "github.com's scans marked repositories gone; web is renamed and tools is on another host")
	last, _ := s.LastScans(ctx, "github.com:", "acme")
	assert.WithinDuration(t, t2, last.Completed, 0, "LastScans completed")
	assert.WithinDuration(t, t2, last.Attempted, 0, "LastScans attempted")
}

// A scan that records a repository between Feanor creating it and
// registering it doesn't make the registration clash: Feanor's project
// absorbs the discovered one. Any other holder of the name still clashes.
func TestMemoryStoreAbsorbsOwnRepository(t *testing.T) {
	ctx := t.Context()
	s := NewMemoryStore()
	s.Now = func() time.Time { return t1 }
	_, err := s.Observe(ctx, []Observation{repo(t, "R_1", "payments", false, claim(t, FromGitHubRepo, AttrDescription, "Payments"))}, t0)
	require.NoError(t, err)
	created := Project{ID: "prj_mine", Name: "payments", Owner: "team-pay", RepoURL: "https://github.com/acme/payments", Source: SourceFeanor, CreatedAt: t1}
	// A put that fails leaves the discovered project in place.
	bad := created
	bad.Owner = strings.Repeat("o", maxClaimString+1)
	require.Error(t, s.PutProject(ctx, bad), "an oversized owner was accepted")
	all, _ := s.ListProjects(ctx, Filter{})
	require.Len(t, all, 1, "after a failed put")
	require.Equal(t, "github.com:R_1", all[0].ExternalID, "after a failed put")
	require.NoError(t, s.PutProject(ctx, created), "registering the repository discovery saw first")
	all, _ = s.ListProjects(ctx, Filter{})
	if assert.Len(t, all, 1, "projects") {
		assert.Equal(t, "prj_mine", all[0].ID)
		assert.Equal(t, "github.com:R_1", all[0].ExternalID)
		assert.Equal(t, "acme", all[0].Namespace)
		assert.Equal(t, SourceFeanor, all[0].Source)
		assert.Equal(t, "Payments", all[0].Description)
		assert.Equal(t, "team-pay", all[0].Owner)
	}
	cs, _ := s.Claims(ctx, "prj_mine")
	assert.Equal(t, "archived(github.repo) description(github.repo) name(github.repo) name owner repo_url(github.repo) repo_url", attributes(cs), "claims")
	// Discovery's next scan finds the same project by external ID.
	res, err := s.Observe(ctx, []Observation{repo(t, "R_1", "payments", false)}, t2)
	require.NoError(t, err, "next scan")
	assert.Empty(t, res.Skipped, "next scan")
	all, _ = s.ListProjects(ctx, Filter{})
	assert.Len(t, all, 1, "projects after the next scan")

	// Another repository of that name is a real clash.
	other := created
	other.ID, other.RepoURL = "prj_other", "https://github.com/acme-labs/payments"
	assert.ErrorIs(t, s.PutProject(ctx, other), ErrConflict, "a different repository's name")
}

func TestMemoryStoreScanLease(t *testing.T) {
	s := NewMemoryStore()
	release, err := s.TryScanLease(t.Context())
	require.NoError(t, err, "first lease")
	require.NotNil(t, release, "first lease")
	again, _ := s.TryScanLease(t.Context())
	assert.Nil(t, again, "a second lease while the first is held")
	release()
	again, _ = s.TryScanLease(t.Context())
	assert.NotNil(t, again, "no lease after release")
}

func TestSameRepoURL(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"https://github.com/acme/Billing", "https://github.com/acme/billing/", true},
		{"https://github.com/acme/billing//", "https://github.com/acme/billing", true},
		{"https://github.com/acme/billing", "https://github.com/acme/billing-api", false},
		{"", "", false},
	} {
		assert.Equal(t, tc.want, SameRepoURL(tc.a, tc.b), "SameRepoURL(%q, %q)", tc.a, tc.b)
	}
}

// A long-running server keeps only each namespace's latest complete scan
// and latest attempt.
func TestMemoryStoreScanHistoryBounded(t *testing.T) {
	ctx := t.Context()
	s := NewMemoryStore()
	start := t0
	for i := range 50 {
		for _, ns := range []string{"acme", "acme-labs"} {
			_, err := s.FinishScan(ctx, Scan{Connector: "github", Namespace: ns, StartedAt: start, FinishedAt: start, Complete: i%3 != 0})
			require.NoError(t, err)
		}
		start = start.Add(time.Minute)
	}
	assert.Len(t, s.scans, 2, "scans kept")
	// The last scan (i = 49) was complete; i = 48 was the last cut short.
	last, _ := s.LastScans(ctx, "github", "acme")
	assert.WithinDuration(t, t0.Add(49*time.Minute), last.Completed, 0, "LastScans completed")
	assert.WithinDuration(t, t0.Add(49*time.Minute), last.Attempted, 0, "LastScans attempted")
	_, err := s.FinishScan(ctx, Scan{Connector: "github", Namespace: "acme", StartedAt: start, FinishedAt: start})
	require.NoError(t, err)
	last, _ = s.LastScans(ctx, "github", "acme")
	assert.WithinDuration(t, t0.Add(49*time.Minute), last.Completed, 0, "LastScans completed after an incomplete scan")
	assert.WithinDuration(t, start, last.Attempted, 0, "LastScans attempted after an incomplete scan")
	assert.Len(t, s.attempts, 2, "attempts kept")
}

// A source an observation lists replaces its claims, even with none (a file
// deleted); one it doesn't list keeps its claims (a file not read).
func TestObserveProjectSources(t *testing.T) {
	owner := claim(t, FromGitHubCodeowners, AttrOwner, "payments")
	tmpl := claim(t, FromGitHubAnswers, AttrTemplate, TemplateClaim{Name: "go-service", Version: "1.0.0"})
	o := repo(t, "R_1", "billing", false, owner, tmpl)
	o.Sources = []string{FromGitHubRepo, FromGitHubCodeowners, FromGitHubAnswers}
	p, cs, err := ObserveProject(nil, nil, o, "prj_1", t0)
	require.NoError(t, err)
	require.Equal(t, "payments", p.Owner, "project")
	require.Equal(t, "go-service", p.TemplateName, "project")
	// CODEOWNERS deleted; answers.json not read this time.
	next := repo(t, "R_1", "billing", false)
	next.Sources = []string{FromGitHubRepo, FromGitHubCodeowners}
	p, cs, err = ObserveProject(&p, cs, next, "prj_1", t1)
	require.NoError(t, err)
	assert.Equal(t, "archived(github.repo) name(github.repo) repo_url(github.repo) template(github.answers)", attributes(cs), "claims")
	assert.Equal(t, "go-service", p.TemplateName, "template")
	// A claim from a source the observation doesn't list is a bug.
	bad := repo(t, "R_1", "billing", false, owner)
	_, _, err = ObserveProject(nil, nil, bad, "prj_2", t0)
	assert.ErrorContains(t, err, "doesn't list", "unlisted source")
}

// A repository pushed from a draft, recognised by its answers.json, claims
// the draft; one whose answers differ is skipped on the name.
func TestMemoryStoreClaimsDraft(t *testing.T) {
	ctx := t.Context()
	s := NewMemoryStore()
	s.Now = func() time.Time { return t0 }
	expires := t0.Add(24 * time.Hour)
	inputs := map[string]any{"name": "ledger", "port": float64(8080)}
	for _, d := range []Project{
		{ID: "prj_ledger", Name: "ledger", Owner: "payments", TemplateName: "go-service", TemplateVersion: "1.0.0", TemplateDigest: "sha256:ab", Inputs: inputs, Source: SourceFeanor, State: StateClient, DraftExpiresAt: &expires},
		{ID: "prj_audit", Name: "audit", Owner: "payments", TemplateName: "go-service", TemplateVersion: "1.0.0", TemplateDigest: "sha256:ab", Inputs: inputs, Source: SourceFeanor, State: StateClient, DraftExpiresAt: &expires},
	} {
		require.NoError(t, s.PutProject(ctx, d))
	}
	pushed := func(id, name string, in map[string]any) Observation {
		o := repo(t, id, name, false, claim(t, FromGitHubAnswers, AttrTemplate, TemplateClaim{Name: "go-service", Version: "1.0.0", Digest: "sha256:ab", Inputs: in}))
		o.Sources = append(o.Sources, FromGitHubAnswers)
		return o
	}
	res, err := s.Observe(ctx, []Observation{pushed("R_1", "ledger", inputs), pushed("R_2", "audit", map[string]any{"name": "other"})}, t1)
	require.NoError(t, err)
	require.Len(t, res.Linked, 1, "linked")
	require.Equal(t, "prj_ledger", res.Linked[0].ID, "linked")
	require.Len(t, res.Skipped, 1, "skipped")
	require.Equal(t, "audit", res.Skipped[0].Name, "skipped")
	p, _ := s.GetProject(ctx, "prj_ledger")
	assert.Empty(t, p.State, "claimed draft")
	assert.Nil(t, p.DraftExpiresAt, "claimed draft")
	assert.Equal(t, "github.com:R_1", p.ExternalID, "claimed draft")
	assert.Equal(t, "https://github.com/acme/ledger", p.RepoURL, "claimed draft")
	assert.Equal(t, SourceFeanor, p.Source, "claimed draft")
	assert.Equal(t, "payments", p.Owner, "claimed draft")
	p, _ = s.GetProject(ctx, "prj_audit")
	assert.Equal(t, StateClient, p.State, "draft with other answers")
	// An expired draft is never claimed.
	assert.False(t, ClaimsDraft(Project{State: StateClient, DraftExpiresAt: &t0}, nil, pushed("R_3", "x", inputs), t1), "an expired draft was claimed")
}
