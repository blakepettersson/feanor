package mcpserver

import (
	"errors"
	"fmt"
	"strings"

	"github.com/blakepettersson/feanor/internal/catalog"
	"github.com/blakepettersson/feanor/internal/untrusted"
)

// The decisions get_context_for makes, as pure functions: what a ref names,
// which project it matches, and what is said about the one found. The
// handler is the shell that reads the catalog.

// repoRef is a get_context_for ref (a repository URL in any remote form,
// owner/repo, or a project name) as lowercase path segments, the last being
// the name. Only owner/repo is compared, since hosts vary between remote
// forms (github.com vs ssh.github.com:443), as do schemes, userinfo and
// ports.
type repoRef []string

// segments reduces s (https, ssh://, scp-style, with userinfo or a port, a
// trailing slash or .git) to lowercase path segments.
func segments(s string) []string {
	s = strings.TrimSuffix(strings.TrimSuffix(strings.ToLower(strings.TrimSpace(s)), "/"), ".git")
	return strings.Split(strings.ReplaceAll(s, ":", "/"), "/")
}

// parseRef reads a ref; one that names nothing is an error.
func parseRef(s string) (repoRef, error) {
	r := repoRef(segments(s))
	if r.name() == "" {
		return nil, errors.New("ref is empty: pass a repository URL (e.g. the output of `git remote get-url origin`), owner/repo, or a project name")
	}
	return r, nil
}

func (r repoRef) name() string { return r[len(r)-1] }

// matches reports whether a project of r's name at repoURL is the one r
// means: any, for a bare name; otherwise only one whose URL has r's owner,
// so evil/my-svc doesn't find acme/my-svc.
func (r repoRef) matches(repoURL string) bool {
	if len(r) == 1 {
		return true
	}
	url := segments(repoURL)
	return len(url) >= 2 && url[len(url)-2] == r[len(r)-2]
}

// contextPath is a get_context_for path as matched against CODEOWNERS:
// relative to the repository root, and bounded, since matching costs about
// its length per rule.
func contextPath(p string) (string, error) {
	p = strings.TrimPrefix(strings.TrimSpace(p), "./")
	if len(p) > catalog.MaxCodeownersPath {
		return "", fmt.Errorf("path is over %d bytes: pass a path relative to the repository root", catalog.MaxCodeownersPath)
	}
	return p, nil
}

// contextOf is what get_context_for says about a found project: its claims'
// conflicts, and path's owners when a path was asked for.
func contextOf(p catalog.Project, claims []catalog.Claim, path string) contextOut {
	dto := toDTO(p)
	out := contextOut{Found: true, Project: &dto}
	if cs := conflictDTOs(claims); len(cs) > 0 {
		out.Conflicts = cs
	}
	if path == "" {
		return out
	}
	o, ok := catalog.OwnersOf(claims, path)
	if !ok {
		out.Hint = "No CODEOWNERS rules are recorded for this repository that this server can read (none in it, or discovery hasn't read it yet), so the project's owner is who to ask about " + path + "."
		return out
	}
	// The rule is the repository's CODEOWNERS, cleaned as toDTO cleans.
	owners := make([]string, len(o.Rule.Owners))
	for i, w := range o.Rule.Owners {
		owners[i] = untrusted.Line(w, maxShownField)
	}
	out.PathOwners = &pathOwnersDTO{Path: path, Owners: owners, Rule: untrusted.Line(o.Rule.Pattern, maxShownField), Source: o.Source}
	return out
}
