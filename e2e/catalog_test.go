package e2e

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/blakepettersson/forge/internal/catalog"
	"github.com/blakepettersson/forge/internal/catalog/postgres"
)

func openStore(t *testing.T, dbURL string) *postgres.Store {
	t.Helper()
	s, err := postgres.Open(context.Background(), dbURL)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(s.Close)
	return s
}

var base = time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)

func project(id, name, owner, tmpl, ver string, age time.Duration) catalog.Project {
	return catalog.Project{
		ID: id, Name: name, Owner: owner, RepoURL: "https://github.com/acme/" + name,
		TemplateName: tmpl, TemplateVersion: ver, TemplateDigest: "sha256:x",
		Inputs: map[string]any{"name": name, "port": float64(8080)},
		Source: catalog.SourceForge, CreatedBy: "e2e", CreatedAt: base.Add(-age),
	}
}

func TestPostgresSchemaIsIdempotent(t *testing.T) {
	dbURL := newDB(t)
	openStore(t, dbURL)
	openStore(t, dbURL) // applying the schema again must not fail
}

func TestPostgresRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, newDB(t))
	want := project("p1", "svc", "platform", "go-service", "0.1.0", 0)
	if err := s.PutProject(ctx, want); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetProject(ctx, "p1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != want.Name || got.RepoURL != want.RepoURL || got.Inputs["port"] != float64(8080) || !got.CreatedAt.Equal(want.CreatedAt) {
		t.Errorf("round trip:\n got %+v\nwant %+v", got, want)
	}
	if _, err := s.GetProject(ctx, "missing"); !errors.Is(err, catalog.ErrNotFound) {
		t.Errorf("missing: want ErrNotFound, got %v", err)
	}
	// Upsert by ID.
	want.Owner = "payments"
	if err := s.PutProject(ctx, want); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetProject(ctx, "p1"); got.Owner != "payments" {
		t.Errorf("upsert: owner = %q", got.Owner)
	}
}

func TestPostgresNameConflict(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, newDB(t))
	if err := s.PutProject(ctx, project("p1", "my-svc", "a", "", "", 0)); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"my-svc", "My-Svc"} { // names are unique case-insensitively
		if err := s.PutProject(ctx, project("p-"+name, name, "a", "", "", 0)); !errors.Is(err, catalog.ErrConflict) {
			t.Errorf("%s: want ErrConflict, got %v", name, err)
		}
	}
}

func TestPostgresListFilters(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, newDB(t))
	for _, p := range []catalog.Project{
		project("1", "billing-api", "payments", "go-service", "0.1.0", 3*time.Hour),
		project("2", "billing_worker", "payments", "go-service", "0.2.0", 2*time.Hour),
		project("3", "Search", "discovery", "py-service", "1.0.0", 1*time.Hour),
	} {
		if err := s.PutProject(ctx, p); err != nil {
			t.Fatal(err)
		}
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
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, p := range ps {
				got = append(got, p.ID)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("got %v, want %v", got, tc.want)
				}
			}
		})
	}
}

func TestPostgresAppendAudit(t *testing.T) {
	ctx := context.Background()
	dbURL := newDB(t)
	s := openStore(t, dbURL)
	if err := s.AppendAudit(ctx, catalog.AuditEvent{
		At: base, Principal: "e2e", Action: "project.create", Subject: "p1",
		Details: map[string]any{"repo_url": "https://github.com/acme/svc"},
	}); err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	var action, repoURL string
	if err := conn.QueryRow(ctx, `SELECT action, details->>'repo_url' FROM audit_log`).Scan(&action, &repoURL); err != nil {
		t.Fatal(err)
	}
	if action != "project.create" || repoURL != "https://github.com/acme/svc" {
		t.Errorf("audit row: %s %s", action, repoURL)
	}
}
