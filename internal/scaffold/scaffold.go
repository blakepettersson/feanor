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
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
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
	ErrUnknownProvider = errors.New("no such provider; call list_providers")
	ErrNoDraft         = errors.New("no draft project with that name; link_repo claims projects created with a client provider (list_projects shows them with state \"client\")")
	ErrRepoMismatch    = errors.New("the repository's .feanor/answers.json doesn't match the draft")
)

// Service wires templates, the catalog and git providers together.
type Service struct {
	Templates templates.Source
	Catalog   catalog.Store
	// Providers are where repositories can be created, by name; a preview
	// picks one, and its create uses the same.
	Providers map[string]gitprovider.Provider
	// DefaultProvider is used when a preview names none.
	DefaultProvider string
	// Funcs extends text/template; use sprig.HermeticTxtFuncMap().
	Funcs template.FuncMap
	// Allowed restricts which templates may be used. Empty allows all.
	Allowed []string
	// DraftTTL is how long a client provider's project stays a draft in
	// the catalog, holding its name, before it is dropped unless claimed.
	DraftTTL time.Duration
	Now      func() time.Time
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

// Bounds on PreviewOptions: a path no file system needs longer, and a name.
const (
	maxDirectory    = 1024
	maxProviderName = 64
)

// PreviewOptions are the caller's choices beyond the template's inputs.
type PreviewOptions struct {
	// Provider names one of Service.Providers; empty means the default.
	Provider string
	// Directory is the parent directory: a local provider creates the
	// project in <Directory>/<repo name>, and a client provider's caller
	// unpacks it there on their own machine.
	Directory string
}

// ProviderInfo describes a configured provider for callers choosing one.
type ProviderInfo struct {
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Default bool   `json:"default"`
	// Where says where it creates repositories (an org, or directories).
	Where string `json:"where"`
}

// Preview is the result of rendering without side effects.
type Preview struct {
	PreviewID string             `json:"preview_id"`
	Template  string             `json:"template"`
	Version   string             `json:"version"`
	Digest    string             `json:"digest"`
	Inputs    map[string]any     `json:"inputs"`
	Repo      templates.RepoSpec `json:"repo"`
	// Provider and Destination say where create_project will put the repo.
	Provider    string `json:"provider"`
	Destination string `json:"destination"`
	// Warnings are parts of the template that won't be applied there.
	Warnings []string `json:"warnings"`
	// ArchiveDigest is the digest of the archive a client provider will
	// serve, which the caller's machine checks before unpacking; empty for
	// other providers.
	ArchiveDigest string     `json:"archive_digest,omitempty"`
	Files         []FileInfo `json:"files"`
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

// ListProviders describes the configured providers, default first, then by
// name.
func (s *Service) ListProviders() []ProviderInfo {
	out := make([]ProviderInfo, 0, len(s.Providers))
	for _, name := range slices.Sorted(maps.Keys(s.Providers)) {
		d := s.Providers[name].Describe()
		out = append(out, ProviderInfo{Name: name, Kind: d.Kind, Default: name == s.DefaultProvider, Where: d.Where})
	}
	slices.SortStableFunc(out, func(a, b ProviderInfo) int {
		switch {
		case a.Default == b.Default:
			return 0
		case a.Default:
			return -1
		}
		return 1
	})
	return out
}

// provider resolves a provider name, empty meaning the default.
func (s *Service) provider(name string) (string, gitprovider.Provider, error) {
	if name == "" {
		name = s.DefaultProvider
	}
	p, ok := s.Providers[name]
	if !ok {
		return "", nil, fmt.Errorf("%w: %q (configured: %s)", ErrUnknownProvider, name, strings.Join(slices.Sorted(maps.Keys(s.Providers)), ", "))
	}
	return name, p, nil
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
		if e := existing[0]; e.State == catalog.StateClient && e.DraftExpiresAt != nil {
			return fmt.Errorf("%w: %s (a draft on a caller's machine, holding the name until %s unless claimed with link_repo)",
				ErrNameTaken, name, e.DraftExpiresAt.UTC().Format(time.RFC3339))
		}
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
	// Provider and Directory are the destination the preview showed; a
	// replica that can't read them must refuse the ID, not guess (hence v2).
	Provider  string `json:"p"`
	Directory string `json:"dir,omitempty"`
}

const (
	previewPrefix  = "pv2_"
	previewVersion = 2
)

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
	if err := json.Unmarshal(b, &t); err != nil || t.V != previewVersion || t.Template == "" || t.Provider == "" || !strings.HasPrefix(t.Digest, templates.DigestPrefix) {
		return t, ErrBadPreview
	}
	return t, nil
}

var keyFiles = []string{"README.md", ".github/CODEOWNERS", "CODEOWNERS"}

// Preview renders a template with inputs and checks where it would go. It
// writes nothing.
func (s *Service) Preview(ctx context.Context, _ principal.Principal, ref string, inputs map[string]any, opts PreviewOptions) (*Preview, error) {
	// Caller-controlled, so bounded: a path, and a name from list_providers.
	if len(opts.Directory) > maxDirectory || len(opts.Provider) > maxProviderName {
		return nil, fmt.Errorf("provider or directory too long (at most %d and %d characters)", maxProviderName, maxDirectory)
	}
	providerName, provider, err := s.provider(opts.Provider)
	if err != nil {
		return nil, err
	}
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
	dest, err := provider.Plan(ctx, r.Repo, r.Files, gitprovider.Options{Directory: opts.Directory})
	if err != nil {
		return nil, err
	}
	if dest.Warnings == nil {
		dest.Warnings = []string{}
	}
	id, err := encodePreview(previewToken{
		V: previewVersion, Template: r.Template, Version: r.Version, Digest: r.Digest, Inputs: r.Inputs,
		Provider: providerName, Directory: opts.Directory,
	})
	if err != nil {
		return nil, err
	}
	p := &Preview{
		PreviewID: id, Template: r.Template, Version: r.Version, Digest: r.Digest,
		Inputs: r.Inputs, Repo: r.Repo, KeyFiles: map[string]string{},
		Provider: providerName, Destination: dest.Location, Warnings: dest.Warnings,
		ArchiveDigest: dest.ArchiveDigest,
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
	// Project is the catalog entry; empty when Download is set.
	Project catalog.Project
	// Warnings are parts of the template that weren't applied (team access
	// for a repository in a user account, say), for the agent to pass on.
	Warnings []string
	// Download is set when a client provider hands the project to the
	// caller to unpack on their own machine instead of creating it.
	Download *gitprovider.Download
}

// previewed is a preview ID rendered again: exactly the files the preview
// showed, for the provider it chose.
type previewed struct {
	tok          previewToken
	providerName string
	provider     gitprovider.Provider
	t            *templates.Template
	r            *templates.Rendered
}

// rerender decodes a preview ID and renders it again, refusing if the
// template's files are no longer the ones previewed.
func (s *Service) rerender(ctx context.Context, previewID string) (previewed, error) {
	tok, err := decodePreview(previewID)
	if err != nil {
		return previewed{}, err
	}
	// The preview ID comes from the caller, so bound what Preview bounded.
	if len(tok.Directory) > maxDirectory || len(tok.Provider) > maxProviderName {
		return previewed{}, ErrBadPreview
	}
	// Exactly the provider the preview showed, never another: a provider
	// removed since then fails rather than sending the repo elsewhere.
	providerName, provider, err := s.provider(tok.Provider)
	if err != nil {
		return previewed{}, fmt.Errorf("the previewed provider is no longer configured; preview again: %w", err)
	}
	// Fetch by digest, not version: the digest pins exactly the files that
	// were previewed, so a source still holding them can serve them even if
	// the version now points elsewhere.
	t, err := s.template(ctx, tok.Template+"@"+tok.Digest)
	if errors.Is(err, templates.ErrTemplateNotFound) {
		// Keep the source's error: it says why, e.g. a template that failed to load.
		return previewed{}, fmt.Errorf("%w: the previewed build of %s@%s is no longer available (%w)", ErrTemplateChanged, tok.Template, tok.Version, err)
	}
	if err != nil {
		return previewed{}, err
	}
	// The preview ID comes from the caller, and a Source may resolve refs
	// more loosely than DirSource does, so check the digest itself.
	if t.Digest != tok.Digest {
		return previewed{}, ErrTemplateChanged
	}
	r, err := templates.Render(t, tok.Inputs, s.Funcs)
	if err != nil {
		return previewed{}, err
	}
	return previewed{tok: tok, providerName: providerName, provider: provider, t: t, r: r}, nil
}

// Delivery is a client provider's project, ready for the caller to
// download.
type Delivery struct {
	Files []templates.File
	// Register records the project as a draft; call it once the caller has
	// every byte.
	Register func(ctx context.Context) error
}

// Deliver renders a preview again for a client provider's download, and
// checks that its name is still free: the name was checked at preview and
// create, but nothing held it since.
func (s *Service) Deliver(ctx context.Context, previewID, createdBy string) (Delivery, error) {
	pv, err := s.rerender(ctx, previewID)
	if err != nil {
		return Delivery{}, err
	}
	r := pv.r
	if err := s.checkName(ctx, r.Repo.Name); err != nil {
		return Delivery{}, err
	}
	register := func(ctx context.Context) error {
		now := s.now()
		ttl := s.DraftTTL
		if ttl <= 0 {
			// A zero TTL would register a draft that is already expired.
			ttl = DefaultDraftTTL
		}
		expires := now.Add(ttl)
		owner, _ := r.Inputs["owner"].(string)
		if owner == "" {
			owner = createdBy
		}
		p := catalog.Project{
			ID: catalog.NewID(), Name: r.Repo.Name, Owner: owner,
			TemplateName: r.Template, TemplateVersion: r.Version, TemplateDigest: r.Digest, Inputs: r.Inputs,
			Source: catalog.SourceFeanor, CreatedBy: createdBy, CreatedAt: now,
			State: catalog.StateClient, DraftExpiresAt: &expires,
		}
		who := principal.Principal{Subject: createdBy}
		if err := s.Catalog.PutProject(ctx, p); err != nil {
			if errors.Is(err, catalog.ErrConflict) {
				err = fmt.Errorf("%w: %s (taken while it was downloading)", ErrNameTaken, p.Name)
			}
			s.audit(ctx, who, "project.draft_failed", p.Name, map[string]any{"error": err.Error(), "template": pv.t.Ref(), "provider": pv.providerName})
			return err
		}
		details := map[string]any{
			"name": p.Name, "template": pv.t.Ref(), "digest": pv.t.Digest, "provider": pv.providerName,
			"draft_expires_at": expires.UTC().Format(time.RFC3339),
		}
		addOrigin(details, pv.t.Origin)
		s.audit(ctx, who, "project.draft", p.ID, details)
		return nil
	}
	return Delivery{Files: r.Files, Register: register}, nil
}

// DefaultDraftTTL is how long a draft holds its name when Service.DraftTTL
// is unset; it matches feanor serve's --draft-ttl default.
const DefaultDraftTTL = 30 * 24 * time.Hour

// Bounds on LinkRepo's inputs: a repository name, and a URL.
const (
	maxLinkName = 256
	maxLinkURL  = 2048
)

// Linked is the result of LinkRepo.
type Linked struct {
	Project catalog.Project
	// Verified is whether the repository's .feanor/answers.json was read
	// and matched; false when no configured provider can read it.
	Verified bool
	Note     string
}

// LinkRepo claims a draft: the caller pushed it, and repoURL is where. If a
// configured provider can read that repository, its .feanor/answers.json
// must match the draft's template and inputs, so the catalog can't be
// pointed at an unrelated repository; otherwise the URL is taken on trust,
// and Note says so.
func (s *Service) LinkRepo(ctx context.Context, who principal.Principal, name, repoURL string) (Linked, error) {
	// An empty Filter.Name matches every project, so it must be refused here.
	if strings.TrimSpace(name) == "" {
		return Linked{}, errors.New("name is required: the draft project's name, as list_projects shows it")
	}
	if len(name) > maxLinkName || len(repoURL) > maxLinkURL {
		return Linked{}, fmt.Errorf("name or repo_url too long (at most %d and %d characters)", maxLinkName, maxLinkURL)
	}
	u, err := url.Parse(repoURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.Trim(u.Path, "/") == "" {
		return Linked{}, fmt.Errorf("repo_url %q must be an https URL of a repository, with no credentials or query, e.g. https://github.com/acme/ledger", repoURL)
	}
	found, err := s.Catalog.ListProjects(ctx, catalog.Filter{Name: name, Limit: 1})
	if err != nil {
		return Linked{}, err
	}
	if len(found) == 0 {
		return Linked{}, fmt.Errorf("%w: %q", ErrNoDraft, name)
	}
	if found[0].State != catalog.StateClient {
		return Linked{}, fmt.Errorf("%w: %q is already linked to %s", ErrNoDraft, found[0].Name, found[0].RepoURL)
	}
	p := found[0]
	c, err := s.checkRepo(ctx, p, repoURL)
	if err != nil {
		s.audit(ctx, who, "project.link_failed", p.ID, map[string]any{"name": p.Name, "repo_url": repoURL, "error": err.Error()})
		return Linked{}, err
	}
	p.RepoURL, p.State, p.DraftExpiresAt = repoURL, "", nil
	if err := s.Catalog.PutProject(ctx, p); err != nil {
		if errors.Is(err, catalog.ErrConflict) {
			// The draft expired while it was checked, and another project took its name.
			err = fmt.Errorf("%w: %q expired and its name was taken; call list_projects", ErrNoDraft, p.Name)
		}
		return Linked{}, err
	}
	s.audit(ctx, who, "project.linked", p.ID, map[string]any{"name": p.Name, "repo_url": repoURL, "verified": c.verified})
	return Linked{Project: p, Verified: c.verified, Note: c.note}, nil
}

// repoCheck is how checkRepo checked a repository: verified, and a note
// saying how, or why it couldn't.
type repoCheck struct {
	verified bool
	note     string
}

// checkRepo reads the repository's answers through the first provider (by
// name) that can, and compares them with the draft.
func (s *Service) checkRepo(ctx context.Context, p catalog.Project, repoURL string) (repoCheck, error) {
	for _, name := range slices.Sorted(maps.Keys(s.Providers)) {
		r, ok := s.Providers[name].(gitprovider.RepoReader)
		if !ok || !r.Owns(repoURL) {
			continue
		}
		b, err := r.ReadFile(ctx, repoURL, templates.AnswersPath)
		if errors.Is(err, gitprovider.ErrNotReadable) {
			// Pushed somewhere this server's credentials don't reach (a
			// private repository of the caller's own, say): like a host no
			// provider reads, it can't be checked, but it can be recorded.
			return repoCheck{note: "not checked: provider " + name + " can't read " + repoURL + " with its credentials, so the URL is recorded as given"}, nil
		}
		if err != nil {
			return repoCheck{}, fmt.Errorf("couldn't read %s from %s through provider %s (check the URL and push the project first, or try again later if the provider is rate limiting): %w", templates.AnswersPath, repoURL, name, err)
		}
		var a templates.Answers
		if err := json.Unmarshal(b, &a); err != nil {
			return repoCheck{}, fmt.Errorf("%w: %s isn't valid JSON: %w", ErrRepoMismatch, templates.AnswersPath, err)
		}
		if a.Template != p.TemplateName || a.Version != p.TemplateVersion || a.Digest != p.TemplateDigest || !sameJSON(a.Inputs, p.Inputs) {
			return repoCheck{}, fmt.Errorf("%w: it says %s@%s (%s), the draft is %s@%s (%s), or the inputs differ", ErrRepoMismatch,
				a.Template, a.Version, a.Digest, p.TemplateName, p.TemplateVersion, p.TemplateDigest)
		}
		return repoCheck{verified: true, note: "checked: " + repoURL + "'s " + templates.AnswersPath + " matches the draft (provider " + name + ")"}, nil
	}
	return repoCheck{note: "not checked: no configured provider can read " + repoURL + ", so the URL is recorded as given"}, nil
}

// sameJSON compares inputs as JSON, since the catalog and the answers file
// decode numbers and nested values the same way only after a round trip.
func sameJSON(a, b map[string]any) bool {
	ja, errA := json.Marshal(a)
	jb, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(ja, jb)
}

// Create re-renders a preview, creates the repository and registers it; a
// client provider instead returns a download for the caller.
func (s *Service) Create(ctx context.Context, who principal.Principal, previewID string) (Created, error) {
	pv, err := s.rerender(ctx, previewID)
	if err != nil {
		return Created{}, err
	}
	tok, providerName, provider, t, r := pv.tok, pv.providerName, pv.provider, pv.t, pv.r
	if err := s.checkName(ctx, r.Repo.Name); err != nil {
		return Created{}, err
	}

	repo, err := provider.CreateRepository(ctx, r.Repo, r.Files, gitprovider.Options{Directory: tok.Directory, Preview: previewID, CreatedBy: who.Subject})
	if err != nil {
		details := map[string]any{"error": err.Error(), "template": t.Ref(), "provider": providerName}
		if repo.URL != "" {
			details["repo_url"] = repo.URL
			err = fmt.Errorf("repository %s was created but not finished, and it is not in the catalog; delete it before retrying: %w", repo.URL, err)
		}
		s.audit(ctx, who, "project.create_failed", r.Repo.Name, details)
		return Created{}, err
	}
	warnings := repo.Warnings
	if warnings == nil {
		warnings = []string{}
	}
	if d := repo.Download; d != nil {
		s.audit(ctx, who, "project.delivery_created", r.Repo.Name, map[string]any{
			"name": r.Repo.Name, "template": t.Ref(), "digest": t.Digest, "provider": providerName,
			"archive_digest": d.Digest, "expires_at": d.ExpiresAt.UTC().Format(time.RFC3339),
		})
		return Created{Warnings: warnings, Download: d}, nil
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
		s.audit(ctx, who, "project.register_failed", p.Name, map[string]any{"error": err.Error(), "repo_url": repo.URL, "template": t.Ref(), "provider": providerName})
		return Created{}, fmt.Errorf("repository %s was created but registering it failed: %w", repo.URL, err)
	}
	details := map[string]any{"name": p.Name, "repo_url": p.RepoURL, "template": t.Ref(), "digest": t.Digest, "provider": providerName}
	addOrigin(details, t.Origin)
	if len(repo.Warnings) > 0 {
		details["warnings"] = repo.Warnings
		for _, w := range repo.Warnings {
			slog.Warn("created with a warning", "project", p.Name, "warning", w)
		}
	}
	s.audit(ctx, who, "project.create", p.ID, details)
	return Created{Project: p, Warnings: warnings}, nil
}

// addOrigin records which package served a template, and who signed it:
// the content digest alone can't be looked up in a registry or tied to a
// signature.
func addOrigin(details map[string]any, o templates.Origin) {
	if o.ManifestDigest == "" {
		return
	}
	details["package_repository"] = o.Repository
	details["manifest_digest"] = o.ManifestDigest
	if o.Signer != "" {
		details["signer"] = o.Signer
	}
}

func (s *Service) audit(ctx context.Context, who principal.Principal, action, subject string, details map[string]any) {
	// Record the event even if the request was cancelled (e.g. a half-created repo).
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = s.Catalog.AppendAudit(ctx, catalog.AuditEvent{
		At: s.now(), Principal: who.Subject, Action: action, Subject: subject, Details: details,
	})
}
