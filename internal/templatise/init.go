package templatise

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing/fstest"
	"unicode/utf8"

	"github.com/blakepettersson/feanor/internal/templates"
)

// Replacement turns every literal occurrence of Value into the input
// Input, written in Form (plain unless it is one of the value's other
// spellings).
type Replacement struct {
	Value string
	Input string
	Type  templates.InputType
	Form  Form
}

// ParseReplace reads VALUE=INPUT[:type]. It splits at the last "=", so a
// value may contain "=" and ":" (URLs, host:port); the type is string
// (the default) or int, since a bool has no value to replace (it takes
// --input).
func ParseReplace(s string) (Replacement, error) {
	i := strings.LastIndexByte(s, '=')
	if i <= 0 || i == len(s)-1 {
		return Replacement{}, fmt.Errorf("--replace %q: want VALUE=INPUT or VALUE=INPUT:int", s)
	}
	r := Replacement{Value: s[:i], Input: s[i+1:], Type: templates.TypeString}
	if in, typ, ok := strings.Cut(r.Input, ":"); ok {
		r.Input = in
		switch templates.InputType(typ) {
		case templates.TypeString, templates.TypeInt:
			r.Type = templates.InputType(typ)
		default:
			return Replacement{}, fmt.Errorf("--replace %q: the type is string or int, not %q; a bool input takes --input NAME:bool=VALUE", s, typ)
		}
	}
	if !templates.IsInputName(r.Input) {
		return Replacement{}, fmt.Errorf("--replace %q: input names are lowercase letters, digits and _, starting with a letter", s)
	}
	if err := canonical(r); err != nil {
		return Replacement{}, fmt.Errorf("--replace %q: %w", s, err)
	}
	return r, nil
}

// canonical refuses a value the template wouldn't write back as it is.
func canonical(r Replacement) error {
	switch r.Type {
	case templates.TypeInt:
		// A template writes an int in canonical form, so "08081" or "+1"
		// would not round-trip.
		if n, err := strconv.Atoi(r.Value); err != nil || strconv.Itoa(n) != r.Value {
			return fmt.Errorf("%q is not an int as a template writes one (no sign or leading zeros); make it a string input", r.Value)
		}
	case templates.TypeBool:
		if r.Value != "true" && r.Value != "false" {
			return fmt.Errorf("%q is not a bool: true or false", r.Value)
		}
	}
	return nil
}

// ParseInput reads NAME[:type]=VALUE: an input the source has no value
// for to replace (an owner only the catalog uses, a feature flag), with
// the value the checks render it with. It splits at the first "=", since
// input names have none; the type is string, int or bool.
func ParseInput(s string) (Replacement, error) {
	name, value, ok := strings.Cut(s, "=")
	if !ok || name == "" || value == "" {
		return Replacement{}, fmt.Errorf("--input %q: want NAME=VALUE, or NAME:int=VALUE or NAME:bool=VALUE", s)
	}
	r := Replacement{Value: value, Input: name, Type: templates.TypeString}
	if in, typ, ok := strings.Cut(name, ":"); ok {
		r.Input = in
		switch templates.InputType(typ) {
		case templates.TypeString, templates.TypeInt, templates.TypeBool:
			r.Type = templates.InputType(typ)
		default:
			return Replacement{}, fmt.Errorf("--input %q: the type is string, int or bool, not %q", s, typ)
		}
	}
	if !templates.IsInputName(r.Input) {
		return Replacement{}, fmt.Errorf("--input %q: input names are lowercase letters, digits and _, starting with a letter", s)
	}
	if r.Input == "name" {
		return Replacement{}, fmt.Errorf("--input %q: %s", s, nameFromReplace)
	}
	if err := canonical(r); err != nil {
		return Replacement{}, fmt.Errorf("--input %q: %w", s, err)
	}
	return r, nil
}

// ParseSpelling reads VALUE=INPUT:FORM: another spelling of an input that a
// --replace declares, written by a form (see Forms). It splits at the last
// "=", like --replace.
func ParseSpelling(s string) (Replacement, error) {
	i := strings.LastIndexByte(s, '=')
	in, form, ok := strings.Cut(s[i+1:], ":")
	if i <= 0 || !ok || in == "" {
		return Replacement{}, fmt.Errorf("--spelling %q: want VALUE=INPUT:FORM, e.g. BillingAPI=name:go-initialisms", s)
	}
	f, err := ParseForm(form)
	if err != nil {
		return Replacement{}, fmt.Errorf("--spelling %q: %w", s, err)
	}
	return Replacement{Value: s[:i], Input: in, Type: templates.TypeString, Form: f}, nil
}

// InitOptions are what the author says about the template to make.
type InitOptions struct {
	Name, Title, Description string
	// Replacements declare the inputs, one value each.
	Replacements []Replacement
	// Spellings are more spellings of those inputs (--spelling).
	Spellings []Replacement
	// Inputs declare inputs that replace nothing (--input): Value is what
	// the checks render them with.
	Inputs []Replacement
	// Literals are texts copied as they are (--literal): a value inside one
	// is neither replaced nor, in the leak check, a leak.
	Literals []string
	// AllowFiles are source paths let through despite likely secrets.
	AllowFiles []string
}

// OutFile is one file of a planned template, at its path in the template
// directory (feanor.yaml, or under files/).
type OutFile struct {
	Path       string
	Content    []byte
	Executable bool
}

// LiteralTexts are the plan's --literal texts, as Options.Literals wants.
func (p InitPlan) LiteralTexts() []string {
	var lits []string
	for _, l := range p.Literals {
		lits = append(lits, l.Text)
	}
	return lits
}

// LiteralUse is a --literal and the times init kept it.
type LiteralUse struct {
	Text  string `json:"text"`
	Count int    `json:"count"`
}

// maxLiteral bounds a --literal: it names a spot in the source, such as a
// CRD group or a URL, not a block of it.
const maxLiteral = 1024

// CheckLiterals refuses a --literal that is empty, too long, or spans
// lines: literals are matched within a line, as leaks are.
func CheckLiterals(lits []string) error {
	for _, l := range lits {
		switch {
		case l == "":
			return errors.New("--literal: the text is empty")
		case len(l) > maxLiteral:
			return fmt.Errorf("--literal %.40q…: at most %d bytes", l, maxLiteral)
		case strings.ContainsAny(l, "\r\n"):
			return fmt.Errorf("--literal %q: one line of text, as it is in a file or path", l)
		}
	}
	return nil
}

// Rename is a source path a replacement changed: To is its path under
// files/ in the template, before any .tmpl suffix.
type Rename struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// Hit counts the occurrences of one spelling of a value in one source file.
type Hit struct {
	Path  string `json:"path"`
	Value string `json:"value"`
	Input string `json:"input"`
	Form  Form   `json:"form"`
	Count int    `json:"count"`
}

// InitPlan is a template made from a source, not yet written.
type InitPlan struct {
	Files []OutFile
	// Rewritten are the source files that became .tmpl files; the others
	// are copied as they are.
	Rewritten []string
	// Hits are the replacements made, per file and value.
	Hits []Hit
	// Lockfiles hold a replaced value but were copied as they are; they
	// need regenerating in a project made from the template.
	Lockfiles []string
	Warnings  []string
	// PathsOnly are the replacements made in paths but no file's contents,
	// which Hits, being per file, don't show.
	PathsOnly []Replacement
	// Renamed are the source paths a replacement changed, which Hits,
	// counting contents, don't show.
	Renamed []Rename
	// AllowedSecrets are likely secrets in files the author let through
	// with AllowFiles; they are in the template.
	AllowedSecrets []Secret
	// Given are the source's values by input, as --set would give them.
	Given map[string]any
	// Literals are the --literal texts, with the times each was kept as it
	// is in SRC's paths and files (lockfiles' contents aside: they are never
	// rewritten or leak-checked).
	Literals []LiteralUse
	// Fixed are the inputs declared with --input, which the leak check
	// doesn't look for (Options.Fixed).
	Fixed []string
}

// Standard patterns from the bundled templates, used only when the source's
// own value fits them: the loader refuses an example its pattern rejects.
var (
	namePattern  = `^[a-z][a-z0-9-]{1,38}[a-z0-9]$`
	ownerPattern = `^[a-z0-9][a-z0-9-]*$`
)

// lockfiles are copied as they are, never rewritten: a value replaced
// inside one of their hashes would corrupt it. The leak check passes over
// them for the same reason.
var lockfiles = []string{
	"go.sum", "go.work.sum", "package-lock.json", "yarn.lock", "pnpm-lock.yaml", "Cargo.lock",
	"poetry.lock", "uv.lock", "Pipfile.lock", "Gemfile.lock", "composer.lock", "flake.lock", ".terraform.lock.hcl",
}

func isLockfile(p string) bool { return slices.Contains(lockfiles, path.Base(p)) }

// Thresholds for values that are likely to match more than intended.
const (
	shortValue    = 4
	frequentValue = 50
)

// PlanInit makes a template from src: every value in opts.Replacements
// becomes its input, in file contents and paths, and feanor.yaml declares
// the inputs. It is pure; the shell writes the plan and checks it.
func PlanInit(src *Source, opts InitOptions) (InitPlan, error) {
	rs, err := checkReplacements(opts.Replacements, opts.Spellings)
	if err != nil {
		return InitPlan{}, err
	}
	if err := addInputs(rs.given, opts.Inputs, rs.reps); err != nil {
		return InitPlan{}, err
	}
	var fixed []string
	for _, in := range opts.Inputs {
		fixed = append(fixed, in.Input)
	}
	reps, given := rs.reps, rs.given
	if err := CheckLiterals(opts.Literals); err != nil {
		return InitPlan{}, err
	}
	lits := sortLiterals(opts.Literals)
	kept := map[string]int{}        // literal to times kept, in paths and contents
	keptInPath := map[string]bool{} // path prefixes ending in a kept literal
	warnings := rs.warnings
	inputOf := map[string]string{} // spelling to input
	for _, r := range reps {
		inputOf[r.Value] = r.Input
	}
	found, err := FindSecrets(src)
	if err != nil {
		return InitPlan{}, err
	}
	allowed, err := screenSecrets(src, found, opts.AllowFiles)
	if err != nil {
		return InitPlan{}, err
	}
	p := InitPlan{Given: given, AllowedSecrets: allowed, Fixed: fixed}
	// Counts are by input, over all its spellings, and by spelling.
	total, bySpelling := map[string]int{}, map[string]int{}
	inPath, spellingInPath := map[string]bool{}, map[string]bool{}
	// The leak check doesn't vary an --input, so note where its value is
	// left in the template after all: a use the template should print.
	// Short values and ints would match too much to mean anything, and the
	// rewritten files are what count, since a --replace sharing the value
	// has already templated those uses.
	var unvaried []Replacement
	variants := map[string][]string{} // --input name to its spellings
	for _, in := range opts.Inputs {
		if in.Type == templates.TypeString && len(in.Value) >= shortValue {
			unvaried = append(unvaried, in)
			variants[in.Input] = Variants(in.Value)
		}
	}
	left := map[string][]string{} // --input name to SRC paths
	// content is what the template holds; a value inside a --literal stays
	// on purpose, so literals are blanked where rewrite kept them, before
	// any "{{" in them is escaped.
	noteLeft := func(srcPath string, content []byte) {
		maskedPath, maskedContent := []byte(rewriteMasked(srcPath, reps, lits)), content
		for _, in := range unvaried {
			if slices.ContainsFunc(variants[in.Input], func(v string) bool {
				return bytes.Contains(maskedPath, []byte(v)) || bytes.Contains(maskedContent, []byte(v))
			}) {
				left[in.Input] = append(left[in.Input], srcPath)
			}
		}
	}
	for _, srcPath := range slices.Sorted(maps.Keys(src.Files)) {
		f := src.Files[srcPath]
		outPath := templatePath(srcPath, reps, lits)
		// A value replaced only in paths was still used, so it is no reason
		// to warn. Path matches stay out of total: a directory's name would
		// count once per file under it, and Hits (the report) are content.
		pathCounts := count([]byte(srcPath), reps, lits)
		pathHits := pathCounts.values
		// A literal in a directory's name counts once, not once per file
		// under it: an occurrence is known by the path up to its end.
		for _, sp := range pathCounts.literalSpans {
			if at := srcPath[:sp.end]; !keptInPath[at] {
				keptInPath[at] = true
				kept[srcPath[sp.start:sp.end]]++
			}
		}
		for v := range pathHits {
			inPath[inputOf[v]], spellingInPath[v] = true, true
		}
		// Only a replacement makes a rename; escaping a "{{" alone doesn't.
		if len(pathHits) > 0 {
			p.Renamed = append(p.Renamed, Rename{From: srcPath, To: strings.TrimPrefix(outPath, templates.FilesDir+"/")})
		}
		switch {
		case isLockfile(srcPath):
			if hits := count(f.Content, reps, lits).values; len(hits) > 0 {
				p.Lockfiles = append(p.Lockfiles, srcPath)
			}
			p.Files = append(p.Files, OutFile{Path: verbatimPath(outPath), Content: f.Content, Executable: f.Executable})
			continue
		case binary(f.Content):
			// Copied as it is, so the leak check still finds values here,
			// except inside a literal.
			for l, n := range count(f.Content, nil, lits).literals {
				kept[l] += n
			}
			noteLeft(srcPath, mask(f.Content, lits))
			p.Files = append(p.Files, OutFile{Path: verbatimPath(outPath), Content: f.Content, Executable: f.Executable})
			continue
		}
		contentCounts := count(f.Content, reps, lits)
		hits := contentCounts.values
		for l, n := range contentCounts.literals {
			kept[l] += n
		}
		// A file is rendered only if its name ends in .tmpl, so one that
		// already does must be rendered too, or the loader would strip it.
		if len(hits) == 0 && !strings.HasSuffix(srcPath, templates.TemplateSuffix) {
			noteLeft(srcPath, mask(f.Content, lits))
			p.Files = append(p.Files, OutFile{Path: outPath, Content: f.Content, Executable: f.Executable})
			continue
		}
		rewritten := []byte(rewrite(string(f.Content), reps, lits))
		noteLeft(srcPath, []byte(rewriteMasked(string(f.Content), reps, lits)))
		p.Files = append(p.Files, OutFile{Path: outPath + templates.TemplateSuffix, Content: rewritten, Executable: f.Executable})
		p.Rewritten = append(p.Rewritten, srcPath)
		for _, r := range reps {
			if n := hits[r.Value]; n > 0 {
				p.Hits = append(p.Hits, Hit{Path: srcPath, Value: r.Value, Input: r.Input, Form: r.Form, Count: n})
				total[r.Input] += n
				bySpelling[r.Value] += n
			}
		}
	}
	for _, r := range opts.Replacements {
		if total[r.Input] == 0 && inPath[r.Input] {
			p.PathsOnly = append(p.PathsOnly, r)
		}
		switch {
		case total[r.Input] == 0 && !inPath[r.Input]:
			p.Warnings = append(p.Warnings, fmt.Sprintf("%q (%s) appears in no rewritten file or path, in any spelling", r.Value, r.Input))
		case len(r.Value) < shortValue:
			p.Warnings = append(p.Warnings, fmt.Sprintf("%q (%s) is short, so it may have replaced more than meant; check the counts", r.Value, r.Input))
		case total[r.Input] > frequentValue:
			p.Warnings = append(p.Warnings, fmt.Sprintf("%q (%s) was replaced %d times, in all its spellings; check it didn't replace more than meant", r.Value, r.Input, total[r.Input]))
		}
	}
	for _, in := range unvaried {
		if where := left[in.Input]; len(where) > 0 {
			p.Warnings = append(p.Warnings, fmt.Sprintf("--input %s=%s: %q, in some spelling, is left in %d SRC file(s) (first %s); if those are uses of %s, make it --replace %s=%s", in.Input, in.Value, in.Value, len(where), where[0], in.Input, in.Value, in.Input))
		}
	}
	// An --input's value inside a literal is protected too, from the
	// warning that it is left in the template.
	holdsInput := func(l string) bool {
		return slices.ContainsFunc(unvaried, func(in Replacement) bool {
			return slices.ContainsFunc(variants[in.Input], func(v string) bool { return strings.Contains(l, v) })
		})
	}
	for _, l := range opts.Literals {
		if slices.ContainsFunc(p.Literals, func(u LiteralUse) bool { return u.Text == l }) {
			continue // given twice
		}
		p.Literals = append(p.Literals, LiteralUse{Text: l, Count: kept[l]})
		switch {
		case kept[l] == 0:
			p.Warnings = append(p.Warnings, fmt.Sprintf("--literal %q is kept nowhere: it isn't in SRC's paths or files (lockfiles' contents aside), or a longer literal or a value starting before it covers it", l))
		case len(count([]byte(l), reps, nil).values) == 0 && !holdsInput(l):
			p.Warnings = append(p.Warnings, fmt.Sprintf("--literal %q holds no value init replaces, so it protects nothing", l))
		}
	}
	for _, sp := range opts.Spellings {
		if bySpelling[sp.Value] == 0 && !spellingInPath[sp.Value] {
			p.Warnings = append(p.Warnings, fmt.Sprintf("--spelling %s=%s:%s appears in no rewritten file or path", sp.Value, sp.Input, sp.Form))
		}
	}
	p.Warnings = append(p.Warnings, warnings...)
	manifest, mw := manifestFor(opts, given)
	p.Warnings = append(p.Warnings, mw...)
	p.Files = append([]OutFile{{Path: "feanor.yaml", Content: manifest}}, p.Files...)
	return p, nil
}

// replacing is what checkReplacements made of the flags.
type replacing struct {
	// reps are every spelling to replace, longest first, so a spelling that
	// contains another wins where both match.
	reps []Replacement
	// given are the source's values by input, as --set gives them.
	given map[string]any
	// warnings are automatic spellings left out because another input
	// has them too.
	warnings []string
}

// nameFromReplace is why --input can't declare name.
const nameFromReplace = "name is the repository's name, so it comes from --replace <repo name>=name"

// addInputs adds the --input values to given, the source's values by
// input, refusing one another flag already declares, and one whose value
// is a spelling of a --replace's: the leak check looks for those wherever
// the --input prints, and would blame the --replace.
func addInputs(given map[string]any, inputs, reps []Replacement) error {
	for _, in := range inputs {
		flag := in.Input
		if in.Type != "" && in.Type != templates.TypeString {
			flag += ":" + string(in.Type)
		}
		flag += "=" + in.Value
		i := slices.IndexFunc(reps, func(r Replacement) bool { return slices.Contains(Variants(r.Value), in.Value) })
		switch _, dup := given[in.Input]; {
		case in.Input == "name":
			return fmt.Errorf("--input %s: %s", flag, nameFromReplace)
		case dup:
			return fmt.Errorf("--input %s: input %s is declared twice (by another --input or a --replace); each input takes one flag", flag, in.Input)
		case i >= 0:
			return fmt.Errorf("--input %s: %q is %s's value (%s), and the checks can't tell two inputs with one value apart; add %s to feanor.yaml by hand", flag, in.Value, reps[i].Input, reps[i].Form, in.Input)
		}
		given[in.Input] = in.Value
	}
	return nil
}

// checkReplacements validates the replacements and spellings, and adds
// each string value's automatic spellings (autoForms). A spelling is used
// only if its form makes it from the value, so the round trip stays exact.
// No spelling may stand for two inputs: two the author gave are refused,
// and an automatic one that clashes with another input's is left out, with
// a warning, since the author never asked for it.
func checkReplacements(reps, spellings []Replacement) (replacing, error) {
	r := replacing{given: map[string]any{}}
	values := map[string]Replacement{} // input to its --replace
	seen := map[string]bool{}
	for _, rp := range reps {
		if rp.Value == "" {
			return replacing{}, fmt.Errorf("--replace for %s: the value is empty", rp.Input)
		}
		if seen[rp.Value] {
			return replacing{}, fmt.Errorf("--replace %s: given twice", rp.Value)
		}
		seen[rp.Value] = true
		if _, dup := values[rp.Input]; dup {
			return replacing{}, fmt.Errorf("--replace ...=%s: input %s is declared twice; each input takes one value (more spellings of it take --spelling)", rp.Input, rp.Input)
		}
		values[rp.Input] = rp
		// As --set gives them: rendering converts each to its input's type.
		r.given[rp.Input] = rp.Value
	}
	if _, ok := r.given["name"]; !ok {
		return replacing{}, fmt.Errorf("one --replace must be for the input name (--replace <repo name>=name): it becomes the repository's name")
	}

	bySpelling := map[string]Replacement{}
	// add records a spelling; clash is the input already holding it, if
	// another one does.
	add := func(rp Replacement) (clash Replacement, ok bool) {
		if prev, seen := bySpelling[rp.Value]; seen {
			return prev, prev.Input == rp.Input // the same input: already there
		}
		bySpelling[rp.Value] = rp
		r.reps = append(r.reps, rp)
		return Replacement{}, true
	}
	given := func(rp Replacement, flag string) error {
		if prev, ok := add(rp); !ok {
			return fmt.Errorf("%s: %q is also a spelling of %s (%s); give one of them a different value", flag, rp.Value, prev.Input, prev.Form)
		}
		return nil
	}
	// What the author named comes first, so it wins over what init adds.
	for _, rp := range reps {
		if err := given(Replacement{Value: rp.Value, Input: rp.Input, Type: rp.Type, Form: FormPlain}, "--replace "+rp.Value+"="+rp.Input); err != nil {
			return replacing{}, err
		}
	}
	for _, sp := range spellings {
		orig, ok := values[sp.Input]
		switch {
		case !ok:
			return replacing{}, fmt.Errorf("--spelling %s=%s:%s: no --replace declares %s", sp.Value, sp.Input, sp.Form, sp.Input)
		case orig.Type == templates.TypeInt:
			return replacing{}, fmt.Errorf("--spelling %s=%s:%s: %s is an int, which has one spelling", sp.Value, sp.Input, sp.Form, sp.Input)
		case sp.Form.Apply(orig.Value) != sp.Value:
			return replacing{}, fmt.Errorf("--spelling %s=%s:%s: %s spells %q as %q, not %q", sp.Value, sp.Input, sp.Form, sp.Form, orig.Value, sp.Form.Apply(orig.Value), sp.Value)
		}
		if err := given(sp, "--spelling "+sp.Value+"="+sp.Input+":"+string(sp.Form)); err != nil {
			return replacing{}, err
		}
	}
	// Clashes are said once per pair of inputs, with every spelling left out.
	type pair struct{ input, other string }
	var pairs []pair
	clashes := map[pair][]string{}
	for _, rp := range reps {
		if rp.Type == templates.TypeInt {
			continue
		}
		for _, f := range autoForms(rp.Value) {
			text := f.Apply(rp.Value)
			if text == "" {
				continue
			}
			prev, ok := add(Replacement{Value: text, Input: rp.Input, Type: rp.Type, Form: f})
			if ok {
				continue
			}
			k := pair{rp.Input, prev.Input}
			if _, seen := clashes[k]; !seen {
				pairs = append(pairs, k)
			}
			if !slices.Contains(clashes[k], text) {
				clashes[k] = append(clashes[k], text)
			}
		}
	}
	for _, k := range pairs {
		r.warnings = append(r.warnings, fmt.Sprintf("spellings of %s left as they are, being spellings of %s too: %s", k.input, k.other, quoteAll(clashes[k])))
	}
	slices.SortStableFunc(r.reps, func(a, b Replacement) int { return len(b.Value) - len(a.Value) })
	return r, nil
}

// quoteAll lists strings, quoted and comma-separated.
func quoteAll(xs []string) string {
	q := make([]string, len(xs))
	for i, x := range xs {
		q[i] = strconv.Quote(x)
	}
	return strings.Join(q, ", ")
}

// verbatimPath keeps a copied file that ends in .tmpl from being rendered:
// the loader renders any file whose template path ends in .tmpl, but checks
// the suffix before rendering the path, so an empty action after it hides
// the suffix and still renders to the source's name.
func verbatimPath(p string) string {
	if strings.HasSuffix(p, templates.TemplateSuffix) {
		return p + `{{ "" }}`
	}
	return p
}

// binary reports content that isn't text: it is copied, never rewritten.
func binary(b []byte) bool { return bytes.IndexByte(b, 0) >= 0 || !utf8.Valid(b) }

// action is how a template writes an input's value.
func action(r Replacement) string { return r.Form.Action(r.Input) }

// Escapes for braces that must reach the output as text. A lone "{" needs
// one only right before an action: "${" plus "{{ .name }}" would open the
// action a brace early.
const (
	escapeOpen  = `{{ "{{" }}`
	escapeBrace = `{{ "{" }}`
)

// rewrite turns text into template text: each value into its action, and
// every "{{" already there, plus any "{" right before an action, escaped.
// Values match as literal bytes, longest first; a value with a digit doesn't
// match inside a longer run of hex digits (a SHA pin or digest), as in the
// leak check. Text matching a literal (--literal, longest first) is copied
// as it is, values in it and all, though a "{{" in it is still escaped.
func rewrite(text string, reps []Replacement, lits []string) string {
	return rewriteWith(text, reps, lits, false)
}

// rewriteMasked is rewrite with every byte of a kept literal written as a
// NUL, as mask blanks them, so a value inside one isn't found in the
// result even when the literal holds a "{{" rewrite would escape.
func rewriteMasked(text string, reps []Replacement, lits []string) string {
	return rewriteWith(text, reps, lits, true)
}

func rewriteWith(text string, reps []Replacement, lits []string, blank bool) string {
	var b []byte
	rawBrace := false // the last byte written is a "{" from text
	protected := 0    // text before this index is in a literal
	for i := 0; i < len(text); {
		if i >= protected {
			if n := literalAt(text, i, lits); n > 0 {
				protected = i + n
			}
		}
		if strings.HasPrefix(text[i:], "{{") {
			if blank && i < protected {
				b = append(b, 0, 0)
			} else {
				b = append(b, escapeOpen...)
			}
			rawBrace = false
			i += 2
			continue
		}
		if r, ok := matchAt(text, i, reps); ok && i >= protected {
			if rawBrace {
				b = append(b[:len(b)-1], escapeBrace...)
			}
			b, rawBrace = append(b, action(r)...), false
			i += len(r.Value)
			continue
		}
		c := text[i]
		if blank && i < protected {
			c = 0
		}
		b, rawBrace = append(b, c), text[i] == '{'
		i++
	}
	return string(b)
}

// matchAt reports the replacement whose value starts at text[i].
func matchAt(text string, i int, reps []Replacement) (Replacement, bool) {
	for _, r := range reps {
		if strings.HasPrefix(text[i:], r.Value) && !inHexRun(text, i, i+len(r.Value), r.Value) {
			return r, true
		}
	}
	return Replacement{}, false
}

// literalAt is the length of the longest literal starting at text[i], or
// 0. lits is sorted longest first (sortLiterals).
func literalAt(text string, i int, lits []string) int {
	for _, l := range lits {
		if strings.HasPrefix(text[i:], l) {
			return len(l)
		}
	}
	return 0
}

// sortLiterals orders literals longest first, so the longest one matching
// at a position wins, as with values.
func sortLiterals(lits []string) []string {
	lits = slices.Clone(lits)
	slices.SortStableFunc(lits, func(a, b string) int { return len(b) - len(a) })
	return lits
}

// counts are what rewrite would do to a text: how many times each value is
// replaced, and how many times each literal is kept.
type counts struct {
	values, literals map[string]int
	// literalSpans are where each kept literal is in the text.
	literalSpans []span
}

// span is text[start:end].
type span struct{ start, end int }

// count is what rewrite would do to b. It scans as rewrite does, so a "{{"
// already in the text is skipped, not matched, and a literal is kept whole.
func count(b []byte, reps []Replacement, lits []string) counts {
	c := counts{values: map[string]int{}, literals: map[string]int{}}
	text := string(b)
	protected := 0
	for i := 0; i < len(text); {
		if i >= protected {
			if n := literalAt(text, i, lits); n > 0 {
				c.literals[text[i:i+n]]++
				protected = i + n
				c.literalSpans = append(c.literalSpans, span{i, protected})
			}
		}
		if strings.HasPrefix(text[i:], "{{") {
			i += 2
			continue
		}
		if r, ok := matchAt(text, i, reps); ok && i >= protected {
			c.values[r.Value]++
			i += len(r.Value)
			continue
		}
		i++
	}
	return c
}

// templatePath is a source path as a template path under files/: values
// become actions and "{{" is escaped, since the renderer renders any path
// that contains "{{", .tmpl or not.
func templatePath(p string, reps []Replacement, lits []string) string {
	return templates.FilesDir + "/" + rewrite(p, reps, lits)
}

// manifestFor writes feanor.yaml for the inputs, with warnings for what it
// had to leave out. It is JSON-quoted YAML, so values need no escaping.
func manifestFor(opts InitOptions, given map[string]any) ([]byte, []string) {
	var warnings []string
	q := func(s string) string { b, _ := json.Marshal(s); return string(b) }
	title, description := opts.Title, opts.Description
	if title == "" {
		title = "TODO: a short title"
	}
	if description == "" {
		description = "TODO: what a project made from this template is, for the developer choosing one"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "name: %s\nversion: 0.1.0\ntitle: %s\ndescription: %s\n\ninputs:\n", q(opts.Name), q(title), q(description))
	for _, r := range append(slices.Clone(opts.Replacements), opts.Inputs...) {
		fmt.Fprintf(&b, "  - name: %s\n    type: %s\n    description: %s\n    required: true\n", q(r.Input), r.Type, q("TODO: describe "+r.Input))
		switch r.Type {
		case templates.TypeInt:
			n, _ := strconv.Atoi(r.Value) // canonical checked it
			fmt.Fprintf(&b, "    example: %d\n", n)
		case templates.TypeBool:
			fmt.Fprintf(&b, "    example: %s\n", r.Value) // true or false: canonical checked it
		default:
			fmt.Fprintf(&b, "    example: %s\n", q(r.Value))
		}
		pattern := map[string]string{"name": namePattern, "owner": ownerPattern}[r.Input]
		if pattern == "" {
			continue
		}
		if regexp.MustCompile(pattern).MatchString(r.Value) {
			fmt.Fprintf(&b, "    pattern: %s\n", q(pattern))
		} else {
			warnings = append(warnings, fmt.Sprintf("input %s has no pattern: the standard one, %s, rejects the source's own value %q", r.Input, pattern, r.Value))
		}
	}
	b.WriteString("\nrepo:\n  name: \"{{ .name }}\"\n  private: true\n")
	if owner, ok := given["owner"].(string); ok {
		if templates.IsTeamSlug(owner) {
			b.WriteString("  teams:\n    - name: \"{{ .owner }}\"\n      permission: maintain\n")
		} else {
			warnings = append(warnings, fmt.Sprintf("repo.teams left out: the owner %q isn't a GitHub team slug (lowercase letters, digits, - and _)", owner))
		}
	}
	return []byte(b.String()), warnings
}

// Load loads a planned template as the server would, from memory.
func (p InitPlan) Load() (*templates.Template, error) {
	fsys := fstest.MapFS{}
	for _, f := range p.Files {
		fsys[f.Path] = &fstest.MapFile{Data: f.Content, Mode: FileMode(f.Executable)}
	}
	return templates.Load(fsys)
}

// FileMode is the mode a template file is written with.
func FileMode(executable bool) fs.FileMode {
	if executable {
		return 0o755
	}
	return 0o644
}

// CheckPlan runs the round trip and the leak check of a planned template
// against the source it was made from, before anything is written.
func CheckPlan(p InitPlan, src *Source, samples map[string]string, keeps []Keep) (Report, error) {
	t, err := p.Load()
	if err != nil {
		return Report{}, fmt.Errorf("the template doesn't load: %w", err)
	}
	pr, err := Prepare(t, Options{Given: p.Given, Samples: samples, Keeps: keeps, Fixed: p.Fixed, Literals: p.LiteralTexts()})
	if err != nil {
		return Report{}, err
	}
	return pr.Check(src), nil
}

// Sidecar is what init was told, saved beside the template (never inside
// it, where it would be pushed) so `render --compare` can repeat the checks
// without the flags. Its presence also marks a directory init may replace.
type Sidecar struct {
	Source  string            `json:"source"`
	Given   map[string]string `json:"given"`
	Samples map[string]string `json:"samples,omitempty"`
	Keeps   []Keep            `json:"keeps,omitempty"`
	// Excludes are the --exclude patterns: compare must leave out the same
	// source files, or it would find them missing from the template.
	Excludes []string `json:"excludes,omitempty"`
	// Fixed are the inputs declared with --input, which compare's leak
	// check doesn't look for either.
	Fixed []string `json:"fixed,omitempty"`
	// Literals are the --literal texts, which compare's leak check doesn't
	// count as leaks either.
	Literals []string `json:"literals,omitempty"`
}

// SidecarPath is where the sidecar of the template directory dir goes. The
// path is made absolute first, so "." names the same sidecar as the
// directory's own name does.
func SidecarPath(dir string) string {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	return filepath.Clean(dir) + ".init.json"
}
