package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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
			if claimsOf(got) != tc.want {
				t.Errorf("claims:\n got %s\nwant %s", claimsOf(got), tc.want)
			}
			if len(got.Problems) != tc.problems {
				t.Errorf("problems = %v", got.Problems)
			}
			if strings.Join(got.Sources, ",") != "github.answers,github.codeowners" {
				t.Errorf("sources = %v", got.Sources)
			}
		})
	}
}

// Repository names and paths go in variables, never into the query text.
func TestFilesQuery(t *testing.T) {
	o := obs(t, "R_1", `x") { evil }`)
	o.Claims = append(o.Claims, headClaim(t, "abc123"))
	noHead := obs(t, "R_2", "empty")
	query, vars, ids := filesQuery("acme", []catalog.Observation{o, noHead})
	if strings.Contains(query, "evil") || vars["r0n"] != `x") { evil }` || vars["r0a"] != "abc123:.feanor/answers.json" || vars["r0c0"] != "abc123:.github/CODEOWNERS" {
		t.Errorf("query %s\nvars %v", query, vars)
	}
	if len(ids) != 1 || ids["r0"] != "github.com:R_1" {
		t.Errorf("ids = %v (a repository without a head has no files to read)", ids)
	}
}

func headClaim(t *testing.T, head string) catalog.Claim {
	t.Helper()
	c, err := catalog.NewClaim(catalog.FromGitHubRepo, catalog.AttrHead, head)
	if err != nil {
		t.Fatal(err)
	}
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
	got, err := gh.ReadFiles(context.Background(), "acme", repos)
	if err == nil {
		t.Error("the failed batch wasn't reported")
	}
	last := repos[filesBatch].ExternalID
	if len(got.Files) != 1 || claimsOf(got.Files[last]) == "" || f.fileRequests != 2 || got.Cost != filesCost {
		t.Errorf("read %d repositories (%v) in %d requests, cost %d", len(got.Files), got.Files, f.fileRequests, got.Cost)
	}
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
	got, err := gh.ReadFiles(context.Background(), "acme", repos)
	if err == nil || strings.Count(err.Error(), "github.com:R_1") != 1 {
		t.Errorf("err = %v; want R_1 named once", err)
	}
	if _, ok := got.Files["github.com:R_1"]; ok || claimsOf(got.Files["github.com:R_0"]) == "" || f.fileRequests != 1 {
		t.Errorf("read %v in %d requests", got.Files, f.fileRequests)
	}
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
	got, err := gh.ReadFiles(context.Background(), "acme", repos)
	if err != nil {
		t.Fatal(err)
	}
	// 4 too large, then 2 read and 2 too large, then 1 read and 1 too large.
	if f.fileRequests != 5 {
		t.Errorf("%d requests, want 5 (no retries of an oversized response)", f.fileRequests)
	}
	for i := range 4 {
		files, ok := got.Files[fmt.Sprintf("github.com:R_%d", i)]
		switch {
		case !ok:
			t.Errorf("r%d not read", i)
		case i == 2 && (len(files.Claims) != 0 || len(files.Problems) != 1 || len(files.Sources) != 2):
			t.Errorf("the oversized repository: %+v", files)
		case i != 2 && !strings.Contains(claimsOf(files), fmt.Sprintf(`"r%d"`, i)):
			t.Errorf("r%d: %s", i, claimsOf(files))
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
	got, err := gh.ReadFiles(context.Background(), "acme", []catalog.Observation{o})
	if err == nil || len(got.Files) != 0 || f.fileRequests != maxAttempts {
		t.Errorf("files %+v, %d requests, %v", got.Files, f.fileRequests, err)
	}
}

// Files are read when a repository is new or its head moved, and again
// after a read failed; never for an unchanged head.
func TestScannerReadsFilesOnlyWhenHeadMoves(t *testing.T) {
	ctx := context.Background()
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
		if err != nil || len(res) != 1 || res[0].Err != nil {
			t.Fatalf("scan: %+v, %v", res, err)
		}
		return res[0]
	}
	owner := func(name string) string {
		t.Helper()
		ps, _ := store.ListProjects(ctx, catalog.Filter{Name: name})
		if len(ps) != 1 {
			t.Fatalf("%s: %+v", name, ps)
		}
		return ps[0].Owner + "|" + ps[0].TemplateName
	}

	if r := scan(); r.Read != 2 || f.fileRequests != 1 || r.Cost != 1+filesCost {
		t.Errorf("first scan read %d repositories in %d requests, cost %d", r.Read, f.fileRequests, r.Cost)
	}
	if owner("api") != "payments|" || owner("web") != "|web" {
		t.Errorf("api %s, web %s", owner("api"), owner("web"))
	}
	if r := scan(); r.Read != 0 || f.fileRequests != 1 || r.Cost != 1 {
		t.Errorf("unchanged heads: read %d, %d requests, cost %d", r.Read, f.fileRequests, r.Cost)
	}

	// api is pushed to: only it is read; web's claims stay.
	f.orgs["acme"][0]["defaultBranchRef"] = head("h2")
	if r := scan(); r.Read != 1 {
		t.Errorf("one head moved: read %d", r.Read)
	}
	if owner("api") != "ledger|" || owner("web") != "|web" {
		t.Errorf("after the push: api %s, web %s", owner("api"), owner("web"))
	}

	// A push removes web's answers.json while reads fail: nothing changes,
	// and the next scan, reads working, sees the file gone.
	f.orgs["acme"][1]["defaultBranchRef"] = head("w2")
	f.failFiles = true
	if r := scan(); r.Read != 0 || owner("web") != "|web" {
		t.Errorf("failed read: read %d, web %s", r.Read, owner("web"))
	}
	f.failFiles = false
	if r := scan(); r.Read != 1 || owner("web") != "|" {
		t.Errorf("after the failed read: read %d, web %s", r.Read, owner("web"))
	}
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
	if strings.Join(heads, ",") != "h2,w2,-" {
		t.Errorf("heads = %v", heads)
	}
}

// A draft claimed during a scan is audited, as link_repo would.
func TestScannerAuditsClaimedDraft(t *testing.T) {
	ctx := context.Background()
	store := catalog.NewMemoryStore()
	expires := time.Now().Add(time.Hour)
	if err := store.PutProject(ctx, catalog.Project{
		ID: "prj_d", Name: "ledger", Owner: "payments", TemplateName: "web", TemplateVersion: "1.0.0",
		Source: catalog.SourceFeanor, State: catalog.StateClient, DraftExpiresAt: &expires,
	}); err != nil {
		t.Fatal(err)
	}
	f := &fakeGitHub{pageSize: 10, orgs: map[string][]map[string]any{"acme": {
		repoNode("R_1", "ledger", map[string]any{"defaultBranchRef": map[string]any{"target": map[string]any{"oid": "l1"}}}),
	}}, files: map[string]map[string]string{"ledger": {"l1:.feanor/answers.json": `{"template":"web","version":"1.0.0","digest":"","inputs":{}}`}}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	res, err := Scanner{Store: store, Connectors: []Connector{GitHub{ConnectorName: "github", API: srv.URL, Token: "t", Orgs: []string{"acme"}, Sleep: noSleep}}}.ScanOnce(ctx)
	if err != nil || res[0].Linked != 1 {
		t.Fatalf("scan = %+v, %v", res, err)
	}
	a := store.Audit()
	if len(a) != 1 || a[0].Action != "project.linked" || a[0].Subject != "prj_d" || a[0].Principal != "discovery" {
		t.Errorf("audit = %+v", a)
	}
}

// A file GitHub gives no text for because it is large is reported by its
// size, not as binary.
func TestReadableLargeFileWithoutText(t *testing.T) {
	_, err := (&blob{Typename: "Blob", ByteSize: 4 << 20}).readable("CODEOWNERS", catalog.MaxCodeownersBytes)
	if err == nil || !strings.Contains(err.Error(), "4194304 bytes") {
		t.Errorf("err = %v", err)
	}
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
	if read.Cost != 3 || claimsOf(read.Files["github.com:R_0"]) == "" || len(read.Files) != 1 {
		t.Errorf("files %v, cost %d", read.Files, read.Cost)
	}
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "repository github.com:R_1: Resource not accessible") {
		t.Errorf("errs = %v; want R_1 named once", errs)
	}
	if len(ids) != 3 {
		t.Errorf("batchFiles changed its ids: %v", ids)
	}

	// Errors on other fields: the cost is lost, the files still read.
	long := strings.Repeat("x", 10_000)
	var others []gqlError
	for i := range 50 {
		others = append(others, gqlError{Type: "INTERNAL", Message: long, Path: []any{"rateLimit", i}})
	}
	read, errs = batchFiles("acme", map[string]string{"r0": "github.com:R_0"}, map[string]json.RawMessage{"rateLimit": json.RawMessage(`null`), "r0": repoData("* @acme/x\n")}, others)
	if read.Cost != 0 || claimsOf(read.Files["github.com:R_0"]) == "" {
		t.Errorf("files %v, cost %d", read.Files, read.Cost)
	}
	joined := errors.Join(errs...).Error()
	if n := strings.Count(joined, "github graphql: [rateLimit"); n != maxGQLErrors {
		t.Errorf("%d errors reported, want %d", n, maxGQLErrors)
	}
	if want := fmt.Sprintf("and %d more errors", 50-maxGQLErrors); !strings.Contains(joined, want) {
		t.Errorf("errors lack %q", want)
	}
	if n, limit := len(joined), maxGQLErrors*700; n > limit {
		t.Errorf("errors are %d bytes, over %d", n, limit)
	}

	// A repository whose data doesn't decode is reported, not dropped silently.
	_, errs = batchFiles("acme", map[string]string{"r0": "github.com:R_0"}, map[string]json.RawMessage{"r0": json.RawMessage(`[1]`)}, nil)
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "repository github.com:R_0") {
		t.Errorf("undecodable: %v", errs)
	}
}
