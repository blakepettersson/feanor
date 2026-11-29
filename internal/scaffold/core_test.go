package scaffold

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/blakepettersson/feanor/internal/catalog"
	"github.com/blakepettersson/feanor/internal/gitprovider"
	"github.com/blakepettersson/feanor/internal/templates"
)

// The core needs no catalog, provider or clock: these tests build values.

// Not UTC, so the tests see that audit details and errors convert times to UTC.
var coreNow = time.Date(2026, 11, 22, 1, 0, 0, 0, time.FixedZone("CET", 3600))

func rendered(inputs map[string]any) *templates.Rendered {
	return &templates.Rendered{
		Template: "svc", Version: "1.0.0", Digest: "sha256:abc", Inputs: inputs,
		Repo: templates.RepoSpec{Name: "ledger"},
		Files: []templates.File{
			{Path: "README.md", Content: []byte("# ledger")},
			{Path: "CODEOWNERS", Content: []byte(strings.Repeat("x", maxKeyFile+1))},
			{Path: "main.go", Content: []byte("package main")},
		},
	}
}

func TestNameTaken(t *testing.T) {
	if err := nameTaken("ledger", nil); err != nil {
		t.Errorf("a free name: %v", err)
	}
	err := nameTaken("ledger", []catalog.Project{{Name: "ledger", RepoURL: "https://github.com/acme/ledger"}})
	if !errors.Is(err, ErrNameTaken) || !strings.Contains(err.Error(), "https://github.com/acme/ledger") {
		t.Errorf("a project: %v", err)
	}
	expires := coreNow.Add(time.Hour)
	err = nameTaken("ledger", []catalog.Project{{Name: "ledger", State: catalog.StateClient, DraftExpiresAt: &expires}})
	if !errors.Is(err, ErrNameTaken) || !strings.Contains(err.Error(), "2026-11-22T01:00:00Z unless claimed with link_repo") {
		t.Errorf("a draft: %v", err)
	}
}

func TestNewPreview(t *testing.T) {
	p := newPreview("pv2_x", rendered(map[string]any{"name": "ledger"}), "work", gitprovider.Destination{Location: "acme/ledger", ArchiveDigest: "sha256:arch"})
	if p.PreviewID != "pv2_x" || p.Provider != "work" || p.Destination != "acme/ledger" || p.ArchiveDigest != "sha256:arch" {
		t.Errorf("preview = %+v", p)
	}
	// Never nil in output, so agents see [] rather than null.
	if p.Warnings == nil || len(p.Warnings) != 0 || len(p.Files) != 3 || p.Files[2] != (FileInfo{Path: "main.go", Bytes: 12}) {
		t.Errorf("warnings %v, files %+v", p.Warnings, p.Files)
	}
	if w := newPreview("pv2_y", rendered(nil), "work", gitprovider.Destination{Warnings: []string{"no teams"}}).Warnings; !slices.Equal(w, []string{"no teams"}) {
		t.Errorf("provider warnings = %v", w)
	}
	// Key files are inline only when small.
	if got := slices.Sorted(maps.Keys(p.KeyFiles)); !slices.Equal(got, []string{"README.md"}) {
		t.Errorf("key files = %v", got)
	}
}

func TestNewProjectAndDraft(t *testing.T) {
	r := rendered(map[string]any{"name": "ledger", "owner": "payments"})
	p := newProject("prj_1", r, "https://github.com/acme/ledger", "dev", coreNow)
	want := catalog.Project{
		ID: "prj_1", Name: "ledger", Owner: "payments", RepoURL: "https://github.com/acme/ledger",
		TemplateName: "svc", TemplateVersion: "1.0.0", TemplateDigest: "sha256:abc", Inputs: r.Inputs,
		Source: catalog.SourceFeanor, CreatedBy: "dev", CreatedAt: coreNow,
	}
	if !sameProject(p, want) {
		t.Errorf("project = %+v, want %+v", p, want)
	}
	// Without an owner input, the caller owns it.
	if p := newProject("prj_2", rendered(map[string]any{"name": "ledger"}), "", "dev", coreNow); p.Owner != "dev" {
		t.Errorf("owner = %q", p.Owner)
	}

	d := newDraft("prj_3", r, "dev", coreNow, time.Hour)
	if d.State != catalog.StateClient || d.RepoURL != "" || d.DraftExpiresAt == nil || !d.DraftExpiresAt.Equal(coreNow.Add(time.Hour)) {
		t.Errorf("draft = %+v", d)
	}
	// An unset TTL falls back to the default rather than expiring at once.
	for _, ttl := range []time.Duration{0, -time.Hour} {
		if d := newDraft("prj_4", r, "dev", coreNow, ttl); !d.DraftExpiresAt.Equal(coreNow.Add(DefaultDraftTTL)) {
			t.Errorf("ttl %v: expires %v", ttl, d.DraftExpiresAt)
		}
	}
}

func sameProject(a, b catalog.Project) bool {
	return a.ID == b.ID && a.Name == b.Name && a.Owner == b.Owner && a.RepoURL == b.RepoURL &&
		a.TemplateName == b.TemplateName && a.TemplateVersion == b.TemplateVersion && a.TemplateDigest == b.TemplateDigest &&
		sameJSON(a.Inputs, b.Inputs) && a.Source == b.Source && a.CreatedBy == b.CreatedBy && a.CreatedAt.Equal(b.CreatedAt) &&
		a.State == b.State && (a.DraftExpiresAt == nil) == (b.DraftExpiresAt == nil)
}

func TestCreateFailed(t *testing.T) {
	cause := errors.New("boom")
	tpl := &templates.Template{Manifest: &templates.Manifest{Name: "svc", Version: "1.0.0"}}
	// Nothing was created: the provider's error as it is, unwrapped.
	if err := createFailed(cause, ""); !errors.Is(err, cause) || err.Error() != "boom" {
		t.Errorf("nothing created: %v", err)
	}
	err := createFailed(cause, "https://github.com/acme/ledger")
	if !errors.Is(err, cause) || !strings.Contains(err.Error(), "repository https://github.com/acme/ledger was created") || !strings.Contains(err.Error(), "delete it before retrying") {
		t.Errorf("half created: %v", err)
	}
	if d := createFailedDetails(cause, "", tpl, "work"); d["error"] != "boom" || d["template"] != "svc@1.0.0" || d["provider"] != "work" || d["repo_url"] != nil {
		t.Errorf("details = %v", d)
	}
	if d := createFailedDetails(cause, "https://github.com/acme/ledger", tpl, "work"); d["repo_url"] != "https://github.com/acme/ledger" {
		t.Errorf("details = %v", d)
	}
}

func TestAuditDetails(t *testing.T) {
	tpl := &templates.Template{Manifest: &templates.Manifest{Name: "svc", Version: "1.0.0"}, Digest: "sha256:abc"}
	signed := &templates.Template{
		Manifest: tpl.Manifest, Digest: tpl.Digest,
		Origin: templates.Origin{Repository: "ghcr.io/acme/svc", ManifestDigest: "sha256:man", Signer: "ci@acme"},
	}
	p := newProject("prj_1", rendered(nil), "https://github.com/acme/ledger", "dev", coreNow)

	d := createdDetails(p, tpl, "work", nil)
	if d["repo_url"] != p.RepoURL || d["digest"] != "sha256:abc" || d["warnings"] != nil || d["manifest_digest"] != nil {
		t.Errorf("created = %v", d)
	}
	d = createdDetails(p, signed, "work", []string{"no teams"})
	if d["manifest_digest"] != "sha256:man" || d["signer"] != "ci@acme" || d["package_repository"] != "ghcr.io/acme/svc" || !slices.Equal(asStrings(d["warnings"]), []string{"no teams"}) {
		t.Errorf("created, signed = %v", d)
	}

	dl := &gitprovider.Download{Digest: "sha256:arch", ExpiresAt: coreNow}
	if d := deliveryDetails("ledger", tpl, "laptop", dl); d["archive_digest"] != "sha256:arch" || d["expires_at"] != "2026-11-22T00:00:00Z" {
		t.Errorf("delivery = %v", d)
	}
	draft := newDraft("prj_2", rendered(nil), "dev", coreNow, time.Hour)
	if d := draftDetails(draft, signed, "laptop"); d["draft_expires_at"] != "2026-11-22T01:00:00Z" || d["signer"] != "ci@acme" {
		t.Errorf("draft = %v", d)
	}
}

func asStrings(v any) []string {
	s, _ := v.([]string)
	return s
}

func TestCheckLinkInput(t *testing.T) {
	if err := checkLinkInput("ledger", "https://github.com/acme/ledger"); err != nil {
		t.Errorf("valid: %v", err)
	}
	for _, tc := range []struct{ name, url, want string }{
		{"ledger", "http://github.com/acme/ledger", "https URL"},
		{"ledger", "https://tok@github.com/acme/ledger", "https URL"},
		{"ledger", "https://github.com/acme/ledger?x=1", "https URL"},
		{"ledger", "https://github.com/acme/ledger#readme", "https URL"},
		{"ledger", "github.com/acme/ledger", "https URL"},
		{"ledger", "https://gitlab.example/", "https URL"},
		{"", "https://github.com/acme/ledger", "name is required"},
		{"  ", "https://github.com/acme/ledger", "name is required"},
		{strings.Repeat("a", maxLinkName+1), "https://github.com/acme/ledger", "too long"},
		{"ledger", "https://github.com/" + strings.Repeat("a", maxLinkURL), "too long"},
	} {
		if err := checkLinkInput(tc.name, tc.url); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q %q: %v, want %q", tc.name, tc.url, err, tc.want)
		}
	}
}

func TestClaimable(t *testing.T) {
	if _, err := claimable("ledger", nil); !errors.Is(err, ErrNoDraft) {
		t.Errorf("none: %v", err)
	}
	_, err := claimable("billing", []catalog.Project{{Name: "billing", RepoURL: "https://github.com/acme/billing"}})
	if !errors.Is(err, ErrNoDraft) || !strings.Contains(err.Error(), "already linked to https://github.com/acme/billing") {
		t.Errorf("a project with a repository: %v", err)
	}
	draft := newDraft("prj_1", rendered(nil), "dev", coreNow, time.Hour)
	got, err := claimable("ledger", []catalog.Project{draft})
	if err != nil || got.ID != "prj_1" {
		t.Errorf("a draft: %+v, %v", got, err)
	}
	l := linked(got, "https://github.com/acme/ledger")
	if l.State != "" || l.DraftExpiresAt != nil || l.RepoURL != "https://github.com/acme/ledger" || l.ID != "prj_1" {
		t.Errorf("linked = %+v", l)
	}
	if draft.State != catalog.StateClient {
		t.Error("linked changed the draft it was given")
	}
}

func TestCompareAnswers(t *testing.T) {
	// Inputs as the catalog holds them: numbers decode as float64 there.
	p := catalog.Project{TemplateName: "svc", TemplateVersion: "1.0.0", TemplateDigest: "sha256:abc", Inputs: map[string]any{"name": "ledger", "port": float64(8080)}}
	ok := `{"template":"svc","version":"1.0.0","digest":"sha256:abc","inputs":{"name":"ledger","port":8080}}`
	if err := compareAnswers([]byte(ok), p); err != nil {
		t.Errorf("matching: %v", err)
	}
	for name, b := range map[string]string{
		"template": `{"template":"web","version":"1.0.0","digest":"sha256:abc","inputs":{"name":"ledger","port":8080}}`,
		"digest":   `{"template":"svc","version":"1.0.0","digest":"sha256:other","inputs":{"name":"ledger","port":8080}}`,
		"version":  `{"template":"svc","version":"1.1.0","digest":"sha256:abc","inputs":{"name":"ledger","port":8080}}`,
		"inputs":   `{"template":"svc","version":"1.0.0","digest":"sha256:abc","inputs":{"name":"ledger","port":9090}}`,
		"not json": `not json`,
	} {
		err := compareAnswers([]byte(b), p)
		if !errors.Is(err, ErrRepoMismatch) {
			t.Errorf("%s: %v", name, err)
		}
		// It names what differs, never what the repository says: the server's
		// token may read repositories the caller can't.
		if name != "not json" && !strings.HasSuffix(err.Error(), "differ from the draft's (svc@1.0.0): "+name) {
			t.Errorf("%s: %v doesn't name it", name, err)
		}
		for _, secret := range []string{"web", "sha256:other", "1.1.0", "9090", "not json"} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("%s: %v repeats the repository's %q", name, err, secret)
			}
		}
	}
}

func TestCheckPreviewOptions(t *testing.T) {
	if err := checkPreviewOptions("work", "/code"); err != nil {
		t.Errorf("valid: %v", err)
	}
	if err := checkPreviewOptions(strings.Repeat("p", maxProviderName+1), ""); err == nil {
		t.Error("a long provider name was accepted")
	}
	if err := checkPreviewOptions("", strings.Repeat("d", maxDirectory+1)); err == nil {
		t.Error("a long directory was accepted")
	}
}

// A read the credentials can't make records the link unchecked; another
// failure stops it, saying what to do; answers decide the rest.
func TestJudgeRepo(t *testing.T) {
	p := catalog.Project{TemplateName: "svc", TemplateVersion: "1.0.0", TemplateDigest: "sha256:abc", Inputs: map[string]any{"name": "ledger"}}
	const url = "https://github.com/acme/ledger"
	ok := []byte(`{"template":"svc","version":"1.0.0","digest":"sha256:abc","inputs":{"name":"ledger"}}`)
	outage := errors.New("HTTP 502")

	c, err := judgeRepo("work", url, nil, fmt.Errorf("private: %w", gitprovider.ErrNotReadable), p)
	if err != nil || c.verified || !strings.Contains(c.note, "provider work can't read "+url) {
		t.Errorf("not readable: %+v, %v", c, err)
	}
	if c, err := judgeRepo("work", url, nil, outage, p); !errors.Is(err, outage) || !strings.Contains(err.Error(), "push the project first") || c.verified {
		t.Errorf("read failed: %+v, %v", c, err)
	}
	if c, err := judgeRepo("work", url, []byte(`{"template":"web"}`), nil, p); !errors.Is(err, ErrRepoMismatch) || c.verified {
		t.Errorf("differing answers: %+v, %v", c, err)
	}
	if c, err := judgeRepo("work", url, ok, nil, p); err != nil || !c.verified || !strings.Contains(c.note, "matches the draft (provider work)") {
		t.Errorf("matching answers: %+v, %v", c, err)
	}
}

func TestFixedByNewPreview(t *testing.T) {
	for _, err := range []error{ErrNameTaken, ErrTemplateChanged, ErrBadPreview, ErrUnknownProvider, ErrNotAllowed} {
		if !FixedByNewPreview(fmt.Errorf("create: %w", err)) {
			t.Errorf("%v: want fixed by a new preview", err)
		}
	}
	for _, err := range []error{nil, errors.New("github: HTTP 500"), ErrRepoMismatch, context.DeadlineExceeded} {
		if FixedByNewPreview(err) {
			t.Errorf("%v: a new preview doesn't fix it", err)
		}
	}
}
