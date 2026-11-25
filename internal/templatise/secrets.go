package templatise

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// A secret in a source would be copied into every project made from its
// template, so init refuses one unless the author lets that file through.
// Two kinds of check find them: gitleaks' default rules on file contents,
// and file names that usually hold credentials.

// gitleaksJSON is gitleaks' default rule set (MIT, gitleaks.LICENSE),
// converted from its TOML by scripts/gitleaks-rules.py (`make
// secret-rules`) so the binary needs no TOML parser.
//
//go:embed gitleaks.json
var gitleaksJSON []byte

// Secret is a likely credential in a source file. It never holds the
// credential itself, so reports and errors can't leak it further.
type Secret struct {
	Path string `json:"path"`
	// Rule is the gitleaks rule ID, or a file-name rule.
	Rule        string `json:"rule"`
	Description string `json:"description"`
	// Line is where in the file (1-based), or 0 for the whole file.
	Line int `json:"line"`
}

type ruleSet struct {
	Allowlist allowlist `json:"allowlist"`
	Rules     []rule    `json:"rules"`
}

type rule struct {
	ID          string      `json:"id"`
	Description string      `json:"description"`
	Regex       string      `json:"regex"`
	Path        string      `json:"path"`
	Entropy     float64     `json:"entropy"`
	Keywords    []string    `json:"keywords"` // lowercase
	SecretGroup int         `json:"secretGroup"`
	Allowlists  []allowlist `json:"allowlists"`

	regex, path *regexp.Regexp
}

type allowlist struct {
	Condition   string   `json:"condition"`   // OR or AND
	RegexTarget string   `json:"regexTarget"` // secret, match or line
	Paths       []string `json:"paths"`
	Regexes     []string `json:"regexes"`
	Stopwords   []string `json:"stopwords"` // lowercase

	paths, regexes []*regexp.Regexp
}

// rules compiles the embedded rule set once. A rule that doesn't compile is
// a broken build, which TestSecretRulesCompile catches.
var rules = sync.OnceValues(func() (*ruleSet, error) {
	var rs ruleSet
	if err := json.Unmarshal(gitleaksJSON, &rs); err != nil {
		return nil, err
	}
	return &rs, rs.compile()
})

func (rs *ruleSet) compile() error {
	if err := rs.Allowlist.compile(); err != nil {
		return fmt.Errorf("global allowlist: %w", err)
	}
	for i := range rs.Rules {
		r := &rs.Rules[i]
		var err error
		if r.Regex != "" {
			if r.regex, err = regexp.Compile(r.Regex); err != nil {
				return fmt.Errorf("rule %s: %w", r.ID, err)
			}
		}
		if r.Path != "" {
			if r.path, err = regexp.Compile(r.Path); err != nil {
				return fmt.Errorf("rule %s path: %w", r.ID, err)
			}
		}
		for j := range r.Allowlists {
			if err := r.Allowlists[j].compile(); err != nil {
				return fmt.Errorf("rule %s allowlist: %w", r.ID, err)
			}
		}
	}
	return nil
}

func (a *allowlist) compile() error {
	compile := func(exprs []string) ([]*regexp.Regexp, error) {
		out := make([]*regexp.Regexp, 0, len(exprs))
		for _, e := range exprs {
			re, err := regexp.Compile(e)
			if err != nil {
				return nil, err
			}
			out = append(out, re)
		}
		return out, nil
	}
	var err error
	if a.paths, err = compile(a.Paths); err != nil {
		return err
	}
	a.regexes, err = compile(a.Regexes)
	return err
}

// allowSignature on a line lets a finding on it through, as in gitleaks.
const allowSignature = "gitleaks:allow"

// FindSecrets checks every file of src, by name and by content, and
// returns what it finds in path order.
func FindSecrets(src *Source) ([]Secret, error) {
	rs, err := rules()
	if err != nil {
		return nil, err
	}
	var found []Secret
	for _, p := range slices.Sorted(maps.Keys(src.Files)) {
		content := src.Files[p].Content
		if s, ok := secretName(p, content); ok {
			found = append(found, s)
		}
		found = append(found, rs.scan(p, content)...)
	}
	return found, nil
}

// scan applies the gitleaks rules to one file, the way gitleaks does: path
// allowlists first, then a keyword prefilter per rule, the secret (its
// group, or the first non-empty capture group), its entropy, and the
// allowlists for what remains.
func (rs *ruleSet) scan(p string, content []byte) []Secret {
	if rs.Allowlist.skipsFile(p) {
		return nil
	}
	text := string(content)
	// Only a NUL marks a binary here, not invalid UTF-8 as for rewriting:
	// a Latin-1 config with one accented comment still holds plain-text keys.
	textual := bytes.IndexByte(content, 0) < 0
	lower := strings.ToLower(text)
	var found []Secret
	for i := range rs.Rules {
		r := &rs.Rules[i]
		if slices.ContainsFunc(r.Allowlists, func(a allowlist) bool { return a.skipsFile(p) }) {
			continue
		}
		if r.path != nil && !r.path.MatchString(p) {
			continue
		}
		if r.regex == nil {
			if r.path != nil {
				found = append(found, Secret{Path: p, Rule: r.ID, Description: r.Description})
			}
			continue
		}
		if !textual || (len(r.Keywords) > 0 && !slices.ContainsFunc(r.Keywords, func(k string) bool { return strings.Contains(lower, k) })) {
			continue
		}
		lineNo, counted := 1, 0 // matches come in order, so lines are counted once
		for _, m := range r.regex.FindAllStringIndex(text, -1) {
			raw := text[m[0]:m[1]]
			// A match may start with the previous line's newline (a rule's
			// leading (?:^|\s)); the finding is on the line after it.
			start := m[0] + len(raw) - len(strings.TrimLeft(raw, "\n"))
			match := strings.Trim(raw, "\n")
			end := start + len(match)
			lineNo += strings.Count(text[counted:start], "\n")
			counted = start
			line := lineAround(text, start, end)
			if strings.Contains(line, allowSignature) {
				continue
			}
			secret := r.secret(match)
			if r.Entropy != 0 && entropy(secret) <= r.Entropy {
				continue
			}
			if rs.Allowlist.allows(p, secret, match, line) || slices.ContainsFunc(r.Allowlists, func(a allowlist) bool { return a.allows(p, secret, match, line) }) {
				continue
			}
			found = append(found, Secret{Path: p, Rule: r.ID, Description: r.Description, Line: lineNo})
		}
	}
	return onePerLine(found)
}

// genericRule matches what many specific rules match too.
const genericRule = "generic-api-key"

// onePerLine keeps one finding per line, the specific rule's over the
// generic one's: a GitHub token is also a generic key, and saying both is
// noise. Findings for the whole file (line 0) all stay.
func onePerLine(found []Secret) []Secret {
	var out []Secret
	at := map[int]int{} // line to index in out
	for _, s := range found {
		i, seen := at[s.Line]
		switch {
		case s.Line == 0 || !seen:
			at[s.Line] = len(out)
			out = append(out, s)
		case out[i].Rule == genericRule && s.Rule != genericRule:
			out[i] = s
		}
	}
	slices.SortStableFunc(out, func(a, b Secret) int { return a.Line - b.Line })
	return out
}

// secret is the part of a match a rule reports: its secret group, or the
// first non-empty capture group, or the whole match.
func (r *rule) secret(match string) string {
	groups := r.regex.FindStringSubmatch(match)
	if len(groups) < 2 {
		return match
	}
	if r.SecretGroup > 0 {
		if r.SecretGroup < len(groups) {
			return groups[r.SecretGroup]
		}
		return match
	}
	for _, g := range groups[1:] {
		if g != "" {
			return g
		}
	}
	return match
}

// lineAround is the text of the lines a match spans.
func lineAround(text string, start, end int) string {
	from := strings.LastIndexByte(text[:start], '\n') + 1
	to := len(text)
	if i := strings.IndexByte(text[end:], '\n'); i >= 0 {
		to = end + i
	}
	return text[from:to]
}

// entropy is the Shannon entropy of s in bits per character, as gitleaks
// computes it (counted by rune, divided by length in bytes).
func entropy(s string) float64 {
	if s == "" {
		return 0
	}
	counts := map[rune]int{}
	for _, c := range s {
		counts[c]++
	}
	var e float64
	for _, n := range counts {
		f := float64(n) / float64(len(s))
		e -= f * math.Log2(f)
	}
	return e
}

func (a *allowlist) pathAllowed(p string) bool {
	return slices.ContainsFunc(a.paths, func(re *regexp.Regexp) bool { return re.MatchString(p) })
}

// skipsFile reports whether a rule's allowlist excludes the whole file: by
// path alone (OR), or when paths are its only condition (AND).
func (a *allowlist) skipsFile(p string) bool {
	if a.Condition == "AND" && (len(a.regexes) > 0 || len(a.Stopwords) > 0) {
		return false // decided per finding
	}
	return len(a.paths) > 0 && a.pathAllowed(p)
}

// allows reports whether a finding is allowed: its regexes match the
// target (the secret, the match or the line) or a stopword is in the
// secret; with AND, every condition the allowlist has must hold.
func (a *allowlist) allows(p, secret, match, line string) bool {
	target := secret
	switch a.RegexTarget {
	case "match":
		target = match
	case "line":
		target = line
	}
	regexOK := target != "" && slices.ContainsFunc(a.regexes, func(re *regexp.Regexp) bool { return re.MatchString(target) })
	lower := strings.ToLower(secret)
	stopOK := secret != "" && slices.ContainsFunc(a.Stopwords, func(w string) bool { return strings.Contains(lower, w) })
	if a.Condition != "AND" {
		return regexOK || stopOK
	}
	var checks []bool
	if len(a.paths) > 0 {
		checks = append(checks, a.pathAllowed(p))
	}
	if len(a.regexes) > 0 {
		checks = append(checks, regexOK)
	}
	if len(a.Stopwords) > 0 {
		checks = append(checks, stopOK)
	}
	return len(checks) > 0 && !slices.Contains(checks, false)
}

// File names that usually hold credentials, whatever their content.
var (
	secretExts  = []string{".pem", ".key", ".p12", ".pfx", ".jks", ".keystore"}
	secretNames = []string{".netrc", "_netrc", ".git-credentials", ".pgpass", ".dockerconfigjson", "kubeconfig"}
	sshKeys     = regexp.MustCompile(`^id_(?:rsa|dsa|ecdsa|ed25519)$`)
	// dotenvSafe are .env files meant to be committed: examples without
	// values, by their last suffix (.env.example, .env.local.example).
	dotenvSafe = []string{"example", "sample", "template", "dist", "defaults"}
	// authLine is a credential in a package manager's config, unless its
	// value comes from the environment (${NPM_TOKEN}).
	// It stays on one line ([ \t], not \s) and looks past YAML quotes; a
	// .yarnrc (v1) separates a key from its value with a space, so a value
	// after a bare space can't start with = or : (that is "key = ${X}").
	// A value starting with # or ; is a comment, and ~ is YAML's empty
	// value: neither holds a secret.
	authLine     = regexp.MustCompile(`(?im)^[ \t]*[^#;\s=]*(?:_auth|_authtoken|authident|password|token)["']?(?:[ \t]*[=:][ \t]*["']?[^\s$"'#;~]|[ \t]+["']?[^\s$"'=:#;~])`)
	authLineCfgs = []string{".npmrc", ".pypirc", ".yarnrc.yml", ".yarnrc"}
)

// secretName reports a file whose name says it holds credentials.
func secretName(p string, content []byte) (Secret, bool) {
	base := strings.ToLower(path.Base(p))
	lowerPath := strings.ToLower(p)
	what := ""
	switch {
	case base == ".env" || strings.HasPrefix(base, ".env.") && !slices.Contains(dotenvSafe, base[strings.LastIndexByte(base, '.')+1:]):
		what = "an environment file, which usually holds secrets"
	case slices.Contains(secretExts, path.Ext(base)):
		what = "a key or keystore file"
	case sshKeys.MatchString(base):
		what = "an SSH private key"
	case slices.Contains(secretNames, base), inDotDir(lowerPath, ".kube/config"), inDotDir(lowerPath, ".docker/config.json"), inDotDir(lowerPath, ".aws/credentials"):
		what = "a credentials file"
	case strings.HasPrefix(base, "credentials") && path.Ext(base) == ".json":
		what = "a credentials file"
	case strings.HasPrefix(base, "terraform.tfstate"):
		what = "Terraform state, which holds resource secrets"
	case slices.Contains(authLineCfgs, base) && authLine.Match(content):
		what = "a package manager config with a credential in it"
	default:
		return Secret{}, false
	}
	return Secret{Path: p, Rule: "file-name", Description: what}, true
}

// inDotDir reports whether p is name (".aws/credentials") at the root or
// under any directory, but not under one merely ending in it (my.aws/).
func inDotDir(p, name string) bool {
	return p == name || strings.HasSuffix(p, "/"+name)
}

// SecretsError refuses a source with likely secrets in it.
type SecretsError struct{ Found []Secret }

// maxSecretsListed bounds the findings an error lists.
const maxSecretsListed = 20

func (e *SecretsError) Error() string {
	var b strings.Builder
	noun := "secrets"
	if len(e.Found) == 1 {
		noun = "secret"
	}
	fmt.Fprintf(&b, "%d likely %s in the source; every project made from the template would get a copy:", len(e.Found), noun)
	for i, s := range e.Found {
		if i == maxSecretsListed {
			fmt.Fprintf(&b, "\n  … and %d more", len(e.Found)-maxSecretsListed)
			break
		}
		where := s.Path
		if s.Line > 0 {
			where = fmt.Sprintf("%s:%d", s.Path, s.Line)
		}
		fmt.Fprintf(&b, "\n  %s  %s: %s", where, s.Rule, s.Description)
	}
	b.WriteString("\nTake them out of what init reads (in a git repository, only tracked files: untrack and ignore them), or pass --allow-file PATH for a file meant to be in every project, or a false positive; a \"gitleaks:allow\" comment lets one line through")
	return b.String()
}

// screenSecrets splits what FindSecrets found into the files the author let
// through and the rest, refusing an --allow-file that names no file.
func screenSecrets(src *Source, found []Secret, allowFiles []string) (allowed []Secret, err error) {
	// Source paths are clean and slash-separated; "./.env" names the same file.
	allowFiles = slices.Clone(allowFiles)
	for i, f := range allowFiles {
		allowFiles[i] = path.Clean(filepath.ToSlash(f))
		if _, ok := src.Files[allowFiles[i]]; !ok {
			return nil, fmt.Errorf("--allow-file %s: no such file in the source (paths are relative to it)", f)
		}
	}
	var blocked []Secret
	for _, s := range found {
		if slices.Contains(allowFiles, s.Path) {
			allowed = append(allowed, s)
		} else {
			blocked = append(blocked, s)
		}
	}
	if len(blocked) > 0 {
		return nil, &SecretsError{Found: blocked}
	}
	return allowed, nil
}
