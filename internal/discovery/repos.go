package discovery

import (
	"errors"
	"fmt"
	"strings"

	"github.com/blakepettersson/feanor/internal/catalog"
)

// Filter says which listed repositories are recorded. Archived ones always
// are, as archived.
type Filter struct {
	// Forks also records forks, which are usually copies, not projects.
	Forks bool
	// SkipPrivate leaves out private and internal repositories: every caller
	// of Feanor sees what discovery records, until callers authenticate.
	SkipPrivate bool
}

// ghRepo is one repository as reposQuery returns it.
type ghRepo struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	URL             string `json:"url"`
	Description     string `json:"description"`
	IsArchived      bool   `json:"isArchived"`
	IsFork          bool   `json:"isFork"`
	Visibility      string `json:"visibility"` // PUBLIC, PRIVATE or INTERNAL
	PrimaryLanguage *struct {
		Name string `json:"name"`
	} `json:"primaryLanguage"`
	DefaultBranchRef *struct {
		Target struct {
			OID string `json:"oid"`
		} `json:"target"`
	} `json:"defaultBranchRef"` // nil for an empty repository
	RepositoryTopics struct {
		Nodes []struct {
			Topic struct {
				Name string `json:"name"`
			} `json:"topic"`
		} `json:"nodes"`
	} `json:"repositoryTopics"`
}

// observe turns a page of repositories into observations, leaving out what
// the filter excludes; a repository whose claims can't be made is left out
// and described in problems.
func observe(host, org string, repos []ghRepo, f Filter) (obs []catalog.Observation, problems []string) {
	obs = []catalog.Observation{}
	for _, r := range repos {
		if r.IsFork && !f.Forks || f.SkipPrivate && r.Visibility != "PUBLIC" {
			continue
		}
		o, err := observation(host, org, r)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", r.URL, err))
			continue
		}
		obs = append(obs, o)
	}
	return obs, problems
}

func observation(host, org string, r ghRepo) (catalog.Observation, error) {
	if r.ID == "" {
		return catalog.Observation{}, errors.New("no node ID")
	}
	o := catalog.Observation{ExternalID: host + ":" + r.ID, Namespace: org, Sources: []string{catalog.FromGitHubRepo}}
	add := func(attr string, v any) error {
		c, err := catalog.NewClaim(catalog.FromGitHubRepo, attr, v)
		o.Claims = append(o.Claims, c)
		return err
	}
	for attr, v := range map[string]string{catalog.AttrName: r.Name, catalog.AttrRepoURL: r.URL} {
		if err := add(attr, v); err != nil {
			return catalog.Observation{}, err
		}
	}
	if err := add(catalog.AttrArchived, r.IsArchived); err != nil {
		return catalog.Observation{}, err
	}
	// Optional facts: an unusable one is dropped, the repository kept.
	optional := func(attr string, v any) {
		if c, err := catalog.NewClaim(catalog.FromGitHubRepo, attr, v); err == nil {
			o.Claims = append(o.Claims, c)
		}
	}
	if d := strings.TrimSpace(r.Description); d != "" {
		optional(catalog.AttrDescription, d)
	}
	if r.PrimaryLanguage != nil && r.PrimaryLanguage.Name != "" {
		optional(catalog.AttrLanguage, r.PrimaryLanguage.Name)
	}
	var topics []string
	for _, t := range r.RepositoryTopics.Nodes {
		if t.Topic.Name != "" {
			topics = append(topics, t.Topic.Name)
		}
	}
	if len(topics) > 0 {
		optional(catalog.AttrTopics, topics)
	}
	if r.DefaultBranchRef != nil && r.DefaultBranchRef.Target.OID != "" {
		optional(catalog.AttrHead, r.DefaultBranchRef.Target.OID)
	}
	catalog.SortClaims(o.Claims)
	return o, nil
}
