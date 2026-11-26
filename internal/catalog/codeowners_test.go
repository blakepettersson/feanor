package catalog

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// githubExample is the example CODEOWNERS in GitHub's documentation
// (about-code-owners), with the paths its comments say each rule covers.
const githubExample = `# This is a comment.
# Each line is a file pattern followed by one or more owners.

# These owners will be the default owners for everything in
# the repo. Unless a later match takes precedence,
# @global-owner1 and @global-owner2 will be requested for
# review when someone opens a pull request.
*       @global-owner1 @global-owner2

# Order is important; the last matching pattern takes the most
# precedence. When someone opens a pull request that only
# modifies JS files, only @js-owner and not the global
# owner(s) will be requested for a review.
*.js    @js-owner #This is an inline comment.

# You can also use email addresses if you prefer. They'll be
# used to look up users just like we do for commit author
# emails.
*.go docs@example.com

# Teams can be specified as code owners as well. Teams should
# be identified in the format @org/team-name. Teams must have
# explicit write access to the repository. In this example,
# the octocats team in the octo-org organization owns all .txt files.
*.txt @octo-org/octocats

# In this example, @doctocat owns any files in the build/logs
# directory at the root of the repository and any of its
# subdirectories.
/build/logs/ @doctocat

# The 'docs/*' pattern will match files like
# 'docs/getting-started.md' but not further nested files like
# 'docs/build-app/troubleshooting.md'.
docs/*  docs@example.com

# In this example, @octocat owns any file in an apps directory
# anywhere in your repository.
apps/ @octocat

# In this example, @doctocat owns any file in the '/docs'
# directory in the root of your repository and any of its
# subdirectories.
/docs/ @doctocat

# In this example, any change inside the '/scripts' directory
# will require approval from @doctocat or @octocat.
/scripts/ @doctocat @octocat

# In this example, @octocat owns any file in a '/logs' directory such as
# '/build/logs', '/scripts/logs', and '/deeply/nested/logs'. Any changes
# in a '/logs' directory will require approval from @octocat.
**/logs @octocat

# In this example, @octocat owns any file in the '/apps'
# directory in the root of your repository except for the '/apps/github'
# subdirectory, as its owners are left empty. Without an owner, changes
# to 'apps/github' can be made with the approval of any user who has
# write access to the repository.
/apps/ @octocat
/apps/github

# In this example, @octocat owns any file in the '/apps'
# directory in the root of your repository except for the '/apps/github'
# subdirectory, as this subdirectory has its own owner @doctocat
/apps/ @octocat
/apps/github @doctocat
`

func TestCodeownersGitHubExample(t *testing.T) {
	rules, problems, err := ParseCodeowners([]byte(githubExample))
	if err != nil || len(problems) != 0 {
		t.Fatalf("parse: %v %v", err, problems)
	}
	if len(rules) != 14 {
		t.Errorf("%d rules, want 14", len(rules))
	}
	for _, tc := range []struct{ path, owners string }{
		{"README.md", "@global-owner1 @global-owner2"},
		{"src/app.js", "@js-owner"},
		{"main.go", "docs@example.com"},
		{"notes/a.txt", "@octo-org/octocats"},
		{"build/logs/today.log", "@octocat"}, // /build/logs/, then **/logs later
		{"build/logs/old/x.log", "@octocat"},
		{"src/build/logs/x.log", "@octocat"},               // **/logs at any depth
		{"docs/getting-started.md", "@doctocat"},           // docs/*, then /docs/ later
		{"docs/build-app/troubleshooting.md", "@doctocat"}, // /docs/ only
		{"guides/docs/intro.md", "@global-owner1 @global-owner2"},
		{"scripts/deploy.sh", "@doctocat @octocat"},
		{"web/apps/index.html", "@octocat"}, // apps/ at any depth
		{"apps/web/main.css", "@octocat"},
		{"apps/github/hook.rb", "@doctocat"}, // the last /apps/github wins
		{"/README.md", "@global-owner1 @global-owner2"},
	} {
		r, ok := MatchCodeowners(rules, tc.path)
		if got := strings.Join(r.Owners, " "); !ok || got != tc.owners {
			t.Errorf("%s: owners %q (rule %q), want %q", tc.path, got, r.Pattern, tc.owners)
		}
	}
	if got := CatchAllOwner(rules); got != "@global-owner1" {
		t.Errorf("CatchAllOwner = %q", got)
	}
}

func TestCodeownersPatterns(t *testing.T) {
	for _, tc := range []struct {
		pattern string
		match   []string
		miss    []string
	}{
		{"docs/*", []string{"docs/a.md"}, []string{"docs/a/b.md", "x/docs/a.md"}},
		{"docs/*.md", []string{"docs/a.md"}, []string{"docs/a.txt", "src/docs/a.md"}},
		{"/apps/github", []string{"apps/github", "apps/github/x/y"}, []string{"apps/githubber", "x/apps/github"}},
		{"Makefile", []string{"Makefile", "a/b/Makefile"}, []string{"Makefile.am"}},
		{"a/**/b", []string{"a/b", "a/x/b", "a/x/y/b/c"}, []string{"x/a/b"}},
		{"apps/**", []string{"apps/x", "apps/x/y"}, []string{"other/apps/x"}},
		{"?.go", []string{"a.go", "x/b.go"}, []string{"ab.go"}},
		{"file.go+", []string{"file.go+"}, []string{"filexgo"}},
	} {
		rules := []CodeownersRule{{Pattern: tc.pattern, Owners: []string{"@o"}}}
		for _, p := range tc.match {
			if _, ok := MatchCodeowners(rules, p); !ok {
				t.Errorf("%s doesn't match %s", tc.pattern, p)
			}
		}
		for _, p := range tc.miss {
			if _, ok := MatchCodeowners(rules, p); ok {
				t.Errorf("%s matches %s", tc.pattern, p)
			}
		}
	}
}

func TestParseCodeowners(t *testing.T) {
	rules, problems, err := ParseCodeowners([]byte("\\#notes @a # comment\n!negated @b\n[ab].txt @c\n  \n/empty\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(rules) != 2 || rules[0].Pattern != "#notes" || !slices.Equal(rules[0].Owners, []string{"@a"}) ||
		rules[1].Pattern != "/empty" || rules[1].Owners == nil || len(rules[1].Owners) != 0 {
		t.Errorf("rules = %+v", rules)
	}
	if len(problems) != 2 || !strings.Contains(problems[0], "line 2") || !strings.Contains(problems[1], "line 3") {
		t.Errorf("problems = %v", problems)
	}
	// A line past a claim's bounds costs only itself, and the rest still
	// make a claim. Too many owners leaves the pattern unowned rather than
	// falling back to an earlier rule; an oversized pattern is left out.
	big := "* @first\n* " + strings.Repeat("@o ", maxClaimTopics+1) + "\n/docs/ " + strings.Repeat("x", maxClaimString+1) +
		"\n/" + strings.Repeat("p", maxClaimString+1) + " @p\n*.go @g\n"
	rules, problems, err = ParseCodeowners([]byte(big))
	if err != nil || len(problems) != 3 {
		t.Errorf("oversized lines: problems %v, %v", problems, err)
	}
	if got := fmt.Sprint(rules); got != "[{* [@first]} {* []} {/docs/ []} {*.go [@g]}]" {
		t.Errorf("oversized lines: rules %s", got)
	}
	if owner := CatchAllOwner(rules); owner != "" {
		t.Errorf("catch-all owner %q; the unowned \"*\" line comes last", owner)
	}
	if _, err := NewClaim(FromGitHubCodeowners, AttrOwnersByPath, rules); err != nil {
		t.Errorf("the remaining rules make no claim: %v", err)
	}
	if _, _, err := ParseCodeowners([]byte(strings.Repeat("* @a\n", MaxCodeownersRules+1))); err == nil {
		t.Error("too many rules accepted")
	}
	if _, _, err := ParseCodeowners(make([]byte, MaxCodeownersBytes+1)); err == nil {
		t.Error("an oversized file accepted")
	}
	// The last catch-all wins; one naming no one leaves no owner.
	if got := CatchAllOwner([]CodeownersRule{{Pattern: "*", Owners: []string{"a"}}, {Pattern: "*.go", Owners: []string{"b"}}}); got != "a" {
		t.Errorf("CatchAllOwner = %q", got)
	}
	if got := CatchAllOwner([]CodeownersRule{{Pattern: "*", Owners: []string{"a"}}, {Pattern: "**/*", Owners: []string{"c"}}}); got != "c" {
		t.Errorf("CatchAllOwner with **/* = %q", got)
	}
	if _, err := NewClaim(FromGitHubCodeowners, AttrOwnersByPath, []CodeownersRule{{Pattern: "*", Owners: []string{strings.Repeat("o", maxClaimString+1)}}}); err == nil {
		t.Error("an oversized owner accepted")
	}
	if _, err := NewClaim(FromGitHubCodeowners, AttrOwnersByPath, []CodeownersRule{{Pattern: "*", Owners: []string{" "}}}); err == nil {
		t.Error("a blank owner accepted")
	}
	if got := CatchAllOwner([]CodeownersRule{{Pattern: "*", Owners: []string{"a"}}, {Pattern: "*", Owners: []string{}}}); got != "" {
		t.Errorf("CatchAllOwner with an emptied catch-all = %q", got)
	}
}

func TestOwnersOf(t *testing.T) {
	rules := []CodeownersRule{{Pattern: "*", Owners: []string{"platform"}}, {Pattern: "/billing/", Owners: []string{"payments", "@alice"}}, {Pattern: "/vendor/", Owners: []string{}}}
	c, err := NewClaim(FromGitHubCodeowners, AttrOwnersByPath, rules)
	if err != nil {
		t.Fatal(err)
	}
	owner, _ := NewClaim(FromFeanor, AttrOwner, "payments")
	claims := []Claim{owner, c}
	for _, tc := range []struct{ path, want string }{
		{"billing/api.go", "/billing/ payments,@alice"},
		{"README.md", "* platform"},
		{"vendor/x/y.go", "/vendor/ "},
	} {
		o, ok := OwnersOf(claims, tc.path)
		if got := o.Rule.Pattern + " " + strings.Join(o.Rule.Owners, ","); !ok || !o.Matched || o.Source != FromGitHubCodeowners || got != tc.want {
			t.Errorf("%s: %+v %v, want %s", tc.path, o, ok, tc.want)
		}
	}
	if o, ok := OwnersOf([]Claim{owner}, "x"); ok {
		t.Errorf("no rules recorded: %+v", o)
	}
	only, _ := NewClaim(FromGitHubCodeowners, AttrOwnersByPath, []CodeownersRule{{Pattern: "/docs/", Owners: []string{"writers"}}})
	if o, ok := OwnersOf([]Claim{only}, "main.go"); !ok || o.Matched {
		t.Errorf("no rule matching: %+v %v", o, ok)
	}
}

// Runs of "*" are bounded, since matching costs about their number times the
// path's length for every rule; redundant ones collapse first, so a pattern
// that only repeats "**/" costs what one does.
func TestCodeownersStarRunBounds(t *testing.T) {
	for _, tc := range []struct {
		pattern string
		match   []string
		miss    []string
	}{
		{strings.Repeat("**/", 1300) + "logs", []string{"logs", "a/b/logs/x"}, []string{"blogs"}},
		{"docs/" + strings.Repeat("*", 50), []string{"docs/a", "docs/a/b"}, []string{"src/docs/a"}},
		{"/**/**/*.go", []string{"main.go", "a/b/c.go"}, []string{"main.rs"}},
	} {
		if w := collapsedStarRuns(tc.pattern); w > 2 {
			t.Errorf("%.30s: %d runs of \"*\" after collapsing", tc.pattern, w)
		}
		rules := []CodeownersRule{{Pattern: tc.pattern, Owners: []string{"@o"}}}
		for _, p := range tc.match {
			if _, ok := MatchCodeowners(rules, p); !ok {
				t.Errorf("%.30s doesn't match %s", tc.pattern, p)
			}
		}
		for _, p := range tc.miss {
			if _, ok := MatchCodeowners(rules, p); ok {
				t.Errorf("%.30s matches %s", tc.pattern, p)
			}
		}
	}

	many := strings.Repeat("a*", MaxCodeownersStarRuns+1)
	rules, problems, err := ParseCodeowners([]byte("* @all\n" + strings.Repeat("a*", MaxCodeownersStarRuns) + " @ok\n" + many + " @x\n"))
	if err != nil || len(rules) != 2 || len(problems) != 1 || !strings.Contains(problems[0], "line 3") {
		t.Errorf("rules %+v, problems %v, %v", rules, problems, err)
	}
	// Stored before the bound: never matches, so the earlier rule decides.
	stored := []CodeownersRule{{Pattern: "*", Owners: []string{"@all"}}, {Pattern: many, Owners: []string{"@x"}}}
	if r, _ := MatchCodeowners(stored, "aaaaaaaaaaaaaaaaaaaaaaaa"); r.Pattern != "*" {
		t.Errorf("an over-bound stored rule matched: %+v", r)
	}
	if _, ok := MatchCodeowners(stored, strings.Repeat("a", MaxCodeownersPath+1)); ok {
		t.Error("a path over the bound matched")
	}
}

// Collapsing changes what a pattern costs, never what it matches.
func TestCollapseKeepsMeaning(t *testing.T) {
	patterns := []string{"***/foo", "***foo", "a/***", "a/***/b", "**/**/logs", "/**/**", "***/**", "a***b", "*****/x/", "**/**/**/*.go", "x/**/**", "a/**/***/b"}
	paths := []string{"foo", "a/foo", "a/b/foo", "xfoo", "a", "a/b", "a/x/b", "ab", "axxb", "a/b/c", "logs", "x/logs/y", "x", "x/y", "x/y/z.go", "m.go", "q/x/r", "foo/bar"}
	for _, p := range patterns {
		before, err := globPattern(p)
		if err != nil {
			t.Fatal(err)
		}
		after, err := globPattern(collapse(p))
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range paths {
			if b, a := before.MatchString(path), after.MatchString(path); b != a {
				t.Errorf("%s (collapsed %s) on %s: %v before, %v after", p, collapse(p), path, b, a)
			}
		}
	}
}

// A catch-all spelled with redundant wildcards is still the project's owner.
func TestCatchAllOwnerCollapsed(t *testing.T) {
	for _, p := range []string{"/**/**", "**/**", "***", "*****"} {
		if got := CatchAllOwner([]CodeownersRule{{Pattern: p, Owners: []string{"@platform"}}}); got != "@platform" {
			t.Errorf("%s: owner %q", p, got)
		}
	}
	if got := CatchAllOwner([]CodeownersRule{{Pattern: "**/x", Owners: []string{"@x"}}}); got != "" {
		t.Errorf("a pattern that isn't a catch-all: %q", got)
	}
}

// Only runs of stars count toward the bound: "?" costs what a letter does,
// and "***/" is one run.
func TestCodeownersStarRunCount(t *testing.T) {
	for _, tc := range []struct {
		pattern string
		want    int
	}{
		{"/migrations/" + strings.Repeat("?", 20) + "_*.sql", 1},
		{strings.Repeat("***/a", 9), 9},
		{"a*b**c***d", 3},
	} {
		if got := collapsedStarRuns(tc.pattern); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.pattern, got, tc.want)
		}
	}
	rules, problems, err := ParseCodeowners([]byte("/migrations/" + strings.Repeat("?", 20) + "_*.sql @db\n"))
	if err != nil || len(rules) != 1 || len(problems) != 0 {
		t.Errorf("a fixed-width pattern: %+v %v %v", rules, problems, err)
	}
}
