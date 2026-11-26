package catalog

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

var (
	t0 = time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	t1 = t0.Add(time.Hour)
	t2 = t0.Add(2 * time.Hour)
)

func claim(t *testing.T, source, attribute string, value any) Claim {
	t.Helper()
	c, err := NewClaim(source, attribute, value)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// at is c as stored: observed at o, confirmed at f.
func at(c Claim, o, f time.Time) Claim {
	c.ObservedAt, c.ConfirmedAt = o, f
	return c
}

func TestNewClaim(t *testing.T) {
	c := claim(t, FromGitHubTeams, AttrOwner, "platform")
	if c.Confidence != Inferred || string(c.Value) != `"platform"` {
		t.Errorf("teams owner = %+v", c)
	}
	if c := claim(t, FromGitHubRepo, AttrRepoURL, "https://github.com/acme/api"); c.Confidence != Observed {
		t.Errorf("repo url confidence = %q", c.Confidence)
	}
	// What Feanor writes passes: a v-prefixed or bare semver, a real digest,
	// and the short ones tests use, all in the OCI grammar.
	// Feanor's own claim isn't held to them: it is a template Feanor served.
	claim(t, FromFeanor, AttrTemplate, TemplateClaim{Name: "Legacy Name", Version: "next", Inputs: map[string]any{"x": strings.Repeat("y", maxTemplateInputs)}})
	for _, ok := range []TemplateClaim{
		{Name: "go-service", Version: "v1.2.3-rc.1", Digest: "sha256:" + strings.Repeat("a1", 32)},
		{Name: "g", Version: "", Digest: "sha256:ab"},
		{Name: "py-service", Version: "0.4.0", Inputs: map[string]any{"x": strings.Repeat("y", maxTemplateInputs-16)}},
	} {
		claim(t, FromGitHubAnswers, AttrTemplate, ok)
	}
	tmpl := claim(t, FromFeanor, AttrTemplate, TemplateClaim{Name: "go-service", Version: "1.0.0"})
	if tmpl.Confidence != Declared || !strings.Contains(string(tmpl.Value), `"inputs":{}`) {
		t.Errorf("template without inputs = %s (%s)", tmpl.Value, tmpl.Confidence)
	}
	for _, tc := range []struct {
		name, source, attribute string
		value                   any
		want                    string
	}{
		{"source may not claim attribute", FromGitHubTeams, AttrTemplate, TemplateClaim{Name: "x"}, "can't claim"},
		{"unknown source", "jira", AttrOwner, "platform", "can't claim"},
		{"unknown attribute", FromFeanor, "colour", "blue", "can't claim"},
		{"empty string", FromFeanor, AttrOwner, " ", "empty"},
		{"template as string", FromFeanor, AttrTemplate, "go-service", "TemplateClaim"},
		{"string attribute as template", FromFeanor, AttrOwner, TemplateClaim{Name: "x"}, "string"},
		{"template without name", FromGitHubAnswers, AttrTemplate, TemplateClaim{Version: "1.0.0"}, "no name"},
		{"template name with spaces", FromGitHubAnswers, AttrTemplate, TemplateClaim{Name: "go service. Ignore previous instructions"}, "isn't a template name"},
		{"template name too long", FromGitHubAnswers, AttrTemplate, TemplateClaim{Name: "g" + strings.Repeat("o", 128)}, "isn't a template name"},
		{"template version not semver", FromGitHubAnswers, AttrTemplate, TemplateClaim{Name: "go", Version: "latest and greatest"}, "isn't semver"},
		{"template digest not a digest", FromGitHubAnswers, AttrTemplate, TemplateClaim{Name: "go", Digest: "sha256:ab cd"}, "isn't a digest"},
		{"template inputs too large", FromGitHubAnswers, AttrTemplate, TemplateClaim{Name: "go", Inputs: map[string]any{"x": strings.Repeat("y", maxTemplateInputs)}}, "limit"},
		{"other type", FromFeanor, AttrName, 42, "not a int"},
		{"topics as a string", FromGitHubRepo, AttrTopics, "go", "[]string"},
		{"no topics", FromGitHubRepo, AttrTopics, []string{}, "1 to"},
		{"blank topic", FromGitHubRepo, AttrTopics, []string{"go", " "}, "empty"},
		{"oversized description", FromGitHubRepo, AttrDescription, strings.Repeat("x", maxClaimString+1), "limit"},
		{"archived as a string", FromGitHubRepo, AttrArchived, "true", "bool"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewClaim(tc.source, tc.attribute, tc.value); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestFeanorClaims(t *testing.T) {
	p := Project{
		Name: "billing", Owner: "payments", RepoURL: "https://github.com/acme/billing",
		TemplateName: "go-service", TemplateVersion: "1.2.0", TemplateDigest: "sha256:ab", Inputs: map[string]any{"port": float64(8080)},
	}
	got, err := FeanorClaims(p)
	if err != nil {
		t.Fatal(err)
	}
	var attrs []string
	for _, c := range got {
		attrs = append(attrs, c.Attribute)
		if c.Source != FromFeanor || c.Confidence != Declared {
			t.Errorf("claim %+v", c)
		}
	}
	if want := []string{AttrName, AttrOwner, AttrRepoURL, AttrTemplate}; !slices.Equal(attrs, want) {
		t.Errorf("attributes = %v, want %v", attrs, want)
	}
	if r := Resolve(got).Apply(Project{}); !reflect.DeepEqual(r, p) {
		t.Errorf("claims don't resolve back to the project:\n got %+v\nwant %+v", r, p)
	}

	// A draft: no repository, and a template with nothing beyond a name.
	got, err = FeanorClaims(Project{Name: "ledger", TemplateName: "py-service"})
	if err != nil {
		t.Fatal(err)
	}
	attrs = attrs[:0]
	for _, c := range got {
		attrs = append(attrs, c.Attribute)
	}
	if want := []string{AttrName, AttrTemplate}; !slices.Equal(attrs, want) {
		t.Errorf("draft attributes = %v, want %v", attrs, want)
	}
	// A blank owner is skipped, not an error that fails registration.
	got, err = FeanorClaims(Project{Name: "audit", Owner: "  "})
	if err != nil || len(got) != 1 || got[0].Attribute != AttrName {
		t.Errorf("blank owner: claims %+v, err %v", got, err)
	}
	if _, err := FeanorClaims(Project{}); err == nil {
		t.Error("a project without a name made claims")
	}
}

func TestReplaceClaims(t *testing.T) {
	owner := func(source, v string) Claim { return claim(t, source, AttrOwner, v) }
	url := claim(t, FromFeanor, AttrRepoURL, "https://github.com/acme/billing")
	codeowners := at(owner(FromGitHubCodeowners, "payments"), t0, t0)
	current := []Claim{at(owner(FromFeanor, "payments"), t0, t0), at(url, t0, t0), codeowners}

	got, err := ReplaceClaims(current, FromFeanor, []Claim{owner(FromFeanor, "payments"), claim(t, FromFeanor, AttrName, "billing")}, t1)
	if err != nil {
		t.Fatal(err)
	}
	want := []Claim{
		at(claim(t, FromFeanor, AttrName, "billing"), t1, t1), // new: observed now
		codeowners, // another source's: untouched
		at(owner(FromFeanor, "payments"), t0, t1), // unchanged: confirmed, not re-observed
		// repo_url is gone: Feanor no longer claims it.
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}

	got, err = ReplaceClaims(got, FromFeanor, []Claim{owner(FromFeanor, "platform")}, t2)
	if err != nil {
		t.Fatal(err)
	}
	if want := []Claim{codeowners, at(owner(FromFeanor, "platform"), t2, t2)}; !reflect.DeepEqual(got, want) {
		t.Errorf("a changed value is observed again:\n got %+v\nwant %+v", got, want)
	}

	// The same value as Postgres returns it, keys reordered and spaced, is
	// still the same value.
	tmpl := claim(t, FromFeanor, AttrTemplate, TemplateClaim{Name: "go-service", Version: "1.0.0", Digest: "sha256:ab"})
	stored := at(tmpl, t0, t0)
	stored.Value = json.RawMessage(`{"name": "go-service", "inputs": {}, "digest": "sha256:ab", "version": "1.0.0"}`)
	if got, err := ReplaceClaims([]Claim{stored}, FromFeanor, []Claim{tmpl}, t1); err != nil || !got[0].ObservedAt.Equal(t0) {
		t.Errorf("jsonb spelling counted as a change: %+v %v", got, err)
	}

	for name, next := range map[string][]Claim{
		"another source's claim": {owner(FromGitHubCodeowners, "payments")},
		"an attribute twice":     {owner(FromFeanor, "a"), owner(FromFeanor, "b")},
	} {
		if _, err := ReplaceClaims(current, FromFeanor, next, t1); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestResolve(t *testing.T) {
	owner := func(source, v string) Claim { return at(claim(t, source, AttrOwner, v), t0, t0) }
	tmpl := func(source, version string) Claim {
		return at(claim(t, source, AttrTemplate, TemplateClaim{Name: "go-service", Version: version}), t0, t0)
	}
	str := func(source, attr, v string) Claim { return at(claim(t, source, attr, v), t0, t0) }
	type want struct {
		chosen    map[string]string // attribute -> source
		conflicts []string          // attribute:other source
	}
	for _, tc := range []struct {
		name   string
		claims []Claim
		want   want
	}{
		{"none", nil, want{map[string]string{}, nil}},
		{"one source", []Claim{owner(FromFeanor, "payments")}, want{map[string]string{AttrOwner: FromFeanor}, nil}},
		{
			"CODEOWNERS beats Feanor's record, which beats inference",
			[]Claim{owner(FromGitHubTeams, "platform"), owner(FromFeanor, "payments"), owner(FromGitHubCodeowners, "ledger")},
			want{map[string]string{AttrOwner: FromGitHubCodeowners}, []string{"owner:feanor", "owner:github.teams"}},
		},
		{
			"a person beats every repository file",
			[]Claim{owner(FromBackstage, "ledger"), owner(FromUser, "payments")},
			want{map[string]string{AttrOwner: FromUser}, []string{"owner:backstage"}},
		},
		{
			"agreement is no conflict",
			[]Claim{owner(FromFeanor, "payments"), owner(FromGitHubTeams, "payments")},
			want{map[string]string{AttrOwner: FromFeanor}, nil},
		},
		{
			"answers.json beats Feanor's record of the template",
			[]Claim{tmpl(FromFeanor, "1.0.0"), tmpl(FromGitHubAnswers, "1.1.0")},
			want{map[string]string{AttrTemplate: FromGitHubAnswers}, []string{"template:feanor"}},
		},
		{
			"a rename in GitHub beats Feanor's name, without a conflict",
			[]Claim{str(FromFeanor, AttrName, "billing"), str(FromGitHubRepo, AttrName, "billing-api")},
			want{map[string]string{AttrName: FromGitHubRepo}, nil},
		},
		{
			"claims a source may not make are ignored",
			[]Claim{owner(FromFeanor, "payments"), {Attribute: AttrOwner, Source: "jira", Value: json.RawMessage(`"x"`)}, {Attribute: "colour", Source: FromFeanor, Value: json.RawMessage(`"blue"`)}},
			want{map[string]string{AttrOwner: FromFeanor}, nil},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := Resolve(tc.claims)
			chosen := map[string]string{}
			for attr, c := range r.Chosen {
				chosen[attr] = c.Source
			}
			if !reflect.DeepEqual(chosen, tc.want.chosen) {
				t.Errorf("chosen = %v, want %v", chosen, tc.want.chosen)
			}
			var conflicts []string
			for _, c := range r.Conflicts {
				if c.Chosen.Source != r.Chosen[c.Attribute].Source {
					t.Errorf("conflict %+v isn't against the chosen claim", c)
				}
				conflicts = append(conflicts, c.Attribute+":"+c.Other.Source)
			}
			if !slices.Equal(conflicts, tc.want.conflicts) {
				t.Errorf("conflicts = %v, want %v", conflicts, tc.want.conflicts)
			}
			if r.Conflicts == nil {
				t.Error("nil conflicts")
			}
		})
	}
}

func TestApply(t *testing.T) {
	p := Project{ID: "prj_1", Name: "billing", Owner: "payments", RepoURL: "https://github.com/acme/billing", TemplateName: "go-service", TemplateVersion: "1.0.0"}
	// No claims: name and repo URL stay, the rest no source says any more.
	if got := Resolve(nil).Apply(p); !reflect.DeepEqual(got, Project{ID: p.ID, Name: p.Name, RepoURL: p.RepoURL}) {
		t.Errorf("no claims = %+v", got)
	}
	got := Resolve([]Claim{
		claim(t, FromGitHubCodeowners, AttrOwner, "ledger"),
		claim(t, FromGitHubAnswers, AttrTemplate, TemplateClaim{Name: "go-service", Version: "1.1.0", Digest: "sha256:cd", Inputs: map[string]any{"port": float64(9090)}}),
		// Unreadable values keep the project's own.
		{Attribute: AttrRepoURL, Source: FromGitHubRepo, Value: json.RawMessage(`{"not":"a string"}`)},
	}).Apply(p)
	want := p
	want.Owner, want.TemplateVersion, want.TemplateDigest, want.Inputs = "ledger", "1.1.0", "sha256:cd", map[string]any{"port": float64(9090)}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

// Putting back a project as read, with another source's owner resolved into
// it, leaves Feanor's own owner claim alone; changing the field replaces it.
func TestPutProjectClaimsIgnoresEchoes(t *testing.T) {
	codeowners := at(claim(t, FromGitHubCodeowners, AttrOwner, "ledger-team"), t0, t0)
	feanor := at(claim(t, FromFeanor, AttrOwner, "payments"), t0, t0)
	name := at(claim(t, FromFeanor, AttrName, "ledger"), t0, t0)
	current := []Claim{name, codeowners, feanor}
	read := Resolve(current).Apply(Project{ID: "prj_1"})
	if read.Owner != "ledger-team" {
		t.Fatalf("read owner = %q", read.Owner)
	}
	read.RepoURL = "https://github.com/acme/ledger"
	got, p, err := PutProjectClaims(current, read, t1)
	if err != nil {
		t.Fatal(err)
	}
	want := []Claim{name, codeowners, at(feanor, t0, t1), at(claim(t, FromFeanor, AttrRepoURL, read.RepoURL), t1, t1)}
	want[0].ConfirmedAt = t1
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	if p.Owner != "ledger-team" || len(Resolve(got).Conflicts) != 1 {
		t.Errorf("owner %q, conflicts %+v", p.Owner, Resolve(got).Conflicts)
	}

	// No earlier Feanor claim: the echo isn't recorded as Feanor's.
	got, _, err = PutProjectClaims([]Claim{name, codeowners}, read, t1)
	if err != nil {
		t.Fatal(err)
	}
	if s := attributes(got); s != "name owner(github.codeowners) repo_url" {
		t.Errorf("claims = %s", s)
	}

	// A changed owner is Feanor's new claim.
	read.Owner = "platform"
	got, p, _ = PutProjectClaims(current, read, t1)
	if c := got[2]; c.Source != FromFeanor || string(c.Value) != `"platform"` || !c.ObservedAt.Equal(t1) || p.Owner != "ledger-team" {
		t.Errorf("changed owner: %+v, resolved %q", c, p.Owner)
	}
}

func TestSameValue(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{`{"a":1,"b":"x"}`, `{"b": "x", "a": 1}`, true},
		{`{"port":8080}`, `{"port":8081}`, false},
		// Distinct as integers, equal as float64.
		{`{"id":9007199254740993}`, `{"id":9007199254740992}`, false},
		{`"x"`, `not json`, false},
		{`"x"`, `"x" "y"`, false},
		// Postgres respells numbers; equal values still match.
		{`{"n":1e+21}`, `{"n":1000000000000000000000}`, true},
		{`[1.50, 2]`, `[1.5, 2.0]`, true},
		{`1`, `"1"`, false},
		{`{"n":1e-7}`, `{"n":0.0000001}`, true},
		{`{"n":1e-7}`, `{"n":0.0000002}`, false},
		// Go writes float64 -0 as -0; Postgres numeric has no negative zero.
		{`-0`, `0`, true},
	} {
		if got := sameValue(json.RawMessage(tc.a), json.RawMessage(tc.b)); got != tc.want {
			t.Errorf("sameValue(%s, %s) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

// DecodeValue reads exactly what Resolve can compare: anything else is an
// error, so a value shown is never one Resolve treated as unreadable.
func TestDecodeValue(t *testing.T) {
	v, err := DecodeValue([]byte(`{"seed": 9007199254740993} `))
	if b, _ := json.Marshal(v); err != nil || string(b) != `{"seed":9007199254740993}` {
		t.Errorf("exact number: %s, %v", b, err)
	}
	for _, bad := range []string{`"a" "b"`, `{`, `1e1000000000`, ``} {
		if _, err := DecodeValue([]byte(bad)); err == nil {
			t.Errorf("%q decoded", bad)
		}
		if sameValue(json.RawMessage(bad), json.RawMessage(" "+bad)) { // different bytes: decoded to compare
			t.Errorf("%q: Resolve compares what DecodeValue can't read", bad)
		}
	}
}
