package catalog

import (
	"context"
	"testing"
	"time"
)

// MemoryStore records Feanor's claims as Postgres does (e2e covers that
// one): on create, on a link, and gone with an expired draft.
func TestMemoryStoreClaims(t *testing.T) {
	ctx := context.Background()
	now := t0
	s := NewMemoryStore()
	s.Now = func() time.Time { return now }

	expires := t0.Add(time.Hour)
	draft := Project{ID: "prj_1", Name: "ledger", Owner: "payments", TemplateName: "go-service", TemplateVersion: "1.0.0", State: StateClient, DraftExpiresAt: &expires}
	if err := s.PutProject(ctx, draft); err != nil {
		t.Fatal(err)
	}
	got, err := s.Claims(ctx, "prj_1")
	if err != nil {
		t.Fatal(err)
	}
	if attrs := attributes(got); attrs != "name owner template" {
		t.Errorf("draft claims = %s", attrs)
	}

	// Linked later: the URL is a new claim, the owner the same one confirmed.
	now = t1
	linked := draft
	linked.RepoURL, linked.State, linked.DraftExpiresAt = "https://github.com/acme/ledger", "", nil
	if err := s.PutProject(ctx, linked); err != nil {
		t.Fatal(err)
	}
	got, _ = s.Claims(ctx, "prj_1")
	if attrs := attributes(got); attrs != "name owner repo_url template" {
		t.Fatalf("linked claims = %s", attrs)
	}
	if o := got[1]; !o.ObservedAt.Equal(t0) || !o.ConfirmedAt.Equal(t1) {
		t.Errorf("owner after link = %+v", o)
	}
	if u := got[2]; !u.ObservedAt.Equal(t1) {
		t.Errorf("repo_url after link = %+v", u)
	}

	// An expired draft takes its claims with it.
	if err := s.PutProject(ctx, Project{ID: "prj_2", Name: "billing", Owner: "payments", DraftExpiresAt: &expires}); err != nil {
		t.Fatal(err)
	}
	now = t2
	if got, _ := s.Claims(ctx, "prj_2"); len(got) != 0 {
		t.Errorf("expired draft's claims = %+v", got)
	}
	if err := s.PutProject(ctx, Project{ID: "prj_3", Name: "billing", Owner: "ledger"}); err != nil {
		t.Fatalf("expired draft's name: %v", err)
	}
	if _, ok := s.claims["prj_2"]; ok {
		t.Error("expired draft's claims kept after it was dropped")
	}
	if got, err := s.Claims(ctx, "missing"); err != nil || got == nil || len(got) != 0 {
		t.Errorf("missing project: %v, %v", got, err)
	}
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
