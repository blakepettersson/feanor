package mcpserver

import (
	"context"
	"testing"

	"github.com/blakepettersson/feanor/internal/catalog"
)

func TestGetContextFor(t *testing.T) {
	store := catalog.NewMemoryStore()
	ctx := context.Background()
	for _, p := range []catalog.Project{
		{ID: "1", Name: "my-svc", RepoURL: "https://github.com/acme/my-svc"},
		{ID: "2", Name: "other", RepoURL: "https://github.com/acme/other"},
	} {
		if err := store.PutProject(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	h := &handlers{d: Deps{Catalog: store}}
	for _, tc := range []struct {
		ref    string
		wantID string // "" = not found
	}{
		{"my-svc", "1"},
		{"acme/my-svc", "1"},
		{"https://github.com/acme/my-svc.git", "1"},
		{"https://github.com/acme/my-svc/", "1"},
		{"https://github.com/Acme/My-Svc.GIT", "1"},
		{"MY-SVC", "1"},
		{"ssh://git@ssh.github.com:443/acme/my-svc.git", "1"},
		{"git@github.com:Acme/My-Svc.git", "1"},
		{"ssh://git@github.com/acme/my-svc.git", "1"},
		{"https://token@github.com/acme/my-svc", "1"},
		{"cme/my-svc", ""},
		{"evil/my-svc", ""},
		{"svc", ""},
	} {
		_, out, err := h.getContextFor(ctx, nil, contextIn{Ref: tc.ref})
		if err != nil {
			t.Errorf("%s: %v", tc.ref, err)
			continue
		}
		got := ""
		if out.Project != nil {
			got = out.Project.ID
		}
		if got != tc.wantID || out.Found != (tc.wantID != "") {
			t.Errorf("%s: got %q (found=%v), want %q", tc.ref, got, out.Found, tc.wantID)
		}
	}
	for _, ref := range []string{"", "  ", ".git", "/"} {
		if _, _, err := h.getContextFor(ctx, nil, contextIn{Ref: ref}); err == nil {
			t.Errorf("%q: want error", ref)
		}
	}
}
