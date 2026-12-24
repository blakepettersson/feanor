package mcpserver

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blakepettersson/feanor/internal/catalog"
	"github.com/blakepettersson/feanor/internal/gitprovider"
	"github.com/blakepettersson/feanor/internal/principal"
	"github.com/blakepettersson/feanor/internal/scaffold"
	"github.com/blakepettersson/feanor/internal/templates"
)

// confirmServer is a server with one template and a local provider; out is
// where it creates projects.
func confirmServer(t *testing.T) (s *mcp.Server, out string) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "svc")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "files"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "feanor.yaml"), []byte("name: svc\nversion: 1.0.0\ninputs:\n  - {name: name, required: true}\nrepo: {name: \"{{ .name }}\"}\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "files", "README.md.tmpl"), []byte("# {{ .name }}\n"), 0o600))
	out = t.TempDir()
	return New(Deps{
		Scaffold: &scaffold.Service{
			Templates: templates.DirSource{Root: root}, Catalog: catalog.NewMemoryStore(), Funcs: templates.Funcs(),
			Providers: map[string]gitprovider.Provider{"local": gitprovider.Local{Root: out}}, DefaultProvider: "local",
		},
		Catalog: catalog.NewMemoryStore(), Principals: principal.StubResolver{Default: "dev"}, Version: "test",
	}), out
}

func connect(t *testing.T, s *mcp.Server, copts *mcp.ClientOptions, protocol string) *mcp.ClientSession {
	t.Helper()
	ct, st := mcp.NewInMemoryTransports()
	_, err := s.Connect(t.Context(), st, nil)
	require.NoError(t, err)
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, copts).Connect(t.Context(), ct, &mcp.ClientSessionOptions{ProtocolVersion: protocol})
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func previewID(t *testing.T, cs *mcp.ClientSession, name string) string {
	t.Helper()
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "preview_project", Arguments: map[string]any{"template": "svc", "inputs": map[string]any{"name": name}}})
	require.NoError(t, err)
	require.False(t, res.IsError, "preview: %+v", res.Content)
	id, _ := res.StructuredContent.(map[string]any)["preview_id"].(string)
	require.NotEmpty(t, id)
	return id
}

// A client that can ask its user does, with the stored preview's details,
// and the project is created only on their yes; one that can't creates as
// before. Both protocols: an older one asks on the session, 2026-07-28 by
// the client retrying the call with the answer.
func TestCreateProjectConfirmation(t *testing.T) {
	for _, protocol := range []string{"2025-11-25", ""} {
		for _, tc := range []struct {
			name    string
			action  string // the user's answer; empty for a client without elicitation
			created bool
			errText string
		}{
			{"accepted", "accept", true, ""},
			{"declined", "decline", false, "the user declined to create the project"},
			{"dismissed", "cancel", false, "closed the confirmation without choosing"},
			{"client can't ask", "", true, ""},
		} {
			t.Run(protocol+"/"+tc.name, func(t *testing.T) {
				s, out := confirmServer(t)
				var asked []string
				var copts *mcp.ClientOptions
				if tc.action != "" {
					copts = &mcp.ClientOptions{ElicitationHandler: func(_ context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
						asked = append(asked, req.Params.Message)
						return &mcp.ElicitResult{Action: tc.action}, nil
					}}
				}
				cs := connect(t, s, copts, protocol)
				id := previewID(t, cs, "ledger")

				res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "create_project", Arguments: map[string]any{"preview_id": id}})
				require.NoError(t, err)
				if tc.action == "" {
					assert.Empty(t, asked)
				} else if assert.Len(t, asked, 1, "the user is asked once") {
					assert.Contains(t, asked[0], "Create ledger at "+filepath.Join(out, "ledger")+" (provider local) from template svc 1.0.0, with 2 files?")
					assert.Contains(t, asked[0], "name: ledger")
					assert.Contains(t, asked[0], "Visibility: private")
				}
				_, statErr := os.Stat(filepath.Join(out, "ledger"))
				if tc.created {
					assert.False(t, res.IsError, "create: %+v", res.Content)
					assert.NoError(t, statErr, "the project was created")
					return
				}
				require.True(t, res.IsError, "create without the user's yes succeeded")
				assert.Contains(t, res.Content[0].(*mcp.TextContent).Text, tc.errText)
				assert.ErrorIs(t, statErr, os.ErrNotExist, "nothing is created")
			})
		}
	}
}

// A client that leaves the input request unanswered gets it back, and
// nothing is created until it answers.
func TestCreateProjectWaitsForAnswer(t *testing.T) {
	s, out := confirmServer(t)
	cs := connect(t, s, &mcp.ClientOptions{
		ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			return nil, assert.AnError // never called: the middleware is off
		},
		MultiRoundTrip: &mcp.MultiRoundTripOptions{Disabled: true},
	}, "")
	id := previewID(t, cs, "ledger")
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "create_project", Arguments: map[string]any{"preview_id": id}})
	require.NoError(t, err)
	assert.True(t, res.NeedsInput(), "an input request: %+v", res)
	require.Contains(t, res.InputRequests, confirmInput)
	_, err = os.Stat(filepath.Join(out, "ledger"))
	require.ErrorIs(t, err, os.ErrNotExist, "nothing is created before the answer")

	// Answering creates it.
	res, err = cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "create_project", Arguments: map[string]any{"preview_id": id},
		InputResponses: mcp.InputResponseMap{confirmInput: &mcp.ElicitResult{Action: "accept"}}, RequestState: res.RequestState,
	})
	require.NoError(t, err)
	assert.False(t, res.IsError, "create: %+v", res.Content)
	_, err = os.Stat(filepath.Join(out, "ledger"))
	assert.NoError(t, err)
}

func TestCanConfirm(t *testing.T) {
	assert.False(t, canConfirm(nil), "unknown capabilities")
	assert.False(t, canConfirm(&mcp.ClientCapabilities{}), "no elicitation")
	assert.True(t, canConfirm(&mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapabilities{}}), "elicitation, no mode named")
	assert.True(t, canConfirm(&mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapabilities{Form: &mcp.FormElicitationCapabilities{}}}), "form")
	assert.False(t, canConfirm(&mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapabilities{URL: &mcp.URLElicitationCapabilities{}}}), "url only")
}

func TestConfirmation(t *testing.T) {
	assert.Equal(t, notAsked, confirmation(nil))
	assert.Equal(t, notAsked, confirmation(mcp.InputResponseMap{"other": &mcp.ElicitResult{Action: "accept"}}))
	assert.Equal(t, accepted, confirmation(mcp.InputResponseMap{confirmInput: &mcp.ElicitResult{Action: "accept"}}))
	assert.Equal(t, declined, confirmation(mcp.InputResponseMap{confirmInput: &mcp.ElicitResult{Action: "decline"}}))
	assert.Equal(t, dismissed, confirmation(mcp.InputResponseMap{confirmInput: &mcp.ElicitResult{Action: "cancel"}}))
	assert.Equal(t, dismissed, confirmation(mcp.InputResponseMap{confirmInput: (*mcp.ElicitResult)(nil)}), "no answer")
}

// The user sees who can see and change the repository, not only where it goes.
func TestConfirmRequest(t *testing.T) {
	p := &scaffold.Preview{
		Template: "svc", Version: "1.0.0", Provider: "github", Destination: "acme/ledger",
		Repo: templates.RepoSpec{
			Name: "ledger", Description: "The ledger.", Private: false,
			Teams: []templates.TeamAccess{{Name: "payments", Permission: "admin"}},
		},
		Inputs:   map[string]any{"owner": "payments", "name": "ledger"},
		Files:    []scaffold.FileInfo{{Path: "README.md"}},
		Warnings: []string{"careful"},
	}
	req, ok := confirmRequest(p)[confirmInput].(*mcp.ElicitParams)
	require.True(t, ok)
	assert.Equal(t, "Create ledger at acme/ledger (provider github) from template svc 1.0.0, with 1 files?\n\n"+
		"Visibility: public\nTeam payments: admin\nDescription: The ledger.\n\n"+
		"Inputs:\n  name: ledger\n  owner: payments\n\nWarning: careful", req.Message)
	assert.Equal(t, "form", req.Mode)
}
