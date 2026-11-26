package catalog

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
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
	return Observation{ExternalID: "github.com:" + id, Namespace: ns, Claims: append(cs, extra...)}
}

func TestObserveProject(t *testing.T) {
	desc := claim(t, FromGitHubRepo, AttrDescription, "Payments API")
	topics := claim(t, FromGitHubRepo, AttrTopics, []string{"go", "payments"})
	o := repo(t, "R_1", "billing", false, desc, topics)

	p, cs, err := ObserveProject(nil, nil, FromGitHubRepo, o, "prj_new", t0)
	if err != nil {
		t.Fatal(err)
	}
	if p.ID != "prj_new" || p.Name != "billing" || p.Namespace != "acme" || p.ExternalID != "github.com:R_1" ||
		p.Source != SourceDiscovered || p.Description != "Payments API" || strings.Join(p.Topics, ",") != "go,payments" ||
		p.RepoURL != "https://github.com/acme/billing" || p.State != "" || !p.CreatedAt.Equal(t0) {
		t.Errorf("new project = %+v", p)
	}
	if len(cs) != 5 {
		t.Errorf("claims = %s", attributes(cs))
	}

	// A project Feanor created, seen for the first time: its own claims and
	// fields stay, the repository's are added, and a rename wins.
	created := Project{ID: "prj_1", Name: "billing", Owner: "payments", RepoURL: "https://github.com/acme/billing", Source: SourceFeanor, CreatedAt: t0}
	mine, _ := FeanorClaims(created)
	mine, _ = ReplaceClaims(nil, FromFeanor, mine, t0)
	renamed := repo(t, "R_1", "billing-api", true)
	p, cs, err = ObserveProject(&created, mine, FromGitHubRepo, renamed, "unused", t1)
	if err != nil {
		t.Fatal(err)
	}
	if p.ID != "prj_1" || p.Source != SourceFeanor || p.Owner != "payments" || p.Name != "billing-api" || p.State != StateArchived || p.Description != "" {
		t.Errorf("matched project = %+v", p)
	}
	if got := attributes(cs); got != "archived(github.repo) name(github.repo) name owner repo_url(github.repo) repo_url" {
		t.Errorf("claims = %s", got)
	}

	// Seen again after being marked gone: back, and unarchived.
	p.State = StateGone
	p, _, err = ObserveProject(&p, cs, FromGitHubRepo, repo(t, "R_1", "billing-api", false), "unused", t2)
	if err != nil || p.State != "" {
		t.Errorf("gone project seen again: state %q, %v", p.State, err)
	}

	if _, _, err := ObserveProject(nil, nil, FromGitHubRepo, Observation{Namespace: "acme", Claims: o.Claims}, "x", t0); err == nil {
		t.Error("an observation without an external ID was recorded")
	}
	noName := Observation{ExternalID: "github.com:R_2", Claims: []Claim{claim(t, FromGitHubRepo, AttrArchived, false)}}
	if _, _, err := ObserveProject(nil, nil, FromGitHubRepo, noName, "x", t0); err == nil {
		t.Error("an observation without a name was recorded")
	}
	if _, _, err := ObserveProject(nil, nil, FromGitHubRepo, Observation{ExternalID: "x", Claims: mine}, "x", t0); err == nil {
		t.Error("Feanor's claims were recorded as GitHub's")
	}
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
			if ok != tc.ok || !got.Equal(tc.want) {
				t.Errorf("GoneBefore = %v, %v; want %v, %v", got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestMemoryStoreObserve(t *testing.T) {
	ctx := context.Background()
	s := NewMemoryStore()
	s.Now = func() time.Time { return t0 }
	if err := s.PutProject(ctx, Project{ID: "prj_mine", Name: "billing", Owner: "payments", RepoURL: "https://github.com/acme/Billing/", Source: SourceFeanor}); err != nil {
		t.Fatal(err)
	}
	expires := t0.Add(time.Hour)
	if err := s.PutProject(ctx, Project{ID: "prj_draft", Name: "ledger", Owner: "payments", State: StateClient, DraftExpiresAt: &expires}); err != nil {
		t.Fatal(err)
	}
	scan := func(start time.Time, complete bool, page ...Observation) []Skipped {
		t.Helper()
		skipped, err := s.Observe(ctx, FromGitHubRepo, page, start)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.FinishScan(ctx, Scan{Connector: "github", Namespace: "acme", Source: FromGitHubRepo, StartedAt: start, FinishedAt: start, Complete: complete}); err != nil {
			t.Fatal(err)
		}
		return skipped
	}
	skipped := scan(t0, true, repo(t, "R_1", "billing", false), repo(t, "R_2", "ledger", false), repo(t, "R_3", "api", false))
	// ledger is a live draft's name: skipped, not renamed or merged.
	if len(skipped) != 1 || skipped[0].Name != "ledger" || !strings.Contains(skipped[0].Reason, "prj_draft") {
		t.Errorf("skipped = %+v", skipped)
	}
	if p, _ := s.GetProject(ctx, "prj_mine"); p.ExternalID != "github.com:R_1" || p.Source != SourceFeanor {
		t.Errorf("Feanor's project wasn't matched by URL: %+v", p)
	}
	if all, _ := s.ListProjects(ctx, Filter{}); len(all) != 3 {
		t.Errorf("projects = %+v", all)
	}

	// api is missing from two complete scans, with an incomplete one
	// between that marks nothing.
	scan(t1, true, repo(t, "R_1", "billing", false))
	scan(t1.Add(time.Minute), false)
	if list, _ := s.ListProjects(ctx, Filter{Name: "api"}); len(list) != 1 {
		t.Fatalf("api marked gone after one complete scan: %+v", list)
	}
	scan(t2, true, repo(t, "R_1", "billing", false))
	if list, _ := s.ListProjects(ctx, Filter{Name: "api"}); len(list) != 0 {
		t.Errorf("api listed after two complete scans missed it: %+v", list)
	}
	if list, _ := s.ListProjects(ctx, Filter{Name: "api", IncludeGone: true}); len(list) != 1 || list[0].State != StateGone {
		t.Errorf("gone api = %+v", list)
	}
	// Feanor's project, seen every time, stays.
	if p, _ := s.GetProject(ctx, "prj_mine"); p.State != "" {
		t.Errorf("billing state = %q", p.State)
	}
}

// A complete scan marks gone only its own host's repositories, and a
// recorded repository skipped for a taken name is still there.
func TestMemoryStoreGoneScope(t *testing.T) {
	ctx := context.Background()
	s := NewMemoryStore()
	ghe := repo(t, "R_9", "tools", false)
	ghe.ExternalID = "ghe.example:R_9"
	finish := func(start time.Time, prefix string) int {
		t.Helper()
		n, err := s.FinishScan(ctx, Scan{Connector: prefix, Namespace: "acme", Source: FromGitHubRepo, StartedAt: start, FinishedAt: start, Complete: true, ExternalIDPrefix: prefix})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if _, err := s.Observe(ctx, FromGitHubRepo, []Observation{repo(t, "R_1", "api", false), repo(t, "R_2", "web", false), ghe}, t0); err != nil {
		t.Fatal(err)
	}
	finish(t0, "github.com:")
	finish(t0, "ghe.example:")
	// web is renamed to api's name: skipped, but seen.
	if sk, _ := s.Observe(ctx, FromGitHubRepo, []Observation{repo(t, "R_1", "api", false), repo(t, "R_2", "api", false)}, t1); len(sk) != 1 {
		t.Fatalf("skipped = %+v", sk)
	}
	finish(t1, "github.com:")
	if _, err := s.Observe(ctx, FromGitHubRepo, []Observation{repo(t, "R_1", "api", false), repo(t, "R_2", "api", false)}, t2); err != nil {
		t.Fatal(err)
	}
	if n := finish(t2, "github.com:"); n != 0 {
		t.Errorf("github.com's scans marked %d gone; web is renamed and tools is on another host", n)
	}
	if last, _ := s.LastScans(ctx, "github.com:", "acme"); !last.Completed.Equal(t2) || !last.Attempted.Equal(t2) {
		t.Errorf("LastScans = %+v", last)
	}
}

// A scan that records a repository between Feanor creating it and
// registering it doesn't make the registration clash: Feanor's project
// absorbs the discovered one. Any other holder of the name still clashes.
func TestMemoryStoreAbsorbsOwnRepository(t *testing.T) {
	ctx := context.Background()
	s := NewMemoryStore()
	s.Now = func() time.Time { return t1 }
	if _, err := s.Observe(ctx, FromGitHubRepo, []Observation{repo(t, "R_1", "payments", false, claim(t, FromGitHubRepo, AttrDescription, "Payments"))}, t0); err != nil {
		t.Fatal(err)
	}
	created := Project{ID: "prj_mine", Name: "payments", Owner: "team-pay", RepoURL: "https://github.com/acme/payments", Source: SourceFeanor, CreatedAt: t1}
	// A put that fails leaves the discovered project in place.
	bad := created
	bad.Owner = strings.Repeat("o", maxClaimString+1)
	if err := s.PutProject(ctx, bad); err == nil {
		t.Fatal("an oversized owner was accepted")
	}
	if all, _ := s.ListProjects(ctx, Filter{}); len(all) != 1 || all[0].ExternalID != "github.com:R_1" {
		t.Fatalf("after a failed put: %+v", all)
	}
	if err := s.PutProject(ctx, created); err != nil {
		t.Fatalf("registering the repository discovery saw first: %v", err)
	}
	all, _ := s.ListProjects(ctx, Filter{})
	if len(all) != 1 || all[0].ID != "prj_mine" || all[0].ExternalID != "github.com:R_1" || all[0].Namespace != "acme" ||
		all[0].Source != SourceFeanor || all[0].Description != "Payments" || all[0].Owner != "team-pay" {
		t.Errorf("projects = %+v", all)
	}
	cs, _ := s.Claims(ctx, "prj_mine")
	if got := attributes(cs); got != "archived(github.repo) description(github.repo) name(github.repo) name owner repo_url(github.repo) repo_url" {
		t.Errorf("claims = %s", got)
	}
	// Discovery's next scan finds the same project by external ID.
	if sk, err := s.Observe(ctx, FromGitHubRepo, []Observation{repo(t, "R_1", "payments", false)}, t2); err != nil || len(sk) != 0 {
		t.Errorf("next scan: %+v, %v", sk, err)
	}
	if all, _ := s.ListProjects(ctx, Filter{}); len(all) != 1 {
		t.Errorf("projects after the next scan = %+v", all)
	}

	// Another repository of that name is a real clash.
	other := created
	other.ID, other.RepoURL = "prj_other", "https://github.com/acme-labs/payments"
	if err := s.PutProject(ctx, other); !errors.Is(err, ErrConflict) {
		t.Errorf("a different repository's name: %v", err)
	}
}

func TestMemoryStoreScanLease(t *testing.T) {
	s := NewMemoryStore()
	release, err := s.TryScanLease(context.Background())
	if err != nil || release == nil {
		t.Fatalf("first lease: %v", err)
	}
	if again, _ := s.TryScanLease(context.Background()); again != nil {
		t.Error("a second lease while the first is held")
	}
	release()
	if again, _ := s.TryScanLease(context.Background()); again == nil {
		t.Error("no lease after release")
	}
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
		if got := SameRepoURL(tc.a, tc.b); got != tc.want {
			t.Errorf("SameRepoURL(%q, %q) = %v", tc.a, tc.b, got)
		}
	}
}

// A long-running server keeps only each namespace's latest complete scan
// and latest attempt.
func TestMemoryStoreScanHistoryBounded(t *testing.T) {
	ctx := context.Background()
	s := NewMemoryStore()
	start := t0
	for i := range 50 {
		for _, ns := range []string{"acme", "acme-labs"} {
			if _, err := s.FinishScan(ctx, Scan{Connector: "github", Namespace: ns, StartedAt: start, FinishedAt: start, Complete: i%3 != 0}); err != nil {
				t.Fatal(err)
			}
		}
		start = start.Add(time.Minute)
	}
	if n := len(s.scans); n != 2 {
		t.Errorf("%d scans kept, want 2", n)
	}
	// The last scan (i = 49) was complete; i = 48 was the last cut short.
	if last, _ := s.LastScans(ctx, "github", "acme"); !last.Completed.Equal(t0.Add(49*time.Minute)) || !last.Attempted.Equal(t0.Add(49*time.Minute)) {
		t.Errorf("LastScans = %+v", last)
	}
	if _, err := s.FinishScan(ctx, Scan{Connector: "github", Namespace: "acme", StartedAt: start, FinishedAt: start}); err != nil {
		t.Fatal(err)
	}
	if last, _ := s.LastScans(ctx, "github", "acme"); !last.Completed.Equal(t0.Add(49*time.Minute)) || !last.Attempted.Equal(start) {
		t.Errorf("LastScans after an incomplete scan = %+v", last)
	}
	if len(s.attempts) != 2 {
		t.Errorf("%d attempts kept, want 2", len(s.attempts))
	}
}
