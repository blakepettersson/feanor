package discovery

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blakepettersson/feanor/internal/catalog"
)

func text(s string) *blob { return &blob{Typename: "Blob", Text: &s, ByteSize: len(s)} }

func claimsOf(f Files) string {
	var out []string
	for _, c := range f.Claims {
		out = append(out, c.Source+"/"+c.Attribute+"="+string(c.Value))
	}
	return strings.Join(out, " ")
}

func TestFileClaims(t *testing.T) {
	answers := `{"template":"go-service","version":"1.2.0","digest":"sha256:ab","inputs":{"name":"billing","port":8080}}`
	for _, tc := range []struct {
		name     string
		files    repoFiles
		want     string
		problems int
	}{
		{"none: both sources say nothing", repoFiles{}, "", 0},
		{
			"answers.json",
			repoFiles{Answers: text(answers)},
			`github.answers/template={"name":"go-service","version":"1.2.0","digest":"sha256:ab","inputs":{"name":"billing","port":8080}}`, 0,
		},
		{
			"CODEOWNERS, the org's teams by bare name",
			repoFiles{Co1: text("* @acme/payments @alice\n/docs/ @Acme/Writers @other-org/x docs@example.com\n")},
			`github.codeowners/owners_by_path=[{"pattern":"*","owners":["payments","@alice"]},{"pattern":"/docs/","owners":["writers","@other-org/x","docs@example.com"]}] github.codeowners/owner="payments"`, 0,
		},
		{
			".github/CODEOWNERS before the root's",
			repoFiles{Co0: text("* @acme/first\n"), Co1: text("* @acme/second\n")},
			`github.codeowners/owners_by_path=[{"pattern":"*","owners":["first"]}] github.codeowners/owner="first"`, 0,
		},
		{
			"no catch-all: rules, no owner",
			repoFiles{Co2: text("*.go @acme/go\n")},
			`github.codeowners/owners_by_path=[{"pattern":"*.go","owners":["go"]}]`, 0,
		},
		{"answers.json not JSON", repoFiles{Answers: text("{")}, "", 1},
		{"answers.json naming no template", repoFiles{Answers: text(`{"version":"1"}`)}, "", 1},
		{"binary answers.json", repoFiles{Answers: &blob{Typename: "Blob", IsBinary: true}}, "", 1},
		{
			"a directory named CODEOWNERS is no file",
			repoFiles{Co0: &blob{Typename: "Tree"}, Co1: text("* @acme/x\n")},
			`github.codeowners/owners_by_path=[{"pattern":"*","owners":["x"]}] github.codeowners/owner="x"`, 0,
		},
		{
			"unsupported CODEOWNERS lines are problems",
			repoFiles{Co1: text("!x @a\n**/* @acme/all\n")},
			`github.codeowners/owners_by_path=[{"pattern":"**/*","owners":["all"]}] github.codeowners/owner="all"`, 1,
		},
		{"a large CODEOWNERS GitHub gives no text for is used, not passed over", repoFiles{Co0: &blob{Typename: "Blob", ByteSize: 4 << 20}, Co1: text("* @acme/x\n")}, "", 1},
		{"truncated CODEOWNERS", repoFiles{Co0: &blob{Typename: "Blob", Text: new(string), ByteSize: 5 << 20, IsTruncated: true}, Co1: text("* @acme/x\n")}, "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := fileClaims("acme", tc.files)
			assert.Equal(t, tc.want, claimsOf(got), "claims")
			assert.Len(t, got.Problems, tc.problems, "problems")
			assert.Equal(t, "github.answers,github.codeowners", strings.Join(got.Sources, ","), "sources")
		})
	}
}

// Repository names and paths go in variables, never into the query text.
func TestFilesQuery(t *testing.T) {
	o := obs(t, "R_1", `x") { evil }`)
	o.Claims = append(o.Claims, headClaim(t, "abc123"))
	noHead := obs(t, "R_2", "empty")
	query, vars, ids := filesQuery("acme", []catalog.Observation{o, noHead})
	assert.NotContains(t, query, "evil")
	assert.Equal(t, `x") { evil }`, vars["r0n"])
	assert.Equal(t, "abc123:.feanor/answers.json", vars["r0a"])
	assert.Equal(t, "abc123:.github/CODEOWNERS", vars["r0c0"])
	assert.Equal(t, map[string]string{"r0": "github.com:R_1"}, ids, "a repository without a head has no files to read")
}

func headClaim(t *testing.T, head string) catalog.Claim {
	t.Helper()
	c, err := catalog.NewClaim(catalog.FromGitHubRepo, catalog.AttrHead, head)
	require.NoError(t, err)
	return c
}

// A failed files request costs only its own batch; the batches after it
// are still read, and the error is reported.
func TestReadFilesContinuesPastFailedBatch(t *testing.T) {
	f := &fakeGitHub{failFileRequest: 1, files: map[string]map[string]string{}}
	var repos []catalog.Observation
	for i := range filesBatch + 1 {
		name := fmt.Sprintf("r%d", i)
		o := obs(t, fmt.Sprintf("R_%d", i), name)
		o.Claims = append(o.Claims, headClaim(t, "h"))
		repos = append(repos, o)
		f.files[name] = map[string]string{"h:CODEOWNERS": "* @acme/x\n"}
	}
	srv := httptest.NewServer(f)
	defer srv.Close()
	gh := GitHub{ConnectorName: "github", API: srv.URL, Token: "tok", Orgs: []string{"acme"}, Sleep: noSleep}
	got, err := gh.ReadFiles(t.Context(), "acme", repos)
	require.Error(t, err, "the failed batch wasn't reported")
	last := repos[filesBatch].ExternalID
	assert.Len(t, got.Files, 1, "repositories read")
	assert.NotEmpty(t, claimsOf(got.Files[last]), "the last repository's claims")
	assert.Equal(t, 2, f.fileRequests, "requests")
	assert.Equal(t, filesCost, got.Cost, "cost")
}

// A repository whose files the token can't read is left out alone; the
// rest of its batch is read.
func TestReadFilesLeavesOutForbiddenRepository(t *testing.T) {
	f := &fakeGitHub{forbidden: map[string]bool{"secret": true}, files: map[string]map[string]string{
		"open": {"h:CODEOWNERS": "* @acme/x\n"}, "secret": {"h:CODEOWNERS": "* @acme/y\n"},
	}}
	var repos []catalog.Observation
	for i, name := range []string{"open", "secret"} {
		o := obs(t, fmt.Sprintf("R_%d", i), name)
		o.Claims = append(o.Claims, headClaim(t, "h"))
		repos = append(repos, o)
	}
	srv := httptest.NewServer(f)
	defer srv.Close()
	gh := GitHub{ConnectorName: "github", API: srv.URL, Token: "tok", Orgs: []string{"acme"}, Sleep: noSleep}
	got, err := gh.ReadFiles(t.Context(), "acme", repos)
	if assert.Error(t, err) {
		assert.Equal(t, 1, strings.Count(err.Error(), "github.com:R_1"), "want R_1 named once in %v", err)
	}
	assert.NotContains(t, got.Files, "github.com:R_1")
	assert.NotEmpty(t, claimsOf(got.Files["github.com:R_0"]), "R_0's claims")
	assert.Equal(t, 1, f.fileRequests, "requests")
}

// A repository whose files alone overflow a response is split out of its
// batch rather than retried: it reads as unusable, so its head is recorded
// and it isn't fetched again each scan, and the rest of the batch is read.
func TestReadFilesSplitsOversizedBatch(t *testing.T) {
	f := &fakeGitHub{huge: map[string]bool{"r2": true}, files: map[string]map[string]string{}}
	var repos []catalog.Observation
	for i := range 4 {
		name := fmt.Sprintf("r%d", i)
		o := obs(t, fmt.Sprintf("R_%d", i), name)
		o.Claims = append(o.Claims, headClaim(t, "h"))
		repos = append(repos, o)
		f.files[name] = map[string]string{"h:CODEOWNERS": "* @acme/" + name + "\n"}
	}
	srv := httptest.NewServer(f)
	defer srv.Close()
	gh := GitHub{ConnectorName: "github", API: srv.URL, Token: "tok", Orgs: []string{"acme"}, Sleep: noSleep}
	got, err := gh.ReadFiles(t.Context(), "acme", repos)
	require.NoError(t, err)
	// 4 too large, then 2 read and 2 too large, then 1 read and 1 too large.
	assert.Equal(t, 5, f.fileRequests, "requests (no retries of an oversized response)")
	for i := range 4 {
		files, ok := got.Files[fmt.Sprintf("github.com:R_%d", i)]
		if !assert.True(t, ok, "r%d not read", i) {
			continue
		}
		if i == 2 {
			assert.Empty(t, files.Claims, "the oversized repository")
			assert.Len(t, files.Problems, 1, "the oversized repository")
			assert.Len(t, files.Sources, 2, "the oversized repository")
		} else {
			assert.Contains(t, claimsOf(files), fmt.Sprintf(`"r%d"`, i))
		}
	}
}

// An oversized error page is an error, retried as one, not a repository
// whose files are unusable.
func TestReadFilesOversizedErrorPage(t *testing.T) {
	f := &fakeGitHub{hugeError: true}
	o := obs(t, "R_1", "api")
	o.Claims = append(o.Claims, headClaim(t, "h"))
	srv := httptest.NewServer(f)
	defer srv.Close()
	gh := GitHub{ConnectorName: "github", API: srv.URL, Token: "tok", Orgs: []string{"acme"}, Sleep: noSleep}
	got, err := gh.ReadFiles(t.Context(), "acme", []catalog.Observation{o})
	require.Error(t, err)
	assert.Empty(t, got.Files)
	assert.Equal(t, maxAttempts, f.fileRequests, "requests")
}

// Files are read when a repository is new or its head moved, and again
// after a read failed; never for an unchanged head.
func TestScannerReadsFilesOnlyWhenHeadMoves(t *testing.T) {
	ctx := t.Context()
	head := func(oid string) map[string]any { return map[string]any{"target": map[string]any{"oid": oid}} }
	f := &fakeGitHub{pageSize: 10, orgs: map[string][]map[string]any{"acme": {
		repoNode("R_1", "api", map[string]any{"defaultBranchRef": head("h1")}),
		repoNode("R_2", "web", map[string]any{"defaultBranchRef": head("w1")}),
		repoNode("R_3", "empty", nil),
	}}, files: map[string]map[string]string{
		"api": {"h1:CODEOWNERS": "* @acme/payments\n", "h2:CODEOWNERS": "* @acme/ledger\n"},
		"web": {"w1:.feanor/answers.json": `{"template":"web","version":"1.0.0"}`},
	}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	store := catalog.NewMemoryStore()
	gh := GitHub{ConnectorName: "github", API: srv.URL, Token: "tok", Orgs: []string{"acme"}, Sleep: noSleep}
	sc := Scanner{Store: store, Connectors: []Connector{gh}}
	scan := func() Result {
		t.Helper()
		res, err := sc.ScanOnce(ctx)
		require.NoError(t, err, "scan")
		require.Len(t, res, 1, "scan")
		require.NoError(t, res[0].Err, "scan")
		return res[0]
	}
	owner := func(name string) string {
		t.Helper()
		ps, _ := store.ListProjects(ctx, catalog.Filter{Name: name})
		require.Len(t, ps, 1, name)
		return ps[0].Owner + "|" + ps[0].TemplateName
	}

	r := scan()
	assert.Equal(t, 2, r.Read, "first scan: read")
	assert.Equal(t, 1, f.fileRequests, "first scan: requests")
	assert.Equal(t, 1+filesCost, r.Cost, "first scan: cost")
	assert.Equal(t, "payments|", owner("api"), "api")
	assert.Equal(t, "|web", owner("web"), "web")
	r = scan()
	assert.Zero(t, r.Read, "unchanged heads: read")
	assert.Equal(t, 1, f.fileRequests, "unchanged heads: requests")
	assert.Equal(t, 1, r.Cost, "unchanged heads: cost")

	// api is pushed to: only it is read; web's claims stay.
	f.orgs["acme"][0]["defaultBranchRef"] = head("h2")
	assert.Equal(t, 1, scan().Read, "one head moved: read")
	assert.Equal(t, "ledger|", owner("api"), "after the push: api")
	assert.Equal(t, "|web", owner("web"), "after the push: web")

	// A push removes web's answers.json while reads fail: nothing changes,
	// and the next scan, reads working, sees the file gone.
	f.orgs["acme"][1]["defaultBranchRef"] = head("w2")
	f.failFiles = true
	assert.Zero(t, scan().Read, "failed read: read")
	assert.Equal(t, "|web", owner("web"), "failed read: web")
	f.failFiles = false
	assert.Equal(t, 1, scan().Read, "after the failed read: read")
	assert.Equal(t, "|", owner("web"), "after the failed read: web")
	var heads []string
	for _, name := range []string{"api", "web", "empty"} {
		ps, _ := store.ListProjects(ctx, catalog.Filter{Name: name})
		cs, _ := store.Claims(ctx, ps[0].ID)
		h := "-"
		for _, c := range cs {
			if c.Attribute == catalog.AttrHead {
				_ = json.Unmarshal(c.Value, &h)
			}
		}
		heads = append(heads, h)
	}
	assert.Equal(t, []string{"h2", "w2", "-"}, heads)
}

// A draft claimed during a scan is audited, as link_repo would.
func TestScannerAuditsClaimedDraft(t *testing.T) {
	ctx := t.Context()
	store := catalog.NewMemoryStore()
	expires := time.Now().Add(time.Hour)
	require.NoError(t, store.PutProject(ctx, catalog.Project{
		ID: "prj_d", Name: "ledger", Owner: "payments", TemplateName: "web", TemplateVersion: "1.0.0",
		Source: catalog.SourceFeanor, State: catalog.StateClient, DraftExpiresAt: &expires,
	}))
	f := &fakeGitHub{pageSize: 10, orgs: map[string][]map[string]any{"acme": {
		repoNode("R_1", "ledger", map[string]any{"defaultBranchRef": map[string]any{"target": map[string]any{"oid": "l1"}}}),
	}}, files: map[string]map[string]string{"ledger": {"l1:.feanor/answers.json": `{"template":"web","version":"1.0.0","digest":"","inputs":{}}`}}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	res, err := Scanner{Store: store, Connectors: []Connector{GitHub{ConnectorName: "github", API: srv.URL, Token: "t", Orgs: []string{"acme"}, Sleep: noSleep}}}.ScanOnce(ctx)
	require.NoError(t, err, "scan")
	require.Equal(t, 1, res[0].Linked, "scan")
	a := store.Audit()
	require.Len(t, a, 1, "audit")
	assert.Equal(t, "project.linked", a[0].Action, "audit")
	assert.Equal(t, "prj_d", a[0].Subject, "audit")
	assert.Equal(t, "discovery", a[0].Principal, "audit")
}

// A file GitHub gives no text for because it is large is reported by its
// size, not as binary.
func TestReadableLargeFileWithoutText(t *testing.T) {
	_, err := (&blob{Typename: "Blob", ByteSize: 4 << 20}).readable("CODEOWNERS", catalog.MaxCodeownersBytes)
	assert.ErrorContains(t, err, "4194304 bytes")
}

// What a files response says, from the response alone: a repository with
// a field error is left out whole and named once; other field errors are
// reported a few at a time, each cut short; the cost is read when present.
func TestBatchFiles(t *testing.T) {
	blob := func(text string) json.RawMessage {
		b, _ := json.Marshal(map[string]any{"__typename": "Blob", "text": text, "byteSize": len(text), "isBinary": false, "isTruncated": false})
		return b
	}
	repoData := func(codeowners string) json.RawMessage {
		return json.RawMessage(`{"answers":null,"co0":` + string(blob(codeowners)) + `,"co1":null,"co2":null}`)
	}
	ids := map[string]string{"r0": "github.com:R_0", "r1": "github.com:R_1", "r2": "github.com:R_2"}
	data := map[string]json.RawMessage{
		"rateLimit": json.RawMessage(`{"cost":3}`),
		"r0":        repoData("* @acme/x\n"),
		"r1":        json.RawMessage(`{"answers":null,"co0":null,"co1":null,"co2":null}`),
		"r2":        json.RawMessage(`null`), // gone since listing, with no error: nothing to say
	}
	forbidden := []gqlError{
		{Type: "FORBIDDEN", Message: "Resource not accessible", Path: []any{"r1", "answers"}},
		{Type: "FORBIDDEN", Message: "Resource not accessible", Path: []any{"r1", "co0"}},
	}

	read, errs := batchFiles("acme", ids, data, forbidden)
	assert.Equal(t, 3, read.Cost, "cost")
	assert.NotEmpty(t, claimsOf(read.Files["github.com:R_0"]), "R_0's claims")
	assert.Len(t, read.Files, 1, "files")
	if assert.Len(t, errs, 1, "want R_1 named once") {
		assert.ErrorContains(t, errs[0], "repository github.com:R_1: Resource not accessible")
	}
	assert.Len(t, ids, 3, "batchFiles changed its ids")

	// Errors on other fields: the cost is lost, the files still read.
	long := strings.Repeat("x", 10_000)
	var others []gqlError
	for i := range 50 {
		others = append(others, gqlError{Type: "INTERNAL", Message: long, Path: []any{"rateLimit", i}})
	}
	read, errs = batchFiles("acme", map[string]string{"r0": "github.com:R_0"}, map[string]json.RawMessage{"rateLimit": json.RawMessage(`null`), "r0": repoData("* @acme/x\n")}, others)
	assert.Zero(t, read.Cost, "cost")
	assert.NotEmpty(t, claimsOf(read.Files["github.com:R_0"]), "R_0's claims")
	joined := errors.Join(errs...).Error()
	assert.Equal(t, maxGQLErrors, strings.Count(joined, "github graphql: [rateLimit"), "errors reported")
	assert.Contains(t, joined, fmt.Sprintf("and %d more errors", 50-maxGQLErrors))
	assert.LessOrEqual(t, len(joined), maxGQLErrors*700, "errors' length")

	// A repository whose data doesn't decode is reported, not dropped silently.
	_, errs = batchFiles("acme", map[string]string{"r0": "github.com:R_0"}, map[string]json.RawMessage{"r0": json.RawMessage(`[1]`)}, nil)
	if assert.Len(t, errs, 1, "undecodable") {
		assert.ErrorContains(t, errs[0], "repository github.com:R_0", "undecodable")
	}
}
