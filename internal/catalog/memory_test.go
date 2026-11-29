package catalog

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// MemoryStore records Feanor's claims as Postgres does (e2e covers that
// one): on create, on a link, and gone with an expired draft.
func TestMemoryStoreClaims(t *testing.T) {
	ctx := t.Context()
	now := t0
	s := NewMemoryStore()
	s.Now = func() time.Time { return now }

	expires := t0.Add(time.Hour)
	draft := Project{ID: "prj_1", Name: "ledger", Owner: "payments", TemplateName: "go-service", TemplateVersion: "1.0.0", State: StateClient, DraftExpiresAt: &expires}
	require.NoError(t, s.PutProject(ctx, draft))
	got, err := s.Claims(ctx, "prj_1")
	require.NoError(t, err)
	assert.Equal(t, "name owner template", attributes(got), "draft claims")

	// Linked later: the URL is a new claim, the owner the same one confirmed.
	now = t1
	linked := draft
	linked.RepoURL, linked.State, linked.DraftExpiresAt = "https://github.com/acme/ledger", "", nil
	require.NoError(t, s.PutProject(ctx, linked))
	got, _ = s.Claims(ctx, "prj_1")
	require.Equal(t, "name owner repo_url template", attributes(got), "linked claims")
	assert.WithinDuration(t, t0, got[1].ObservedAt, 0, "owner observed after link")
	assert.WithinDuration(t, t1, got[1].ConfirmedAt, 0, "owner confirmed after link")
	assert.WithinDuration(t, t1, got[2].ObservedAt, 0, "repo_url observed after link")

	// An expired draft takes its claims with it.
	require.NoError(t, s.PutProject(ctx, Project{ID: "prj_2", Name: "billing", Owner: "payments", DraftExpiresAt: &expires}))
	now = t2
	got, _ = s.Claims(ctx, "prj_2")
	assert.Empty(t, got, "expired draft's claims")
	require.NoError(t, s.PutProject(ctx, Project{ID: "prj_3", Name: "billing", Owner: "ledger"}), "expired draft's name")
	assert.NotContains(t, s.claims, "prj_2", "expired draft's claims kept after it was dropped")
	got, err = s.Claims(ctx, "missing")
	require.NoError(t, err, "missing project")
	assert.NotNil(t, got, "missing project")
	assert.Empty(t, got, "missing project")

	// A caller editing what Claims returned doesn't edit the store.
	got, _ = s.Claims(ctx, "prj_1")
	got[0].Value[1] = 'X'
	again, _ := s.Claims(ctx, "prj_1")
	assert.Equal(t, `"ledger"`, string(again[0].Value), "stored claim edited through Claims")

	// Linking a draft that expired while it was checked keeps its claims:
	// observed times carry over, and other sources still count.
	gone := t2.Add(-time.Minute)
	old := Project{ID: "prj_4", Name: "audit", Owner: "payments", DraftExpiresAt: &gone}
	now = t1
	require.NoError(t, s.PutProject(ctx, old))
	s.claims["prj_4"] = append(s.claims["prj_4"], at(claim(t, FromGitHubCodeowners, AttrOwner, "audit-team"), t1, t1))
	now = t2
	old.RepoURL, old.DraftExpiresAt = "https://github.com/acme/audit", nil
	require.NoError(t, s.PutProject(ctx, old))
	p, _ := s.GetProject(ctx, "prj_4")
	assert.Equal(t, "audit-team", p.Owner, "relinked owner: CODEOWNERS' over Feanor's")
	got, _ = s.Claims(ctx, "prj_4")
	require.NotEmpty(t, got, "relinked claims")
	assert.Equal(t, AttrName, got[0].Attribute, "relinked claims")
	assert.WithinDuration(t, t1, got[0].ObservedAt, 0, "relinked name observed")
}

func attributes(cs []Claim) string {
	var s string
	for i, c := range cs {
		if i > 0 {
			s += " "
		}
		s += c.Attribute
		if c.Source != FromFeanor {
			s += "(" + c.Source + ")"
		}
	}
	return s
}
