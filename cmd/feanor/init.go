package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/blakepettersson/feanor/internal/templatise"
)

func newTemplatesInitCmd() *cobra.Command {
	var name, title, description string
	var replaces, spellings, inputs, literals, samples, keeps, allowFiles, excludes []string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "init SRC OUT",
		Short: "Make a template from an existing project",
		Long: `Make a template in OUT from the project in SRC. Each --replace VALUE=INPUT
turns every literal VALUE, in file contents and paths, into the input INPUT
({{ .INPUT }}); one must be for the input name, the repository's name.
Each --input NAME=VALUE declares an input with no value in SRC to replace
(an owner only the catalog uses), which the checks render with VALUE.
Each --literal TEXT is copied as it is wherever it appears, so a value in
it stays (a CRD group such as kargo.akuity.io beside --replace akuity=org)
and the leak check doesn't count it.
Files with a replacement become .tmpl files, with any {{ already in them
escaped; the rest are copied as they are, and so are lockfiles, whose hashes
a replacement would break. feanor.yaml declares the inputs, with TODO
descriptions to fill in.

Which SRC files count is as for "render --compare": a git repository's
tracked files, otherwise every file except the built-in excludes, less any
--exclude GLOB (matching a path or a directory above it). Anything
in them is copied into every project made from the template, so init
refuses likely secrets: gitleaks' rules on contents, and names such as .env,
*.pem, id_rsa or terraform.tfstate. Remove them, or let a file through with
--allow-file PATH when it is meant to be there or is a false positive; a
"gitleaks:allow" comment on a line lets that line through. init then
runs the same round trip and leak check on the result, and exits non-zero
if either fails; OUT is written either way, so you can fix it and rerun.

OUT must not exist, unless init made it: a rerun replaces it whole, so make
hand edits after the last run. Beside it, OUT.init.json records the flags,
so "render OUT --compare SRC" repeats the checks without them.`,
		Example: `  feanor templates init ~/src/billing-api ./my-templates/billing-service \
    --name billing-service --replace billing-api=name --replace payments=owner --replace 8081=port:int`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			src, out := args[0], args[1]
			opts := templatise.InitOptions{Name: name, Title: title, Description: description, AllowFiles: allowFiles, Literals: literals}
			for _, s := range spellings {
				r, err := templatise.ParseSpelling(s)
				if err != nil {
					return err
				}
				opts.Spellings = append(opts.Spellings, r)
			}
			for _, s := range replaces {
				r, err := templatise.ParseReplace(s)
				if err != nil {
					return err
				}
				opts.Replacements = append(opts.Replacements, r)
			}
			for _, s := range inputs {
				r, err := templatise.ParseInput(s)
				if err != nil {
					return err
				}
				opts.Inputs = append(opts.Inputs, r)
			}
			check, err := compareOptions(nil, samples, keeps)
			if err != nil {
				return err
			}
			abs, err := filepath.Abs(src)
			if err != nil {
				return err
			}
			if err := checkApart(abs, out); err != nil {
				return err
			}
			// Patterns match slash-separated SRC paths, and the sidecar keeps
			// them so, whatever the OS that wrote it.
			for i, e := range excludes {
				excludes[i] = filepath.ToSlash(e)
			}
			source, err := templatise.Select(cmd.Context(), src, excludes)
			if err != nil {
				return err
			}
			// Suggestions only advise, so answers that don't parse stop init
			// only when it has nothing else to go on.
			sugg, suggErr := templatise.Suggest(source.Answers)
			if len(opts.Replacements) == 0 {
				if suggErr != nil {
					return fmt.Errorf("give at least --replace <repo name>=name (no suggestions: %w)", suggErr)
				}
				// Suggestions for what --input already declared would repeat
				// them; with none left, the error says only what --replace does.
				var left templatise.Suggestions
				if u := unusedSuggestions(sugg, opts.Inputs); u != nil {
					left = *u
				}
				return noReplacements(left)
			}
			plan, err := templatise.PlanInit(source, opts)
			if err != nil {
				return err
			}
			rep, err := templatise.CheckPlan(plan, source, check.Samples, check.Keeps)
			if err != nil {
				return err
			}
			// Resolved before the write: a rerun into the working directory
			// replaces it, and on Linux the replaced directory has no path.
			sidecar := templatise.SidecarPath(out)
			if err := templatise.WritePlan(out, plan, sidecarFor(abs, plan, check, excludes)); err != nil {
				return err
			}

			view := newInitReport(out, sidecar, plan, newCompareReport(src, rep))
			view.Suggested = unusedSuggestions(sugg, append(slices.Clone(opts.Replacements), opts.Inputs...))
			w := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(w)
				enc.SetIndent("", "  ")
				if err := enc.Encode(view); err != nil {
					return err
				}
			} else if _, err := fmt.Fprint(w, formatInit(view)); err != nil {
				return err
			}
			return compareFailure(view.Check)
		},
	}
	f := cmd.Flags()
	f.StringVar(&name, "name", "", "the template's name, as developers ask for it (lowercase letters, digits and dashes)")
	f.StringVar(&title, "title", "", "the template's title in list_templates")
	f.StringVar(&description, "description", "", "what a project made from it is, for the developer choosing one")
	f.StringArrayVar(&replaces, "replace", nil, "a value in SRC to turn into an input, as VALUE=INPUT or VALUE=INPUT:int (repeatable; split at the last =); its snake_case, CamelCase, camelCase and UPPER_SNAKE spellings are replaced too")
	f.StringArrayVar(&spellings, "spelling", nil, "another spelling of an input's value, as VALUE=INPUT:FORM, FORM one of plain, snake, camel, lower-camel, upper-snake, go-initialisms (repeatable)")
	f.StringArrayVar(&inputs, "input", nil, "an input SRC has no value to replace for (an owner only the catalog uses, a feature flag), as NAME=VALUE, NAME:int=VALUE or NAME:bool=VALUE; VALUE is what the checks render it with (repeatable)")
	f.StringArrayVar(&literals, "literal", nil, "text in SRC to copy as it is, with any value in it, such as kargo.akuity.io beside --replace akuity=github_org; the leak check doesn't count values inside it (repeatable; render --compare too)")
	f.StringArrayVar(&samples, "sample", nil, "the value the leak check renders an input with, as key=value (repeatable)")
	f.StringArrayVar(&keeps, "keep", nil, "a value left in a file on purpose, as VALUE:PATH (a glob on SRC paths; repeatable)")
	f.StringArrayVar(&excludes, "exclude", nil, "a SRC path to leave out of the template, as a glob matching it or a directory above it, such as docs/*.png or scripts (repeatable; render --compare leaves it out too)")
	f.StringArrayVar(&allowFiles, "allow-file", nil, "a SRC file to copy despite likely secrets in it, for one meant to be in every project or a false positive (repeatable)")
	f.BoolVar(&asJSON, "json", false, "print the report as JSON")
	_ = cmd.MarkFlagRequired("name")
	return cmd
}

// checkApart refuses an OUT that is SRC or holds it, which a rerun's
// replace would delete, and one inside SRC, which a rerun would read back
// in as part of the project. Directories are compared by identity
// (os.SameFile) along their resolved paths, not by name, so neither a
// symlink nor another spelling on a case-insensitive filesystem can hide an
// overlap.
func checkApart(src, out string) error {
	given := src
	src, err := filepath.EvalSymlinks(src)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("SRC %s doesn't exist: pass the project's directory", given)
	}
	if err != nil {
		return err
	}
	srcInfo, err := os.Stat(src)
	if err != nil {
		return err
	}
	absOut, err := resolved(out)
	if err != nil {
		return err
	}
	overlap := fmt.Errorf("OUT %s and SRC %s overlap; write the template outside the project", out, src)
	// OUT is SRC or inside it: some existing ancestor of OUT is SRC. OUT
	// usually doesn't exist yet, so missing ancestors are skipped.
	if hasAncestor(absOut, srcInfo) {
		return overlap
	}
	// OUT holds SRC: OUT exists and is SRC or one of its ancestors.
	if outInfo, err := os.Stat(absOut); err == nil && hasAncestor(src, outInfo) {
		return overlap
	}
	return nil
}

// resolved is p made absolute with symlinks resolved in the part of it
// that exists (OUT usually doesn't yet), so walking its parents passes
// through the directories it really lies under, not a link's own parents.
func resolved(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	var rest []string
	for dir := abs; ; dir = filepath.Dir(dir) {
		target, err := filepath.EvalSymlinks(dir)
		if err == nil {
			return filepath.Join(append([]string{target}, rest...)...), nil
		}
		if !errors.Is(err, fs.ErrNotExist) || filepath.Dir(dir) == dir {
			return "", err
		}
		rest = append([]string{filepath.Base(dir)}, rest...)
	}
}

// hasAncestor reports whether p, or a directory above it, is target.
func hasAncestor(p string, target os.FileInfo) bool {
	for dir := p; ; dir = filepath.Dir(dir) {
		if info, err := os.Stat(dir); err == nil && os.SameFile(info, target) {
			return true
		}
		if filepath.Dir(dir) == dir {
			return false
		}
	}
}

// sidecarFor records what init was told, for reruns and render --compare.
func sidecarFor(src string, plan templatise.InitPlan, opts templatise.Options, excludes []string) templatise.Sidecar {
	sc := templatise.Sidecar{Source: src, Given: map[string]string{}, Samples: opts.Samples, Keeps: opts.Keeps, Excludes: excludes, Fixed: plan.Fixed, Literals: plan.LiteralTexts()}
	for k, v := range plan.Given {
		sc.Given[k] = fmt.Sprint(v)
	}
	if len(sc.Samples) == 0 {
		sc.Samples = nil
	}
	return sc
}

// initReport is `templates init --json`'s output.
type initReport struct {
	Template  string                  `json:"template"`
	Sidecar   string                  `json:"sidecar"`
	Copied    int                     `json:"copied"`
	Rewritten []string                `json:"rewritten"`
	Hits      []templatise.Hit        `json:"replacements"`
	PathsOnly []string                `json:"paths_only"` // values replaced in paths but no file's contents
	Renamed   []templatise.Rename     `json:"renamed"`    // every path a replacement changed
	Literals  []templatise.LiteralUse `json:"literals"`   // each --literal, with the times it was kept
	Lockfiles []string                `json:"lockfiles"`
	// Suggested are --replace flags from SRC's .feanor/answers.json for
	// inputs no --replace declared; nil when Feanor didn't make SRC.
	Suggested *templatise.Suggestions `json:"suggested,omitempty"`
	// AllowedSecrets are likely secrets let through with --allow-file.
	AllowedSecrets []templatise.Secret `json:"allowed_secrets"`
	Warnings       []string            `json:"warnings"`
	Check          compareReport       `json:"check"`
	Counts         map[string]int      `json:"counts"`
	totals         map[string]int      // replacements per spelling, for the text
	inputs         map[string]string   // value to input, for the text
	pathsOnly      []templatise.Replacement
}

func newInitReport(out, sidecar string, plan templatise.InitPlan, check compareReport) initReport {
	v := initReport{
		Template: out, Sidecar: sidecar, Check: check,
		Copied:    len(plan.Files) - 1 - len(plan.Rewritten), // less feanor.yaml
		Rewritten: orEmpty(plan.Rewritten), Hits: orEmpty(plan.Hits), Renamed: orEmpty(plan.Renamed), Literals: orEmpty(plan.Literals), Lockfiles: orEmpty(plan.Lockfiles), Warnings: orEmpty(plan.Warnings),
		totals: map[string]int{}, inputs: map[string]string{},
		PathsOnly: []string{}, pathsOnly: plan.PathsOnly, AllowedSecrets: orEmpty(plan.AllowedSecrets),
	}
	for _, r := range plan.PathsOnly {
		v.PathsOnly = append(v.PathsOnly, r.Value)
	}
	for _, h := range plan.Hits {
		v.totals[h.Value] += h.Count
		v.inputs[h.Value] = h.Form.Action(h.Input)
	}
	v.Counts = map[string]int{"rewritten": len(v.Rewritten), "replacements": len(v.Hits), "renamed": len(v.Renamed), "allowed_secrets": len(v.AllowedSecrets)}
	v.Rewritten, v.Hits, v.Renamed, v.AllowedSecrets = capped(v.Rewritten), capped(v.Hits), capped(v.Renamed), capped(v.AllowedSecrets)
	return v
}

func orEmpty[T any](xs []T) []T {
	if xs == nil {
		return []T{}
	}
	return xs
}

func formatInit(v initReport) string {
	var b strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&b, format, a...) }
	p("wrote %s: feanor.yaml, %d rewritten files (.tmpl), %d copied as they are\n", v.Template, v.Counts["rewritten"], v.Copied)
	for _, val := range slices.Sorted(maps.Keys(v.totals)) {
		p("  %q -> %s  %d times\n", val, v.inputs[val], v.totals[val])
	}
	for _, r := range v.pathsOnly {
		p("  %q -> {{ .%s }}  in paths only\n", r.Value, r.Input)
	}
	for _, r := range v.Renamed {
		p("renamed %s -> %s\n", r.From, r.To)
	}
	if n := v.Counts["renamed"]; n > maxListed {
		p("  … and %d more renamed\n", n-maxListed)
	}
	for _, l := range v.Literals {
		p("kept %q as it is  %d times\n", l.Text, l.Count)
	}
	if sg := v.Suggested; sg != nil {
		p("made from %s; its answers suggest%s\n", sg.Template, suggestionText(*sg))
	}
	for _, s := range v.AllowedSecrets {
		where := s.Path
		if s.Line > 0 {
			where = fmt.Sprintf("%s:%d", s.Path, s.Line)
		}
		p("let through with --allow-file: %s  %s: %s\n", where, s.Rule, s.Description)
	}
	if n := v.Counts["allowed_secrets"]; n > maxListed {
		p("  … and %d more let through\n", n-maxListed)
	}
	for _, l := range v.Lockfiles {
		p("lockfile %s holds a replaced value; projects need to regenerate it\n", l)
	}
	for _, w := range v.Warnings {
		p("warning: %s\n", w)
	}
	p("%s", formatCompare(v.Check))
	p("next: fill in the TODO descriptions in feanor.yaml, then rerun `feanor templates render %s --compare SRC` after each edit (%s keeps the values)\n", v.Template, v.Sidecar)
	return b.String()
}

// noReplacements is init's error without a --replace: the suggestions from
// SRC's answers when Feanor made it.
func noReplacements(s templatise.Suggestions) error {
	if s.Template == "" {
		return errors.New("give at least --replace <repo name>=name: each --replace turns a value in SRC into an input")
	}
	return fmt.Errorf("give at least --replace <repo name>=name. SRC was made from %s, and its answers suggest%s", s.Template, suggestionText(s))
}

// unusedSuggestions are the suggestions for inputs no --replace or
// --input declared, or nil when there are none to make.
func unusedSuggestions(s templatise.Suggestions, declared []templatise.Replacement) *templatise.Suggestions {
	if s.Template == "" {
		return nil
	}
	has := func(input string) bool {
		return slices.ContainsFunc(declared, func(d templatise.Replacement) bool { return d.Input == input })
	}
	s.Replace = slices.DeleteFunc(slices.Clone(s.Replace), func(flag string) bool {
		r, err := templatise.ParseReplace(flag)
		return err == nil && has(r.Input)
	})
	s.Input = slices.DeleteFunc(slices.Clone(s.Input), func(flag string) bool {
		r, err := templatise.ParseInput(flag)
		return err == nil && has(r.Input)
	})
	s.ByHand = slices.DeleteFunc(slices.Clone(s.ByHand), has)
	if len(s.Replace) == 0 && len(s.Input) == 0 && len(s.ByHand) == 0 {
		return nil
	}
	return &s
}

// suggestionText lists suggestions as flags to paste, quoted for a shell.
func suggestionText(s templatise.Suggestions) string {
	var b strings.Builder
	for _, r := range s.Replace {
		b.WriteString(" --replace " + shellQuote(r))
	}
	for _, in := range s.Input {
		b.WriteString(" --input " + shellQuote(in))
	}
	switch {
	case len(s.ByHand) == 0:
	case len(s.Replace)+len(s.Input) == 0:
		fmt.Fprintf(&b, " adding %s to feanor.yaml by hand", strings.Join(s.ByHand, ", "))
	default:
		fmt.Fprintf(&b, " (add %s to feanor.yaml by hand)", strings.Join(s.ByHand, ", "))
	}
	return b.String()
}

// shellQuote quotes s for a POSIX shell when it needs it.
func shellQuote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && !strings.ContainsRune("-_./:=@+,", r)
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
