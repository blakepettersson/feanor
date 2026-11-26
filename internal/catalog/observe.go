package catalog

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Discovery writes what connectors observe in git hosts. A repository is
// matched to its project by ExternalID, or, the first time, by the URL of a
// project Feanor created there; otherwise it becomes a new discovered
// project. This file is the pure part; the stores apply it a page at a time.

// Observation is what a connector saw of one repository: everything each
// of Sources says about it. A source listed with no claims says nothing any
// more (a file deleted), so its earlier claims go; a source not listed is
// left as it was (a file not read this time).
type Observation struct {
	ExternalID string
	Namespace  string
	Sources    []string
	Claims     []Claim
}

// ObserveResult is what a store did with a page of observations.
type ObserveResult struct {
	Skipped []Skipped
	// Linked are drafts the page claimed: repositories pushed from a
	// client provider's delivery, recognised by their answers.json.
	Linked []Project
}

// Skipped is an observed repository a store didn't record, and why.
type Skipped struct {
	ExternalID string `json:"external_id"`
	Name       string `json:"name"`
	Reason     string `json:"reason"`
}

// Scan is one connector's pass over one namespace.
type Scan struct {
	Connector string
	Namespace string
	Source    string // the source of the claims it wrote
	// ExternalIDPrefix is what the external IDs of its host's repositories
	// start with ("github.com:"), so marking gone stays within this host:
	// two connectors can scan namespaces of the same name on different
	// hosts, with the same claim source.
	ExternalIDPrefix string
	StartedAt        time.Time
	FinishedAt       time.Time
	// Complete is whether every repository in the namespace was listed. A
	// scan that stopped early proves nothing about what it didn't reach.
	Complete bool
}

// discoveredBy is CreatedBy for a project discovery added.
const discoveredBy = "discovery"

// ScanTimes is when a connector last scanned a namespace: Attempted by
// any scan, finished or cut short, and Completed by a complete one. Zero
// when there is none.
type ScanTimes struct {
	Attempted, Completed time.Time
}

// ObserveProject is the project and claims to store for o: existing is the
// project it matched (nil for a new one, which gets id) and current its
// claims. Being observed means the repository is there, so a gone project
// comes back.
func ObserveProject(existing *Project, current []Claim, o Observation, id string, now time.Time) (Project, []Claim, error) {
	if o.ExternalID == "" {
		return Project{}, nil, errors.New("an observed repository needs its external ID")
	}
	claims := current
	if existing != nil && len(current) == 0 {
		// A row with no claims was written by a release before claims (one
		// still running beside this one in a rolling deploy): its fields are
		// Feanor's record, so they stay claimed rather than cleared by Apply.
		seed, err := FeanorClaims(*existing)
		if err != nil {
			return Project{}, nil, err
		}
		if claims, err = ReplaceClaims(nil, FromFeanor, seed, existing.CreatedAt); err != nil {
			return Project{}, nil, err
		}
	}
	for _, src := range o.Sources {
		var mine []Claim
		for _, c := range o.Claims {
			if c.Source == src {
				mine = append(mine, c)
			}
		}
		var err error
		if claims, err = ReplaceClaims(claims, src, mine, now); err != nil {
			return Project{}, nil, err
		}
	}
	for _, c := range o.Claims {
		if !slices.Contains(o.Sources, c.Source) {
			return Project{}, nil, fmt.Errorf("repository %s: a %s claim from %s, which the observation doesn't list", o.ExternalID, c.Attribute, c.Source)
		}
	}
	p := Project{ID: id, Source: SourceDiscovered, CreatedBy: discoveredBy, CreatedAt: now}
	if existing != nil {
		p = *existing
	}
	switch p.State {
	case StateGone:
		p.State = ""
	case StateClient: // a draft this repository claims (ClaimsDraft)
		p.State, p.DraftExpiresAt = "", nil
	}
	p.Namespace, p.ExternalID = o.Namespace, o.ExternalID
	p = Resolve(claims).Apply(p)
	if p.Name == "" {
		return Project{}, nil, fmt.Errorf("repository %s has no name claim", o.ExternalID)
	}
	return p, claims, nil
}

// ClaimsDraft reports whether o is the repository a draft was pushed to:
// its answers.json names the draft's template, version, digest and inputs,
// the comparison link_repo makes. draftClaims are the draft's own.
func ClaimsDraft(draft Project, draftClaims []Claim, o Observation, now time.Time) bool {
	if draft.State != StateClient || draft.Expired(now) {
		return false
	}
	var answers, mine *Claim
	for i, c := range o.Claims {
		if c.Source == FromGitHubAnswers && c.Attribute == AttrTemplate {
			answers = &o.Claims[i]
		}
	}
	for i, c := range draftClaims {
		if c.Source == FromFeanor && c.Attribute == AttrTemplate {
			mine = &draftClaims[i]
		}
	}
	return answers != nil && mine != nil && sameValue(answers.Value, mine.Value)
}

// ObservedName is the name o claims for its repository, for checking it
// against other projects' names before writing.
func ObservedName(o Observation) string { return observedString(o, AttrName) }

// ObservedURL is the repository URL o claims, used to match a project Feanor
// created before discovery first saw its repository.
func ObservedURL(o Observation) string { return observedString(o, AttrRepoURL) }

func observedString(o Observation, attr string) string {
	var s string
	if i := slices.IndexFunc(o.Claims, func(c Claim) bool { return c.Attribute == attr }); i >= 0 {
		_ = json.Unmarshal(o.Claims[i].Value, &s)
	}
	return s
}

// Absorb is PutProject's answer to p's name being held by holder. When
// holder is p's own repository, recorded by a discovery scan that reached it
// between Feanor creating the repository and registering it, p takes it
// over: absorbed is p with holder's external ID and namespace, and extra
// is holder's claims from other sources, for AddClaims once p's own are
// made; the store then removes holder. ok is false for any other holder,
// which is a real name clash.
func Absorb(p Project, holder Project, holderClaims []Claim) (absorbed Project, extra []Claim, ok bool) {
	if holder.Source != SourceDiscovered || !SameRepoURL(holder.RepoURL, p.RepoURL) ||
		p.ExternalID != "" && p.ExternalID != holder.ExternalID {
		return p, nil, false
	}
	for _, c := range holderClaims {
		if c.Source != FromFeanor {
			extra = append(extra, c)
		}
	}
	p.ExternalID, p.Namespace = holder.ExternalID, holder.Namespace
	return p, extra, true
}

// AddClaims adds extra to a project's claims, keeping a claim it already
// has for the same attribute and source, and resolves p again. Added after
// Feanor's claims are made (PutProjectClaims), so they are not taken for
// echoes of what p says.
func AddClaims(p Project, claims, extra []Claim) ([]Claim, Project) {
	have := map[[2]string]bool{}
	for _, c := range claims {
		have[[2]string{c.Attribute, c.Source}] = true
	}
	out := slices.Clone(claims)
	for _, c := range extra {
		if !have[[2]string{c.Attribute, c.Source}] {
			out = append(out, c)
		}
	}
	SortClaims(out)
	return out, Resolve(out).Apply(p)
}

// NameTaken is why an observed repository was skipped. Project names are
// unique across namespaces until the catalog keys them by namespace too.
func NameTaken(name, holder string) string {
	return fmt.Sprintf("the name %q is taken by project %s", name, holder)
}

// GoneBefore is the cutoff for marking scan's namespace gone, given the
// connector's earlier complete scans of it: a project whose claims from
// scan.Source were last confirmed before the previous complete scan started
// was missing from that scan and from this one. ok is false when there is
// no cutoff: this scan is incomplete, or it is the first complete one.
func GoneBefore(scan Scan, earlier []Scan) (cutoff time.Time, ok bool) {
	if !scan.Complete {
		return time.Time{}, false
	}
	for _, s := range earlier {
		if s.Complete && s.Connector == scan.Connector && s.Namespace == scan.Namespace &&
			s.StartedAt.Before(scan.StartedAt) && s.StartedAt.After(cutoff) {
			cutoff, ok = s.StartedAt, true
		}
	}
	return cutoff, ok
}

// SameRepoURL compares repository URLs the way git hosts do: without case
// or trailing slashes (as the Postgres store's lower(rtrim(repo_url, '/'))).
func SameRepoURL(a, b string) bool {
	return a != "" && strings.EqualFold(strings.TrimRight(a, "/"), strings.TrimRight(b, "/"))
}
