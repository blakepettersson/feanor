package templates

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"text/template"
	"text/template/parse"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"github.com/blakepettersson/feanor/internal/untrusted"
)

// File is one rendered project file.
type File struct {
	Path       string `json:"path"`
	Content    []byte `json:"-"`
	Executable bool   `json:"executable,omitempty"`
}

// RepoSpec is the rendered repository settings.
type RepoSpec struct {
	Name        string       `json:"name"`
	Description string       `json:"description,omitempty"`
	Private     bool         `json:"private"`
	Topics      []string     `json:"topics,omitempty"`
	Teams       []TeamAccess `json:"teams,omitempty"`
}

// TeamAccess is a GitHub team and the role it gets on the new repository.
type TeamAccess struct {
	Name       string `json:"name"`
	Permission string `json:"permission"`
}

// TeamList names teams and their roles for messages, e.g. "payments:maintain, sre:push".
func TeamList(teams []TeamAccess) string {
	names := make([]string, 0, len(teams))
	for _, t := range teams {
		names = append(names, t.Name+":"+t.Permission)
	}
	return strings.Join(names, ", ")
}

// Rendered is the full output of rendering a template.
type Rendered struct {
	Template string         `json:"template"`
	Version  string         `json:"version"`
	Digest   string         `json:"digest"`
	Inputs   map[string]any `json:"inputs"`
	Repo     RepoSpec       `json:"repo"`
	Files    []File         `json:"files"`
}

// Answers is the content of AnswersPath in every generated project.
type Answers struct {
	Template string         `json:"template"`
	Version  string         `json:"version"`
	Digest   string         `json:"digest"`
	Inputs   map[string]any `json:"inputs"`
}

// Render resolves inputs and renders the template. funcs is usually
// Funcs(); it may be nil.
func Render(t *Template, inputs map[string]any, funcs template.FuncMap) (*Rendered, error) {
	resolved, err := t.Manifest.ResolveInputs(inputs)
	if err != nil {
		return nil, err
	}
	return renderResolved(t, resolved, funcs)
}

// teamSlugRe is the form of a GitHub team slug: GitHub derives it from the
// team name, lowercased, with other characters turned into dashes.
var teamSlugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,99}$`)

// IsTeamSlug reports whether s is a GitHub team slug, the form a
// repo.teams name must render to. It is the one copy of that rule.
func IsTeamSlug(s string) bool { return teamSlugRe.MatchString(s) }

// repoNameRe is GitHub's rule for repository names.
var repoNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

// renderResolved renders with inputs that ResolveInputs has already checked.
func renderResolved(t *Template, resolved map[string]any, funcs template.FuncMap) (*Rendered, error) {
	if t.FS == nil {
		return nil, fmt.Errorf("template %s has no files: render what its source's Get returns, not what List does", t.Manifest.Name)
	}
	m := t.Manifest
	data := make(map[string]any, len(resolved)+1)
	maps.Copy(data, resolved)
	data["_template"] = map[string]any{"name": m.Name, "version": m.Version, "digest": t.Digest}

	r := &renderer{funcs: funcs, data: data}
	out := &Rendered{Template: m.Name, Version: m.Version, Digest: t.Digest, Inputs: resolved}

	out.Repo.Name = r.str("repo.name", m.Repo.Name)
	out.Repo.Description = r.str("repo.description", m.Repo.Description)
	out.Repo.Private = m.Repo.Private == nil || *m.Repo.Private
	for i, topic := range m.Repo.Topics {
		if s := r.str(fmt.Sprintf("repo.topics[%d]", i), topic); s != "" {
			out.Repo.Topics = append(out.Repo.Topics, s)
		}
	}
	out.Repo.Name = strings.TrimSpace(out.Repo.Name)
	if r.err == nil && !repoNameRe.MatchString(out.Repo.Name) {
		r.fail(fmt.Errorf("repo.name renders to %q, which is not a valid repository name (letters, digits, . _ -; at most 100)", out.Repo.Name))
	}
	for i, team := range m.Repo.Teams {
		name := strings.TrimSpace(r.str(fmt.Sprintf("repo.teams[%d].name", i), team.Name))
		switch {
		case r.err != nil:
		case name == "":
			continue // e.g. an optional owner input left empty
		case !IsTeamSlug(name):
			r.fail(fmt.Errorf("repo.teams[%d].name renders to %q, which is not a GitHub team slug (lowercase letters, digits, - and _)", i, name))
		case slices.ContainsFunc(out.Repo.Teams, func(t TeamAccess) bool { return t.Name == name }):
			r.fail(fmt.Errorf("repo.teams[%d].name renders to %q, which is listed twice", i, name))
		default:
			out.Repo.Teams = append(out.Repo.Teams, TeamAccess{Name: name, Permission: team.Permission})
		}
	}

	seen := map[string]bool{}
	walkErr := fs.WalkDir(t.FS, FilesDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel := strings.TrimPrefix(p, FilesDir+"/")
		if expr, ok := m.Conditions[rel]; ok {
			switch v := strings.TrimSpace(r.str("condition "+rel, expr)); v {
			case "true":
			case "false", "":
				return nil
			default:
				r.fail(fmt.Errorf("condition %s: want true or false, got %q", rel, v))
				return nil
			}
		}
		outPath, rendered := strings.CutSuffix(rel, TemplateSuffix)
		if strings.Contains(outPath, "{{") {
			outPath = r.str("path "+rel, outPath)
		}
		if outPath == "" {
			return nil // a path that renders empty is skipped; its content is never read
		}
		clean := path.Clean(outPath)
		if path.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") {
			r.fail(fmt.Errorf("%s: path %q escapes the project", rel, outPath))
			return nil
		}
		// Writing into .git would plant hooks or config in the new repo.
		if slices.ContainsFunc(strings.Split(clean, "/"), IsGitDir) {
			r.fail(fmt.Errorf("%s: path %q is inside .git", rel, clean))
			return nil
		}
		if clean == AnswersPath {
			r.fail(fmt.Errorf("%s: %s is reserved", rel, AnswersPath))
			return nil
		}
		if seen[clean] {
			r.fail(fmt.Errorf("%s: duplicate output path %q", rel, clean))
			return nil
		}
		seen[clean] = true
		// Content is read only once the path is accepted, so a rejected or
		// skipped file spends none of the render's budget.
		content, err := fs.ReadFile(t.FS, p)
		if err != nil {
			return err
		}
		if rendered {
			content = []byte(r.str(rel, string(content)))
		} else {
			r.count(len(content))
		}
		exec := false
		if fi, err := fs.Stat(t.FS, p); err == nil && fi.Mode().Perm()&0o111 != 0 {
			exec = true
		}
		out.Files = append(out.Files, File{Path: clean, Content: content, Executable: exec})
		return nil
	})
	if walkErr != nil {
		return nil, walkErr
	}
	if r.err != nil {
		return nil, r.err
	}

	answers, err := json.MarshalIndent(Answers{Template: m.Name, Version: m.Version, Digest: t.Digest, Inputs: resolved}, "", "  ")
	if err != nil {
		return nil, err
	}
	out.Files = append(out.Files, File{Path: AnswersPath, Content: append(answers, '\n')})
	sort.Slice(out.Files, func(i, j int) bool { return out.Files[i].Path < out.Files[j].Path })
	return out, nil
}

// renderer keeps the first error so callers can render many strings and
// check once.
type renderer struct {
	funcs template.FuncMap
	data  map[string]any
	err   error
	// written is what this render has produced so far, against
	// MaxRenderedBytes.
	written int
}

// MaxRenderedBytes bounds one render's output, every file and field
// together: a template's loops, over inputs or constants, can otherwise
// write until the replica runs out of memory. It counts what is written,
// not values a template builds in variables, which only its author
// controls. It matches what a package may unpack to and what a bundle may
// hold.
const MaxRenderedBytes = 64 << 20

// errRenderTooLarge stops a render that writes past MaxRenderedBytes.
var errRenderTooLarge = fmt.Errorf("the rendered project is over %d bytes", MaxRenderedBytes)

// cappedWriter counts what a render writes, refusing past its budget;
// text/template stops at the first write that fails.
type cappedWriter struct {
	buf bytes.Buffer
	r   *renderer
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	if w.r.written+len(p) > MaxRenderedBytes {
		return 0, errRenderTooLarge
	}
	w.r.written += len(p)
	return w.buf.Write(p)
}

func (r *renderer) fail(err error) {
	if r.err == nil {
		r.err = err
	}
}

// count adds n bytes that a render produces without executing a template
// (a file copied as it is) to what it has written.
func (r *renderer) count(n int) {
	if r.written+n > MaxRenderedBytes {
		r.fail(errRenderTooLarge)
		return
	}
	r.written += n
}

func (r *renderer) str(name, text string) string {
	if r.err != nil {
		return text
	}
	if !strings.Contains(text, "{{") {
		r.count(len(text))
		return text
	}
	tpl := template.New(name).Option("missingkey=error")
	if r.funcs != nil {
		tpl = tpl.Funcs(r.funcs)
	}
	tpl, err := tpl.Parse(text)
	if err != nil {
		r.fail(fmt.Errorf("parse %s: %w", name, err))
		return ""
	}
	w := &cappedWriter{r: r}
	if err := tpl.Execute(w, r.data); err != nil {
		r.fail(fmt.Errorf("render %s: %w", name, err))
		return ""
	}
	return w.buf.String()
}

// Check renders t with sample inputs, so mistakes show up without real
// inputs. The samples are what a developer would most likely send: required
// inputs get their default or example (one of them is required), and
// optional inputs are left out, as they usually are (so they get their
// default, if any). The samples go through ResolveInputs like real inputs, every
// template string that a render would execute is executed, the rest are
// parsed, and then t is rendered in full. Without samples, everything is
// still parsed. It returns every problem, not just the first.
func Check(t *Template, funcs template.FuncMap) error {
	m := t.Manifest
	var errs []error
	given := map[string]any{}
	for i := range m.Inputs {
		in := &m.Inputs[i]
		switch {
		case in.Default != nil: // ResolveInputs applies it
		case in.Required && in.Example != nil:
			given[in.Name] = in.Example
		case in.Required && len(in.Enum) > 0:
			given[in.Name] = in.Enum[0]
		case in.Required:
			errs = append(errs, fmt.Errorf("input %q: required with no default; add an example (e.g. `example: ...`) so the template can be checked", in.Name))
		}
	}
	var samples map[string]any
	if len(errs) == 0 {
		var err error
		if samples, err = m.ResolveInputs(given); err != nil {
			errs = append(errs, fmt.Errorf("defaults and examples: %w", err))
		}
	}
	data := map[string]any{"_template": map[string]any{"name": m.Name, "version": m.Version, "digest": t.Digest}}
	maps.Copy(data, samples)

	// parse is defined first: exec falls back to it when there are no samples.
	var parse func(name, text string)
	exec := func(name, text string) string {
		if samples == nil {
			parse(name, text)
			return ""
		}
		r := &renderer{funcs: funcs, data: data}
		out := r.str(name, text)
		if r.err != nil {
			errs = append(errs, r.err)
		}
		return out
	}
	// Files the render would skip with these samples are only parsed: their
	// code may rely on values that only exist when they are included.
	parse = func(name, text string) {
		tpl := template.New(name)
		if funcs != nil {
			tpl = tpl.Funcs(funcs)
		}
		if _, err := tpl.Parse(text); err != nil {
			errs = append(errs, fmt.Errorf("parse %s: %w", name, err))
		}
	}

	exec("repo.name", m.Repo.Name)
	exec("repo.description", m.Repo.Description)
	for i, topic := range m.Repo.Topics {
		exec(fmt.Sprintf("repo.topics[%d]", i), topic)
	}
	for i, team := range m.Repo.Teams {
		exec(fmt.Sprintf("repo.teams[%d].name", i), team.Name)
	}
	included := map[string]bool{}
	for _, p := range slices.Sorted(maps.Keys(m.Conditions)) {
		included[p] = strings.TrimSpace(exec("condition "+p, m.Conditions[p])) == "true"
	}
	err := fs.WalkDir(t.FS, FilesDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel := strings.TrimPrefix(p, FilesDir+"/")
		if n := untrusted.Count(rel); n > 0 {
			errs = append(errs, fmt.Errorf("path %q has %d invisible or control character(s): rename it, so the file list a user confirms shows its real name", rel, n))
		}
		in := true
		if _, conditional := m.Conditions[rel]; conditional {
			in = included[rel]
		}
		// As in the render, the path renders without its suffix, so a
		// template whose path renders empty is skipped, not executed.
		if outPath := strings.TrimSuffix(rel, TemplateSuffix); strings.Contains(outPath, "{{") {
			if in {
				in = exec("path "+rel, outPath) != ""
			} else {
				parse("path "+rel, outPath)
			}
		}
		if strings.HasSuffix(rel, TemplateSuffix) {
			b, err := fs.ReadFile(t.FS, p)
			if err != nil {
				return err
			}
			if in {
				exec(rel, string(b))
			} else {
				parse(rel, string(b))
			}
		}
		return nil
	})
	if err != nil {
		errs = append(errs, err)
	}
	// Render once in full for the checks on its results: condition values,
	// reserved, duplicate and .git paths, the repo name and team slugs.
	if len(errs) == 0 && samples != nil {
		if _, err := renderResolved(t, samples, funcs); err != nil {
			errs = append(errs, err)
		}
	}
	errs = append(errs, checkText(m)...)
	return errors.Join(errs...)
}

// Warnings are what Check lets through but an author should hear about:
// string inputs used in a file path with neither a pattern nor an enum.
// Render refuses a path that escapes the project or reaches .git, but any
// other value lands in a file name as sent, so a slash makes directories
// and odd characters make names some systems can't check out. A path that
// doesn't parse is Check's to report, so it gives no warning here.
func Warnings(t *Template, funcs template.FuncMap) []string {
	open := map[string]bool{}
	for _, in := range t.Manifest.Inputs {
		if in.Type == TypeString && in.Pattern == "" && len(in.Enum) == 0 {
			open[in.Name] = true
		}
	}
	// A walk error is Check's to report; the paths before it still count.
	var paths []string
	_ = fs.WalkDir(t.FS, FilesDir, func(p string, _ fs.DirEntry, err error) error {
		if rel := strings.TrimPrefix(p, FilesDir+"/"); err == nil && p != FilesDir && strings.Contains(rel, "{{") {
			paths = append(paths, rel)
		}
		return err
	})
	first := map[string]string{} // input -> the first path using it
	for _, rel := range paths {
		tpl := template.New(rel)
		if funcs != nil {
			tpl = tpl.Funcs(funcs)
		}
		if _, err := tpl.Parse(strings.TrimSuffix(rel, TemplateSuffix)); err != nil {
			continue
		}
		used := map[string]bool{}
		inputsIn(tpl.Root, true, used)
		for name := range used {
			if _, seen := first[name]; open[name] && !seen {
				first[name] = rel
			}
		}
	}
	out := make([]string, 0, len(first))
	for _, name := range slices.Sorted(maps.Keys(first)) {
		out = append(out, fmt.Sprintf("input %q is used in the path %s but has no pattern or enum, so a caller's value becomes a file name as sent (a slash makes directories); add a pattern", name, first[name]))
	}
	return out
}

// rebindsToInputs is whether a with's pipe leaves dot as the inputs in its
// body: {{ with $ }}, or {{ with . }} where dot already was. A declaration
// ({{ with $x := . }}) still sets dot to the pipe's value, so it counts too.
func rebindsToInputs(pipe *parse.PipeNode, root bool) bool {
	if pipe == nil || len(pipe.Cmds) != 1 || len(pipe.Cmds[0].Args) != 1 {
		return false
	}
	switch a := pipe.Cmds[0].Args[0].(type) {
	case *parse.DotNode:
		return root
	case *parse.VariableNode:
		return len(a.Ident) == 1 && a.Ident[0] == "$"
	}
	return false
}

// inputsIn adds to used the names of the top-level fields node reads
// (.name, $.name), which are the inputs. root is whether dot is still the
// inputs there: range and with rebind it in their bodies (unless a with's
// pipe is the inputs again), so a .name there is a field of something else,
// while $.name still names an input.
func inputsIn(node parse.Node, root bool, used map[string]bool) {
	switch n := node.(type) {
	case *parse.ListNode:
		if n != nil {
			for _, c := range n.Nodes {
				inputsIn(c, root, used)
			}
		}
	case *parse.ActionNode:
		inputsIn(n.Pipe, root, used)
	case *parse.PipeNode:
		if n != nil {
			for _, c := range n.Cmds {
				inputsIn(c, root, used)
			}
		}
	case *parse.CommandNode:
		for _, a := range n.Args {
			inputsIn(a, root, used)
		}
	case *parse.FieldNode:
		if root {
			used[n.Ident[0]] = true
		}
	case *parse.VariableNode:
		if len(n.Ident) > 1 && n.Ident[0] == "$" {
			used[n.Ident[1]] = true
		}
	case *parse.ChainNode:
		inputsIn(n.Node, root, used)
	case *parse.IfNode:
		inputsIn(n.Pipe, root, used)
		inputsIn(n.List, root, used)
		inputsIn(n.ElseList, root, used)
	case *parse.RangeNode:
		inputsIn(n.Pipe, root, used)
		inputsIn(n.List, false, used)
		inputsIn(n.ElseList, root, used)
	case *parse.WithNode:
		inputsIn(n.Pipe, root, used)
		inputsIn(n.List, rebindsToInputs(n.Pipe, root), used)
		inputsIn(n.ElseList, root, used)
	case *parse.TemplateNode:
		inputsIn(n.Pipe, root, used)
	}
}

// IsGitDir reports whether a path element names .git on some filesystem,
// so a file under it would land in the repository's own .git: macOS and
// Windows ignore case, and Windows drops trailing dots and spaces (.GIT,
// ".git."); NTFS reads "name:stream" as a stream of name, so
// ".git::$INDEX_ALLOCATION" is .git's own directory; and its 8.3 short
// name is GIT~1. These are the spellings Git itself refuses (its
// core.protectNTFS). Render and bundle both use it, so they agree.
func IsGitDir(elem string) bool {
	f := FoldPath(elem)
	if name, _, ok := strings.Cut(f, ":"); ok {
		f = strings.TrimRight(name, ". ")
	}
	return f == ".git" || f == "git~1"
}

// FoldPath maps p to the name a case-insensitive filesystem sees: format
// characters dropped (HFS+ ignores some, such as U+200C), then Unicode case
// folding between NFC passes (APFS and HFS+ ignore normalization), then
// trailing dots and spaces trimmed from each element (Windows drops them).
// Format characters go first because one can sit between a letter and its
// combining mark, and only once it is gone does NFC see the pair. IsGitDir
// and bundle's collision check both use it, so they agree.
func FoldPath(p string) string {
	p = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, p)
	// A Caser isn't safe for concurrent use, so one per call.
	elems := strings.Split(norm.NFC.String(cases.Fold().String(norm.NFC.String(p))), "/")
	for i, e := range elems {
		elems[i] = strings.TrimRight(e, ". ")
	}
	return strings.Join(elems, "/")
}
