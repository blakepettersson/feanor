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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	require.NoError(t, nameTaken("ledger", nil), "a free name")
	err := nameTaken("ledger", []catalog.Project{{Name: "ledger", RepoURL: "https://github.com/acme/ledger"}})
	require.ErrorIs(t, err, ErrNameTaken, "a project")
	require.ErrorContains(t, err, "https://github.com/acme/ledger", "a project")
	expires := coreNow.Add(time.Hour)
	err = nameTaken("ledger", []catalog.Project{{Name: "ledger", State: catalog.StateClient, DraftExpiresAt: &expires}})
	require.ErrorIs(t, err, ErrNameTaken, "a draft")
	assert.ErrorContains(t, err, "2026-11-22T01:00:00Z unless claimed with link_repo", "a draft")
}

func TestNewPreview(t *testing.T) {
	p := newPreview("pv2_x", rendered(map[string]any{"name": "ledger"}), "work", gitprovider.Destination{Location: "acme/ledger", ArchiveDigest: "sha256:arch"})
	assert.Equal(t, "pv2_x", p.PreviewID)
	assert.Equal(t, "work", p.Provider)
	assert.Equal(t, "acme/ledger", p.Destination)
	assert.Equal(t, "sha256:arch", p.ArchiveDigest)
	// Never nil in output, so agents see [] rather than null.
	assert.NotNil(t, p.Warnings)
	assert.Empty(t, p.Warnings)
	require.Len(t, p.Files, 3)
	assert.Equal(t, FileInfo{Path: "main.go", Bytes: 12}, p.Files[2])
	assert.Equal(t, []string{"no teams"}, newPreview("pv2_y", rendered(nil), "work", gitprovider.Destination{Warnings: []string{"no teams"}}).Warnings, "provider warnings")
	// Key files are inline only when small.
	assert.Equal(t, []string{"README.md"}, slices.Sorted(maps.Keys(p.KeyFiles)), "key files")
}

func TestNewProjectAndDraft(t *testing.T) {
	r := rendered(map[string]any{"name": "ledger", "owner": "payments"})
	p := newProject("prj_1", r, "https://github.com/acme/ledger", "dev", coreNow)
	want := catalog.Project{
		ID: "prj_1", Name: "ledger", Owner: "payments", RepoURL: "https://github.com/acme/ledger",
		TemplateName: "svc", TemplateVersion: "1.0.0", TemplateDigest: "sha256:abc", Inputs: r.Inputs,
		Source: catalog.SourceFeanor, CreatedBy: "dev", CreatedAt: coreNow,
	}
	assert.True(t, sameProject(p, want), "project = %+v, want %+v", p, want)
	// Without an owner input, the caller owns it.
	assert.Equal(t, "dev", newProject("prj_2", rendered(map[string]any{"name": "ledger"}), "", "dev", coreNow).Owner)

	d := newDraft("prj_3", r, "dev", coreNow, time.Hour)
	assert.Equal(t, catalog.StateClient, d.State)
	assert.Empty(t, d.RepoURL)
	require.NotNil(t, d.DraftExpiresAt)
	assert.WithinDuration(t, coreNow.Add(time.Hour), *d.DraftExpiresAt, 0)
	// An unset TTL falls back to the default rather than expiring at once.
	for _, ttl := range []time.Duration{0, -time.Hour} {
		d := newDraft("prj_4", r, "dev", coreNow, ttl)
		require.NotNil(t, d.DraftExpiresAt, "ttl %v", ttl)
		assert.WithinDuration(t, coreNow.Add(DefaultDraftTTL), *d.DraftExpiresAt, 0, "ttl %v", ttl)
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
	err := createFailed(cause, "")
	require.ErrorIs(t, err, cause, "nothing created")
	require.EqualError(t, err, "boom", "nothing created")
	err = createFailed(cause, "https://github.com/acme/ledger")
	require.ErrorIs(t, err, cause, "half created")
	require.ErrorContains(t, err, "repository https://github.com/acme/ledger was created", "half created")
	require.ErrorContains(t, err, "delete it before retrying", "half created")
	d := createFailedDetails(cause, "", tpl, "work")
	assert.Equal(t, "boom", d["error"])
	assert.Equal(t, "svc@1.0.0", d["template"])
	assert.Equal(t, "work", d["provider"])
	assert.Nil(t, d["repo_url"])
	d = createFailedDetails(cause, "https://github.com/acme/ledger", tpl, "work")
	assert.Equal(t, "https://github.com/acme/ledger", d["repo_url"])
}

func TestAuditDetails(t *testing.T) {
	tpl := &templates.Template{Manifest: &templates.Manifest{Name: "svc", Version: "1.0.0"}, Digest: "sha256:abc"}
	signed := &templates.Template{
		Manifest: tpl.Manifest, Digest: tpl.Digest,
		Origin: templates.Origin{Repository: "ghcr.io/acme/svc", ManifestDigest: "sha256:man", Signer: "ci@acme"},
	}
	p := newProject("prj_1", rendered(nil), "https://github.com/acme/ledger", "dev", coreNow)

	d := createdDetails(p, tpl, "work", nil)
	assert.Equal(t, p.RepoURL, d["repo_url"], "created")
	assert.Equal(t, "sha256:abc", d["digest"], "created")
	assert.Nil(t, d["warnings"], "created")
	assert.Nil(t, d["manifest_digest"], "created")
	d = createdDetails(p, signed, "work", []string{"no teams"})
	assert.Equal(t, "sha256:man", d["manifest_digest"], "created, signed")
	assert.Equal(t, "ci@acme", d["signer"], "created, signed")
	assert.Equal(t, "ghcr.io/acme/svc", d["package_repository"], "created, signed")
	assert.Equal(t, []string{"no teams"}, asStrings(d["warnings"]), "created, signed")

	dl := &gitprovider.Download{Digest: "sha256:arch", ExpiresAt: coreNow}
	d = deliveryDetails("ledger", tpl, "laptop", dl)
	assert.Equal(t, "sha256:arch", d["archive_digest"], "delivery")
	assert.Equal(t, "2026-11-22T00:00:00Z", d["expires_at"], "delivery")
	draft := newDraft("prj_2", rendered(nil), "dev", coreNow, time.Hour)
	d = draftDetails(draft, signed, "laptop")
	assert.Equal(t, "2026-11-22T01:00:00Z", d["draft_expires_at"], "draft")
	assert.Equal(t, "ci@acme", d["signer"], "draft")
}

func asStrings(v any) []string {
	s, _ := v.([]string)
	return s
}

func TestCheckLinkInput(t *testing.T) {
	require.NoError(t, checkLinkInput("ledger", "https://github.com/acme/ledger"), "valid")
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
		assert.ErrorContains(t, checkLinkInput(tc.name, tc.url), tc.want, "%q %q", tc.name, tc.url)
	}
}

func TestClaimable(t *testing.T) {
	_, err := claimable("ledger", nil)
	require.ErrorIs(t, err, ErrNoDraft, "none")
	_, err = claimable("billing", []catalog.Project{{Name: "billing", RepoURL: "https://github.com/acme/billing"}})
	require.ErrorIs(t, err, ErrNoDraft, "a project with a repository")
	require.ErrorContains(t, err, "already linked to https://github.com/acme/billing", "a project with a repository")
	draft := newDraft("prj_1", rendered(nil), "dev", coreNow, time.Hour)
	got, err := claimable("ledger", []catalog.Project{draft})
	require.NoError(t, err, "a draft")
	assert.Equal(t, "prj_1", got.ID, "a draft")
	l := linked(got, "https://github.com/acme/ledger")
	assert.Empty(t, l.State, "linked")
	assert.Nil(t, l.DraftExpiresAt, "linked")
	assert.Equal(t, "https://github.com/acme/ledger", l.RepoURL, "linked")
	assert.Equal(t, "prj_1", l.ID, "linked")
	assert.Equal(t, catalog.StateClient, draft.State, "linked changed the draft it was given")
}

func TestCompareAnswers(t *testing.T) {
	// Inputs as the catalog holds them: numbers decode as float64 there.
	p := catalog.Project{TemplateName: "svc", TemplateVersion: "1.0.0", TemplateDigest: "sha256:abc", Inputs: map[string]any{"name": "ledger", "port": float64(8080)}}
	ok := `{"template":"svc","version":"1.0.0","digest":"sha256:abc","inputs":{"name":"ledger","port":8080}}`
	require.NoError(t, compareAnswers([]byte(ok), p), "matching")
	for name, b := range map[string]string{
		"template": `{"template":"web","version":"1.0.0","digest":"sha256:abc","inputs":{"name":"ledger","port":8080}}`,
		"digest":   `{"template":"svc","version":"1.0.0","digest":"sha256:other","inputs":{"name":"ledger","port":8080}}`,
		"version":  `{"template":"svc","version":"1.1.0","digest":"sha256:abc","inputs":{"name":"ledger","port":8080}}`,
		"inputs":   `{"template":"svc","version":"1.0.0","digest":"sha256:abc","inputs":{"name":"ledger","port":9090}}`,
		"not json": `not json`,
	} {
		err := compareAnswers([]byte(b), p)
		require.ErrorIs(t, err, ErrRepoMismatch, name)
		// It names what differs, never what the repository says: the server's
		// token may read repositories the caller can't.
		if name != "not json" {
			assert.True(t, strings.HasSuffix(err.Error(), "differ from the draft's (svc@1.0.0): "+name), "%s: %v doesn't name it", name, err)
		}
		for _, secret := range []string{"web", "sha256:other", "1.1.0", "9090", "not json"} {
			assert.NotContains(t, err.Error(), secret, "%s: repeats the repository's value", name)
		}
	}
}

func TestCheckPreviewOptions(t *testing.T) {
	require.NoError(t, checkPreviewOptions("work", "/code"), "valid")
	require.Error(t, checkPreviewOptions(strings.Repeat("p", maxProviderName+1), ""), "a long provider name was accepted")
	assert.Error(t, checkPreviewOptions("", strings.Repeat("d", maxDirectory+1)), "a long directory was accepted")
}

// A read the credentials can't make records the link unchecked; another
// failure stops it, saying what to do; answers decide the rest.
func TestJudgeRepo(t *testing.T) {
	p := catalog.Project{TemplateName: "svc", TemplateVersion: "1.0.0", TemplateDigest: "sha256:abc", Inputs: map[string]any{"name": "ledger"}}
	const url = "https://github.com/acme/ledger"
	ok := []byte(`{"template":"svc","version":"1.0.0","digest":"sha256:abc","inputs":{"name":"ledger"}}`)
	outage := errors.New("HTTP 502")

	c, err := judgeRepo("work", url, nil, fmt.Errorf("private: %w", gitprovider.ErrNotReadable), p)
	require.NoError(t, err, "not readable")
	assert.False(t, c.verified, "not readable")
	assert.Contains(t, c.note, "provider work can't read "+url, "not readable")
	c, err = judgeRepo("work", url, nil, outage, p)
	require.ErrorIs(t, err, outage, "read failed")
	require.ErrorContains(t, err, "push the project first", "read failed")
	assert.False(t, c.verified, "read failed")
	c, err = judgeRepo("work", url, []byte(`{"template":"web"}`), nil, p)
	require.ErrorIs(t, err, ErrRepoMismatch, "differing answers")
	assert.False(t, c.verified, "differing answers")
	c, err = judgeRepo("work", url, ok, nil, p)
	require.NoError(t, err, "matching answers")
	assert.True(t, c.verified, "matching answers")
	assert.Contains(t, c.note, "matches the draft (provider work)", "matching answers")
}

func TestFixedByNewPreview(t *testing.T) {
	for _, err := range []error{ErrNameTaken, ErrTemplateChanged, ErrBadPreview, ErrUnknownProvider, ErrNotAllowed} {
		assert.True(t, FixedByNewPreview(fmt.Errorf("create: %w", err)), "%v: want fixed by a new preview", err)
	}
	for _, err := range []error{nil, errors.New("github: HTTP 500"), ErrRepoMismatch, context.DeadlineExceeded} {
		assert.False(t, FixedByNewPreview(err), "%v: a new preview doesn't fix it", err)
	}
}
