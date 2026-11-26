// Package mcpserver exposes Feanor over MCP. It is the only package that
// imports the MCP SDK; everything else is plain Go and unit-tested without it.
package mcpserver

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/blakepettersson/feanor/internal/catalog"
	"github.com/blakepettersson/feanor/internal/principal"
	"github.com/blakepettersson/feanor/internal/scaffold"
)

// Deps are the server's collaborators.
type Deps struct {
	Scaffold   *scaffold.Service
	Catalog    catalog.Store
	Principals principal.Resolver
	Version    string
}

const instructions = `Feanor creates new projects from standard templates and lists the projects in this organisation.

To create a project:
1. Call list_templates and pick one with the user.
2. Call preview_project with the template and inputs. If it reports invalid inputs, fix all of them and preview again.
   If more than one provider is configured (list_providers), ask the user where the project should go unless they said; for a local provider they may also name a directory.
   A client provider puts the project on the user's own machine: pass directory, the absolute path of the parent directory there (your working directory unless the user names another); the server adds the repo name.
3. Show the user the repo name, where it will be created (destination), any warnings, the file list and key files from the preview, and ask them to confirm.
4. Only after the user confirms, call create_project with the preview_id.
5. If create_project returns a command (client provider), run it on the user's machine as given: it downloads the project, checks its archive_digest, unpacks it and makes the git repository. The link works once and expires at expires_at.
   The project is then a draft in the catalog (state "client"), holding its name for a while. When the user pushes it somewhere, call link_repo with its name and the repository URL.

An input's "example" only illustrates a value. Never send an example as an input unless the user chose that value.

Use list_projects / get_project to answer questions about existing projects, and get_context_for to map a repo URL or name to its project.

To make a new template from an existing project, call templatise_instructions and follow its steps with the user: they run the feanor CLI on the user's machine. (Users can start the same steps themselves as this server's templatise prompt.)`

// New builds the MCP server with all v1 tools registered.
func New(d Deps) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "feanor", Version: d.Version}, &mcp.ServerOptions{
		Instructions: instructions,
	})
	h := &handlers{d: d}
	addTemplatise(s, d.Version)
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true}
	notDestructive := false

	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_templates",
		Title:       "List project templates",
		Description: "List the standard templates a new project can be created from, with their inputs.",
		Annotations: readOnly,
	}, h.listTemplates)

	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_providers",
		Title:       "List providers",
		Description: "List where projects can be created (for example GitHub, or this machine), with the default first. Pass a provider's name to preview_project to choose it.",
		Annotations: readOnly,
	}, h.listProviders)

	mcp.AddTool(s, &mcp.Tool{
		Name:  "preview_project",
		Title: "Preview a new project",
		Description: "Render a template with inputs and return the repo settings, file list and key files. " +
			"Writes nothing. Returns a preview_id to pass to create_project after the user confirms.",
		Annotations: readOnly,
	}, h.previewProject)

	mcp.AddTool(s, &mcp.Tool{
		Name:  "create_project",
		Title: "Create a project",
		Description: "Create the repository from a preview and register it in the catalog. " +
			"Only call this after the user has seen the preview and confirmed.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: &notDestructive},
	}, h.createProject)

	mcp.AddTool(s, &mcp.Tool{
		Name:  "link_repo",
		Title: "Link a draft to its repository",
		Description: "Claim a draft project (one a client provider put on the user's machine) once the user has pushed it: " +
			"records repo_url and makes it a normal catalog entry. When a configured provider can read the repository, " +
			"its .feanor/answers.json must match the draft.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: &notDestructive},
	}, h.linkRepo)

	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_projects",
		Title:       "List projects",
		Description: "List projects in the catalog, newest first. Filter by owner, template, template version or name.",
		Annotations: readOnly,
	}, h.listProjects)

	mcp.AddTool(s, &mcp.Tool{
		Name:        "get_project",
		Title:       "Get a project",
		Description: "Get one project by ID, including the template version and inputs it was created with.",
		Annotations: readOnly,
	}, h.getProject)

	mcp.AddTool(s, &mcp.Tool{
		Name:  "get_context_for",
		Title: "Find the project for a repo",
		Description: "Resolve a repository URL, owner/repo name or project name to its catalog entry and owner. " +
			"Useful when working inside a repo and asking who owns it or which template it uses.",
		Annotations: readOnly,
	}, h.getContextFor)

	return s
}

type handlers struct{ d Deps }

func (h *handlers) who(req *mcp.CallToolRequest) principal.Principal {
	var hdr http.Header
	if req != nil && req.Extra != nil {
		hdr = req.Extra.Header
	}
	return h.d.Principals.Resolve(hdr)
}

// --- list_templates ---

type listTemplatesIn struct{}

type listTemplatesOut struct {
	Templates []scaffold.TemplateInfo `json:"templates"`
}

func (h *handlers) listTemplates(ctx context.Context, _ *mcp.CallToolRequest, _ listTemplatesIn) (*mcp.CallToolResult, listTemplatesOut, error) {
	ts, err := h.d.Scaffold.ListTemplates(ctx)
	if err != nil {
		return nil, listTemplatesOut{}, err
	}
	if ts == nil {
		ts = []scaffold.TemplateInfo{}
	}
	return nil, listTemplatesOut{Templates: ts}, nil
}

// --- list_providers ---

type listProvidersOut struct {
	Providers []scaffold.ProviderInfo `json:"providers"`
}

func (h *handlers) listProviders(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, listProvidersOut, error) {
	return nil, listProvidersOut{Providers: h.d.Scaffold.ListProviders()}, nil
}

// --- preview_project ---

type previewIn struct {
	Template  string         `json:"template" jsonschema:"template name from list_templates, optionally pinned as name@version or name@digest (the digest from list_templates)"`
	Inputs    map[string]any `json:"inputs,omitempty" jsonschema:"values for the template's inputs, keyed by input name"`
	Provider  string         `json:"provider,omitempty" jsonschema:"where to create the project: a name from list_providers; empty means the default"`
	Directory string         `json:"directory,omitempty" jsonschema:"the parent directory, an absolute path or ~/...; the project goes in a new <repo name> subdirectory of it, so don't append the repo name yourself: for a local provider, inside the directories it allows (list_providers); for a client provider (required), on the user's own machine"`
}

func (h *handlers) previewProject(ctx context.Context, req *mcp.CallToolRequest, in previewIn) (*mcp.CallToolResult, scaffold.Preview, error) {
	p, err := h.d.Scaffold.Preview(ctx, h.who(req), in.Template, in.Inputs, scaffold.PreviewOptions{Provider: in.Provider, Directory: in.Directory})
	if err != nil {
		return nil, scaffold.Preview{}, err
	}
	return nil, *p, nil
}

// --- create_project ---

type createIn struct {
	PreviewID string `json:"preview_id" jsonschema:"the preview_id returned by preview_project"`
}

type createOut struct {
	// Project is the catalog entry. A client provider leaves it out: the
	// draft is registered only when the download completes.
	Project *projectDTO `json:"project,omitempty"`
	// Warnings are parts of the template that weren't applied; empty if none.
	Warnings []string `json:"warnings"`
	Next     string   `json:"next"`
	// A client provider's download: a single-use link, the digest the
	// archive must match, and the command that fetches and unpacks it.
	DownloadURL   string `json:"download_url,omitempty"`
	ArchiveDigest string `json:"archive_digest,omitempty"`
	Command       string `json:"command,omitempty"`
	ExpiresAt     string `json:"expires_at,omitempty"`
}

func (h *handlers) createProject(ctx context.Context, req *mcp.CallToolRequest, in createIn) (*mcp.CallToolResult, createOut, error) {
	created, err := h.d.Scaffold.Create(ctx, h.who(req), in.PreviewID)
	if err != nil {
		return nil, createOut{}, err
	}
	if d := created.Download; d != nil {
		next := "Run command on the user's machine, as given: it downloads the project once, checks it against archive_digest, unpacks it into <directory>/<repo name> (the preview's destination) and commits it with the user's git identity. Then tell the user where it is. The project is registered as a draft (list_projects) when the command's download completes, so there is no project here; once they push it, call link_repo with the repository URL."
		if len(created.Warnings) > 0 {
			next += " Tell the user about the warnings: part of the template wasn't applied."
		}
		return nil, createOut{
			Warnings: created.Warnings, Next: next,
			DownloadURL: d.URL, ArchiveDigest: d.Digest, Command: d.Command, ExpiresAt: d.ExpiresAt.UTC().Format(time.RFC3339),
		}, nil
	}
	next := "Share the repository URL with the user. The project is now in the catalog."
	if len(created.Warnings) > 0 {
		next += " Tell the user about the warnings: part of the template wasn't applied."
	}
	dto := toDTO(created.Project)
	return nil, createOut{Project: &dto, Warnings: created.Warnings, Next: next}, nil
}

// --- list_projects ---

type listProjectsIn struct {
	Owner           string `json:"owner,omitempty" jsonschema:"only projects owned by this team or person"`
	Template        string `json:"template,omitempty" jsonschema:"only projects created from this template"`
	TemplateVersion string `json:"template_version,omitempty" jsonschema:"only projects on this template version, e.g. to find outdated ones"`
	NameContains    string `json:"name_contains,omitempty" jsonschema:"case-insensitive substring of the project name"`
	Limit           int    `json:"limit,omitempty" jsonschema:"maximum results (default 50, max 500)"`
}

type listProjectsOut struct {
	Projects []projectDTO `json:"projects"`
}

func (h *handlers) listProjects(ctx context.Context, _ *mcp.CallToolRequest, in listProjectsIn) (*mcp.CallToolResult, listProjectsOut, error) {
	ps, err := h.d.Catalog.ListProjects(ctx, catalog.Filter{
		Owner: in.Owner, TemplateName: in.Template, TemplateVersion: in.TemplateVersion,
		NameContains: in.NameContains, Limit: in.Limit,
	})
	if err != nil {
		return nil, listProjectsOut{}, err
	}
	out := listProjectsOut{Projects: make([]projectDTO, 0, len(ps))}
	for _, p := range ps {
		out.Projects = append(out.Projects, toDTO(p))
	}
	return nil, out, nil
}

// --- get_project ---

type getProjectIn struct {
	ID string `json:"id" jsonschema:"project ID from list_projects"`
}

type getProjectOut struct {
	Project projectDTO `json:"project"`
}

func (h *handlers) getProject(ctx context.Context, _ *mcp.CallToolRequest, in getProjectIn) (*mcp.CallToolResult, getProjectOut, error) {
	p, err := h.d.Catalog.GetProject(ctx, in.ID)
	if errors.Is(err, catalog.ErrNotFound) {
		return nil, getProjectOut{}, errors.New("no project with that ID; use list_projects to find one")
	}
	if err != nil {
		return nil, getProjectOut{}, err
	}
	return nil, getProjectOut{Project: toDTO(p)}, nil
}

// --- get_context_for ---

type contextIn struct {
	Ref string `json:"ref" jsonschema:"a repository URL, owner/repo, or project name"`
}

type contextOut struct {
	Found   bool        `json:"found"`
	Project *projectDTO `json:"project,omitempty"`
	Hint    string      `json:"hint,omitempty"`
}

// getContextFor matches the catalog by name or repo URL. File paths and
// owners from CODEOWNERS come with discovery's file reads.
func (h *handlers) getContextFor(ctx context.Context, _ *mcp.CallToolRequest, in contextIn) (*mcp.CallToolResult, contextOut, error) {
	// Reduce any URL or remote form (https, ssh://, scp-style, with userinfo or
	// a port) to lowercase path segments; only owner/repo is compared, since
	// hosts vary between remote forms (github.com vs ssh.github.com:443).
	segs := func(s string) []string {
		s = strings.TrimSuffix(strings.TrimSuffix(strings.ToLower(strings.TrimSpace(s)), "/"), ".git")
		return strings.Split(strings.ReplaceAll(s, ":", "/"), "/")
	}
	ref := segs(in.Ref)
	name := ref[len(ref)-1]
	if name == "" {
		return nil, contextOut{}, errors.New("ref is empty: pass a repository URL (e.g. the output of `git remote get-url origin`), owner/repo, or a project name")
	}
	ps, err := h.d.Catalog.ListProjects(ctx, catalog.Filter{Name: name, Limit: 5})
	if err != nil {
		return nil, contextOut{}, err
	}
	for _, p := range ps {
		url := segs(p.RepoURL)
		if len(ref) == 1 || (len(url) >= 2 && url[len(url)-2] == ref[len(ref)-2]) {
			dto := toDTO(p)
			return nil, contextOut{Found: true, Project: &dto}, nil
		}
	}
	return nil, contextOut{Found: false, Hint: "Not in the catalog. Projects created through Feanor are listed, and, on a server that runs discovery, repositories in the orgs it scans, from the next scan after they are created."}, nil
}

// projectDTO is the wire form of catalog.Project (times as RFC 3339 strings).
type projectDTO struct {
	ID              string         `json:"id"`
	Name            string         `json:"name"`
	Owner           string         `json:"owner"`
	RepoURL         string         `json:"repo_url"`
	TemplateName    string         `json:"template_name,omitempty"`
	TemplateVersion string         `json:"template_version,omitempty"`
	TemplateDigest  string         `json:"template_digest,omitempty"`
	Inputs          map[string]any `json:"inputs,omitempty"`
	Source          string         `json:"source"`
	CreatedBy       string         `json:"created_by"`
	CreatedAt       string         `json:"created_at"`
	// State is "client" for a draft: a project on a caller's machine, not
	// yet pushed and claimed with link_repo; it has no repo_url and is
	// dropped at draft_expires_at unless claimed. "archived" is a repository
	// archived in its git host, and "gone" one discovery no longer finds.
	State          string `json:"state,omitempty"`
	DraftExpiresAt string `json:"draft_expires_at,omitempty"`
}

func toDTO(p catalog.Project) projectDTO {
	d := projectDTO{
		ID: p.ID, Name: p.Name, Owner: p.Owner, RepoURL: p.RepoURL,
		TemplateName: p.TemplateName, TemplateVersion: p.TemplateVersion, TemplateDigest: p.TemplateDigest,
		Inputs: p.Inputs, Source: p.Source, CreatedBy: p.CreatedBy,
		CreatedAt: p.CreatedAt.UTC().Format(time.RFC3339), State: p.State,
	}
	if p.DraftExpiresAt != nil {
		d.DraftExpiresAt = p.DraftExpiresAt.UTC().Format(time.RFC3339)
	}
	return d
}

// --- link_repo ---

type linkRepoIn struct {
	Name    string `json:"name" jsonschema:"the draft project's name (list_projects shows drafts with state client)"`
	RepoURL string `json:"repo_url" jsonschema:"where the user pushed it, an https URL such as https://github.com/acme/ledger"`
}

type linkRepoOut struct {
	Project projectDTO `json:"project"`
	// Verified is whether the repository's .feanor/answers.json was read and
	// matched the draft; note says how it was checked, or why not.
	Verified bool   `json:"verified"`
	Note     string `json:"note"`
}

func (h *handlers) linkRepo(ctx context.Context, req *mcp.CallToolRequest, in linkRepoIn) (*mcp.CallToolResult, linkRepoOut, error) {
	l, err := h.d.Scaffold.LinkRepo(ctx, h.who(req), in.Name, in.RepoURL)
	if err != nil {
		return nil, linkRepoOut{}, err
	}
	return nil, linkRepoOut{Project: toDTO(l.Project), Verified: l.Verified, Note: l.Note}, nil
}
