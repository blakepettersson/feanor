package catalog

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// ids hands out prj_new1, prj_new2, ... so a test can name new projects.
func ids() func() string {
	n := 0
	return func() string {
		n++
		return fmt.Sprintf("prj_new%d", n)
	}
}

func written(p ObservePlan) string {
	var out []string
	for _, w := range p.Writes {
		out = append(out, w.Project.ID+"="+w.Project.Name+"["+strings.Join(w.Sources, ",")+"]")
	}
	return strings.Join(out, " ")
}

// What a page does, decided from values alone: matching, drafts, names
// taken and freed within the page, and the sources a store writes.
func TestPlanObserve(t *testing.T) {
	expires := t0.Add(24 * time.Hour)
	inputs := map[string]any{"name": "ledger"}
	answers := claim(t, FromGitHubAnswers, AttrTemplate, TemplateClaim{Name: "go-service", Version: "1.0.0", Digest: "sha256:ab", Inputs: inputs})
	pushed := func(id, name string) Observation {
		o := repo(t, id, name, false, answers)
		o.Sources = append(o.Sources, FromGitHubAnswers)
		return o
	}
	feanor := func(p Project) []Claim {
		cs, _, err := PutProjectClaims(nil, p, t0)
		if err != nil {
			t.Fatal(err)
		}
		return cs
	}
	mine := Project{ID: "prj_mine", Name: "billing", RepoURL: "https://github.com/acme/billing", Source: SourceFeanor}
	draft := Project{ID: "prj_draft", Name: "ledger", TemplateName: "go-service", TemplateVersion: "1.0.0", TemplateDigest: "sha256:ab", Inputs: inputs, Source: SourceFeanor, State: StateClient, DraftExpiresAt: &expires}
	known := Project{ID: "prj_known", Name: "old-name", ExternalID: "github.com:R_9", Source: SourceDiscovered}
	knownClaims := []Claim{at(claim(t, FromGitHubRepo, AttrName, "old-name"), t0, t0)}

	for _, tc := range []struct {
		name    string
		found   []Project
		claims  map[string][]Claim
		page    []Observation
		writes  string
		skipped string // names, space-separated
		linked  string
		confirm string
	}{
		{
			name:   "a new repository",
			page:   []Observation{repo(t, "R_1", "api", false)},
			writes: "prj_new1=api[github.repo]",
		},
		{
			name:  "Feanor's project, by URL; seeded claims written too",
			found: []Project{mine}, claims: map[string][]Claim{},
			page:   []Observation{repo(t, "R_1", "billing", false)},
			writes: "prj_mine=billing[github.repo,feanor]",
		},
		{
			name:  "Feanor's project with claims: only the observation's source",
			found: []Project{mine}, claims: map[string][]Claim{"prj_mine": feanor(mine)},
			page:   []Observation{repo(t, "R_1", "billing", false)},
			writes: "prj_mine=billing[github.repo]",
		},
		{
			name:  "a known repository, by external ID, renamed",
			found: []Project{known}, claims: map[string][]Claim{"prj_known": knownClaims},
			page:   []Observation{repo(t, "R_9", "new-name", false)},
			writes: "prj_known=new-name[github.repo]",
		},
		{
			name:  "a draft claimed by its answers",
			found: []Project{draft}, claims: map[string][]Claim{"prj_draft": feanor(draft)},
			page:   []Observation{pushed("R_1", "ledger")},
			writes: "prj_draft=ledger[github.repo,github.answers]", linked: "prj_draft",
		},
		{
			name:  "a draft's name without its answers: skipped",
			found: []Project{draft}, claims: map[string][]Claim{"prj_draft": feanor(draft)},
			page:    []Observation{repo(t, "R_1", "ledger", false)},
			skipped: "ledger",
		},
		{
			name:  "an expired draft holds nothing",
			found: []Project{{ID: "prj_old", Name: "ledger", State: StateClient, DraftExpiresAt: &t0}},
			page:  []Observation{repo(t, "R_1", "ledger", false)}, writes: "prj_new1=ledger[github.repo]",
		},
		{
			name:  "a known repository renamed onto a taken name: skipped, its claims confirmed",
			found: []Project{known, mine}, claims: map[string][]Claim{"prj_known": knownClaims, "prj_mine": feanor(mine)},
			page:    []Observation{repo(t, "R_9", "billing", false)},
			skipped: "billing", confirm: "prj_known[github.repo]",
		},
		{
			name:  "a rename frees its old name for a later observation",
			found: []Project{known}, claims: map[string][]Claim{"prj_known": knownClaims},
			page:   []Observation{repo(t, "R_9", "new-name", false), repo(t, "R_1", "old-name", false)},
			writes: "prj_known=new-name[github.repo] prj_new1=old-name[github.repo]",
		},
		{
			name:   "a name taken earlier in the page",
			page:   []Observation{repo(t, "R_1", "api", false), repo(t, "R_2", "API", false)},
			writes: "prj_new1=api[github.repo]", skipped: "API",
		},
	} {
		claimsBefore := fmt.Sprint(tc.claims)
		foundBefore := fmt.Sprint(tc.found)
		plan, err := PlanObserve(tc.found, tc.claims, tc.page, t1, ids())
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		var skipped, linked, confirm []string
		for _, s := range plan.Result.Skipped {
			skipped = append(skipped, s.Name)
		}
		for _, p := range plan.Result.Linked {
			linked = append(linked, p.ID)
		}
		for _, c := range plan.Confirm {
			confirm = append(confirm, c.ProjectID+"["+strings.Join(c.Sources, ",")+"]")
		}
		got := fmt.Sprintf("writes %q skipped %q linked %q confirm %q", written(plan), strings.Join(skipped, " "), strings.Join(linked, " "), strings.Join(confirm, " "))
		want := fmt.Sprintf("writes %q skipped %q linked %q confirm %q", tc.writes, tc.skipped, tc.linked, tc.confirm)
		if got != want {
			t.Errorf("%s:\n got %s\nwant %s", tc.name, got, want)
		}
		if fmt.Sprint(tc.claims) != claimsBefore || fmt.Sprint(tc.found) != foundBefore {
			t.Errorf("%s: PlanObserve modified its inputs", tc.name)
		}
	}
	if _, err := PlanObserve(nil, nil, []Observation{{}}, t1, ids()); err == nil {
		t.Error("an observation without an external ID was planned")
	}
}

// A page that fails part way changes nothing in MemoryStore: the plan is
// made before any write.
func TestMemoryStoreObserveIsAtomic(t *testing.T) {
	s := NewMemoryStore()
	s.Now = func() time.Time { return t0 }
	expires := t0.Add(time.Hour)
	if err := s.PutProject(context.Background(), Project{
		ID: "prj_draft", Name: "ledger", Source: SourceFeanor,
		State: StateClient, DraftExpiresAt: &expires,
	}); err != nil {
		t.Fatal(err)
	}
	before, err := s.Claims(context.Background(), "prj_draft")
	if err != nil || len(before) == 0 {
		t.Fatalf("draft claims = %+v, %v", before, err)
	}
	// Past the draft's expiry, so a page that went through would delete it.
	_, err = s.Observe(context.Background(), []Observation{repo(t, "R_1", "api", false), {}}, expires.Add(time.Minute))
	if err == nil {
		t.Fatal("a page with a broken observation was recorded")
	}
	if all, _ := s.ListProjects(context.Background(), Filter{IncludeGone: true}); len(all) != 1 || all[0].ID != "prj_draft" {
		t.Errorf("a failed page changed the store: %+v", all)
	}
	if after, err := s.Claims(context.Background(), "prj_draft"); err != nil || !reflect.DeepEqual(after, before) {
		t.Errorf("a failed page changed the draft's claims: %+v, want %+v (%v)", after, before, err)
	}
}

// A draft expires by the page's time throughout Observe, as in the Postgres
// store: one expired by then, though not by the store's clock, is deleted
// rather than left listed beside the project that takes its name.
func TestMemoryStoreObserveExpiresDraftsByPageTime(t *testing.T) {
	ctx := context.Background()
	s := NewMemoryStore()
	s.Now = func() time.Time { return t0 }
	expires := t0.Add(time.Hour)
	if err := s.PutProject(ctx, Project{
		ID: "prj_draft", Name: "ledger", Owner: "payments", Source: SourceFeanor,
		State: StateClient, DraftExpiresAt: &expires,
	}); err != nil {
		t.Fatal(err)
	}
	res, err := s.Observe(ctx, []Observation{repo(t, "R_1", "ledger", false)}, expires.Add(time.Minute))
	if err != nil || len(res.Skipped) != 0 {
		t.Fatalf("observing past the draft's expiry: %+v, %v", res, err)
	}
	ps, err := s.ListProjects(ctx, Filter{Name: "ledger"})
	if err != nil || len(ps) != 1 || ps[0].ID == "prj_draft" || ps[0].ExternalID != "github.com:R_1" {
		t.Errorf("projects = %+v, %v", ps, err)
	}
}

func TestPlanPut(t *testing.T) {
	p := Project{ID: "prj_1", Name: "ledger", Owner: "payments", RepoURL: "https://github.com/acme/ledger", Source: SourceFeanor}
	discovered := Project{ID: "prj_d", Name: "ledger", ExternalID: "github.com:R_1", RepoURL: "https://github.com/acme/ledger/", Source: SourceDiscovered}
	theirs := map[string][]Claim{"prj_d": {
		at(claim(t, FromGitHubRepo, AttrName, "ledger"), t0, t0),
		at(claim(t, FromGitHubCodeowners, AttrOwner, "ledger-team"), t0, t0),
	}}

	plan, err := PlanPut(p, nil, nil, nil, t1)
	if err != nil || plan.Absorbed != "" || !slices.Equal(plan.Sources, []string{FromFeanor}) || plan.Project.ID != "prj_1" {
		t.Errorf("no holders: %+v, %v", plan, err)
	}

	// Its own repository, discovered first: taken over, with its claims.
	plan, err = PlanPut(p, nil, []Project{discovered}, theirs, t1)
	if err != nil || plan.Absorbed != "prj_d" || plan.Project.ExternalID != "github.com:R_1" ||
		!slices.Equal(plan.Sources, []string{FromFeanor, FromGitHubRepo, FromGitHubCodeowners}) {
		t.Errorf("absorbing: %+v, %v", plan, err)
	}
	if plan.Project.Owner != "ledger-team" {
		t.Errorf("the absorbed CODEOWNERS owner wasn't resolved: %q", plan.Project.Owner)
	}

	// Another repository of that name, or one Feanor made: not absorbed (the
	// store refuses the name).
	elsewhere := discovered
	elsewhere.RepoURL = "https://github.com/other/ledger"
	feanorMade := discovered
	feanorMade.Source = SourceFeanor
	for _, h := range []Project{elsewhere, feanorMade} {
		if plan, err := PlanPut(p, nil, []Project{h}, theirs, t1); err != nil || plan.Absorbed != "" {
			t.Errorf("%s at %s: %+v, %v", h.Source, h.RepoURL, plan, err)
		}
	}
}

func TestMissedScan(t *testing.T) {
	scan := Scan{Connector: "github", Namespace: "acme", Source: FromGitHubRepo, ExternalIDPrefix: "github.com:"}
	cutoff := t1
	stale := []Claim{at(claim(t, FromGitHubRepo, AttrName, "api"), t0, t0)}
	fresh := []Claim{at(claim(t, FromGitHubRepo, AttrName, "api"), t0, t1)}
	other := []Claim{at(claim(t, FromGitHubCodeowners, AttrOwner, "x"), t0, t0)}
	p := Project{ID: "1", Namespace: "acme", ExternalID: "github.com:R_1"}
	with := func(f func(*Project)) Project { q := p; f(&q); return q }
	for _, tc := range []struct {
		name   string
		p      Project
		claims []Claim
		want   bool
	}{
		{"missed", p, stale, true},
		{"seen since the cutoff", p, fresh, false},
		{"no name claim from the scan's source", p, other, false},
		{"another namespace", with(func(q *Project) { q.Namespace = "other" }), stale, false},
		{"another host", with(func(q *Project) { q.ExternalID = "ghe.example:R_1" }), stale, false},
		{"already gone", with(func(q *Project) { q.State = StateGone }), stale, false},
		{"a draft", with(func(q *Project) { q.State = StateClient }), stale, false},
	} {
		if got := MissedScan(tc.p, tc.claims, scan, cutoff); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}
