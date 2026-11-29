package e2e

import (
	"database/sql"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/stretchr/testify/require"

	"github.com/jackc/pgx/v5"
	_ "github.com/jackc/pgx/v5/stdlib" // the "pgx" database/sql driver goose runs on
	"github.com/pressly/goose/v3"

	"github.com/blakepettersson/feanor/internal/catalog"
)

func sqlExec(t *testing.T, dbURL, q string, args ...any) {
	t.Helper()
	ctx := t.Context()
	conn, err := pgx.Connect(ctx, dbURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close(ctx) }()
	_, err = conn.Exec(ctx, q, args...)
	require.NoError(t, err)
}

// summary is claims as "attribute/source", in the store's order.
func summary(cs []catalog.Claim) string {
	var out []string
	for _, c := range cs {
		out = append(out, c.Attribute+"/"+c.Source)
	}
	return strings.Join(out, " ")
}

func TestPostgresClaims(t *testing.T) {
	ctx := t.Context()
	dbURL := newDB(t)
	s := openStore(t, dbURL)

	// A draft: Feanor claims its name, owner and template, not a repository.
	expires := time.Now().Add(time.Hour)
	p := project("prj_1", "ledger", "payments", "go-service", "1.0.0", 0)
	p.RepoURL, p.State, p.DraftExpiresAt = "", catalog.StateClient, &expires
	require.NoError(t, s.PutProject(ctx, p))
	draft, err := s.Claims(ctx, "prj_1")
	require.NoError(t, err)
	require.Equal(t, "name/feanor owner/feanor template/feanor", summary(draft), "draft claims")
	var tmpl catalog.TemplateClaim
	require.NoError(t, json.Unmarshal(draft[2].Value, &tmpl), "template claim = %s", draft[2].Value)
	assert.Equal(t, "go-service", tmpl.Name, "template claim = %s", draft[2].Value)
	assert.InDelta(t, float64(8080), tmpl.Inputs["port"], 0, "template claim = %s", draft[2].Value)

	// Linked: a new repo_url claim; the others confirmed, not observed again.
	p.RepoURL, p.State, p.DraftExpiresAt = "https://github.com/acme/ledger", "", nil
	require.NoError(t, s.PutProject(ctx, p))
	linked, _ := s.Claims(ctx, "prj_1")
	require.Equal(t, "name/feanor owner/feanor repo_url/feanor template/feanor", summary(linked), "linked claims")
	for i, c := range []catalog.Claim{linked[0], linked[1], linked[3]} {
		assert.WithinDuration(t, draft[i].ObservedAt, c.ObservedAt, 0, "%s after link: observed again", c.Attribute)
		assert.True(t, c.ConfirmedAt.After(draft[i].ConfirmedAt), "%s after link: confirmed %v -> %v", c.Attribute, draft[i].ConfirmedAt, c.ConfirmedAt)
	}

	// Another source's claim outranks Feanor's record, and survives Feanor's
	// next write: the project stored is the resolution, not what was put.
	sqlExec(t, dbURL, `INSERT INTO claims VALUES ('prj_1', 'owner', 'github.codeowners', '"ledger-team"', 'declared', now(), now())`)
	p.Owner = "payments-2"
	require.NoError(t, s.PutProject(ctx, p))
	got, _ := s.GetProject(ctx, "prj_1")
	assert.Equal(t, "ledger-team", got.Owner, "want CODEOWNERS' owner over Feanor's")
	claims, _ := s.Claims(ctx, "prj_1")
	assert.Equal(t, "name/feanor owner/github.codeowners owner/feanor repo_url/feanor template/feanor", summary(claims))

	// An expired draft is deleted with its claims, as the previous release
	// deletes it too, knowing nothing of claims.
	past := time.Now().Add(-time.Minute)
	old := project("prj_old", "billing", "payments", "go-service", "1.0.0", 0)
	old.RepoURL, old.State, old.DraftExpiresAt = "", catalog.StateClient, &past
	require.NoError(t, s.PutProject(ctx, old))
	claims, err = s.Claims(ctx, "prj_old")
	require.NoError(t, err, "expired draft's claims")
	assert.Empty(t, claims, "expired draft's claims = %s", summary(claims))

	// Linking a draft that expired while link_repo checked it keeps its
	// claims: observed times carry over, and other sources still count.
	sqlExec(t, dbURL, `INSERT INTO claims VALUES ('prj_old', 'owner', 'github.codeowners', '"billing-team"', 'declared', now(), now())`)
	oldObserved := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sqlExec(t, dbURL, `UPDATE claims SET observed_at = $1 WHERE project_id = 'prj_old' AND source = 'feanor'`, oldObserved)
	old.RepoURL, old.State, old.DraftExpiresAt = "https://github.com/acme/billing", "", nil
	require.NoError(t, s.PutProject(ctx, old))
	got, _ = s.GetProject(ctx, "prj_old")
	assert.Equal(t, "billing-team", got.Owner, "relinked owner: want CODEOWNERS' over Feanor's")
	relinked, _ := s.Claims(ctx, "prj_old")
	if assert.NotEmpty(t, relinked, "relinked claims") {
		assert.Equal(t, catalog.AttrName, relinked[0].Attribute, "relinked claims = %+v", relinked)
		assert.WithinDuration(t, oldObserved, relinked[0].ObservedAt, 0, "relinked name's observed time")
	}
	sqlExec(t, dbURL, `DELETE FROM projects WHERE draft_expires_at <= now()`)
	missing, _ := s.Claims(ctx, "missing")
	assert.NotNil(t, missing, "missing project's claims")
	assert.Empty(t, missing, "missing project's claims")
}

// A database the previous release wrote: migration 5 turns its projects into
// Feanor's claims, and they resolve to the same projects.
func TestPostgresMigratesProjectsToClaims(t *testing.T) {
	ctx := t.Context()
	dbURL := newDB(t)
	db, err := sql.Open("pgx", dbURL)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	gp, err := goose.NewProvider(goose.DialectPostgres, db, os.DirFS("../internal/catalog/postgres/migrations"))
	require.NoError(t, err)
	_, err = gp.UpTo(ctx, 4)
	require.NoError(t, err)
	sqlExec(t, dbURL, `
		INSERT INTO projects (id, name, owner, repo_url, template_name, template_version, template_digest, inputs, source, created_by, created_at, state, draft_expires_at) VALUES
		('created', 'billing', 'payments', 'https://github.com/acme/billing', 'go-service', '1.0.0', 'sha256:ab', '{"port": 8080}', 'feanor', 'dev', '2026-10-01T09:00:00Z', '', NULL),
		('draft',   'ledger',  'payments', '',                               'py-service', '0.4.0', 'sha256:cd', '{}',             'feanor', 'dev', '2026-10-02T09:00:00Z', 'client', now() + interval '1 day'),
		('bare',    'legacy',  'a',        'x',                              '',           '',      '',          '{}',             'feanor', 'dev', '2026-10-03T09:00:00Z', '', NULL),
		('blank',   'quiet',   E'\t\u00a0\u2003', 'y',                         '',           '',      '',          '{}',             'feanor', 'dev', '2026-10-04T09:00:00Z', '', NULL)`)
	before := map[string]catalog.Project{}
	s := openStore(t, dbURL)
	for _, id := range []string{"created", "draft", "bare", "blank"} {
		before[id], err = s.GetProject(ctx, id)
		require.NoError(t, err)
	}

	for id, want := range map[string]string{
		"created": "name/feanor owner/feanor repo_url/feanor template/feanor",
		"draft":   "name/feanor owner/feanor template/feanor",
		"bare":    "name/feanor owner/feanor repo_url/feanor",
		// Blank to Go's unicode.IsSpace, so no owner claim, whatever the locale.
		"blank": "name/feanor repo_url/feanor",
	} {
		cs, err := s.Claims(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, want, summary(cs), "%s: claims", id)
		for _, c := range cs {
			assert.Equal(t, catalog.Declared, c.Confidence, "%s: %+v", id, c)
			assert.WithinDuration(t, before[id].CreatedAt, c.ObservedAt, 0, "%s: %+v, want observed when the project was created", id, c)
			assert.WithinDuration(t, before[id].CreatedAt, c.ConfirmedAt, 0, "%s: %+v, want confirmed when the project was created", id, c)
		}
		// What the migration wrote is what this release would have: putting
		// the project again changes no value, so none is observed anew.
		mine, err := catalog.FeanorClaims(before[id])
		require.NoError(t, err)
		next, resolved, err := catalog.PutProjectClaims(cs, before[id], time.Now())
		require.NoError(t, err)
		want := before[id]
		if strings.TrimSpace(want.Owner) == "" {
			want.Owner = "" // a blank owner is no owner: nothing claims it
		}
		assert.Equal(t, want, resolved, "%s: resolves to", id)
		assert.Len(t, next, len(mine), "%s: claims", id)
		for i, c := range next {
			assert.WithinDuration(t, cs[i].ObservedAt, c.ObservedAt, 0, "%s: migrated %s claim differs from this release's: %s vs %s", id, c.Attribute, cs[i].Value, c.Value)
		}
	}
}
