package e2e

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	_ "github.com/jackc/pgx/v5/stdlib" // the "pgx" database/sql driver goose runs on
	"github.com/pressly/goose/v3"

	"github.com/blakepettersson/feanor/internal/catalog"
)

func sqlExec(t *testing.T, dbURL, q string, args ...any) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	if _, err := conn.Exec(ctx, q, args...); err != nil {
		t.Fatal(err)
	}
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
	ctx := context.Background()
	dbURL := newDB(t)
	s := openStore(t, dbURL)

	// A draft: Feanor claims its name, owner and template, not a repository.
	expires := time.Now().Add(time.Hour)
	p := project("prj_1", "ledger", "payments", "go-service", "1.0.0", 0)
	p.RepoURL, p.State, p.DraftExpiresAt = "", catalog.StateClient, &expires
	if err := s.PutProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	draft, err := s.Claims(ctx, "prj_1")
	if err != nil {
		t.Fatal(err)
	}
	if got := summary(draft); got != "name/feanor owner/feanor template/feanor" {
		t.Fatalf("draft claims = %s", got)
	}
	var tmpl catalog.TemplateClaim
	if err := json.Unmarshal(draft[2].Value, &tmpl); err != nil || tmpl.Name != "go-service" || tmpl.Inputs["port"] != float64(8080) {
		t.Errorf("template claim = %s (%v)", draft[2].Value, err)
	}

	// Linked: a new repo_url claim; the others confirmed, not observed again.
	p.RepoURL, p.State, p.DraftExpiresAt = "https://github.com/acme/ledger", "", nil
	if err := s.PutProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	linked, _ := s.Claims(ctx, "prj_1")
	if got := summary(linked); got != "name/feanor owner/feanor repo_url/feanor template/feanor" {
		t.Fatalf("linked claims = %s", got)
	}
	for i, c := range []catalog.Claim{linked[0], linked[1], linked[3]} {
		if !c.ObservedAt.Equal(draft[i].ObservedAt) || !c.ConfirmedAt.After(draft[i].ConfirmedAt) {
			t.Errorf("%s after link: observed %v -> %v, confirmed %v -> %v", c.Attribute, draft[i].ObservedAt, c.ObservedAt, draft[i].ConfirmedAt, c.ConfirmedAt)
		}
	}

	// Another source's claim outranks Feanor's record, and survives Feanor's
	// next write: the project stored is the resolution, not what was put.
	sqlExec(t, dbURL, `INSERT INTO claims VALUES ('prj_1', 'owner', 'github.codeowners', '"ledger-team"', 'declared', now(), now())`)
	p.Owner = "payments-2"
	if err := s.PutProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetProject(ctx, "prj_1"); got.Owner != "ledger-team" {
		t.Errorf("owner = %q, want CODEOWNERS' over Feanor's", got.Owner)
	}
	if got, _ := s.Claims(ctx, "prj_1"); summary(got) != "name/feanor owner/github.codeowners owner/feanor repo_url/feanor template/feanor" {
		t.Errorf("claims = %s", summary(got))
	}

	// An expired draft is deleted with its claims, as the previous release
	// deletes it too, knowing nothing of claims.
	past := time.Now().Add(-time.Minute)
	old := project("prj_old", "billing", "payments", "go-service", "1.0.0", 0)
	old.RepoURL, old.State, old.DraftExpiresAt = "", catalog.StateClient, &past
	if err := s.PutProject(ctx, old); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Claims(ctx, "prj_old"); err != nil || len(got) != 0 {
		t.Errorf("expired draft's claims = %s, %v", summary(got), err)
	}

	// Linking a draft that expired while link_repo checked it keeps its
	// claims: observed times carry over, and other sources still count.
	sqlExec(t, dbURL, `INSERT INTO claims VALUES ('prj_old', 'owner', 'github.codeowners', '"billing-team"', 'declared', now(), now())`)
	oldObserved := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sqlExec(t, dbURL, `UPDATE claims SET observed_at = $1 WHERE project_id = 'prj_old' AND source = 'feanor'`, oldObserved)
	old.RepoURL, old.State, old.DraftExpiresAt = "https://github.com/acme/billing", "", nil
	if err := s.PutProject(ctx, old); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetProject(ctx, "prj_old"); got.Owner != "billing-team" {
		t.Errorf("relinked owner = %q, want CODEOWNERS' over Feanor's", got.Owner)
	}
	relinked, _ := s.Claims(ctx, "prj_old")
	if len(relinked) == 0 || relinked[0].Attribute != catalog.AttrName || !relinked[0].ObservedAt.Equal(oldObserved) {
		t.Errorf("relinked claims = %+v, want name observed at %v", relinked, oldObserved)
	}
	sqlExec(t, dbURL, `DELETE FROM projects WHERE draft_expires_at <= now()`)
	if got, _ := s.Claims(ctx, "missing"); got == nil || len(got) != 0 {
		t.Errorf("missing project's claims = %#v", got)
	}
}

// A database the previous release wrote: migration 5 turns its projects into
// Feanor's claims, and they resolve to the same projects.
func TestPostgresMigratesProjectsToClaims(t *testing.T) {
	ctx := context.Background()
	dbURL := newDB(t)
	db, err := sql.Open("pgx", dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	gp, err := goose.NewProvider(goose.DialectPostgres, db, os.DirFS("../internal/catalog/postgres/migrations"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gp.UpTo(ctx, 4); err != nil {
		t.Fatal(err)
	}
	sqlExec(t, dbURL, `
		INSERT INTO projects (id, name, owner, repo_url, template_name, template_version, template_digest, inputs, source, created_by, created_at, state, draft_expires_at) VALUES
		('created', 'billing', 'payments', 'https://github.com/acme/billing', 'go-service', '1.0.0', 'sha256:ab', '{"port": 8080}', 'feanor', 'dev', '2026-10-01T09:00:00Z', '', NULL),
		('draft',   'ledger',  'payments', '',                               'py-service', '0.4.0', 'sha256:cd', '{}',             'feanor', 'dev', '2026-10-02T09:00:00Z', 'client', now() + interval '1 day'),
		('bare',    'legacy',  'a',        'x',                              '',           '',      '',          '{}',             'feanor', 'dev', '2026-10-03T09:00:00Z', '', NULL),
		('blank',   'quiet',   E'\t\u00a0\u2003', 'y',                         '',           '',      '',          '{}',             'feanor', 'dev', '2026-10-04T09:00:00Z', '', NULL)`)
	before := map[string]catalog.Project{}
	s := openStore(t, dbURL)
	for _, id := range []string{"created", "draft", "bare", "blank"} {
		if before[id], err = s.GetProject(ctx, id); err != nil {
			t.Fatal(err)
		}
	}

	for id, want := range map[string]string{
		"created": "name/feanor owner/feanor repo_url/feanor template/feanor",
		"draft":   "name/feanor owner/feanor template/feanor",
		"bare":    "name/feanor owner/feanor repo_url/feanor",
		// Blank to Go's unicode.IsSpace, so no owner claim, whatever the locale.
		"blank": "name/feanor repo_url/feanor",
	} {
		cs, err := s.Claims(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got := summary(cs); got != want {
			t.Errorf("%s: claims = %s, want %s", id, got, want)
		}
		for _, c := range cs {
			if c.Confidence != catalog.Declared || !c.ObservedAt.Equal(before[id].CreatedAt) || !c.ConfirmedAt.Equal(before[id].CreatedAt) {
				t.Errorf("%s: %+v, want declared and observed when the project was created", id, c)
			}
		}
		// What the migration wrote is what this release would have: putting
		// the project again changes no value, so none is observed anew.
		mine, err := catalog.FeanorClaims(before[id])
		if err != nil {
			t.Fatal(err)
		}
		next, resolved, err := catalog.PutProjectClaims(cs, before[id], time.Now())
		if err != nil {
			t.Fatal(err)
		}
		want := before[id]
		if strings.TrimSpace(want.Owner) == "" {
			want.Owner = "" // a blank owner is no owner: nothing claims it
		}
		if !reflect.DeepEqual(resolved, want) || len(next) != len(mine) {
			t.Errorf("%s: resolves to %+v, want %+v", id, resolved, want)
		}
		for i, c := range next {
			if !c.ObservedAt.Equal(cs[i].ObservedAt) {
				t.Errorf("%s: migrated %s claim differs from this release's: %s vs %s", id, c.Attribute, cs[i].Value, c.Value)
			}
		}
	}
}
