package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/blakepettersson/feanor/internal/catalog"
)

// A ref in any remote form finds its project by owner and name, and only
// with the owner the project's URL has.
func TestParseRefMatches(t *testing.T) {
	const url = "https://github.com/acme/my-svc"
	for _, tc := range []struct {
		ref   string
		name  string
		match bool
	}{
		{"my-svc", "my-svc", true},
		{"MY-SVC", "my-svc", true},
		{"acme/my-svc", "my-svc", true},
		{"https://github.com/acme/my-svc.git", "my-svc", true},
		{"https://github.com/acme/my-svc/", "my-svc", true},
		{"https://github.com/Acme/My-Svc.GIT", "my-svc", true},
		{"ssh://git@ssh.github.com:443/acme/my-svc.git", "my-svc", true},
		{"git@github.com:Acme/My-Svc.git", "my-svc", true},
		{"ssh://git@github.com/acme/my-svc.git", "my-svc", true},
		{"https://token@github.com/acme/my-svc", "my-svc", true},
		{"cme/my-svc", "my-svc", false},
		{"evil/my-svc", "my-svc", false},
		{"  acme/svc  ", "svc", true}, // the name is the catalog's to match
	} {
		r, err := parseRef(tc.ref)
		if err != nil {
			t.Errorf("%q: %v", tc.ref, err)
			continue
		}
		if r.name() != tc.name || r.matches(url) != tc.match {
			t.Errorf("%q: name %q, matches %v; want %q, %v", tc.ref, r.name(), r.matches(url), tc.name, tc.match)
		}
	}
	if r, _ := parseRef("acme/my-svc"); r.matches("not a url") {
		t.Error("an owner/repo ref matched a URL without an owner")
	}
	for _, ref := range []string{"", "  ", ".git", "/"} {
		if _, err := parseRef(ref); err == nil {
			t.Errorf("%q: want error", ref)
		}
	}
}

func TestContextPath(t *testing.T) {
	if p, err := contextPath("  ./src/main.go "); err != nil || p != "src/main.go" {
		t.Errorf("got %q, %v", p, err)
	}
	if _, err := contextPath(strings.Repeat("a", catalog.MaxCodeownersPath+1)); err == nil {
		t.Error("an oversized path was accepted")
	}
}

// The handler finds a project through the catalog by name, then owner.
func TestGetContextFor(t *testing.T) {
	store := catalog.NewMemoryStore()
	ctx := context.Background()
	for _, p := range []catalog.Project{
		{ID: "1", Name: "my-svc", RepoURL: "https://github.com/acme/my-svc"},
		{ID: "2", Name: "other", RepoURL: "https://github.com/acme/other"},
	} {
		if err := store.PutProject(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	h := &handlers{d: Deps{Catalog: store}}
	for _, tc := range []struct {
		ref    string
		wantID string // "" = not found
	}{
		{"git@github.com:Acme/My-Svc.git", "1"},
		{"evil/my-svc", ""},
		{"svc", ""},
	} {
		_, out, err := h.getContextFor(ctx, nil, contextIn{Ref: tc.ref})
		if err != nil {
			t.Errorf("%s: %v", tc.ref, err)
			continue
		}
		got := ""
		if out.Project != nil {
			got = out.Project.ID
		}
		if got != tc.wantID || out.Found != (tc.wantID != "") {
			t.Errorf("%s: got %q (found=%v), want %q", tc.ref, got, out.Found, tc.wantID)
		}
	}
	if _, _, err := h.getContextFor(ctx, nil, contextIn{Ref: " "}); err == nil {
		t.Error("an empty ref was accepted")
	}
}

// A discovered repository's CODEOWNERS answers for a path, and sources that
// disagree on the owner are shown, in get_context_for and get_project.
func TestContextPathOwnersAndConflicts(t *testing.T) {
	ctx := context.Background()
	store := catalog.NewMemoryStore()
	if err := store.PutProject(ctx, catalog.Project{ID: "prj_1", Name: "ledger", Owner: "payments", RepoURL: "https://github.com/acme/ledger", Source: catalog.SourceFeanor}); err != nil {
		t.Fatal(err)
	}
	cl := func(source, attr string, v any) catalog.Claim {
		c, err := catalog.NewClaim(source, attr, v)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	rules := []catalog.CodeownersRule{{Pattern: "*", Owners: []string{"ledger-team"}}, {Pattern: "/billing/", Owners: []string{"payments", "@alice"}}, {Pattern: "/vendor/"}}
	if _, err := store.Observe(ctx, []catalog.Observation{{
		ExternalID: "github.com:R_1", Namespace: "acme",
		Sources: []string{catalog.FromGitHubRepo, catalog.FromGitHubCodeowners}, Claims: []catalog.Claim{
			cl(catalog.FromGitHubRepo, catalog.AttrName, "ledger"),
			cl(catalog.FromGitHubRepo, catalog.AttrRepoURL, "https://github.com/acme/ledger"),
			cl(catalog.FromGitHubRepo, catalog.AttrTopics, []string{"kafka"}),
			cl(catalog.FromGitHubCodeowners, catalog.AttrOwner, "ledger-team"),
			cl(catalog.FromGitHubCodeowners, catalog.AttrOwnersByPath, rules),
		},
	}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	h := &handlers{d: Deps{Catalog: store}}

	// Through the handler once; contextOf's table has the rest.
	for _, tc := range []struct{ path, want string }{
		{"./billing/api.go", "/billing/ [payments @alice]"},
	} {
		_, out, err := h.getContextFor(ctx, nil, contextIn{Ref: "acme/ledger", Path: tc.path})
		if err != nil || out.PathOwners == nil {
			t.Fatalf("%s: %+v, %v", tc.path, out, err)
		}
		if got := out.PathOwners.Rule + " " + fmt.Sprint(out.PathOwners.Owners); got != tc.want || out.PathOwners.Owners == nil || out.PathOwners.Source != catalog.FromGitHubCodeowners {
			t.Errorf("%s: %+v, want %s", tc.path, out.PathOwners, tc.want)
		}
	}
	_, out, err := h.getContextFor(ctx, nil, contextIn{Ref: "ledger"})
	if err != nil || out.PathOwners != nil || out.Project.Owner != "ledger-team" || out.Project.ExternalID != "github.com:R_1" ||
		len(out.Conflicts) != 1 || out.Conflicts[0].ChosenValue != "ledger-team" || out.Conflicts[0].OtherSource != catalog.FromFeanor || out.Conflicts[0].OtherValue != "payments" {
		t.Errorf("without a path: %+v, %v", out, err)
	}
	if _, _, err := h.getContextFor(ctx, nil, contextIn{Ref: "ledger", Path: strings.Repeat("a/", catalog.MaxCodeownersPath)}); err == nil {
		t.Error("an oversized path was accepted")
	}

	_, got, err := h.getProject(ctx, nil, getProjectIn{ID: "prj_1"})
	if err != nil || len(got.Conflicts) != 1 || strings.Join(got.Project.Topics, ",") != "kafka" {
		t.Fatalf("get_project: %+v, %v", got, err)
	}
	var summary []string
	for _, c := range got.Claims {
		rules := 0
		if c.Rules != nil {
			rules = *c.Rules
		}
		summary = append(summary, fmt.Sprintf("%s/%s=%v,%d,%v", c.Attribute, c.Source, c.Value, rules, c.Chosen))
	}
	slices.Sort(summary)
	want := "name/feanor=ledger,0,false name/github.repo=ledger,0,true owner/feanor=payments,0,false owner/github.codeowners=ledger-team,0,true " +
		"owners_by_path/github.codeowners=<nil>,3,true repo_url/feanor=https://github.com/acme/ledger,0,false repo_url/github.repo=https://github.com/acme/ledger,0,true topics/github.repo=[kafka],0,true"
	if strings.Join(summary, " ") != want {
		t.Errorf("claims:\n got %s\nwant %s", strings.Join(summary, " "), want)
	}
}

func TestListProjectsQueryBounds(t *testing.T) {
	h := &handlers{d: Deps{Catalog: catalog.NewMemoryStore()}}
	for _, q := range []string{strings.Repeat("a ", catalog.MaxQueryTerms+1), strings.Repeat("a", catalog.MaxQueryBytes+1)} {
		if _, _, err := h.listProjects(context.Background(), nil, listProjectsIn{Query: q}); err == nil {
			t.Errorf("query of %d bytes accepted", len(q))
		}
	}
	if _, _, err := h.listProjects(context.Background(), nil, listProjectsIn{Language: strings.Repeat("g", catalog.MaxQueryBytes+1)}); err == nil {
		t.Error("an oversized language was accepted")
	}
	if _, out, err := h.listProjects(context.Background(), nil, listProjectsIn{Query: strings.Repeat("a ", catalog.MaxQueryTerms)}); err != nil || out.Projects == nil {
		t.Errorf("%d words: %+v, %v", catalog.MaxQueryTerms, out, err)
	}
}

// Claim values go out as stored: numbers exact, an empty CODEOWNERS as zero
// rules, and a value this server can't decode marked rather than dropped.
func TestClaimDTOs(t *testing.T) {
	claims := []catalog.Claim{
		{Attribute: catalog.AttrTemplate, Source: catalog.FromGitHubAnswers, Value: json.RawMessage(`{"name":"go-service","inputs":{"seed":9007199254740993}}`)},
		{Attribute: catalog.AttrOwnersByPath, Source: catalog.FromGitHubCodeowners, Value: json.RawMessage(`[]`)},
		{Attribute: catalog.AttrOwner, Source: catalog.FromGitHubCodeowners, Value: json.RawMessage(`{`)},
		{Attribute: catalog.AttrOwnersByPath, Source: "github.future", Value: json.RawMessage(`{"v2":true}`)},
	}
	got := claimDTOs(claims)
	b, err := json.Marshal(got[0].Value)
	if err != nil || !strings.Contains(string(b), `"seed":9007199254740993`) {
		t.Errorf("template value = %s, %v", b, err)
	}
	if got[1].Rules == nil || *got[1].Rules != 0 || got[1].Unreadable {
		t.Errorf("empty CODEOWNERS = %+v", got[1])
	}
	if !got[2].Unreadable || got[2].Value != nil || !got[3].Unreadable || got[3].Rules != nil {
		t.Errorf("unreadable values = %+v, %+v", got[2], got[3])
	}
}

// Resolve lists a value it can't decode as a conflict too; it goes out
// marked, not as a null the other source claimed.
func TestConflictDTOsUnreadable(t *testing.T) {
	got := conflictDTOs([]catalog.Claim{
		{Attribute: catalog.AttrOwner, Source: catalog.FromGitHubCodeowners, Value: json.RawMessage(`"payments"`)},
		{Attribute: catalog.AttrOwner, Source: catalog.FromFeanor, Value: json.RawMessage(`{`)},
	})
	if len(got) != 1 || got[0].ChosenValue != "payments" || got[0].ChosenUnreadable || got[0].OtherValue != nil || !got[0].OtherUnreadable {
		t.Errorf("conflicts = %+v", got)
	}
	// Trailing data: Resolve finds it differs from "ledger", so it must
	// not go out as a plain "ledger".
	got = conflictDTOs([]catalog.Claim{
		{Attribute: catalog.AttrOwner, Source: catalog.FromGitHubCodeowners, Value: json.RawMessage(`"ledger" "x"`)},
		{Attribute: catalog.AttrOwner, Source: catalog.FromFeanor, Value: json.RawMessage(`"ledger"`)},
	})
	if len(got) != 1 || got[0].ChosenValue != nil || !got[0].ChosenUnreadable || got[0].OtherValue != "ledger" || got[0].OtherUnreadable {
		t.Errorf("trailing data conflicts = %+v", got)
	}
}

// What get_context_for says about a found project, from its claims: path's
// owners by the chosen rules (an empty list when none matches), a hint when
// none can be read, and the sources that disagree.
func TestContextOf(t *testing.T) {
	cl := func(source, attr string, v any) catalog.Claim {
		c, err := catalog.NewClaim(source, attr, v)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	p := catalog.Project{ID: "1", Name: "ledger", Owner: "ledger-team"}
	rules := []catalog.CodeownersRule{{Pattern: "*", Owners: []string{"ledger-team"}}, {Pattern: "/billing/", Owners: []string{"payments", "@alice"}}, {Pattern: "/vendor/"}}
	claims := []catalog.Claim{
		cl(catalog.FromFeanor, catalog.AttrOwner, "payments"),
		cl(catalog.FromGitHubCodeowners, catalog.AttrOwner, "ledger-team"),
		cl(catalog.FromGitHubCodeowners, catalog.AttrOwnersByPath, rules),
	}
	for _, tc := range []struct{ path, want string }{
		{"billing/api.go", "/billing/ [payments @alice]"},
		{"README.md", "* [ledger-team]"},
		{"billing/", "/billing/ [payments @alice]"}, // a directory, as the path's description says to write it
		{"vendor/lib.go", "/vendor/ []"},
	} {
		out := contextOf(p, claims, tc.path)
		if out.PathOwners == nil {
			t.Errorf("%s: no owners", tc.path)
			continue
		}
		if got := out.PathOwners.Rule + " " + fmt.Sprint(out.PathOwners.Owners); got != tc.want || out.PathOwners.Owners == nil || out.PathOwners.Source != catalog.FromGitHubCodeowners {
			t.Errorf("%s: %+v, want %s", tc.path, out.PathOwners, tc.want)
		}
	}
	out := contextOf(p, claims, "")
	if !out.Found || out.Project.ID != "1" || out.PathOwners != nil || out.Hint != "" ||
		len(out.Conflicts) != 1 || out.Conflicts[0].ChosenValue != "ledger-team" || out.Conflicts[0].OtherValue != "payments" {
		t.Errorf("without a path: %+v", out)
	}
	// No rules recorded: a hint, and no conflicts to show.
	out = contextOf(p, nil, "main.go")
	if out.PathOwners != nil || !strings.Contains(out.Hint, "No CODEOWNERS rules") || out.Conflicts != nil {
		t.Errorf("without rules: %+v", out)
	}
	// Rules recorded, none matching: unowned, an empty list rather than null.
	out = contextOf(p, []catalog.Claim{cl(catalog.FromGitHubCodeowners, catalog.AttrOwnersByPath, []catalog.CodeownersRule{{Pattern: "/docs/", Owners: []string{"writers"}}})}, "main.go")
	if out.PathOwners == nil || out.PathOwners.Owners == nil || len(out.PathOwners.Owners) != 0 || out.PathOwners.Rule != "" {
		t.Errorf("no rule matching: %+v", out.PathOwners)
	}
}
