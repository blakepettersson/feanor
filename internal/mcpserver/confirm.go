package mcpserver

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/blakepettersson/feanor/internal/scaffold"
)

// create_project asks the user to confirm through their client (an MCP
// input request), so the yes is theirs: an agent steered by text in a
// template or repository can't give it for them. The decisions are pure
// functions here; createProject is the shell.

// confirmInput names create_project's input request.
const confirmInput = "confirm_create"

// canConfirm reports whether a client with caps can ask its user. Form
// elicitation is answered on the session (stdio) or, from protocol
// 2026-07-28, by the client retrying the call with the answer, which works
// over stateless HTTP too. An older client over stateless HTTP has no
// session to be asked on and reports no capabilities, so it isn't asked.
func canConfirm(caps *mcp.ClientCapabilities) bool {
	if caps == nil || caps.Elicitation == nil {
		return false
	}
	// Neither mode named means form: the spec's first elicitation had only it.
	return caps.Elicitation.Form != nil || caps.Elicitation.URL == nil
}

// answer is the user's reply to confirmInput in a call's input responses.
type answer int

const (
	notAsked answer = iota
	accepted
	declined
	dismissed
)

// confirmation reads the user's reply from r. The client sends it, never
// the agent: an agent's tool call carries only arguments.
func confirmation(r mcp.InputResponseMap) answer {
	resp, ok := r[confirmInput]
	if !ok {
		return notAsked
	}
	er, ok := resp.(*mcp.ElicitResult)
	switch {
	case !ok || er == nil:
		return dismissed
	case er.Action == "accept":
		return accepted
	case er.Action == "decline":
		return declined
	}
	return dismissed
}

// confirmRequest asks the user to confirm p, the preview as stored and
// rendered again (scaffold.Service.Recall), not as the agent described it.
// Its text is cleaned already (scaffold's newPreview).
func confirmRequest(p *scaffold.Preview) mcp.InputRequestMap {
	var b strings.Builder
	fmt.Fprintf(&b, "Create %s at %s (provider %s) from template %s %s, with %d files?",
		p.Repo.Name, p.Destination, p.Provider, p.Template, p.Version, len(p.Files))
	// What the repository will be, beyond its files: who can see and change it.
	visibility := "public"
	if p.Repo.Private {
		visibility = "private"
	}
	b.WriteString("\n\nVisibility: " + visibility)
	for _, t := range p.Repo.Teams {
		fmt.Fprintf(&b, "\nTeam %s: %s", t.Name, t.Permission)
	}
	if p.Repo.Description != "" {
		b.WriteString("\nDescription: " + p.Repo.Description)
	}
	if len(p.Inputs) > 0 {
		b.WriteString("\n\nInputs:")
		for _, k := range slices.Sorted(maps.Keys(p.Inputs)) {
			fmt.Fprintf(&b, "\n  %s: %v", k, p.Inputs[k])
		}
	}
	for _, w := range p.Warnings {
		b.WriteString("\n\nWarning: " + w)
	}
	return mcp.InputRequestMap{confirmInput: &mcp.ElicitParams{
		Mode:    "form",
		Message: b.String(),
		// Nothing to fill in: accepting is the answer.
		RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{}},
	}}
}

// Errors for a create the user didn't confirm; nothing was created.
const (
	errDeclined  = "the user declined to create the project, so nothing was created. Ask them what to change; preview_project again for a different project"
	errDismissed = "the user closed the confirmation without choosing, so nothing was created. Ask them whether to create it, then call create_project again"
)
