package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blakepettersson/feanor/internal/catalog"
)

// fakeGitHub serves reposQuery for orgs, pageSize repositories a page.
type fakeGitHub struct {
	mu       sync.Mutex
	orgs     map[string][]map[string]any
	pageSize int
	// respond, when set, answers request n (from 1) instead.
	respond  func(n int, w http.ResponseWriter) bool
	requests int
	auth     []string
	// files are repository files by repository name, then "head:path"
	// (as a files query's expressions name them); fileRequests counts
	// files queries.
	files        map[string]map[string]string
	fileRequests int
	failFiles    bool
	// failFileRequest fails only that files request (1-based; 0 fails
	// none), with a status that isn't retried.
	failFileRequest int
	// forbidden repositories' files fail as GitHub fails a field the token
	// can't read: null, with an error naming its path.
	forbidden map[string]bool
	// huge repositories' answers.json alone fills a response.
	huge map[string]bool
	// hugeError answers files queries with a 502 whose page is over the
	// response limit.
	hugeError bool
}

func repoNode(id, name string, extra map[string]any) map[string]any {
	n := map[string]any{
		"id": id, "name": name, "url": "https://github.com/acme/" + name, "description": "", "isArchived": false,
		"isFork": false, "visibility": "PUBLIC", "primaryLanguage": nil, "repositoryTopics": map[string]any{"nodes": []any{}},
	}
	maps.Copy(n, extra)
	return n
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests++
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	if r.URL.Path != "/graphql" {
		http.NotFound(w, r)
		return
	}
	if f.respond != nil && f.respond(f.requests, w) {
		return
	}
	var req struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	b, _ := io.ReadAll(r.Body)
	if err := json.Unmarshal(b, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if _, list := req.Variables["after"]; !list {
		f.serveFiles(w, req.Variables)
		return
	}
	org, _ := req.Variables["org"].(string)
	after, _ := req.Variables["after"].(string)
	repos, ok := f.orgs[org]
	data := map[string]any{"rateLimit": map[string]any{"cost": 1, "remaining": 4999}, "organization": nil}
	if ok {
		start := 0
		if after != "" {
			_, _ = fmt.Sscan(after, &start)
		}
		end := min(start+f.pageSize, len(repos))
		data["organization"] = map[string]any{"repositories": map[string]any{
			"pageInfo": map[string]any{"hasNextPage": end < len(repos), "endCursor": fmt.Sprint(end)},
			"nodes":    repos[start:end],
		}}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}

// filesCost is what the fake charges for a files query, unlike a listing
// page's 1, so a test can tell the two apart.
const filesCost = 2

// serveFiles answers a files query: each alias rN reads repository
// vars["rNn"] at the expressions vars["rNa"] (answers.json) and
// vars["rNc0".."rNc2"] (the CODEOWNERS paths).
func (f *fakeGitHub) serveFiles(w http.ResponseWriter, vars map[string]any) {
	f.fileRequests++
	if f.fileRequests == f.failFileRequest {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if f.hugeError {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(strings.Repeat("<html>", maxResponse/5)))
		return
	}
	if f.failFiles {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	data := map[string]any{"rateLimit": map[string]any{"cost": filesCost}}
	var errs []any
	for k, v := range vars {
		alias, ok := strings.CutSuffix(k, "n")
		if !ok || !strings.HasPrefix(alias, "r") {
			continue
		}
		files := f.files[v.(string)]
		file := func(expr any) any {
			text, ok := files[expr.(string)]
			if !ok {
				return nil
			}
			return map[string]any{"__typename": "Blob", "text": text, "byteSize": len(text), "isBinary": false, "isTruncated": false}
		}
		data[alias] = map[string]any{
			"answers": file(vars[alias+"a"]),
			"co0":     file(vars[alias+"c0"]), "co1": file(vars[alias+"c1"]), "co2": file(vars[alias+"c2"]),
		}
		if f.huge[v.(string)] {
			big := strings.Repeat("x", maxResponse)
			data[alias].(map[string]any)["answers"] = map[string]any{"__typename": "Blob", "text": big, "byteSize": len(big)}
		}
		if f.forbidden[v.(string)] {
			for _, field := range []string{"answers", "co0"} {
				data[alias].(map[string]any)[field] = nil
				errs = append(errs, map[string]any{"type": "FORBIDDEN", "message": "Resource not accessible", "path": []any{alias, field}})
			}
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "errors": errs})
}

func noSleep(context.Context, time.Duration) error { return nil }

func TestGitHubList(t *testing.T) {
	f := &fakeGitHub{pageSize: 2, orgs: map[string][]map[string]any{"acme": {
		repoNode("R_1", "api", map[string]any{
			"description": " The API ", "primaryLanguage": map[string]any{"name": "Go"},
			"repositoryTopics": map[string]any{"nodes": []any{map[string]any{"topic": map[string]any{"name": "payments"}}}},
		}),
		repoNode("R_2", "api-fork", map[string]any{"isFork": true}),
		repoNode("R_3", "secrets", map[string]any{"visibility": "PRIVATE"}),
		repoNode("R_4", "old", map[string]any{"isArchived": true}),
		repoNode("", "broken", nil),
	}}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	g := GitHub{ConnectorName: "github", API: srv.URL, Token: "tok", Orgs: []string{"acme"}, Sleep: noSleep}

	var pages [][]string
	var all []catalog.Observation
	cost, err := g.List(t.Context(), "acme", func(obs []catalog.Observation) error {
		var names []string
		for _, o := range obs {
			names = append(names, catalog.ObservedName(o))
		}
		pages = append(pages, names)
		all = append(all, obs...)
		return nil
	})
	require.NoError(t, err)
	// Three pages of two; the fork and the node without an ID left out.
	assert.Equal(t, "[[api] [secrets old] []]", fmt.Sprint(pages), "pages")
	assert.Equal(t, 3, cost, "cost")
	assert.Equal(t, "Bearer tok", f.auth[0], "Authorization")
	p, _, err := catalog.ObserveProject(nil, nil, all[0], "prj_1", time.Now())
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1:"+strings.Split(srv.URL, ":")[2]+":R_1", p.ExternalID, "api")
	assert.Equal(t, "The API", p.Description, "api")
	assert.Equal(t, "Go", p.Language, "api")
	assert.Equal(t, []string{"payments"}, p.Topics, "api")
	assert.Equal(t, "acme", p.Namespace, "api")
	old, _, _ := catalog.ObserveProject(nil, nil, all[2], "prj_2", time.Now())
	assert.Equal(t, catalog.StateArchived, old.State, "old")

	// Forks in, private out.
	g.Filter = Filter{Forks: true, SkipPrivate: true}
	var names []string
	_, err = g.List(t.Context(), "acme", func(obs []catalog.Observation) error {
		for _, o := range obs {
			names = append(names, catalog.ObservedName(o))
		}
		return nil
	})
	require.NoError(t, err, "filtered")
	assert.Equal(t, "api,api-fork,old", strings.Join(names, ","), "filtered")

	_, err = g.List(t.Context(), "nobody", func([]catalog.Observation) error { return nil })
	require.ErrorContains(t, err, "not found", "unknown org")
	stop := errors.New("store down")
	_, err = g.List(t.Context(), "acme", func([]catalog.Observation) error { return stop })
	assert.ErrorIs(t, err, stop, "page error")
}

// A rate limit with Retry-After is waited out; errors that won't change are not retried.
func TestGitHubRetries(t *testing.T) {
	for _, tc := range []struct {
		name     string
		respond  func(n int, w http.ResponseWriter) bool
		requests int
		wantErr  string
	}{
		{"secondary limit, then fine", func(n int, w http.ResponseWriter) bool {
			if n > 1 {
				return false
			}
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(http.StatusForbidden)
			return true
		}, 2, ""},
		{"RATE_LIMITED in a 200, then fine", func(n int, w http.ResponseWriter) bool {
			if n > 1 {
				return false
			}
			_, _ = io.WriteString(w, `{"errors":[{"type":"RATE_LIMITED","message":"API rate limit exceeded"}]}`)
			return true
		}, 2, ""},
		{"server errors until the attempts run out", func(_ int, w http.ResponseWriter) bool {
			w.WriteHeader(http.StatusBadGateway)
			return true
		}, maxAttempts, "HTTP 502"},
		{"hourly budget spent: stop", func(_ int, w http.ResponseWriter) bool {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.WriteHeader(http.StatusForbidden)
			return true
		}, 1, "rate limited"},
		{"hourly budget spent, reset given: stop", func(_ int, w http.ResponseWriter) bool {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", "1700000000")
			w.WriteHeader(http.StatusForbidden)
			return true
		}, 1, "until 2023-11-14T22:13:20Z"},
		{"long Retry-After without a reset: stop", func(_ int, w http.ResponseWriter) bool {
			w.Header().Set("Retry-After", "600")
			w.WriteHeader(http.StatusForbidden)
			return true
		}, 1, "retry after 600s"},
		{"bad token: stop", func(_ int, w http.ResponseWriter) bool {
			w.WriteHeader(http.StatusUnauthorized)
			return true
		}, 1, "token is missing, expired or revoked"},
		{"query error: stop", func(_ int, w http.ResponseWriter) bool {
			_, _ = io.WriteString(w, `{"errors":[{"type":"FORBIDDEN","message":"Resource not accessible"}]}`)
			return true
		}, 1, "Resource not accessible"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeGitHub{pageSize: 10, orgs: map[string][]map[string]any{"acme": {repoNode("R_1", "api", nil)}}, respond: tc.respond}
			srv := httptest.NewServer(f)
			defer srv.Close()
			var waits []time.Duration
			g := GitHub{API: srv.URL, Token: "tok", Sleep: func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }}
			_, err := g.List(t.Context(), "acme", func([]catalog.Observation) error { return nil })
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
			assert.Equal(t, tc.requests, f.requests, "requests (waits %v)", waits)
			if tc.name == "secondary limit, then fine" {
				assert.Equal(t, []time.Duration{3 * time.Second}, waits, "want Retry-After's 3s")
			}
		})
	}
}

func TestEndpoints(t *testing.T) {
	for api, want := range map[string]string{
		"https://api.github.com":          "https://api.github.com/graphql github.com",
		"https://api.github.com/":         "https://api.github.com/graphql github.com",
		"https://ghe.example/api/v3":      "https://ghe.example/api/graphql ghe.example",
		"http://127.0.0.1:9999":           "http://127.0.0.1:9999/graphql 127.0.0.1:9999",
		"https://GHE.example:8443/api/v3": "https://GHE.example:8443/api/graphql ghe.example:8443",
	} {
		gql, err1 := graphQLURL(api)
		host, err2 := webHost(api)
		assert.NoError(t, err1, api)
		assert.NoError(t, err2, api)
		assert.Equal(t, want, gql+" "+host, api)
	}
	_, err := graphQLURL("not a url")
	assert.Error(t, err, "a relative API URL was accepted")
}

// stubConnector lists fixed pages, or fails after them.
type stubConnector struct {
	pages [][]catalog.Observation
	err   error
}

func (stubConnector) Name() string             { return "github" }
func (stubConnector) Source() string           { return catalog.FromGitHubRepo }
func (stubConnector) Namespaces() []string     { return []string{"acme"} }
func (stubConnector) ExternalIDPrefix() string { return "github.com:" }
func (stubConnector) ReadFiles(context.Context, string, []catalog.Observation) (FilesRead, error) {
	return FilesRead{Files: map[string]Files{}}, nil
}

func (c stubConnector) List(_ context.Context, _ string, page func([]catalog.Observation) error) (int, error) {
	for _, p := range c.pages {
		if err := page(p); err != nil {
			return 0, err
		}
	}
	return len(c.pages), c.err
}

func obs(t *testing.T, id, name string) catalog.Observation {
	t.Helper()
	o, err := observation("github.com", "acme", ghRepo{ID: id, Name: name, URL: "https://github.com/acme/" + name})
	require.NoError(t, err)
	return o
}

func TestScanner(t *testing.T) {
	ctx := t.Context()
	store := catalog.NewMemoryStore()
	clock := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	now := func() time.Time { clock = clock.Add(time.Second); return clock }
	scanner := func(c Connector) Scanner { return Scanner{Store: store, Connectors: []Connector{c}, Now: now} }

	full := stubConnector{pages: [][]catalog.Observation{{obs(t, "R_1", "api")}, {obs(t, "R_2", "web")}}}
	res, err := scanner(full).ScanOnce(ctx)
	require.NoError(t, err, "full scan")
	require.Len(t, res, 1, "full scan")
	require.True(t, res[0].Complete, "full scan")
	require.Equal(t, 2, res[0].Listed, "full scan")
	require.Equal(t, 2, res[0].Cost, "full scan")

	// web is missing from two scans, but the second ended early: not gone.
	partial := stubConnector{pages: [][]catalog.Observation{{obs(t, "R_1", "api")}}, err: errors.New("HTTP 502")}
	onlyAPI := stubConnector{pages: [][]catalog.Observation{{obs(t, "R_1", "api")}}}
	for i, c := range []stubConnector{onlyAPI, partial} {
		res, err := scanner(c).ScanOnce(ctx)
		require.NoError(t, err, "scan %d", i)
		require.Zero(t, res[0].Gone, "scan %d", i)
		require.Equal(t, i == 0, res[0].Complete, "scan %d", i)
	}
	res, _ = scanner(onlyAPI).ScanOnce(ctx)
	assert.Equal(t, 1, res[0].Gone, "second complete scan without web")
	list, _ := store.ListProjects(ctx, catalog.Filter{})
	if assert.Len(t, list, 1, "listed") {
		assert.Equal(t, "api", list[0].Name, "listed")
	}

	// Another replica scanned acme within MinGap: left to it.
	recent := scanner(full)
	recent.MinGap = time.Hour
	res, err = recent.ScanOnce(ctx)
	require.NoError(t, err, "scan within MinGap")
	assert.Empty(t, res, "scan within MinGap")

	// Another scan holds the lease: this one doesn't start.
	release, _ := store.TryScanLease(ctx)
	_, err = scanner(full).ScanOnce(ctx)
	require.ErrorIs(t, err, ErrBusy, "concurrent scan")
	release()
}

// nsConnector lists empty namespaces, recording the order it was asked.
type nsConnector struct {
	namespaces []string
	order      *[]string
}

func (nsConnector) Name() string             { return "github" }
func (nsConnector) Source() string           { return catalog.FromGitHubRepo }
func (c nsConnector) Namespaces() []string   { return c.namespaces }
func (nsConnector) ExternalIDPrefix() string { return "github.com:" }
func (nsConnector) ReadFiles(context.Context, string, []catalog.Observation) (FilesRead, error) {
	return FilesRead{Files: map[string]Files{}}, nil
}

func (c nsConnector) List(ctx context.Context, ns string, _ func([]catalog.Observation) error) (int, error) {
	*c.order = append(*c.order, ns)
	return 0, ctx.Err()
}

// A scan cut short reaches the namespaces it missed first next time: the
// least recently attempted go first.
func TestScannerLeastRecentFirst(t *testing.T) {
	ctx := t.Context()
	store := catalog.NewMemoryStore()
	clock := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	now := func() time.Time { clock = clock.Add(time.Second); return clock }
	var order []string
	s := Scanner{Store: store, Connectors: []Connector{nsConnector{namespaces: []string{"a", "b", "c"}, order: &order}}, Now: now}
	_, err := s.ScanOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, "a,b,c", strings.Join(order, ","), "first scan order")
	// a completes again later, as if the next scan was cut short after it.
	_, err = store.FinishScan(ctx, catalog.Scan{Connector: "github", Namespace: "a", StartedAt: now(), FinishedAt: now(), Complete: true})
	require.NoError(t, err)
	order = nil
	_, err = s.ScanOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, "b,c,a", strings.Join(order, ","), "order")
	// b is cut short each time: it goes to the back, not first again.
	_, err = store.FinishScan(ctx, catalog.Scan{Connector: "github", Namespace: "b", StartedAt: now(), FinishedAt: now()})
	require.NoError(t, err)
	order = nil
	_, err = s.ScanOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, "c,a,b", strings.Join(order, ","), "order after b was cut short")
}

// cancelConnector ends the scan's context while listing cutAt, as the
// interval's time limit does.
type cancelConnector struct {
	nsConnector
	cutAt  string
	cancel context.CancelFunc
}

func (c cancelConnector) List(ctx context.Context, ns string, page func([]catalog.Observation) error) (int, error) {
	if ns == c.cutAt {
		c.cancel()
	}
	return c.nsConnector.List(ctx, ns, page)
}

// The namespaces a scan never reached before its time limit aren't
// recorded as attempted, so they go before the one it was cut short in.
func TestScannerCutShortKeepsUnreachedFirst(t *testing.T) {
	store := catalog.NewMemoryStore()
	clock := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	now := func() time.Time { clock = clock.Add(time.Second); return clock }
	var order []string
	ctx, cancel := context.WithCancel(t.Context())
	nc := nsConnector{namespaces: []string{"a", "b", "c"}, order: &order}
	s := Scanner{Store: store, Connectors: []Connector{cancelConnector{nc, "a", cancel}}, Now: now}
	_, err := s.ScanOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, "a", strings.Join(order, ","), "scan cut short in a")
	for _, ns := range []string{"b", "c"} {
		last, err := store.LastScans(t.Context(), "github", ns)
		require.NoError(t, err, ns)
		assert.Zero(t, last.Attempted, "%s, never reached, recorded as attempted", ns)
	}
	order = nil
	s.Connectors = []Connector{nc}
	_, err = s.ScanOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "b,c,a", strings.Join(order, ","), "next order")
}

// A stopping rate-limit error says when to retry, in seconds or as the
// HTTP date GitHub sent.
func TestDecideRetryAfterMessage(t *testing.T) {
	for _, tc := range []struct{ retryAfter, want string }{
		{"600", "github graphql: rate limited (HTTP 403); retry after 600s"},
		{"Wed, 21 Oct 2015 07:28:00 GMT", "github graphql: rate limited (HTTP 403); retry after Wed, 21 Oct 2015 07:28:00 GMT"},
	} {
		h := http.Header{}
		h.Set("Retry-After", tc.retryAfter)
		_, retry, err := decide(http.StatusForbidden, h, nil, nil, 1, nil)
		assert.False(t, retry, "Retry-After %q", tc.retryAfter)
		assert.EqualError(t, err, tc.want, "Retry-After %q", tc.retryAfter)
	}
}

func TestResetTime(t *testing.T) {
	assert.Equal(t, "2023-11-14T22:13:20Z", resetTime("1700000000"))
	assert.Empty(t, resetTime(""))
}

// A server whose next page's cursor repeats (or is empty) would be listed
// until the scan's time ran out; listing stops at the repeat instead.
func TestGitHubListStopsOnRepeatedCursor(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cursors []string // the endCursor of each page in turn
		pages   int      // pages requested before stopping
	}{
		{"the same cursor again", []string{"a", "a"}, 2},
		{"an earlier cursor", []string{"a", "b", "a"}, 3},
		{"an empty cursor", []string{""}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeGitHub{respond: func(n int, w http.ResponseWriter) bool {
				cursor := tc.cursors[min(n, len(tc.cursors))-1]
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
					"rateLimit": map[string]any{"cost": 1},
					"organization": map[string]any{"repositories": map[string]any{
						// Ends after 10 pages, so a listing that doesn't stop fails
						// rather than hangs.
						"pageInfo": map[string]any{"hasNextPage": n < 10, "endCursor": cursor},
						"nodes":    []any{repoNode("R_"+fmt.Sprint(n), "r"+fmt.Sprint(n), nil)},
					}},
				}})
				return true
			}}
			srv := httptest.NewServer(f)
			gh := GitHub{ConnectorName: "github", API: srv.URL, Token: "tok", Orgs: []string{"acme"}, Sleep: noSleep}
			_, err := gh.List(t.Context(), "acme", func([]catalog.Observation) error { return nil })
			srv.Close()
			require.ErrorContains(t, err, "repeats or is empty")
			assert.Equal(t, tc.pages, f.requests, "pages requested")
		})
	}
}

// What a server says in its errors is reported in part: a few messages,
// each cut short, however many or long it sends.
func TestDecideBoundsErrors(t *testing.T) {
	long := strings.Repeat("é", 4096)
	var errs []gqlError
	for range maxGQLErrors + 3 {
		errs = append(errs, gqlError{Message: long})
	}
	_, retry, err := decide(http.StatusOK, http.Header{}, errs, nil, 1, nil)
	require.False(t, retry)
	require.Error(t, err)
	tail := err.Error()[max(len(err.Error())-40, 0):]
	assert.True(t, strings.HasSuffix(err.Error(), "; and 3 more"), "err ends %q", tail)
	assert.True(t, utf8.ValidString(err.Error()), "err ends %q", tail)
	assert.LessOrEqual(t, len(err.Error()), maxGQLErrors*600+100, "err length")
}
