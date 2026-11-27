package discovery

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/blakepettersson/feanor/internal/catalog"
	"github.com/blakepettersson/feanor/internal/safehttp"
)

// GitHub lists the repositories of GitHub orgs through the GraphQL API,
// with the standard library only, one request at a time (as GitHub asks,
// to stay under its secondary rate limits).
type GitHub struct {
	ConnectorName string
	API           string // REST base URL, e.g. https://api.github.com or https://ghe.example/api/v3
	Token         string
	Orgs          []string
	Filter        Filter
	Client        *http.Client
	// Sleep waits between retries; nil means a timer that ctx can cut short.
	Sleep func(ctx context.Context, d time.Duration) error
}

func (g GitHub) Name() string         { return g.ConnectorName }
func (g GitHub) Source() string       { return catalog.FromGitHubRepo }
func (g GitHub) Namespaces() []string { return g.Orgs }

// ExternalIDPrefix is the host part of its repositories' external IDs. An
// unusable API URL gives "", but then List fails and nothing is marked gone.
func (g GitHub) ExternalIDPrefix() string {
	host, _ := webHost(g.API)
	return host + ":"
}

// requestTimeout bounds one GraphQL request, so a stalled connection fails
// the page instead of the whole scan's time.
const requestTimeout = 30 * time.Second

// maxResponse bounds a GraphQL response. A page of 100 repositories with 20
// topics each is well under 1 MiB.
const maxResponse = 8 << 20

// errTooLarge is a response over maxResponse: the same query gets the same
// answer, so it isn't retried.
var errTooLarge = fmt.Errorf("github graphql: response over %d bytes", maxResponse)

// reposQuery lists one page of an org's repositories, with what the
// claims need and the query's own cost.
const reposQuery = `query($org: String!, $after: String) {
  organization(login: $org) {
    repositories(first: 100, after: $after, orderBy: {field: NAME, direction: ASC}) {
      pageInfo { hasNextPage endCursor }
      nodes {
        id name url description isArchived isFork visibility
        primaryLanguage { name }
        defaultBranchRef { target { oid } }
        repositoryTopics(first: 20) { nodes { topic { name } } }
      }
    }
  }
  rateLimit { cost remaining resetAt }
}`

// List calls page with each page of org's repositories that pass the
// filter, and returns the GraphQL points it spent.
func (g GitHub) List(ctx context.Context, org string, page func([]catalog.Observation) error) (int, error) {
	host, err := webHost(g.API)
	if err != nil {
		return 0, err
	}
	points := 0
	after := ""
	seen := map[string]bool{}
	for {
		vars := map[string]any{"org": org, "after": nil}
		if after != "" {
			vars["after"] = after
		}
		var r reposData
		if err := g.graphql(ctx, reposQuery, vars, &r); err != nil {
			return points, err
		}
		points += r.RateLimit.Cost
		if r.Organization == nil {
			return points, fmt.Errorf("org %q not found, or the token can't see it", org)
		}
		repos := r.Organization.Repositories
		obs, problems := observe(host, org, repos.Nodes, g.Filter)
		for _, p := range problems {
			// One malformed repository mustn't stop the scan; it is left
			// out, and so eventually marked gone if it stays that way.
			slog.WarnContext(ctx, "repository left out", "org", org, "problem", p)
		}
		if err := page(obs); err != nil {
			return points, err
		}
		if !repos.PageInfo.HasNextPage {
			return points, nil
		}
		// A cursor already followed would list the same pages again until
		// the scan's time runs out; an empty one would start over.
		after = repos.PageInfo.EndCursor
		if after == "" || seen[after] {
			return points, fmt.Errorf("org %q: github graphql: the next page's cursor %q repeats or is empty; stopped listing", org, safehttp.ErrorBody([]byte(after)))
		}
		seen[after] = true
	}
}

type reposData struct {
	Organization *struct {
		Repositories struct {
			PageInfo struct {
				HasNextPage bool   `json:"hasNextPage"`
				EndCursor   string `json:"endCursor"`
			} `json:"pageInfo"`
			Nodes []ghRepo `json:"nodes"`
		} `json:"repositories"`
	} `json:"organization"`
	RateLimit rateLimit `json:"rateLimit"`
}

type rateLimit struct {
	Cost      int `json:"cost"`
	Remaining int `json:"remaining"`
}

// gqlResponse is every GraphQL response: data, whose shape is the query's,
// and errors.
type gqlResponse struct {
	Data   json.RawMessage `json:"data"`
	Errors []gqlError      `json:"errors"`
}

type gqlError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
	// Path is the field that failed, from the query's root: an error in
	// one aliased field leaves the others' data good.
	Path []any `json:"path"`
}

// maxGQLErrors bounds how many of a response's errors are reported: what
// the server sends ends up in logs and scan errors, so neither its number
// of errors nor their size (see message) is the server's to choose.
const maxGQLErrors = 5

// message is e's message, quoted in part as safehttp.ErrorBody does.
func (e gqlError) message() string { return string(safehttp.ErrorBody([]byte(e.Message))) }

// path is e's path, bounded the same way.
func (e gqlError) path() string { return string(safehttp.ErrorBody(fmt.Appendf(nil, "%v", e.Path))) }

// maxAttempts bounds the requests for one page: the first and its retries.
const maxAttempts = 4

// graphql runs query with vars and decodes its data into out, retrying as
// decide says.
func (g GitHub) graphql(ctx context.Context, query string, vars map[string]any, out any) error {
	_, err := g.graphqlPartial(ctx, query, vars, out, false)
	return err
}

// graphqlPartial is graphql that, when partial, accepts a response whose
// errors each name a field (Path): data is decoded, and those errors are
// returned for the caller to drop their fields. Any other error fails the
// request as in graphql.
func (g GitHub) graphqlPartial(ctx context.Context, query string, vars map[string]any, out any, partial bool) ([]gqlError, error) {
	endpoint, err := graphQLURL(g.API)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(map[string]any{"query": query, "variables": vars})
	if err != nil {
		return nil, err
	}
	for attempt := 1; ; attempt++ {
		status, header, data, err := g.post(ctx, endpoint, body)
		if errors.Is(err, errTooLarge) {
			return nil, err
		}
		var r gqlResponse
		if err == nil && status == http.StatusOK {
			if err := json.Unmarshal(data, &r); err != nil {
				return nil, fmt.Errorf("github graphql: decode: %w", err)
			}
		}
		fatal, fieldErrs := r.Errors, []gqlError(nil)
		if partial && len(r.Data) > 0 && string(r.Data) != "null" {
			fatal = nil
			for _, e := range r.Errors {
				if len(e.Path) > 0 && e.Type != "RATE_LIMITED" {
					fieldErrs = append(fieldErrs, e)
				} else {
					fatal = append(fatal, e)
				}
			}
		}
		wait, retry, ferr := decide(status, header, fatal, err, attempt, data)
		if ferr == nil {
			if len(r.Data) == 0 || string(r.Data) == "null" {
				return nil, errors.New("github graphql: no data")
			}
			if err := json.Unmarshal(r.Data, out); err != nil {
				return nil, fmt.Errorf("github graphql: decode: %w", err)
			}
			return fieldErrs, nil
		}
		if !retry {
			return nil, ferr
		}
		if err := g.sleep(ctx, wait); err != nil {
			return nil, errors.Join(ferr, err)
		}
	}
}

func (g GitHub) post(ctx context.Context, endpoint string, body []byte) (int, http.Header, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+g.Token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "feanor-discovery")
	resp, err := safehttp.Client(g.Client).Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err == nil && len(data) > maxResponse {
		// Only a successful answer is too large to use; an oversized error
		// page is still an error status, for decide to judge.
		if resp.StatusCode == http.StatusOK {
			err = errTooLarge
		} else {
			data = data[:maxResponse]
		}
	}
	return resp.StatusCode, resp.Header, data, err
}

func (g GitHub) sleep(ctx context.Context, d time.Duration) error {
	if g.Sleep != nil {
		return g.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// maxRetryWait caps how long one retry waits. A longer Retry-After, or an
// exhausted hourly budget, ends the scan instead: it resumes next interval.
const maxRetryWait = time.Minute

// decide says what a GraphQL response means: done (nil error), retry after
// wait, or fail with err. GitHub reports a rate limit as HTTP 403 or 429,
// or as HTTP 200 with an error of type RATE_LIMITED.
func decide(status int, header http.Header, gqlErrs []gqlError, netErr error, attempt int, body []byte) (wait time.Duration, retry bool, err error) {
	backoff := time.Duration(1<<(attempt-1)) * time.Second // 1s, 2s, 4s
	more := attempt < maxAttempts
	limited := status == http.StatusTooManyRequests || status == http.StatusForbidden && header.Get("Retry-After") != "" ||
		status == http.StatusForbidden && header.Get("X-RateLimit-Remaining") == "0"
	for _, e := range gqlErrs {
		limited = limited || e.Type == "RATE_LIMITED"
	}
	switch {
	case netErr != nil:
		return backoff, more, fmt.Errorf("github graphql: %w", netErr)
	case limited:
		err := fmt.Errorf("github graphql: rate limited (HTTP %d)", status)
		if s := header.Get("Retry-After"); s != "" {
			secs, perr := strconv.Atoi(s)
			if perr == nil && time.Duration(secs)*time.Second <= maxRetryWait {
				return time.Duration(secs) * time.Second, more, err
			}
		}
		// The hourly budget is spent (or Retry-After is long): stop.
		if header.Get("X-RateLimit-Remaining") == "0" || header.Get("Retry-After") != "" {
			if reset := header.Get("X-RateLimit-Reset"); reset != "" {
				return 0, false, fmt.Errorf("%w until %s", err, resetTime(reset))
			}
			if ra := header.Get("Retry-After"); ra != "" {
				// Retry-After is seconds or an HTTP date (RFC 9110, 10.2.3).
				if _, perr := strconv.Atoi(ra); perr == nil {
					ra += "s"
				}
				return 0, false, fmt.Errorf("%w; retry after %s", err, ra)
			}
			return 0, false, err
		}
		return backoff, more, err
	case status == http.StatusUnauthorized:
		return 0, false, errors.New("github graphql: HTTP 401: the discovery token is missing, expired or revoked")
	case status >= 500:
		return backoff, more, fmt.Errorf("github graphql: HTTP %d", status)
	case status != http.StatusOK:
		return 0, false, fmt.Errorf("github graphql: HTTP %d: %s", status, safehttp.ErrorBody(body))
	case len(gqlErrs) > 0:
		msgs := make([]string, 0, min(len(gqlErrs), maxGQLErrors)+1)
		for _, e := range gqlErrs[:min(len(gqlErrs), maxGQLErrors)] {
			msgs = append(msgs, e.message())
		}
		if n := len(gqlErrs) - maxGQLErrors; n > 0 {
			msgs = append(msgs, fmt.Sprintf("and %d more", n))
		}
		return 0, false, fmt.Errorf("github graphql: %s", strings.Join(msgs, "; "))
	}
	return 0, false, nil
}

// resetTime renders X-RateLimit-Reset, seconds since the epoch, as a time;
// anything else as given.
func resetTime(s string) string {
	secs, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return s
	}
	return time.Unix(secs, 0).UTC().Format(time.RFC3339)
}

// graphQLURL is the GraphQL endpoint for a REST base URL: api.github.com's
// is /graphql, GitHub Enterprise's (https://ghe/api/v3) is /api/graphql.
func graphQLURL(api string) (string, error) {
	u, err := url.Parse(strings.TrimRight(api, "/"))
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("github api %q: want an absolute URL", api)
	}
	if p, ok := strings.CutSuffix(u.Path, "/v3"); ok {
		u.Path = p + "/graphql"
	} else {
		u.Path += "/graphql"
	}
	return u.String(), nil
}

// webHost names the git host in external IDs: github.com for the public
// API, the API's own host for GitHub Enterprise.
func webHost(api string) (string, error) {
	u, err := url.Parse(api)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("github api %q: want an absolute URL", api)
	}
	if strings.EqualFold(u.Hostname(), "api.github.com") {
		return "github.com", nil
	}
	return strings.ToLower(u.Host), nil
}
