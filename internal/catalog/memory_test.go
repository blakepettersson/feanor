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

	// A caller editing what Claims returned doesn't edit the store.
	got, _ = s.Claims(ctx, "prj_1")
	got[0].Value[1] = 'X'
	if again, _ := s.Claims(ctx, "prj_1"); string(again[0].Value) != `"ledger"` {
		t.Errorf("stored claim edited through Claims: %s", again[0].Value)
	}

	// Linking a draft that expired while it was checked keeps its claims:
	// observed times carry over, and other sources still count.
	gone := t2.Add(-time.Minute)
	old := Project{ID: "prj_4", Name: "audit", Owner: "payments", DraftExpiresAt: &gone}
	now = t1
	if err := s.PutProject(ctx, old); err != nil {
		t.Fatal(err)
	}
	s.claims["prj_4"] = append(s.claims["prj_4"], at(claim(t, FromGitHubCodeowners, AttrOwner, "audit-team"), t1, t1))
	now = t2
	old.RepoURL, old.DraftExpiresAt = "https://github.com/acme/audit", nil
	if err := s.PutProject(ctx, old); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.GetProject(ctx, "prj_4"); p.Owner != "audit-team" {
		t.Errorf("relinked owner = %q, want CODEOWNERS' over Feanor's", p.Owner)
	}
	if got, _ := s.Claims(ctx, "prj_4"); len(got) == 0 || got[0].Attribute != AttrName || !got[0].ObservedAt.Equal(t1) {
		t.Errorf("relinked claims = %+v, want name observed at %v", got, t1)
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
