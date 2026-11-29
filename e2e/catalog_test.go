package e2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/stretchr/testify/require"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/blakepettersson/feanor/internal/catalog"
	"github.com/blakepettersson/feanor/internal/catalog/postgres"
)

func openStore(t *testing.T, dbURL string) *postgres.Store {
	t.Helper()
	s, err := postgres.Open(t.Context(), dbURL)
	require.NoError(t, err, "Open")
	t.Cleanup(s.Close)
	return s
}

var base = time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)

func project(id, name, owner, tmpl, ver string, age time.Duration) catalog.Project {
	return catalog.Project{
		ID: id, Name: name, Owner: owner, RepoURL: "https://github.com/acme/" + name,
		TemplateName: tmpl, TemplateVersion: ver, TemplateDigest: "sha256:x",
		Inputs: map[string]any{"name": name, "port": float64(8080)},
		Source: catalog.SourceFeanor, CreatedBy: "e2e", CreatedAt: base.Add(-age),
	}
}

// migratedVersion returns the latest goose version applied to the database.
func migratedVersion(t *testing.T, dbURL string) int64 {
	t.Helper()
	ctx := t.Context()
	conn, err := pgx.Connect(ctx, dbURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close(ctx) }()
	var v int64
	require.NoError(t, conn.QueryRow(ctx, `SELECT max(version_id) FROM goose_db_version WHERE is_applied`).Scan(&v))
	return v
}

func TestPostgresMigrateIsIdempotent(t *testing.T) {
	dbURL := newDB(t)
	openStore(t, dbURL)
	v := migratedVersion(t, dbURL)
	require.GreaterOrEqual(t, v, int64(1), "version after first open")
	openStore(t, dbURL) // nothing pending: must not fail or re-apply
	assert.Equal(t, v, migratedVersion(t, dbURL), "version changed on second open")
}

// Replicas start at the same time; the advisory lock must serialise them.
func TestPostgresConcurrentMigrate(t *testing.T) {
	dbURL := newDB(t)
	const replicas = 4
	errs := make(chan error, replicas)
	for range replicas {
		go func() {
			s, err := postgres.Open(t.Context(), dbURL)
			if err == nil {
				s.Close()
			}
			errs <- err
		}()
	}
	for range replicas {
		require.NoError(t, <-errs, "concurrent Open")
	}
}

// Databases created before goose (by the old startup schema.sql) have the
// tables but no goose_db_version; migration 1 must adopt them.
func TestPostgresAdoptsPreGooseDatabase(t *testing.T) {
	ctx := t.Context()
	dbURL := newDB(t)
	conn, err := pgx.Connect(ctx, dbURL)
	require.NoError(t, err)
	_, err = conn.Exec(ctx, `
		CREATE TABLE projects (
			id text PRIMARY KEY, name text NOT NULL UNIQUE, owner text NOT NULL, repo_url text NOT NULL,
			template_name text NOT NULL DEFAULT '', template_version text NOT NULL DEFAULT '',
			template_digest text NOT NULL DEFAULT '', inputs jsonb NOT NULL DEFAULT '{}',
			source text NOT NULL, created_by text NOT NULL, created_at timestamptz NOT NULL DEFAULT now());
		CREATE TABLE audit_log (
			id bigserial PRIMARY KEY, at timestamptz NOT NULL DEFAULT now(), principal text NOT NULL,
			client text NOT NULL DEFAULT '', action text NOT NULL, subject text NOT NULL DEFAULT '',
			details jsonb NOT NULL DEFAULT '{}');
		INSERT INTO projects (id, name, owner, repo_url, source, created_by) VALUES ('old', 'legacy', 'a', 'x', 'forge', 'e2e');`)
	_ = conn.Close(ctx)
	require.NoError(t, err)
	s := openStore(t, dbURL)
	// Rows created while the project was called Forge get the new source.
	p, err := s.GetProject(ctx, "old")
	require.NoError(t, err, "existing row after migrate")
	assert.Equal(t, "legacy", p.Name, "existing row after migrate")
	assert.Equal(t, catalog.SourceFeanor, p.Source, "existing row after migrate")
	assert.GreaterOrEqual(t, migratedVersion(t, dbURL), int64(2), "goose version")
}

func TestPostgresRoundTrip(t *testing.T) {
	ctx := t.Context()
	s := openStore(t, newDB(t))
	want := project("p1", "svc", "platform", "go-service", "0.1.0", 0)
	require.NoError(t, s.PutProject(ctx, want))
	got, err := s.GetProject(ctx, "p1")
	require.NoError(t, err)
	assert.Equal(t, want.Name, got.Name, "round trip")
	assert.Equal(t, want.RepoURL, got.RepoURL, "round trip")
	assert.InDelta(t, float64(8080), got.Inputs["port"], 0, "round trip")
	assert.WithinDuration(t, want.CreatedAt, got.CreatedAt, 0, "round trip")
	_, err = s.GetProject(ctx, "missing")
	require.ErrorIs(t, err, catalog.ErrNotFound, "missing")
	// Upsert by ID.
	want.Owner = "payments"
	require.NoError(t, s.PutProject(ctx, want))
	got, _ = s.GetProject(ctx, "p1")
	assert.Equal(t, "payments", got.Owner, "upsert")
}

func TestPostgresNameConflict(t *testing.T) {
	ctx := t.Context()
	s := openStore(t, newDB(t))
	require.NoError(t, s.PutProject(ctx, project("p1", "my-svc", "a", "", "", 0)))
	for _, name := range []string{"my-svc", "My-Svc"} { // names are unique case-insensitively
		require.ErrorIs(t, s.PutProject(ctx, project("p-"+name, name, "a", "", "", 0)), catalog.ErrConflict, name)
	}
}

func TestPostgresListFilters(t *testing.T) {
	ctx := t.Context()
	s := openStore(t, newDB(t))
	for _, p := range []catalog.Project{
		project("1", "billing-api", "payments", "go-service", "0.1.0", 3*time.Hour),
		project("2", "billing_worker", "payments", "go-service", "0.2.0", 2*time.Hour),
		project("3", "Search", "discovery", "py-service", "1.0.0", 1*time.Hour),
	} {
		require.NoError(t, s.PutProject(ctx, p))
	}
	for _, tc := range []struct {
		name   string
		filter catalog.Filter
		want   []string // IDs, newest first
	}{
		{"all, newest first", catalog.Filter{}, []string{"3", "2", "1"}},
		{"exact name ignores case", catalog.Filter{Name: "search"}, []string{"3"}},
		{"name_contains", catalog.Filter{NameContains: "BILLING"}, []string{"2", "1"}},
		{"name_contains treats _ literally", catalog.Filter{NameContains: "_"}, []string{"2"}},
		{"name_contains treats % literally", catalog.Filter{NameContains: "%"}, nil},
		{"owner", catalog.Filter{Owner: "payments"}, []string{"2", "1"}},
		{"template and version", catalog.Filter{TemplateName: "go-service", TemplateVersion: "0.1.0"}, []string{"1"}},
		{"limit", catalog.Filter{Limit: 1}, []string{"3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ps, err := s.ListProjects(ctx, tc.filter)
			require.NoError(t, err)
			var got []string
			for _, p := range ps {
				got = append(got, p.ID)
			}
			require.Equal(t, tc.want, got)
		})
	}
}

func TestPostgresAppendAudit(t *testing.T) {
	ctx := t.Context()
	dbURL := newDB(t)
	s := openStore(t, dbURL)
	require.NoError(t, s.AppendAudit(ctx, catalog.AuditEvent{
		At: base, Principal: "e2e", Action: "project.create", Subject: "p1",
		Details: map[string]any{"repo_url": "https://github.com/acme/svc"},
	}))
	conn, err := pgx.Connect(ctx, dbURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close(ctx) }()
	var action, repoURL string
	require.NoError(t, conn.QueryRow(ctx, `SELECT action, details->>'repo_url' FROM audit_log`).Scan(&action, &repoURL))
	assert.Equal(t, "project.create", action, "audit row")
	assert.Equal(t, "https://github.com/acme/svc", repoURL, "audit row")

	// Append-only, for anyone connected, the app's own role included.
	for _, q := range []string{
		`UPDATE audit_log SET principal = 'someone-else'`,
		`DELETE FROM audit_log`,
		`TRUNCATE audit_log`,
	} {
		_, err := conn.Exec(ctx, q)
		// 42501, insufficient_privilege: the code the trigger raises. The
		// message tells it from a real privilege error, which would mean the
		// test's role, not the trigger, refused; its TG_OP shows which
		// trigger fired.
		op, _, _ := strings.Cut(q, " ")
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr, q)
		assert.Equal(t, "42501", pgErr.Code, q)
		assert.Contains(t, pgErr.Message, "append-only: "+op+" refused", q)
	}
	require.NoError(t, s.AppendAudit(ctx, catalog.AuditEvent{At: base, Principal: "e2e", Action: "project.linked", Subject: "p1"}), "appending after")
	var n int
	require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE principal = 'e2e'`).Scan(&n))
	assert.Equal(t, 2, n, "rows: want both, unchanged")
}

// observed is a repository as discovery records it, with the fields query
// searches.
func observed(t *testing.T, id, name, owner, description, language string, topics ...string) catalog.Observation {
	t.Helper()
	cl := func(source, attr string, v any) catalog.Claim {
		c, err := catalog.NewClaim(source, attr, v)
		require.NoError(t, err)
		return c
	}
	cs := []catalog.Claim{
		cl(catalog.FromGitHubRepo, catalog.AttrName, name),
		cl(catalog.FromGitHubRepo, catalog.AttrRepoURL, "https://github.com/acme/"+name),
		cl(catalog.FromGitHubRepo, catalog.AttrDescription, description),
		cl(catalog.FromGitHubRepo, catalog.AttrLanguage, language),
		cl(catalog.FromGitHubCodeowners, catalog.AttrOwner, owner),
	}
	if len(topics) > 0 {
		cs = append(cs, cl(catalog.FromGitHubRepo, catalog.AttrTopics, topics))
	}
	return catalog.Observation{
		ExternalID: "github.com:" + id, Namespace: "acme",
		Sources: []string{catalog.FromGitHubRepo, catalog.FromGitHubCodeowners}, Claims: cs,
	}
}

// query and language filter alike in both stores: every word somewhere in
// the name, description, language, owner or a topic.
func TestListQuery(t *testing.T) {
	ctx := t.Context()
	page := []catalog.Observation{
		observed(t, "R_1", "ledger", "payments", "Double-entry ledger for card payments", "Go", "kafka", "postgres"),
		observed(t, "R_2", "checkout-web", "storefront", "Checkout pages", "TypeScript", "web"),
		observed(t, "R_3", "fraud", "risk", "Scores card transactions", "Python", "ml", "kafka-streams"),
		observed(t, "R_4", "100%_done", "misc", "Odd characters", "Go"),
		observed(t, "R_5", "uber", "misc", "Über-Service", "Rust"),
	}
	for name, s := range map[string]catalog.Store{"postgres": openStore(t, newDB(t)), "memory": catalog.NewMemoryStore()} {
		obs := s.(interface {
			Observe(context.Context, []catalog.Observation, time.Time) (catalog.ObserveResult, error)
		})
		_, err := obs.Observe(ctx, page, base)
		require.NoError(t, err)
		for _, tc := range []struct {
			filter catalog.Filter
			want   string // names, sorted
		}{
			{catalog.Filter{Query: "KAFKA"}, "fraud ledger"},           // topics, by substring
			{catalog.Filter{Query: "card kafka"}, "fraud ledger"},      // description and topic
			{catalog.Filter{Query: "card web"}, ""},                    // every word must match
			{catalog.Filter{Query: "payments"}, "ledger"},              // owner and description
			{catalog.Filter{Query: "storefront"}, "checkout-web"},      // owner only
			{catalog.Filter{Query: "script"}, "checkout-web"},          // language
			{catalog.Filter{Query: "  checkout  "}, "checkout-web"},    // name, spaces trimmed
			{catalog.Filter{Query: "%"}, "100%_done"},                  // literal, not a pattern
			{catalog.Filter{Query: "_"}, "100%_done"},                  // literal, not a pattern
			{catalog.Filter{Language: "go"}, "100%_done ledger"},       // exact, any case
			{catalog.Filter{Language: "Go", Query: "kafka"}, "ledger"}, // combined
			{catalog.Filter{Language: "Pyth"}, ""},                     // not a substring
			{catalog.Filter{Query: "kafka", Owner: "risk"}, "fraud"},   // with the other filters
			{catalog.Filter{Query: "Über"}, "uber"},                    // non-ASCII letters in the same case
			{catalog.Filter{Query: "über-"}, ""},                       // but not in another: A to Z fold only
			{catalog.Filter{Query: "SERVICE Über"}, "uber"},
			{catalog.Filter{Language: "RUST"}, "uber"},
		} {
			t.Run(fmt.Sprintf("query %q language %q owner %q", tc.filter.Query, tc.filter.Language, tc.filter.Owner), func(t *testing.T) {
				ps, err := s.ListProjects(ctx, tc.filter)
				require.NoError(t, err)
				var got []string
				for _, p := range ps {
					got = append(got, p.Name)
				}
				slices.Sort(got)
				assert.Equal(t, tc.want, strings.Join(got, " "), "%s %+v", name, tc.filter)
			})
		}
	}
}
