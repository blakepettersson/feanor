// Package templates loads, validates and renders project templates.
//
// A template is a directory (later: an OCI artifact) containing:
//
//	feanor.yaml     the manifest: name, version, inputs, repo settings, conditions
//	files/         the project files. Files ending in .tmpl are rendered with
//	               text/template and the suffix is stripped; all other files are
//	               copied verbatim (so GitHub Actions' ${{ }} needs no escaping).
//
// Rendering is deterministic: given the same template digest and inputs it
// always produces the same files. Upgrades depend on this, so only hermetic
// template functions may be used (no time, randomness or environment).
package templates

import (
	"bytes"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"go.yaml.in/yaml/v3"

	"github.com/blakepettersson/feanor/internal/untrusted"
)

// Bounds on the manifest text list_templates shows, which is cut there and
// refused by Check: a title is a few words, a description a paragraph.
const (
	MaxTitle            = 200
	MaxDescription      = 2048
	MaxInputDescription = 1024
)

// MaxStringInput bounds a string input. Inputs are names, slugs and one-line
// descriptions; GitHub caps repo descriptions at 350 characters.
const MaxStringInput = 1024

// MaxIntInput bounds an int input either way: ports, counts and sizes fit,
// and a template looping over one (until, repeat) can't be made to build
// without end.
const MaxIntInput = 1_000_000

const (
	// ManifestFile is the manifest's file name at the template root.
	ManifestFile = "feanor.yaml"
	// LegacyManifestFile is still read when ManifestFile is absent. YAML is a
	// superset of JSON, so it parses the same way.
	LegacyManifestFile = "feanor.json"
	// FilesDir holds the files that make up a generated project.
	FilesDir = "files"
	// TemplateSuffix marks files whose content is rendered.
	TemplateSuffix = ".tmpl"
	// AnswersPath is written into every generated project. It records the
	// template, version, digest and inputs so the project can be upgraded and
	// rediscovered later (similar to Copier's answers file).
	AnswersPath = ".feanor/answers.json"
)

// InputType is the type of a template input.
type InputType string

const (
	TypeString InputType = "string"
	TypeBool   InputType = "bool"
	TypeInt    InputType = "int"
)

// Input describes one value the template needs from the user.
//
// Input is also part of list_templates' output, whose schema the MCP SDK
// derives from these tags, so it has no author-facing jsonschema tags: the
// descriptions editors show for feanor.yaml are set in ManifestSchema.
type Input struct {
	Name        string    `json:"name"`
	Type        InputType `json:"type"`
	Description string    `json:"description,omitempty"`
	Required    bool      `json:"required,omitempty"`
	Default     any       `json:"default,omitempty"`
	// Example illustrates a value for developers and agents; it is never a
	// value to submit. `feanor templates validate` renders required inputs
	// with it when there is no default.
	Example any      `json:"example,omitempty"`
	Pattern string   `json:"pattern,omitempty"`
	Enum    []string `json:"enum,omitempty"`

	re *regexp.Regexp
}

// RepoTemplate holds repository settings. String fields may use template syntax.
type RepoTemplate struct {
	Name        string         `json:"name" jsonschema:"The repository name, usually \"{{ .name }}\". Letters, digits, . _ and -; at most 100 characters."`
	Description string         `json:"description,omitempty" jsonschema:"One line; GitHub allows up to 350 characters."`
	Private     *bool          `json:"private,omitempty" jsonschema:"Defaults to true."`
	Topics      []string       `json:"topics,omitempty" jsonschema:"GitHub topics. A topic that renders empty is dropped."`
	Teams       []TeamTemplate `json:"teams,omitempty" jsonschema:"GitHub teams to give access to the new repository, which must be created in an org (--github-org). A team whose name renders empty is dropped."`
}

// TeamTemplate gives one GitHub team access to the new repository.
type TeamTemplate struct {
	Name       string `json:"name" jsonschema:"The team's slug, usually \"{{ .owner }}\". Lowercase letters, digits, - and _."`
	Permission string `json:"permission" jsonschema:"The team's role on the repository: pull, triage, push, maintain or admin."`
}

// teamPermissions are GitHub's repository roles for a team, least first.
var teamPermissions = []string{"pull", "triage", "push", "maintain", "admin"}

// Manifest is the parsed feanor.yaml.
type Manifest struct {
	Name        string       `json:"name" jsonschema:"The template name developers and agents ask for. Lowercase letters, digits and dashes."`
	Version     string       `json:"version" jsonschema:"Semver, such as 1.2.0 (a leading v is optional). Bump it on every change."`
	Title       string       `json:"title,omitempty" jsonschema:"Shown by list_templates."`
	Description string       `json:"description,omitempty" jsonschema:"Shown by list_templates: write it for the developer choosing a template."`
	Inputs      []Input      `json:"inputs,omitempty" jsonschema:"What the developer provides."`
	Repo        RepoTemplate `json:"repo" jsonschema:"The repository's settings. Fields may use template expressions."`
	// Conditions maps a path under files/ to a template expression. The file is
	// included only when the expression renders to "true".
	Conditions map[string]string `json:"conditions,omitempty" jsonschema:"Maps a path under files/ to an expression; the file is included only when it renders to true."`
}

var (
	identRe    = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	tmplNameRe = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
)

// IsInputName reports whether s may name an input: the rule the loader
// applies, for flags that declare inputs to check at the boundary.
func IsInputName(s string) bool { return identRe.MatchString(s) }

// ParseManifest decodes and validates a manifest, in YAML or JSON. Unknown
// and duplicate keys are errors, so a misspelt key fails loudly.
func ParseManifest(b []byte) (*Manifest, error) {
	// Valid JSON is decoded as JSON: YAML rejects some valid JSON (the \/
	// escape), and existing feanor.json files must keep loading.
	j := b
	if !json.Valid(b) {
		// yaml.v3 follows YAML 1.2: on/off/yes/no stay strings, and duplicate
		// keys are errors.
		docs := yaml.NewDecoder(bytes.NewReader(b))
		var doc any
		if err := docs.Decode(&doc); err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("parse manifest: %w", err)
		}
		for {
			var extra any
			err := docs.Decode(&extra)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("parse manifest: %w", err)
			}
			if extra != nil { // an empty document after a trailing --- is fine
				return nil, errors.New("parse manifest: more than one YAML document (a --- line); a manifest is one document")
			}
		}
		var err error
		if j, err = json.Marshal(doc); err != nil {
			return nil, fmt.Errorf("parse manifest: %w", err)
		}
	}
	// json/v2 matches keys exactly (v1 ignores case, so Title: would load)
	// and rejects duplicate keys, in JSON as in YAML.
	var m Manifest
	if err := jsonv2.Unmarshal(j, &m, jsonv2.RejectUnknownMembers(true)); err != nil {
		se, ok := errors.AsType[*jsonv2.SemanticError](err)
		if !ok {
			return nil, fmt.Errorf("parse manifest: %w", err)
		}
		field := strings.TrimPrefix(strings.ReplaceAll(string(se.JSONPointer), "/", "."), ".")
		if errors.Is(err, jsonv2.ErrUnknownName) {
			return nil, fmt.Errorf("parse manifest: unknown key %q (keys are lowercase, as documented)", field)
		}
		if field == "" {
			field = "the manifest"
		}
		if se.GoType != nil && se.JSONKind != 0 {
			got := se.JSONKind.String()
			switch se.JSONKind {
			case 't', 'f':
				got = "boolean"
			case '[':
				got = "array"
			case '{':
				got = "object"
			}
			msg := fmt.Sprintf("parse manifest: %s: want %s, got %s", field, se.GoType, got)
			if se.GoType.Kind() == reflect.String {
				msg += "; quote the value (YAML reads 1.10 as a number and true/false as booleans)"
			}
			return nil, errors.New(msg)
		}
		return nil, fmt.Errorf("parse manifest: %w", err)
	}
	if err := m.validate(); err != nil {
		return nil, fmt.Errorf("invalid manifest: %w", err)
	}
	return &m, nil
}

// manifestPath returns which manifest file fsys has.
func manifestPath(fsys fs.FS) (string, error) {
	_, errYAML := fs.Stat(fsys, ManifestFile)
	_, errJSON := fs.Stat(fsys, LegacyManifestFile)
	if errYAML != nil && errJSON != nil {
		if _, err := fs.Stat(fsys, "feanor.yml"); err == nil {
			return "", fmt.Errorf("found feanor.yml; name it %s", ManifestFile)
		}
		// Templates written before the project was renamed from Forge.
		for _, old := range []string{"forge.yaml", "forge.json", "forge.yml"} {
			if _, err := fs.Stat(fsys, old); err == nil {
				return "", fmt.Errorf("found %s: Forge is now called Feanor; rename it %s", old, ManifestFile)
			}
		}
	}
	switch {
	case errYAML == nil && errJSON == nil:
		return "", fmt.Errorf("both %s and %s exist; keep one", ManifestFile, LegacyManifestFile)
	case errYAML == nil:
		return ManifestFile, nil
	case errJSON == nil:
		return LegacyManifestFile, nil
	}
	return "", fmt.Errorf("no %s: %w", ManifestFile, fs.ErrNotExist)
}

// HasManifest reports whether dir looks like a template (it has a manifest).
func HasManifest(dir string) bool {
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return false
	}
	_, err := manifestPath(os.DirFS(dir))
	return err == nil || !errors.Is(err, fs.ErrNotExist)
}

func (m *Manifest) validate() error {
	var errs []error
	if !tmplNameRe.MatchString(m.Name) {
		errs = append(errs, fmt.Errorf("name %q must match %s", m.Name, tmplNameRe))
	}
	if m.Version == "" {
		errs = append(errs, errors.New("version is required"))
	} else if !ValidVersion(m.Version) {
		errs = append(errs, fmt.Errorf("version %q must be semver (e.g. 1.2.0)", m.Version))
	}
	if strings.TrimSpace(m.Repo.Name) == "" {
		errs = append(errs, errors.New("repo.name is required"))
	}
	for i, team := range m.Repo.Teams {
		if strings.TrimSpace(team.Name) == "" {
			errs = append(errs, fmt.Errorf("repo.teams[%d]: name is required", i))
		}
		if !slices.Contains(teamPermissions, team.Permission) {
			errs = append(errs, fmt.Errorf("repo.teams[%d]: permission %q must be one of %s", i, team.Permission, strings.Join(teamPermissions, ", ")))
		}
	}
	seen := map[string]bool{}
	for i := range m.Inputs {
		in := &m.Inputs[i]
		if !identRe.MatchString(in.Name) {
			errs = append(errs, fmt.Errorf("input %q: name must match %s", in.Name, identRe))
		}
		if seen[in.Name] {
			errs = append(errs, fmt.Errorf("input %q: duplicate name", in.Name))
		}
		seen[in.Name] = true
		switch in.Type {
		case TypeString, TypeBool, TypeInt:
		case "":
			in.Type = TypeString
		default:
			errs = append(errs, fmt.Errorf("input %q: unknown type %q", in.Name, in.Type))
		}
		if in.Pattern != "" {
			re, err := regexp.Compile(in.Pattern)
			if err != nil {
				errs = append(errs, fmt.Errorf("input %q: bad pattern: %w", in.Name, err))
			}
			in.re = re
		}
		for _, v := range []struct {
			field string
			value any
		}{{"default", in.Default}, {"example", in.Example}} {
			if v.value == nil {
				continue
			}
			c, err := in.coerce(v.value)
			if err != nil {
				errs = append(errs, fmt.Errorf("input %q: bad %s: %w", in.Name, v.field, err))
			} else if s, ok := c.(string); ok && s != "" {
				if len(in.Enum) > 0 && !slices.Contains(in.Enum, s) {
					errs = append(errs, fmt.Errorf("input %q: %s %q is not one of %s", in.Name, v.field, s, strings.Join(in.Enum, ", ")))
				}
				if in.re != nil && !in.re.MatchString(s) {
					errs = append(errs, fmt.Errorf("input %q: %s %q does not match %s", in.Name, v.field, s, in.Pattern))
				}
			}
		}
	}
	return errors.Join(errs...)
}

// InputError lists every problem with the supplied inputs at once, so an
// agent can fix them all in one retry.
type InputError struct {
	Problems []string
}

func (e *InputError) Error() string {
	return "invalid inputs: " + strings.Join(e.Problems, "; ")
}

// ResolveInputs applies defaults, coerces types and validates the given inputs.
func (m *Manifest) ResolveInputs(given map[string]any) (map[string]any, error) {
	known := map[string]*Input{}
	for i := range m.Inputs {
		known[m.Inputs[i].Name] = &m.Inputs[i]
	}
	var problems []string
	for k := range given {
		if _, ok := known[k]; !ok {
			problems = append(problems, fmt.Sprintf("%s: unknown input", k))
		}
	}

	out := make(map[string]any, len(m.Inputs))
	for i := range m.Inputs {
		in := &m.Inputs[i]
		raw, ok := given[in.Name]
		if !ok || raw == nil {
			switch {
			case in.Default != nil:
				raw = in.Default
			case in.Required:
				problems = append(problems, fmt.Sprintf("%s: required", in.Name))
				continue
			default:
				raw = in.zero()
			}
		}
		v, err := in.coerce(raw)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", in.Name, err))
			continue
		}
		if s, isStr := v.(string); isStr {
			if in.Required && s == "" {
				problems = append(problems, fmt.Sprintf("%s: required", in.Name))
				continue
			}
			if len(s) > MaxStringInput {
				problems = append(problems, fmt.Sprintf("%s: %d bytes, at most %d allowed", in.Name, len(s), MaxStringInput))
				continue
			}
			// Inputs land in files such as go.mod, CODEOWNERS and workflow YAML,
			// where a newline would let a value add lines of its own.
			if i := strings.IndexFunc(s, unicode.IsControl); i >= 0 {
				problems = append(problems, fmt.Sprintf("%s: control character %q at byte %d is not allowed; use a single line", in.Name, s[i], i))
				continue
			}
			if in.re != nil && (s != "" || in.Required) && !in.re.MatchString(s) {
				problems = append(problems, fmt.Sprintf("%s: %q does not match %s", in.Name, s, in.Pattern))
				continue
			}
			if len(in.Enum) > 0 && (s != "" || in.Required) && !slices.Contains(in.Enum, s) {
				problems = append(problems, fmt.Sprintf("%s: %q is not one of %s", in.Name, s, strings.Join(in.Enum, ", ")))
				continue
			}
		}
		out[in.Name] = v
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		return nil, &InputError{Problems: problems}
	}
	return out, nil
}

func (in *Input) zero() any {
	switch in.Type {
	case TypeBool:
		return false
	case TypeInt:
		return 0
	default:
		return ""
	}
}

func (in *Input) coerce(v any) (any, error) {
	switch in.Type {
	case TypeBool:
		switch x := v.(type) {
		case bool:
			return x, nil
		case string:
			b, err := strconv.ParseBool(x)
			if err != nil {
				return nil, fmt.Errorf("want a boolean, got %q", x)
			}
			return b, nil
		}
		return nil, fmt.Errorf("want a boolean, got %T", v)
	case TypeInt:
		var n int64
		switch x := v.(type) {
		case int:
			n = int64(x)
		case int64:
			n = x
		case float64: // JSON numbers
			if x != math.Trunc(x) || math.Abs(x) > MaxIntInput {
				return nil, fmt.Errorf("want an integer from %d to %d, got %s", -MaxIntInput, MaxIntInput, strconv.FormatFloat(x, 'f', -1, 64))
			}
			n = int64(x)
		case string:
			var err error
			if n, err = strconv.ParseInt(x, 10, 64); errors.Is(err, strconv.ErrRange) {
				return nil, fmt.Errorf("want an integer from %d to %d, got %s", -MaxIntInput, MaxIntInput, echo(x))
			} else if err != nil {
				return nil, fmt.Errorf("want an integer, got %s", echo(x))
			}
		default:
			return nil, fmt.Errorf("want an integer, got %T", v)
		}
		if n < -MaxIntInput || n > MaxIntInput {
			return nil, fmt.Errorf("want an integer from %d to %d, got %d", -MaxIntInput, MaxIntInput, n)
		}
		return int(n), nil
	default:
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("want a string, got %T", v)
		}
		return s, nil
	}
}

// maxEcho bounds how much of a rejected value an error repeats: enough to
// recognise it, not the megabytes a caller may have sent.
const maxEcho = 32

// echo is s quoted and cut to maxEcho runes, marked outside the quotes
// when cut so the reader doesn't take the prefix for the whole value.
func echo(s string) string {
	n := 0
	for i := range s {
		if n == maxEcho {
			return strconv.Quote(s[:i]) + "..."
		}
		n++
	}
	return strconv.Quote(s)
}

// checkText reports manifest text an agent and its user would read
// differently, because it holds characters the user can't see
// (untrusted.Hidden), and text longer than list_templates shows.
func checkText(m *Manifest) []error {
	var errs []error
	text := func(field, s string, limit int) {
		if n := untrusted.Count(s); n > 0 {
			errs = append(errs, fmt.Errorf("%s has %d invisible or control character(s) (such as bidirectional overrides, zero-width or tag characters): remove them, so agents read what users see", field, n))
		}
		if limit > 0 && len(s) > limit {
			errs = append(errs, fmt.Errorf("%s is %d bytes, over %d: list_templates shows only the first %d", field, len(s), limit, limit))
		}
	}
	// A rule the server applies to what agents send (pattern, enum value,
	// default) is shown only as it is, so list_templates leaves out one it
	// would have to change: refuse those it would.
	rule := func(field, s string) {
		text(field, s, 0)
		if len(s) > MaxStringInput {
			errs = append(errs, fmt.Errorf("%s is %d bytes, over %d: list_templates leaves it out", field, len(s), MaxStringInput))
		}
		if strings.ContainsAny(s, "  ") {
			errs = append(errs, fmt.Errorf("%s has a line or paragraph separator (U+2028, U+2029): remove it, or list_templates can't show it", field))
		}
	}
	text("title", m.Title, MaxTitle)
	text("description", m.Description, MaxDescription)
	for _, in := range m.Inputs {
		field := fmt.Sprintf("input %q", in.Name)
		text(field+" description", in.Description, MaxInputDescription)
		rule(field+" pattern", in.Pattern)
		for _, e := range in.Enum {
			rule(field+" enum value", e)
		}
		if s, ok := in.Example.(string); ok {
			text(field+" example", s, 0)
		}
		if s, ok := in.Default.(string); ok {
			rule(field+" default", s)
		}
	}
	return errs
}
