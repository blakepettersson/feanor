package catalog

import (
	"maps"
	"slices"
	"strings"
	"time"
)

// The decisions the stores' writes make, as pure functions over what a
// store gathered: both stores apply the same plan, MemoryStore to its maps
// and the Postgres store in a few statements, so the two can't drift apart.

// ObservePlan is what recording a page of observations does.
type ObservePlan struct {
	// Writes are the projects to write, in page order: a store applying them
	// in order frees a renamed project's old name before a later write takes
	// it. A project written twice appears twice; the later write wins.
	Writes []ObserveWrite
	// Confirm are the projects skipped for their new name whose claims from
	// these sources are confirmed at the page's time: the repository is
	// still there, so it mustn't be marked gone.
	Confirm []Confirm
	Result  ObserveResult
}

// ObserveWrite is one project and its claims after an observation.
type ObserveWrite struct {
	Project Project
	Claims  []Claim
	// Sources are those whose claims changed, for a store that writes
	// claims source by source: the observation's, plus FromFeanor when
	// ObserveProject seeded Feanor's claims for a row that had none.
	Sources []string
}

// Confirm is a project whose claims from Sources are confirmed.
type Confirm struct {
	ProjectID string
	Sources   []string
}

// PlanObserve decides what recording page does, given found (every project
// a page's observation could be: by external ID, by URL, or holding its
// name) and their claims by project ID. Each observation is matched to its
// project (by external ID, then the URL of a project Feanor created before
// discovery saw it), else to a live draft holding its name that it claims
// (ClaimsDraft), else becomes a new project with newID's ID; and is skipped
// when another live project holds its name. Later observations see earlier
// ones' writes. found and claims are not modified.
func PlanObserve(found []Project, claims map[string][]Claim, page []Observation, now time.Time, newID func() string) (ObservePlan, error) {
	projects := make([]Project, len(found))
	copy(projects, found)
	current := make(map[string][]Claim, len(claims))
	maps.Copy(current, claims)
	plan := ObservePlan{Result: ObserveResult{Skipped: []Skipped{}, Linked: []Project{}}}
	for _, o := range page {
		existing := matchObserved(projects, o)
		if existing == nil {
			name := ObservedName(o)
			if i := slices.IndexFunc(projects, func(p Project) bool {
				return strings.EqualFold(p.Name, name) && ClaimsDraft(p, current[p.ID], o, now)
			}); i >= 0 {
				existing = &projects[i]
			}
		}
		var id string
		if existing != nil {
			id = existing.ID
		} else {
			id = newID()
		}
		p, cs, err := ObserveProject(existing, current[id], o, id, now)
		if err != nil {
			return ObservePlan{}, err
		}
		if other := liveHolder(projects, p.Name, p.ID, now); other != "" {
			plan.Result.Skipped = append(plan.Result.Skipped, Skipped{ExternalID: o.ExternalID, Name: p.Name, Reason: NameTaken(p.Name, other)})
			if existing != nil {
				plan.Confirm = append(plan.Confirm, Confirm{ProjectID: existing.ID, Sources: slices.Clone(o.Sources)})
			}
			continue
		}
		if existing != nil && existing.State == StateClient {
			plan.Result.Linked = append(plan.Result.Linked, p)
		}
		sources := slices.Clone(o.Sources)
		if existing != nil && len(current[id]) == 0 {
			sources = append(sources, FromFeanor) // ObserveProject seeded these
		}
		plan.Writes = append(plan.Writes, ObserveWrite{Project: p, Claims: cs, Sources: sources})
		// Later observations see this write: its new name taken, any old
		// one freed, its claims current.
		if existing != nil {
			*existing = p
		} else {
			projects = append(projects, p)
		}
		current[id] = cs
	}
	return plan, nil
}

// matchObserved is o's project among projects: by external ID, or else the
// project Feanor created at o's URL before discovery saw it (a draft has no
// URL of its own to match; it is claimed by its answers instead).
func matchObserved(projects []Project, o Observation) *Project {
	url := ObservedURL(o)
	var byURL *Project
	for i, p := range projects {
		if p.ExternalID == o.ExternalID {
			return &projects[i]
		}
		if p.ExternalID == "" && p.State != StateClient && SameRepoURL(p.RepoURL, url) {
			byURL = &projects[i]
		}
	}
	return byURL
}

// liveHolder is the ID of a live project other than id named name, or "".
func liveHolder(projects []Project, name, id string, now time.Time) string {
	for _, p := range projects {
		if p.ID != id && !p.Expired(now) && strings.EqualFold(p.Name, name) {
			return p.ID
		}
	}
	return ""
}

// PutPlan is what writing a project through PutProject does.
type PutPlan struct {
	Project Project
	Claims  []Claim
	// Sources are those whose claims changed: FromFeanor, plus the sources
	// of claims taken over from an absorbed project.
	Sources []string
	// Absorbed is the ID of the discovered project Project took over (its
	// own repository, recorded before Feanor linked it), to delete; "" when
	// none.
	Absorbed string
}

// PlanPut decides what writing p does, given its current claims and the
// other projects holding its name (with their claims by ID): a discovered
// project that is p's own repository is absorbed (Absorb), and p's Feanor
// claims are replaced (PutProjectClaims). Whether another holder makes the
// name taken is the store's to enforce, as its unique name index does.
func PlanPut(p Project, current []Claim, holders []Project, holderClaims map[string][]Claim, now time.Time) (PutPlan, error) {
	var extra []Claim
	absorbed := ""
	for _, h := range holders {
		if h.ID == p.ID || !strings.EqualFold(h.Name, p.Name) {
			continue
		}
		if a, theirs, ok := Absorb(p, h, holderClaims[h.ID]); ok {
			p, extra, absorbed = a, theirs, h.ID
		}
	}
	claims, p, err := PutProjectClaims(current, p, now)
	if err != nil {
		return PutPlan{}, err
	}
	claims, p = AddClaims(p, claims, extra)
	sources := []string{FromFeanor}
	for _, c := range extra {
		if !slices.Contains(sources, c.Source) {
			sources = append(sources, c.Source)
		}
	}
	return PutPlan{Project: p, Claims: claims, Sources: sources, Absorbed: absorbed}, nil
}

// MissedScan reports whether p is gone after scan, given the cutoff
// GoneBefore returned: one of scan's namespace and connector (by external
// ID prefix), not already gone or a draft, whose name claim from scan's
// source was last confirmed before cutoff. The Postgres store's FinishScan
// is the same rule in SQL.
func MissedScan(p Project, claims []Claim, scan Scan, cutoff time.Time) bool {
	if p.Namespace != scan.Namespace || p.State == StateGone || p.State == StateClient || !strings.HasPrefix(p.ExternalID, scan.ExternalIDPrefix) {
		return false
	}
	return slices.ContainsFunc(claims, func(c Claim) bool {
		return c.Source == scan.Source && c.Attribute == AttrName && c.ConfirmedAt.Before(cutoff)
	})
}
