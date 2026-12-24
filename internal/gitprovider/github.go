package gitprovider

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/blakepettersson/feanor/internal/safehttp"
	"github.com/blakepettersson/feanor/internal/templates"
)

// GitHub creates repositories through the REST API using only the standard
// library. MVP: one token (a personal token locally, a GitHub App or bot
// token in-cluster). Later the token comes from the caller's identity.
type GitHub struct {
	BaseURL string // default https://api.github.com; set for GitHub Enterprise
	Token   string
	Org     string // empty creates under the token's user
	Client  *http.Client
}

func (g GitHub) Describe() Description {
	if g.Org == "" {
		return Description{Kind: "github", Where: "GitHub repositories in the token's own account"}
	}
	return Description{Kind: "github", Where: "GitHub repositories in the " + g.Org + " org"}
}

// noOrgTeamsWarning says that team access isn't applied, if spec has teams
// and the repository goes to a user account, which has none.
func (g GitHub) noOrgTeamsWarning(spec templates.RepoSpec) []string {
	if len(spec.Teams) == 0 || g.Org != "" {
		return nil
	}
	return []string{"team access (" + templates.TeamList(spec.Teams) + ") is not applied: the repository goes to a user account, which has no teams; configure the provider with an org to create repos there"}
}

// Plan says where the repository would go. It makes no GitHub calls, so a
// preview stays fast; the team lookups happen when creating.
func (g GitHub) Plan(_ context.Context, spec templates.RepoSpec, _ []templates.File, opts Options) (Destination, error) {
	if opts.Directory != "" {
		return Destination{}, errors.New("directory applies only to a local or client provider; GitHub repositories have no directory")
	}
	owner := g.Org
	if owner == "" {
		owner = "the token's account"
	}
	warnings := g.noOrgTeamsWarning(spec)
	if warnings == nil {
		warnings = []string{}
	}
	return Destination{Location: owner + "/" + spec.Name, Warnings: warnings}, nil
}

func (g GitHub) CreateRepository(ctx context.Context, spec templates.RepoSpec, files []templates.File, opts Options) (Repository, error) {
	if opts.Directory != "" {
		return Repository{}, errors.New("directory applies only to a local or client provider; GitHub repositories have no directory")
	}
	if g.Token == "" {
		return Repository{}, errors.New("github: no token configured (set GITHUB_TOKEN)")
	}
	// A user account has no teams: the repo is still created, and the agent
	// is told the template's team access wasn't applied.
	warnings := g.noOrgTeamsWarning(spec)
	if warnings != nil {
		spec.Teams = nil
	}
	// Checked before anything is created: a team that doesn't exist (often a
	// typo in the owner input) must not leave a half-set-up repository.
	if err := g.checkTeams(ctx, spec.Teams); err != nil {
		return Repository{}, err
	}

	// 1. Create the repo with an initial commit so a default branch exists.
	createPath := "/user/repos"
	if g.Org != "" {
		createPath = "/orgs/" + url.PathEscape(g.Org) + "/repos"
	}
	var repo struct {
		FullName      string `json:"full_name"`
		HTMLURL       string `json:"html_url"`
		DefaultBranch string `json:"default_branch"`
	}
	status, err := g.do(ctx, http.MethodPost, createPath, map[string]any{
		"name":        spec.Name,
		"description": spec.Description,
		"private":     spec.Private,
		"auto_init":   true,
	}, &repo)
	if err := createFailure(status, err, spec.Name); err != nil {
		return Repository{}, err
	}
	out := Repository{FullName: repo.FullName, URL: repo.HTMLURL, Warnings: warnings}
	base := "/repos/" + repo.FullName

	// 2. Find the initial commit (auto_init can take a moment to appear).
	var ref struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	for attempt := 0; ; attempt++ {
		status, err = g.do(ctx, http.MethodGet, base+"/git/ref/heads/"+repo.DefaultBranch, nil, &ref)
		if err == nil {
			break
		}
		wait, again := branchRetry(attempt, status)
		if !again {
			return out, fmt.Errorf("repo %s created, but reading its default branch failed: %w", repo.FullName, err)
		}
		select {
		case <-ctx.Done():
			return out, ctx.Err()
		case <-time.After(wait):
		}
	}

	// 3. Upload blobs and build a tree containing exactly the template's files.
	type entry struct {
		Path string `json:"path"`
		Mode string `json:"mode"`
		Type string `json:"type"`
		SHA  string `json:"sha"`
	}
	tree := make([]entry, 0, len(files))
	for _, f := range files {
		var blob struct {
			SHA string `json:"sha"`
		}
		if _, err := g.do(ctx, http.MethodPost, base+"/git/blobs", map[string]any{
			"content":  base64.StdEncoding.EncodeToString(f.Content),
			"encoding": "base64",
		}, &blob); err != nil {
			return out, fmt.Errorf("upload %s: %w", f.Path, err)
		}
		mode := "100644"
		if f.Executable {
			mode = "100755"
		}
		tree = append(tree, entry{Path: f.Path, Mode: mode, Type: "blob", SHA: blob.SHA})
	}
	var newTree struct {
		SHA string `json:"sha"`
	}
	if _, err := g.do(ctx, http.MethodPost, base+"/git/trees", map[string]any{"tree": tree}, &newTree); err != nil {
		return out, fmt.Errorf("create tree: %w", err)
	}

	// 4. Commit on top of the initial commit and move the branch.
	var commit struct {
		SHA string `json:"sha"`
	}
	if _, err := g.do(ctx, http.MethodPost, base+"/git/commits", map[string]any{
		"message": "Initial commit from Feanor",
		"tree":    newTree.SHA,
		"parents": []string{ref.Object.SHA},
	}, &commit); err != nil {
		return out, fmt.Errorf("create commit: %w", err)
	}
	if _, err := g.do(ctx, http.MethodPatch, base+"/git/refs/heads/"+repo.DefaultBranch, map[string]any{
		"sha": commit.SHA,
	}, nil); err != nil {
		return out, fmt.Errorf("update branch: %w", err)
	}

	// 5. Team access. Not best-effort: a repo the owning team can't reach
	// isn't finished.
	for _, team := range spec.Teams {
		path := "/orgs/" + url.PathEscape(g.Org) + "/teams/" + url.PathEscape(team.Name) + "/repos/" + repo.FullName
		if _, err := g.do(ctx, http.MethodPut, path, map[string]any{"permission": team.Permission}, nil); err != nil {
			return out, fmt.Errorf("give team %s %s access: %w", team.Name, team.Permission, err)
		}
	}

	// 6. Topics are best-effort.
	if len(spec.Topics) > 0 {
		_, _ = g.do(ctx, http.MethodPut, base+"/topics", map[string]any{"names": spec.Topics}, nil)
	}
	// TODO: branch protection once the token's permissions are settled.
	return out, nil
}

// createFailure is what a failed create call means, or nil if it didn't
// fail. GitHub uses 422 for every validation failure, and says only in its
// message which one (no error code to match), so only a name clash is
// ErrRepoExists. With no status, a 5xx, or a 2xx whose body couldn't be
// read, GitHub may have created the repository anyway, so the caller is
// told to check before retrying.
func createFailure(status int, err error, name string) error {
	switch {
	case err == nil:
		return nil
	case status == http.StatusUnprocessableEntity && mentions(err, "name already exists"):
		return fmt.Errorf("%w: %s (%w)", ErrRepoExists, name, err)
	case status == 0 || status < 300 || status >= 500:
		return fmt.Errorf("create repo: unclear whether GitHub created %s; check before retrying: %w", name, err)
	}
	return fmt.Errorf("create repo: %w", err)
}

// apiError is a GitHub API call answered with an error status. Its message
// goes into tool errors an agent reads, so it quotes the body only in part
// (GitHub's message is short; a proxy's page isn't); the whole body stays
// here for matching.
type apiError struct {
	call, status string
	body         []byte
}

func (e *apiError) Error() string {
	return fmt.Sprintf("%s: %s: %s", e.call, e.status, safehttp.ErrorBody(e.body))
}

// mentions reports whether err is an API error whose response body says s,
// anywhere in it. Any other error (no response, an unreadable body) carries
// no message from GitHub to match.
func mentions(err error, s string) bool {
	ae, ok := errors.AsType[*apiError](err)
	return ok && bytes.Contains(ae.body, []byte(s))
}

// branchRetries bounds the wait for a new repository's default branch: its
// initial commit (auto_init) can take a moment to appear.
const branchRetries = 5

// branchRetry says whether to read the default branch again after a failed
// attempt, and how long to wait first: only while GitHub answers 404 or 409
// (not there yet), backing off by half a second each time.
func branchRetry(attempt, status int) (time.Duration, bool) {
	if attempt >= branchRetries || (status != http.StatusNotFound && status != http.StatusConflict) {
		return 0, false
	}
	return time.Duration(attempt+1) * 500 * time.Millisecond, true
}

// checkTeams confirms that every team exists in the org, so CreateRepository
// can refuse before creating anything.
func (g GitHub) checkTeams(ctx context.Context, teams []templates.TeamAccess) error {
	for _, team := range teams {
		status, err := g.do(ctx, http.MethodGet, "/orgs/"+url.PathEscape(g.Org)+"/teams/"+url.PathEscape(team.Name), nil, nil)
		switch {
		case status == http.StatusNotFound:
			// GitHub also answers 404 for a team the token can't see (a secret
			// team, or a token without org members read access).
			return fmt.Errorf("%w: %q in org %s; check the input it comes from (a team slug, such as the owner) and preview again. If the team exists, check that --github-org is the right org and that the configured token can read its teams", ErrTeamNotFound, team.Name, g.Org)
		case err != nil:
			return fmt.Errorf("look up team %s in org %s: %w", team.Name, g.Org, err)
		}
	}
	return nil
}

// do sends a JSON request and decodes a JSON response into out (if non-nil).
// It returns the HTTP status even on error so callers can branch on it.
func (g GitHub) do(ctx context.Context, method, path string, body, out any) (int, error) {
	baseURL := strings.TrimRight(g.BaseURL, "/")
	if baseURL == "" {
		baseURL = "https://api.github.com"
	}
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, baseURL+path, rdr)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+g.Token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := g.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := safehttp.Client(client).Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode >= 300 {
		return resp.StatusCode, &apiError{call: method + " " + path, status: resp.Status, body: data}
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return resp.StatusCode, fmt.Errorf("%s %s: decode: %w", method, path, err)
		}
	}
	return resp.StatusCode, nil
}

// webHost is the host repositories are browsed at: github.com for the
// public API, the same host for GitHub Enterprise (https://ghe/api/v3).
func (g GitHub) webHost() string {
	base := g.BaseURL
	if base == "" {
		base = "https://api.github.com"
	}
	u, err := url.Parse(base)
	if err != nil {
		return ""
	}
	if strings.EqualFold(u.Hostname(), "api.github.com") {
		return "github.com"
	}
	return u.Hostname()
}

// onHost parses repoURL if it is an https URL, without credentials, on
// this provider's host.
func (g GitHub) onHost(repoURL string) (*url.URL, bool) {
	u, err := url.Parse(repoURL)
	if err != nil || u.Scheme != "https" || u.User != nil || !strings.EqualFold(u.Hostname(), g.webHost()) {
		return nil, false
	}
	return u, true
}

// ownerRepo splits https://<host>/<owner>/<repo>[.git] on this provider's
// host; ok is false for any other URL.
func (g GitHub) ownerRepo(repoURL string) (owner, repo string, ok bool) {
	u, ok := g.onHost(repoURL)
	if !ok {
		return "", "", false
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) != 2 {
		return "", "", false
	}
	owner, repo = parts[0], strings.TrimSuffix(parts[1], ".git")
	// "." and ".." survive PathEscape, and the API would resolve them to
	// some other path whose 404 reads as an unreadable repository.
	for _, seg := range []string{owner, repo} {
		if seg == "" || seg == "." || seg == ".." {
			return "", "", false
		}
	}
	return owner, repo, true
}

// Owns reports whether repoURL is on this provider's host, whatever its
// path: a URL there that isn't a repository must fail ReadFile, not pass
// as one no provider can check.
func (g GitHub) Owns(repoURL string) bool {
	_, ok := g.onHost(repoURL)
	return ok
}

// ReadFile reads one file from the default branch through the contents
// API, which returns it base64-encoded (files up to 1 MB).
func (g GitHub) ReadFile(ctx context.Context, repoURL, path string) ([]byte, error) {
	owner, repo, ok := g.ownerRepo(repoURL)
	if !ok {
		return nil, fmt.Errorf("%s is not a repository URL on %s; give https://%s/<owner>/<repo>", repoURL, g.webHost(), g.webHost())
	}
	var out struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
	}
	repoPath := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo)
	if status, err := g.do(ctx, http.MethodGet, repoPath+"/contents/"+path, nil, &out); err != nil {
		// GitHub answers 404 both for a repository the token can't see and
		// for a missing file; asking for the repository tells them apart.
		// Only a 404 means unreadable: a 403 is also a rate limit or an SSO
		// block, which says nothing about the repository and must not let
		// it be linked unchecked.
		if status == http.StatusNotFound || status == http.StatusForbidden {
			if rs, rerr := g.do(ctx, http.MethodGet, repoPath, nil, nil); rs == http.StatusNotFound {
				return nil, fmt.Errorf("%w: %s/%s: %w", ErrNotReadable, owner, repo, rerr)
			}
		}
		return nil, err
	}
	if out.Encoding != "base64" {
		return nil, fmt.Errorf("%s in %s/%s: unexpected encoding %q", path, owner, repo, out.Encoding)
	}
	// GitHub wraps the base64 at 60 columns.
	return base64.StdEncoding.DecodeString(strings.ReplaceAll(out.Content, "\n", ""))
}

var _ RepoReader = GitHub{}
