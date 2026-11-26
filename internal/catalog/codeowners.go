package catalog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// A CODEOWNERS file maps paths to owners, by rules in file order; for a
// path, the last rule that matches wins, and a rule with no owners leaves
// the path unowned. The syntax is gitignore's, with GitHub's differences:
// no "!" negation or "[ ]" ranges, "\#" escapes a leading "#", and "dir/*"
// matches only the files directly in dir.
// https://docs.github.com/en/repositories/managing-your-repositorys-settings-and-features/customizing-your-repository/about-code-owners

// CodeownersRule is one rule: a pattern and its owners as written (@user,
// @org/team, an email), or as a connector normalised them.
type CodeownersRule struct {
	Pattern string   `json:"pattern"`
	Owners  []string `json:"owners"`
}

// Bounds on a CODEOWNERS file, which anyone with push access writes.
// GitHub itself reads at most 3 MB; 1,000 rules is far past any real file.
const (
	MaxCodeownersBytes = 1 << 20
	MaxCodeownersRules = 1000
	// Matching costs about a pattern's runs of "*" times the path's length,
	// for every rule ("?" costs what a letter does): 16 runs (after
	// collapsing "***" and "**/**") and a 1 KiB path keep the worst file
	// near 0.2s, where unbounded ones cost tens of seconds. Real patterns
	// have a handful; real paths are shorter.
	MaxCodeownersStarRuns = 16
	MaxCodeownersPath     = 1024
)

// ParseCodeowners reads a CODEOWNERS file. Lines GitHub would reject (a "!"
// negation, a "[" range) are left out and described in problems, as GitHub
// ignores them too. A line past a claim's bounds is described there too:
// an oversized pattern, or one with more than MaxCodeownersStarRuns runs
// of "*", is left out (its paths keep an earlier rule's owners; no real
// pattern is either), and too many or oversized owners leave the pattern
// with none. A file over the bounds is an error.
func ParseCodeowners(b []byte) (rules []CodeownersRule, problems []string, err error) {
	if len(b) > MaxCodeownersBytes {
		return nil, nil, fmt.Errorf("CODEOWNERS is %d bytes; the limit is %d", len(b), MaxCodeownersBytes)
	}
	for i, line := range bytes.Split(b, []byte("\n")) {
		fields := codeownersFields(strings.TrimSpace(string(line)))
		if len(fields) == 0 {
			continue
		}
		pattern := fields[0]
		if strings.HasPrefix(pattern, "!") || strings.Contains(pattern, "[") {
			problems = append(problems, fmt.Sprintf("line %d: %q isn't a pattern GitHub supports", i+1, pattern))
			continue
		}
		// The bounds a claim of these rules has (NewClaim), applied per rule,
		// so one outlandish line costs only itself.
		if len(pattern) > maxClaimString {
			problems = append(problems, fmt.Sprintf("line %d: the pattern is over %d bytes", i+1, maxClaimString))
			continue
		}
		if collapsedStarRuns(pattern) > MaxCodeownersStarRuns {
			// Left out, as an oversized pattern is: matching it is what
			// costs, so it can't be kept as an unowned rule either.
			problems = append(problems, fmt.Sprintf("line %d: the pattern has more than %d runs of \"*\"; its paths keep an earlier rule's owners", i+1, MaxCodeownersStarRuns))
			continue
		}
		owners := append([]string{}, fields[1:]...)
		if len(owners) > maxClaimTopics || slices.ContainsFunc(owners, func(f string) bool { return len(f) > maxClaimString }) {
			// Kept with no owners rather than left out: GitHub uses this
			// line, so dropping it would hand its paths to an earlier rule's
			// owners.
			problems = append(problems, fmt.Sprintf("line %d: more than %d owners, or one over %d bytes; its paths are read as unowned", i+1, maxClaimTopics, maxClaimString))
			owners = []string{}
		}
		if len(rules) == MaxCodeownersRules {
			return nil, nil, fmt.Errorf("CODEOWNERS has more than %d rules", MaxCodeownersRules)
		}
		rules = append(rules, CodeownersRule{Pattern: pattern, Owners: owners})
	}
	return rules, problems, nil
}

// codeownersFields splits a line into its pattern and owners, dropping a
// comment: a field starting with "#", unless the "#" is escaped.
func codeownersFields(line string) []string {
	var out []string
	for f := range strings.FieldsSeq(line) {
		if strings.HasPrefix(f, "#") {
			break
		}
		out = append(out, strings.ReplaceAll(f, `\#`, "#"))
	}
	return out
}

// MatchCodeowners is the rule that decides path's owners: the last one
// whose pattern matches. ok is false when none does, or path is over
// MaxCodeownersPath. A rule past MaxCodeownersStarRuns (stored before it) or
// that doesn't compile never matches, as ParseCodeowners would have left it
// out.
func MatchCodeowners(rules []CodeownersRule, path string) (rule CodeownersRule, ok bool) {
	path = strings.TrimPrefix(path, "/")
	if len(path) > MaxCodeownersPath {
		return CodeownersRule{}, false
	}
	for _, r := range slices.Backward(rules) {
		p := collapse(r.Pattern)
		if starRuns(p) > MaxCodeownersStarRuns {
			continue
		}
		if re, err := globPattern(p); err == nil && re.MatchString(path) {
			return r, true
		}
	}
	return CodeownersRule{}, false
}

// collapse rewrites p's redundant wildcards without changing what it
// matches: a run of stars not before "/" matches what "**" does (any
// text), one before "/" what "***/" does (any text, then a slash), and
// "**/**" not after another star matches what "**" does.
func collapse(p string) string {
	for {
		q := starRunRe.ReplaceAllStringFunc(p, func(run string) string {
			if strings.HasSuffix(run, "/") {
				return "***/"
			}
			return "**"
		})
		q = doubleStarsRe.ReplaceAllString(q, "${1}**")
		if q == p {
			return p
		}
		p = q
	}
}

var (
	starRunRe     = regexp.MustCompile(`\*{3,}/?`)
	doubleStarsRe = regexp.MustCompile(`(^|[^*])\*\*/\*\*`)
	starsRe       = regexp.MustCompile(`\*+`)
)

// collapsedStarRuns counts p's runs of "*" once collapsed, which are
// what matching costs ("?" costs what a letter does).
func collapsedStarRuns(p string) int { return starRuns(collapse(p)) }

func starRuns(p string) int { return len(starsRe.FindAllStringIndex(p, -1)) }

// catchAll are the patterns that match every path.
var catchAll = map[string]bool{"*": true, "**": true, "/**": true, "**/*": true, "/**/*": true}

// CatchAllOwner is the project's owner by CODEOWNERS: the first owner of
// the last rule matching every path, or "" when there is none or it names
// no one. A pattern counts once collapsed, so "/**/**" is one.
func CatchAllOwner(rules []CodeownersRule) string {
	for _, r := range slices.Backward(rules) {
		if catchAll[collapse(r.Pattern)] {
			if len(r.Owners) == 0 {
				return ""
			}
			return r.Owners[0]
		}
	}
	return ""
}

// globPattern compiles a pattern to a regular expression over a
// repository-relative path; callers collapse it first, which keeps what it
// matches and shrinks what matching costs. A pattern with a slash other
// than a trailing one is anchored at the root; one without matches at any
// depth. Matching a directory matches everything under it, except for
// "dir/*", which GitHub limits to dir's own files.
func globPattern(p string) (*regexp.Regexp, error) {
	dirOnly := strings.HasSuffix(p, "/")
	p = strings.TrimSuffix(p, "/")
	anchored := strings.Contains(p, "/")
	p = strings.TrimPrefix(p, "/")
	var re strings.Builder
	re.WriteString("^")
	if !anchored {
		re.WriteString("(?:.*/)?")
	}
	for i := 0; i < len(p); i++ {
		switch {
		case strings.HasPrefix(p[i:], "**/"):
			re.WriteString("(?:.*/)?")
			i += 2
		case strings.HasPrefix(p[i:], "**"):
			re.WriteString(".*")
			i++
		case p[i] == '*':
			re.WriteString("[^/]*")
		case p[i] == '?':
			re.WriteString("[^/]")
		default:
			re.WriteString(regexp.QuoteMeta(p[i : i+1]))
		}
	}
	switch {
	case dirOnly:
		re.WriteString("/.*")
	case strings.HasSuffix(p, "/*") && !strings.HasSuffix(p, "/**"):
		// dir/*: only the files directly in dir.
	default:
		re.WriteString("(?:/.*)?")
	}
	re.WriteString("$")
	return regexp.Compile(re.String())
}

// PathOwnership is who owns one path of a project, by its rules: the rule
// that decides it (Matched false when none does, leaving the path unowned)
// and the source of the rules.
type PathOwnership struct {
	Source  string
	Rule    CodeownersRule
	Matched bool
}

// OwnersOf is path's owners by the project's chosen owners_by_path claim.
// A path over MaxCodeownersPath matches no rule, so callers bound it first.
// ok is false when no source has recorded the project's rules, or this
// release can't read them.
func OwnersOf(claims []Claim, path string) (o PathOwnership, ok bool) {
	c, ok := Resolve(claims).Chosen[AttrOwnersByPath]
	if !ok {
		return PathOwnership{}, false
	}
	var rules []CodeownersRule
	if err := json.Unmarshal(c.Value, &rules); err != nil {
		return PathOwnership{}, false
	}
	rule, matched := MatchCodeowners(rules, path)
	return PathOwnership{Source: c.Source, Rule: rule, Matched: matched}, true
}
