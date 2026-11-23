// Package scaffold is the create-a-project use case: list templates, preview
// a render, and create the repository plus its catalog entry.
//
// Previews are stateless: the preview ID encodes the template ref, digest and
// resolved inputs, and Create re-renders from them. Because rendering is
// hermetic, the result is identical to what was previewed; if the template
// changed in between, Create refuses and asks for a new preview. This keeps
// the server free of session state, matching the stateless MCP spec.
package scaffold

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"text/template"
	"time"

	"github.com/blakepettersson/feanor/internal/catalog"
	"github.com/blakepettersson/feanor/internal/gitprovider"
	"github.com/blakepettersson/feanor/internal/principal"
	"github.com/blakepettersson/feanor/internal/templates"
)

var (
	ErrNotAllowed      = errors.New("template is not on the allow-list")
	ErrNameTaken       = errors.New("a project with this name already exists")
	ErrTemplateChanged = errors.New("the template changed since the preview; preview again")
	ErrBadPreview      = errors.New("invalid or outdated preview_id; call preview_project again")
)

// Service wires templates, the catalog and a git provider together.
type Service struct {
	Templates templates.Source
	Catalog   catalog.Store
	Provider  gitprovider.Provider
	// Funcs extends text/template; use sprig.HermeticTxtFuncMap().
	Funcs template.FuncMap
	// Allowed restricts which templates may be used. Empty allows all.
	Allowed []string
	Now     func() time.Time
}

// TemplateInfo is what agents see when choosing a template.
type TemplateInfo struct {
	Name        string            `json:"name"`
	Version     string            `json:"version"`
	Title       string            `json:"title,omitempty"`
	Description string            `json:"description,omitempty"`
	Digest      string            `json:"digest"`
	Inputs      []templates.Input `json:"inputs"`
}

// FileInfo summarises a rendered file in a preview.
type FileInfo struct {
	Path  string `json:"path"`
	Bytes int    `json:"bytes"`
}

// Preview is the result of rendering without side effects.
type Preview struct {
	PreviewID string             `json:"preview_id"`
	Template  string             `json:"template"`
	Version   string             `json:"version"`
	Digest    string             `json:"digest"`
	Inputs    map[string]any     `json:"inputs"`
	Repo      templates.RepoSpec `json:"repo"`
	Files     []FileInfo         `json:"files"`
	// KeyFiles holds the content of a few small, high-signal files so the user
	// can sanity-check the render before confirming.
	KeyFiles map[string]string `json:"key_files,omitempty"`
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now().UTC()
}

func (s *Service) allowed(name string) bool {
	if len(s.Allowed) == 0 {
		return true
	}
	return slices.Contains(s.Allowed, name)
}

// ListTemplates returns the templates a user may choose from.
func (s *Service) ListTemplates(ctx context.Context) ([]TemplateInfo, error) {
	all, err := s.Templates.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]TemplateInfo, 0, len(all))
	for _, t := range all {
		if !s.allowed(t.Manifest.Name) {
			continue
		}
		m := t.Manifest
		inputs := m.Inputs
		if inputs == nil {
			inputs = []templates.Input{}
		}
		out = append(out, TemplateInfo{
			Name: m.Name, Version: m.Version, Title: m.Title,
			Description: m.Description, Digest: t.Digest, Inputs: inputs,
		})
	}
	return out, nil
}

func (s *Service) template(ctx context.Context, ref string) (*templates.Template, error) {
	name, _, _ := strings.Cut(ref, "@")
	if !s.allowed(name) {
		return nil, fmt.Errorf("%w: %s", ErrNotAllowed, name)
	}
	return s.Templates.Get(ctx, ref)
}

func (s *Service) checkName(ctx context.Context, name string) error {
	existing, err := s.Catalog.ListProjects(ctx, catalog.Filter{Name: name, Limit: 1})
	if err != nil {
		return err
	}
	if len(existing) > 0 {
		return fmt.Errorf("%w: %s (%s)", ErrNameTaken, name, existing[0].RepoURL)
	}
	return nil
}

// previewToken is what a preview ID encodes.
type previewToken struct {
	V        int            `json:"v"`
	Template string         `json:"t"`
	Version  string         `json:"ver"`
	Digest   string         `json:"d"`
	Inputs   map[string]any `json:"i"`
}

const previewPrefix = "pv1_"

func encodePreview(t previewToken) (string, error) {
	b, err := json.Marshal(t)
	if err != nil {
		return "", err
	}
	return previewPrefix + base64.RawURLEncoding.EncodeToString(b), nil
}

func decodePreview(id string) (previewToken, error) {
	var t previewToken
	raw, ok := strings.CutPrefix(id, previewPrefix)
	if !ok {
		return t, ErrBadPreview
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return t, ErrBadPreview
	}
	// Without a digest, Create could not pin the previewed files.
	if err := json.Unmarshal(b, &t); err != nil || t.V != 1 || t.Template == "" || !strings.HasPrefix(t.Digest, templates.DigestPrefix) {
		return t, ErrBadPreview
	}
	return t, nil
}

var keyFiles = []string{"README.md", ".github/CODEOWNERS", "CODEOWNERS"}

// Preview renders a template with inputs. It writes nothing.
func (s *Service) Preview(ctx context.Context, _ principal.Principal, ref string, inputs map[string]any) (*Preview, error) {
	t, err := s.template(ctx, ref)
	if err != nil {
		return nil, err
	}
	r, err := templates.Render(t, inputs, s.Funcs)
	if err != nil {
		return nil, err
	}
	if err := s.checkName(ctx, r.Repo.Name); err != nil {
		return nil, err
	}
	id, err := encodePreview(previewToken{V: 1, Template: r.Template, Version: r.Version, Digest: r.Digest, Inputs: r.Inputs})
	if err != nil {
		return nil, err
	}
	p := &Preview{
		PreviewID: id, Template: r.Template, Version: r.Version, Digest: r.Digest,
		Inputs: r.Inputs, Repo: r.Repo, KeyFiles: map[string]string{},
	}
	for _, f := range r.Files {
		p.Files = append(p.Files, FileInfo{Path: f.Path, Bytes: len(f.Content)})
		for _, k := range keyFiles {
			if f.Path == k && len(f.Content) <= 4096 {
				p.KeyFiles[k] = string(f.Content)
			}
		}
	}
	return p, nil
}

// Created is the result of Create.
type Created struct {
	Project catalog.Project
	// Warnings are parts of the template that weren't applied (team access
	// for a repository in a user account, say), for the agent to pass on.
	Warnings []string
}

// Create re-renders a preview, creates the repository and registers it.
func (s *Service) Create(ctx context.Context, who principal.Principal, previewID string) (Created, error) {
	tok, err := decodePreview(previewID)
	if err != nil {
		return Created{}, err
	}
	// Fetch by digest, not version: the digest pins exactly the files that
	// were previewed, so a source still holding them can serve them even if
	// the version now points elsewhere.
	t, err := s.template(ctx, tok.Template+"@"+tok.Digest)
	if errors.Is(err, templates.ErrTemplateNotFound) {
		// Keep the source's error: it says why, e.g. a template that failed to load.
		return Created{}, fmt.Errorf("%w: the previewed build of %s@%s is no longer available (%w)", ErrTemplateChanged, tok.Template, tok.Version, err)
	}
	if err != nil {
		return Created{}, err
	}
	// The preview ID comes from the caller, and a Source may resolve refs
	// more loosely than DirSource does, so check the digest itself.
	if t.Digest != tok.Digest {
		return Created{}, ErrTemplateChanged
	}
	r, err := templates.Render(t, tok.Inputs, s.Funcs)
	if err != nil {
		return Created{}, err
	}
	if err := s.checkName(ctx, r.Repo.Name); err != nil {
		return Created{}, err
	}

	repo, err := s.Provider.CreateRepository(ctx, r.Repo, r.Files)
	if err != nil {
		details := map[string]any{"error": err.Error(), "template": t.Ref()}
		if repo.URL != "" {
			details["repo_url"] = repo.URL
			err = fmt.Errorf("repository %s was created but not finished, and it is not in the catalog; delete it before retrying: %w", repo.URL, err)
		}
		s.audit(ctx, who, "project.create_failed", r.Repo.Name, details)
		return Created{}, err
	}

	// By convention templates declare an "owner" input; fall back to the caller.
	owner, _ := r.Inputs["owner"].(string)
	if owner == "" {
		owner = who.Subject
	}
	p := catalog.Project{
		ID:              catalog.NewID(),
		Name:            r.Repo.Name,
		Owner:           owner,
		RepoURL:         repo.URL,
		TemplateName:    r.Template,
		TemplateVersion: r.Version,
		TemplateDigest:  r.Digest,
		Inputs:          r.Inputs,
		Source:          catalog.SourceFeanor,
		CreatedBy:       who.Subject,
		CreatedAt:       s.now(),
	}
	if err := s.Catalog.PutProject(ctx, p); err != nil {
		s.audit(ctx, who, "project.register_failed", p.Name, map[string]any{"error": err.Error(), "repo_url": repo.URL})
		return Created{}, fmt.Errorf("repository %s was created but registering it failed: %w", repo.URL, err)
	}
	details := map[string]any{"name": p.Name, "repo_url": p.RepoURL, "template": t.Ref(), "digest": t.Digest}
	// Which package, and who approved it: the content digest alone can't be
	// looked up in a registry or tied to a signature.
	if o := t.Origin; o.ManifestDigest != "" {
		details["package_repository"] = o.Repository
		details["manifest_digest"] = o.ManifestDigest
		if o.Signer != "" {
			details["signer"] = o.Signer
		}
	}
	if len(repo.Warnings) > 0 {
		details["warnings"] = repo.Warnings
		for _, w := range repo.Warnings {
			slog.Warn("created with a warning", "project", p.Name, "warning", w)
		}
	}
	s.audit(ctx, who, "project.create", p.ID, details)
	warnings := repo.Warnings
	if warnings == nil {
		warnings = []string{}
	}
	return Created{Project: p, Warnings: warnings}, nil
}

func (s *Service) audit(ctx context.Context, who principal.Principal, action, subject string, details map[string]any) {
	// Record the event even if the request was cancelled (e.g. a half-created repo).
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = s.Catalog.AppendAudit(ctx, catalog.AuditEvent{
		At: s.now(), Principal: who.Subject, Action: action, Subject: subject, Details: details,
	})
}
