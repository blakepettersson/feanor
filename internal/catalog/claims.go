package catalog

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/mod/semver"
)

// Every fact about a project is a claim: what one source says about one
// attribute, when that was first seen and when last confirmed. Sources never
// overwrite each other; Resolve picks each attribute's value by a fixed
// precedence, and the projects the tools return are that resolution. This
// file is the pure part; the stores keep claims beside projects.

// Confidence says what kind of fact a claim is. A closed set rather than a
// number, since nothing could justify 0.7 over 0.8.
const (
	// Declared: written down as a fact for this purpose (Feanor created
	// it, .feanor/answers.json, a catalog-info.yaml owner).
	Declared = "declared"
	// Observed: a system of record's own metadata (a repository's URL).
	Observed = "observed"
	// Inferred: a heuristic (the one team with admin is probably the owner).
	Inferred = "inferred"
)

// Claim sources.
const (
	FromUser             = "user"              // a person, through a tool
	FromFeanor           = "feanor"            // created or linked through Feanor
	FromGitHubAnswers    = "github.answers"    // the repository's .feanor/answers.json
	FromBackstage        = "backstage"         // the repository's catalog-info.yaml
	FromGitHubCodeowners = "github.codeowners" // the repository's CODEOWNERS
	FromGitHubRepo       = "github.repo"       // the repository's metadata
	FromGitHubTeams      = "github.teams"      // team permissions on the repository
)

// Claim attributes.
const (
	AttrName        = "name"        // a string
	AttrOwner       = "owner"       // a string
	AttrRepoURL     = "repo_url"    // a string
	AttrTemplate    = "template"    // a TemplateClaim
	AttrDescription = "description" // a string
	AttrLanguage    = "language"    // a string: the repository's primary language
	AttrTopics      = "topics"      // a []string
	AttrArchived    = "archived"    // a bool
	// AttrHead is the commit the repository's default branch points at, so
	// discovery re-reads its files only when it moved.
	AttrHead = "head" // a string
	// AttrOwnersByPath is the repository's CODEOWNERS rules, in file order,
	// for owners of a path (MatchCodeowners).
	AttrOwnersByPath = "owners_by_path" // a []CodeownersRule
)

// Bounds on claim values, which come from repositories anyone with push
// access writes. GitHub's own limits are lower (350-character descriptions,
// 20 topics of 50 characters), so these only stop what no source should send.
const (
	maxClaimString = 4096
	maxClaimTopics = 100
)

// sourceConfidence is each source's confidence: fixed by what the source
// is, so two claims from one source can't disagree on how sure they are.
var sourceConfidence = map[string]string{
	FromUser:             Declared,
	FromFeanor:           Declared,
	FromGitHubAnswers:    Declared,
	FromBackstage:        Declared,
	FromGitHubCodeowners: Declared,
	FromGitHubRepo:       Observed,
	FromGitHubTeams:      Inferred,
}

// precedence lists, for each attribute, the sources that may claim it,
// highest first. A live system of record beats Feanor's own record, which is
// what was true when Feanor created the project: a repository renamed in
// GitHub, an owner changed in CODEOWNERS, or answers.json rewritten by an
// upgrade is the newer fact. Feanor's record still beats inference.
var precedence = map[string][]string{
	AttrName:     {FromGitHubRepo, FromFeanor},
	AttrRepoURL:  {FromGitHubRepo, FromFeanor},
	AttrOwner:    {FromUser, FromBackstage, FromGitHubCodeowners, FromFeanor, FromGitHubTeams},
	AttrTemplate: {FromGitHubAnswers, FromFeanor},
	// What the repository says about itself; a person can still overrule it.
	AttrDescription:  {FromUser, FromBackstage, FromGitHubRepo},
	AttrLanguage:     {FromGitHubRepo},
	AttrTopics:       {FromGitHubRepo},
	AttrArchived:     {FromGitHubRepo},
	AttrHead:         {FromGitHubRepo},
	AttrOwnersByPath: {FromGitHubCodeowners},
}

// kinds is the Go type of each attribute's value, as %T prints it.
var kinds = map[string]string{
	AttrName: "string", AttrOwner: "string", AttrRepoURL: "string", AttrDescription: "string", AttrLanguage: "string",
	AttrHead: "string", AttrTemplate: "catalog.TemplateClaim", AttrTopics: "[]string", AttrArchived: "bool",
	AttrOwnersByPath: "[]catalog.CodeownersRule",
}

// conflicted are the attributes whose disagreements Resolve reports: the
// ones an agent acts on (whom to ask, what to upgrade from).
var conflicted = map[string]bool{AttrOwner: true, AttrTemplate: true}

// Claim is what one source says about one attribute of one project. Value
// is JSON, as stored.
type Claim struct {
	Attribute  string          `json:"attribute"`
	Source     string          `json:"source"`
	Value      json.RawMessage `json:"value"`
	Confidence string          `json:"confidence"`
	// ObservedAt is when this value was first seen from this source.
	ObservedAt time.Time `json:"observed_at"`
	// ConfirmedAt is when the source last said it, so a stale claim shows
	// without its value being rewritten.
	ConfirmedAt time.Time `json:"confirmed_at"`
}

// TemplateClaim is the value of a template claim: what .feanor/answers.json
// records.
type TemplateClaim struct {
	Name    string         `json:"name"`
	Version string         `json:"version"`
	Digest  string         `json:"digest"`
	Inputs  map[string]any `json:"inputs"`
}

// NewClaim is source's claim that a project's attribute is value, with the
// source's confidence and no times yet (ReplaceClaims sets them).
func NewClaim(source, attribute string, value any) (Claim, error) {
	if !slices.Contains(precedence[attribute], source) {
		return Claim{}, fmt.Errorf("source %q can't claim %q", source, attribute)
	}
	if got := fmt.Sprintf("%T", value); got != kinds[attribute] {
		return Claim{}, fmt.Errorf("a %s claim is a %s, not a %s", attribute, strings.TrimPrefix(kinds[attribute], "catalog."), strings.TrimPrefix(got, "catalog."))
	}
	switch v := value.(type) {
	case string:
		if strings.TrimSpace(v) == "" {
			return Claim{}, fmt.Errorf("%s claim from %s is empty", attribute, source)
		}
		if len(v) > maxClaimString {
			return Claim{}, fmt.Errorf("%s claim from %s is %d bytes; the limit is %d", attribute, source, len(v), maxClaimString)
		}
	case []string:
		if len(v) == 0 || len(v) > maxClaimTopics {
			return Claim{}, fmt.Errorf("%s claim from %s has %d entries; want 1 to %d", attribute, source, len(v), maxClaimTopics)
		}
		for _, e := range v {
			if strings.TrimSpace(e) == "" || len(e) > maxClaimString {
				return Claim{}, fmt.Errorf("%s claim from %s has an empty or oversized entry", attribute, source)
			}
		}
	case bool:
	case []CodeownersRule:
		v = slices.Clone(v) // normalised below, without changing the caller's
		value = v
		if len(v) == 0 || len(v) > MaxCodeownersRules {
			return Claim{}, fmt.Errorf("%s claim from %s has %d rules; want 1 to %d", attribute, source, len(v), MaxCodeownersRules)
		}
		for i, r := range v {
			if r.Pattern == "" || len(r.Pattern) > maxClaimString || len(r.Owners) > maxClaimTopics ||
				slices.ContainsFunc(r.Owners, func(o string) bool { return strings.TrimSpace(o) == "" || len(o) > maxClaimString }) {
				return Claim{}, fmt.Errorf("%s claim from %s: rule %d is empty or oversized", attribute, source, i+1)
			}
			// No owners is a rule too (it unsets them); one spelling of it.
			if r.Owners == nil {
				v[i].Owners = []string{}
			}
		}
	case TemplateClaim:
		if v.Name == "" {
			return Claim{}, fmt.Errorf("template claim from %s has no name", source)
		}
		// Feanor's own claim is a template it served, checked by the manifest
		// rules; holding it to these as well could fail a create after its
		// repository exists, or every later write of a project whose fields
		// echo another source's claim.
		if source != FromFeanor {
			if err := checkTemplateClaim(v); err != nil {
				return Claim{}, fmt.Errorf("template claim from %s: %w", source, err)
			}
		}
		// One spelling of "no inputs", so it compares equal to what was
		// stored before.
		if v.Inputs == nil {
			v.Inputs = map[string]any{}
		}
		value = v
	}
	b, err := json.Marshal(value)
	if err != nil {
		return Claim{}, fmt.Errorf("%s claim from %s: %w", attribute, source, err)
	}
	return Claim{Attribute: attribute, Source: source, Value: b, Confidence: sourceConfidence[source]}, nil
}

// A template claim from a repository comes from answers.json, which anyone
// with push access writes, and goes out to agents in every project listing:
// its fields are held to the shapes Feanor writes them in, and its inputs to
// a size far past any template's.
var (
	templateNameRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,127}$`) // templates' manifest name rule, bounded
	// templateDigestRe is the OCI digest grammar (algorithm:encoded).
	templateDigestRe = regexp.MustCompile(`^[a-z0-9]+(?:[+._-][a-z0-9]+)*:[a-zA-Z0-9=_-]{1,128}$`)
)

const maxTemplateInputs = 64 << 10

func checkTemplateClaim(t TemplateClaim) error {
	switch {
	case !templateNameRe.MatchString(t.Name):
		return fmt.Errorf("the name %.64q isn't a template name", t.Name)
	case t.Version != "" && !semver.IsValid("v"+strings.TrimPrefix(t.Version, "v")):
		return fmt.Errorf("the version %.64q isn't semver", t.Version)
	case t.Digest != "" && !templateDigestRe.MatchString(t.Digest):
		return fmt.Errorf("the digest %.64q isn't a digest", t.Digest)
	}
	b, err := json.Marshal(t.Inputs)
	if err != nil {
		return err
	}
	if len(b) > maxTemplateInputs {
		return fmt.Errorf("the inputs are %d bytes encoded; the limit is %d", len(b), maxTemplateInputs)
	}
	return nil
}

// FeanorClaims is what Feanor itself says about p: the fields it set when it
// created, registered or linked the project.
func FeanorClaims(p Project) ([]Claim, error) {
	var out []Claim
	var errs []error
	add := func(attribute string, value any) {
		c, err := NewClaim(FromFeanor, attribute, value)
		out = append(out, c)
		errs = append(errs, err)
	}
	add(AttrName, p.Name)
	// A blank owner is no claim: templates without an owner pattern let one
	// through, and registering the project must not fail on it.
	if strings.TrimSpace(p.Owner) != "" {
		add(AttrOwner, p.Owner)
	}
	// A draft has no repository yet.
	if p.RepoURL != "" {
		add(AttrRepoURL, p.RepoURL)
	}
	if p.TemplateName != "" {
		add(AttrTemplate, TemplateClaim{Name: p.TemplateName, Version: p.TemplateVersion, Digest: p.TemplateDigest, Inputs: p.Inputs})
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return out, nil
}

// ReplaceClaims returns a project's claims with source's replaced by next,
// as of now: what source says now is all it says, so an attribute it no
// longer claims is dropped, and other sources' claims are untouched. A claim
// whose value is unchanged keeps its ObservedAt; every claim in next is
// confirmed at now.
func ReplaceClaims(current []Claim, source string, next []Claim, now time.Time) ([]Claim, error) {
	prev := map[string]Claim{}
	out := make([]Claim, 0, len(current)+len(next))
	for _, c := range current {
		if c.Source == source {
			prev[c.Attribute] = c
		} else {
			out = append(out, c)
		}
	}
	seen := map[string]bool{}
	for _, c := range next {
		switch {
		case c.Source != source:
			return nil, fmt.Errorf("a %s claim from %s among %s's", c.Attribute, c.Source, source)
		case seen[c.Attribute]:
			return nil, fmt.Errorf("%s claims %s twice", source, c.Attribute)
		}
		seen[c.Attribute] = true
		c.ObservedAt, c.ConfirmedAt = now, now
		if p, ok := prev[c.Attribute]; ok && sameValue(p.Value, c.Value) {
			c.ObservedAt = p.ObservedAt
		}
		out = append(out, c)
	}
	SortClaims(out)
	return out, nil
}

// SortClaims orders claims by attribute, then precedence, so stores and
// tests see one order.
func SortClaims(cs []Claim) {
	slices.SortFunc(cs, func(a, b Claim) int {
		if c := strings.Compare(a.Attribute, b.Attribute); c != 0 {
			return c
		}
		if c := rank(a) - rank(b); c != 0 {
			return c
		}
		return strings.Compare(a.Source, b.Source)
	})
}

// rank is c's place in its attribute's precedence, or past the end for a
// source that may not claim it.
func rank(c Claim) int {
	ps := precedence[c.Attribute]
	if i := slices.Index(ps, c.Source); i >= 0 {
		return i
	}
	return len(ps)
}

// sameValue compares two JSON values by meaning: Postgres returns jsonb
// with its own key order, spacing and number spelling (1e+21 comes back as
// 1000000000000000000000). Numbers compare exactly, as rationals, since
// float64 would make distinct large integers (inputs) equal.
func sameValue(a, b json.RawMessage) bool {
	if bytes.Equal(a, b) {
		return true
	}
	x, errA := decodeExact(a)
	y, errB := decodeExact(b)
	if errA != nil || errB != nil {
		return false
	}
	return reflect.DeepEqual(x, y)
}

// DecodeValue decodes a claim's value for showing: one JSON value, numbers
// as json.Number, exact. It fails exactly when Resolve can't read the value
// to compare it, so a value shown is one Resolve compared.
func DecodeValue(b []byte) (any, error) {
	if _, err := decodeExact(b); err != nil {
		return nil, err
	}
	return decodeOne(b) // again: decodeExact rewrites numbers in place
}

func decodeOne(b []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing data after JSON value")
	}
	return v, nil
}

// decodeExact decodes one JSON value with each number as its exact
// rational in lowest terms, so equal numbers spelled differently match.
func decodeExact(b []byte) (any, error) {
	v, err := decodeOne(b)
	if err != nil {
		return nil, err
	}
	return exactNumbers(v)
}

// exactNumber is its own type so the number 1 never equals the string "1".
type exactNumber string

func exactNumbers(v any) (any, error) {
	switch v := v.(type) {
	case json.Number:
		r, ok := new(big.Rat).SetString(string(v))
		if !ok {
			return nil, fmt.Errorf("number %s", v)
		}
		return exactNumber(r.RatString()), nil
	case map[string]any:
		for k, e := range v {
			n, err := exactNumbers(e)
			if err != nil {
				return nil, err
			}
			v[k] = n
		}
	case []any:
		for i, e := range v {
			n, err := exactNumbers(e)
			if err != nil {
				return nil, err
			}
			v[i] = n
		}
	}
	return v, nil
}

// Conflict is a claim that disagrees with the one Resolve chose.
type Conflict struct {
	Attribute string `json:"attribute"`
	Chosen    Claim  `json:"chosen"`
	Other     Claim  `json:"other"`
}

// Resolution is the value chosen for each claimed attribute, and the
// disagreements behind the ones that matter.
type Resolution struct {
	Chosen    map[string]Claim
	Conflicts []Conflict
}

// Resolve picks each attribute's claim from the highest-precedence source
// that has one. Claims a source may not make are ignored: a newer release
// may know sources this one doesn't. Owner and template claims that
// disagree with the chosen one are listed as conflicts, highest first.
func Resolve(claims []Claim) Resolution {
	cs := slices.Clone(claims)
	SortClaims(cs)
	r := Resolution{Chosen: map[string]Claim{}, Conflicts: []Conflict{}}
	for _, c := range cs {
		if rank(c) == len(precedence[c.Attribute]) {
			continue
		}
		chosen, ok := r.Chosen[c.Attribute]
		if !ok {
			r.Chosen[c.Attribute] = c
			continue
		}
		if conflicted[c.Attribute] && !sameValue(chosen.Value, c.Value) {
			r.Conflicts = append(r.Conflicts, Conflict{Attribute: c.Attribute, Chosen: chosen, Other: c})
		}
	}
	return r
}

// Apply returns p with its claimed fields set to the chosen values. Name
// and repo URL keep p's value when nothing claims them (every project has
// them); every other field is cleared, since its last claim going (a
// CODEOWNERS or answers.json deleted) means no source says it any more. A
// value this release can't read keeps p's.
func (r Resolution) Apply(p Project) Project {
	for attr, field := range map[string]*string{AttrName: &p.Name, AttrRepoURL: &p.RepoURL} {
		var s string
		if c, ok := r.Chosen[attr]; ok && json.Unmarshal(c.Value, &s) == nil && s != "" {
			*field = s
		}
	}
	for attr, field := range map[string]*string{AttrOwner: &p.Owner, AttrDescription: &p.Description, AttrLanguage: &p.Language} {
		var s string
		if c, ok := r.Chosen[attr]; ok && json.Unmarshal(c.Value, &s) == nil {
			*field = s
		} else if !ok {
			*field = ""
		}
	}
	var topics []string
	if c, ok := r.Chosen[AttrTopics]; ok && json.Unmarshal(c.Value, &topics) == nil {
		p.Topics = topics
	} else if !ok {
		p.Topics = nil
	}
	var t TemplateClaim
	if c, ok := r.Chosen[AttrTemplate]; ok && json.Unmarshal(c.Value, &t) == nil && t.Name != "" {
		p.TemplateName, p.TemplateVersion, p.TemplateDigest, p.Inputs = t.Name, t.Version, t.Digest, t.Inputs
	} else if !ok && p.TemplateName != "" {
		p.TemplateName, p.TemplateVersion, p.TemplateDigest, p.Inputs = "", "", "", nil
	}
	// Archived is a state; a draft or a gone project keeps its own.
	var archived bool
	if c, ok := r.Chosen[AttrArchived]; ok && json.Unmarshal(c.Value, &archived) == nil {
		switch {
		case archived && p.State == "":
			p.State = StateArchived
		case !archived && p.State == StateArchived:
			p.State = ""
		}
	}
	return p
}

// PutProjectClaims is PutProject's decision, shared by the stores: given a
// project's current claims, p's fields become Feanor's claims, and the
// project stored is p resolved from all of its claims.
func PutProjectClaims(current []Claim, p Project, now time.Time) ([]Claim, Project, error) {
	mine, err := FeanorClaims(p)
	if err != nil {
		return nil, Project{}, err
	}
	mine = withoutEchoes(current, mine)
	claims, err := ReplaceClaims(current, FromFeanor, mine, now)
	if err != nil {
		return nil, Project{}, err
	}
	return claims, Resolve(claims).Apply(p), nil
}

// withoutEchoes drops from mine the values another source gave p. Callers
// put a project they read, which is resolved: a field carrying the chosen
// claim of another source wasn't changed by the caller, so Feanor's own
// earlier claim stays as it was (or stays absent), rather than becoming a
// copy that hides the disagreement and outlives the other source's claim.
// The limit: a caller that deliberately sets a field to the value another
// source already gives it is read as not changing it; a person's choice
// belongs in a user claim, which outranks them all.
func withoutEchoes(current, mine []Claim) []Claim {
	chosen := Resolve(current).Chosen
	prev := map[string]Claim{}
	for _, c := range current {
		if c.Source == FromFeanor {
			prev[c.Attribute] = c
		}
	}
	out := make([]Claim, 0, len(mine))
	for _, c := range mine {
		if w, ok := chosen[c.Attribute]; ok && w.Source != FromFeanor && sameValue(w.Value, c.Value) {
			old, ok := prev[c.Attribute]
			if !ok {
				continue
			}
			c.Value = old.Value
		}
		out = append(out, c)
	}
	return out
}
