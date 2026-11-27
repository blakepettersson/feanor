package scaffold

// This file is the package's functional core: the decisions the Service
// methods in scaffold.go make, as pure functions over values. The methods
// are the shell: they read the catalog, call providers, read the clock,
// make IDs and append audit events, and ask these functions what to do.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/blakepettersson/feanor/internal/catalog"
	"github.com/blakepettersson/feanor/internal/gitprovider"
	"github.com/blakepettersson/feanor/internal/templates"
)

// nameTaken says why name can't be used, given the catalog's projects of
// that name (at most one is needed), or nil when it is free.
func nameTaken(name string, existing []catalog.Project) error {
	if len(existing) == 0 {
		return nil
	}
	if e := existing[0]; e.State == catalog.StateClient && e.DraftExpiresAt != nil {
		return fmt.Errorf("%w: %s (a draft on a caller's machine, holding the name until %s unless claimed with link_repo)",
			ErrNameTaken, name, e.DraftExpiresAt.UTC().Format(time.RFC3339))
	}
	if e := existing[0]; e.State == catalog.StateGone {
		return fmt.Errorf("%w: %s (%s, which discovery no longer finds; its catalog record keeps the name)", ErrNameTaken, name, e.RepoURL)
	}
	return fmt.Errorf("%w: %s (%s)", ErrNameTaken, name, existing[0].RepoURL)
}

// checkPreviewOptions bounds what the caller controls: a path, and a name
// from list_providers.
func checkPreviewOptions(provider, directory string) error {
	if len(directory) > maxDirectory || len(provider) > maxProviderName {
		return fmt.Errorf("provider or directory too long (at most %d and %d characters)", maxProviderName, maxDirectory)
	}
	return nil
}

// newPreview assembles what preview_project returns from a render and the
// provider's plan for it.
func newPreview(id string, r *templates.Rendered, providerName string, dest gitprovider.Destination) *Preview {
	warnings := dest.Warnings
	if warnings == nil {
		warnings = []string{}
	}
	p := &Preview{
		PreviewID: id, Template: r.Template, Version: r.Version, Digest: r.Digest,
		Inputs: r.Inputs, Repo: r.Repo, KeyFiles: map[string]string{},
		Provider: providerName, Destination: dest.Location, Warnings: warnings,
		ArchiveDigest: dest.ArchiveDigest,
	}
	for _, f := range r.Files {
		p.Files = append(p.Files, FileInfo{Path: f.Path, Bytes: len(f.Content)})
		for _, k := range keyFiles {
			if f.Path == k && len(f.Content) <= maxKeyFile {
				p.KeyFiles[k] = string(f.Content)
			}
		}
	}
	return p
}

// maxKeyFile bounds a key file shown inline in a preview.
const maxKeyFile = 4096

// owner is the project's owner: by convention templates declare an "owner"
// input; without one, the caller.
func owner(r *templates.Rendered, createdBy string) string {
	if o, _ := r.Inputs["owner"].(string); o != "" {
		return o
	}
	return createdBy
}

// newProject is the catalog entry for a repository created from r.
func newProject(id string, r *templates.Rendered, repoURL, createdBy string, now time.Time) catalog.Project {
	return catalog.Project{
		ID: id, Name: r.Repo.Name, Owner: owner(r, createdBy), RepoURL: repoURL,
		TemplateName: r.Template, TemplateVersion: r.Version, TemplateDigest: r.Digest, Inputs: r.Inputs,
		Source: catalog.SourceFeanor, CreatedBy: createdBy, CreatedAt: now,
	}
}

// newDraft is the catalog entry for a project delivered to a caller's
// machine: no repository yet, and dropped at now+ttl unless claimed. A
// zero ttl would register a draft that is already expired, so it means the
// default.
func newDraft(id string, r *templates.Rendered, createdBy string, now time.Time, ttl time.Duration) catalog.Project {
	if ttl <= 0 {
		ttl = DefaultDraftTTL
	}
	expires := now.Add(ttl)
	p := newProject(id, r, "", createdBy, now)
	p.State, p.DraftExpiresAt = catalog.StateClient, &expires
	return p
}

// createFailed is the error for a provider that failed to create a
// repository. A repository it left half-made is outside the catalog, so the
// caller is told to delete it before retrying.
func createFailed(err error, repoURL string) error {
	if repoURL == "" {
		return err
	}
	return fmt.Errorf("repository %s was created but not finished, and it is not in the catalog; delete it before retrying: %w", repoURL, err)
}

// createFailedDetails are the project.create_failed audit details.
func createFailedDetails(err error, repoURL string, t *templates.Template, providerName string) map[string]any {
	details := map[string]any{"error": err.Error(), "template": t.Ref(), "provider": providerName}
	if repoURL != "" {
		details["repo_url"] = repoURL
	}
	return details
}

// createdDetails are the project.create audit details.
func createdDetails(p catalog.Project, t *templates.Template, providerName string, warnings []string) map[string]any {
	details := map[string]any{"name": p.Name, "repo_url": p.RepoURL, "template": t.Ref(), "digest": t.Digest, "provider": providerName}
	addOrigin(details, t.Origin)
	if len(warnings) > 0 {
		details["warnings"] = warnings
	}
	return details
}

// deliveryDetails are the project.delivery_created audit details.
func deliveryDetails(name string, t *templates.Template, providerName string, d *gitprovider.Download) map[string]any {
	return map[string]any{
		"name": name, "template": t.Ref(), "digest": t.Digest, "provider": providerName,
		"archive_digest": d.Digest, "expires_at": d.ExpiresAt.UTC().Format(time.RFC3339),
	}
}

// draftDetails are the project.draft audit details.
func draftDetails(p catalog.Project, t *templates.Template, providerName string) map[string]any {
	details := map[string]any{
		"name": p.Name, "template": t.Ref(), "digest": t.Digest, "provider": providerName,
		"draft_expires_at": p.DraftExpiresAt.UTC().Format(time.RFC3339),
	}
	addOrigin(details, t.Origin)
	return details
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

// checkLinkInput validates link_repo's inputs before anything is looked up.
func checkLinkInput(name, repoURL string) error {
	// An empty Filter.Name matches every project, so it must be refused here.
	if strings.TrimSpace(name) == "" {
		return errors.New("name is required: the draft project's name, as list_projects shows it")
	}
	if len(name) > maxLinkName || len(repoURL) > maxLinkURL {
		return fmt.Errorf("name or repo_url too long (at most %d and %d characters)", maxLinkName, maxLinkURL)
	}
	u, err := url.Parse(repoURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.Trim(u.Path, "/") == "" {
		return fmt.Errorf("repo_url %q must be an https URL of a repository, with no credentials or query, e.g. https://github.com/acme/ledger", repoURL)
	}
	return nil
}

// claimable picks the draft link_repo claims from the catalog's projects of
// that name.
func claimable(name string, found []catalog.Project) (catalog.Project, error) {
	if len(found) == 0 {
		return catalog.Project{}, fmt.Errorf("%w: %q", ErrNoDraft, name)
	}
	if found[0].State != catalog.StateClient {
		return catalog.Project{}, fmt.Errorf("%w: %q is already linked to %s", ErrNoDraft, found[0].Name, found[0].RepoURL)
	}
	return found[0], nil
}

// linked is the draft p claimed for repoURL: a project like any other.
func linked(p catalog.Project, repoURL string) catalog.Project {
	p.RepoURL, p.State, p.DraftExpiresAt = repoURL, "", nil
	return p
}

// compareAnswers checks a repository's .feanor/answers.json against the
// draft it claims to be.
func compareAnswers(b []byte, p catalog.Project) error {
	var a templates.Answers
	if err := json.Unmarshal(b, &a); err != nil {
		return fmt.Errorf("%w: %s isn't valid JSON", ErrRepoMismatch, templates.AnswersPath)
	}
	// Which fields differ, not what the repository says: link_repo reads it
	// with the server's token, which may see repositories the caller can't.
	var differ []string
	for _, f := range []struct {
		name string
		same bool
	}{
		{"template", a.Template == p.TemplateName},
		{"version", a.Version == p.TemplateVersion},
		{"digest", a.Digest == p.TemplateDigest},
		{"inputs", sameJSON(a.Inputs, p.Inputs)},
	} {
		if !f.same {
			differ = append(differ, f.name)
		}
	}
	if len(differ) > 0 {
		return fmt.Errorf("%w: these differ from the draft's (%s@%s): %s", ErrRepoMismatch, p.TemplateName, p.TemplateVersion, strings.Join(differ, ", "))
	}
	return nil
}

// sameJSON compares inputs as JSON, since the catalog and the answers file
// decode numbers and nested values the same way only after a round trip.
func sameJSON(a, b map[string]any) bool {
	ja, errA := json.Marshal(a)
	jb, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(ja, jb)
}

// judgeRepo is what link_repo makes of reading the repository's answers
// through provider: b, or readErr. A repository the provider's credentials
// don't reach (a private one of the caller's own, say) can't be checked,
// but, like a host no provider reads, can be recorded; any other failure
// stops the link, and answers that differ from the draft's refuse it.
func judgeRepo(provider, repoURL string, b []byte, readErr error, p catalog.Project) (repoCheck, error) {
	switch {
	case errors.Is(readErr, gitprovider.ErrNotReadable):
		return repoCheck{note: "not checked: provider " + provider + " can't read " + repoURL + " with its credentials, so the URL is recorded as given"}, nil
	case readErr != nil:
		return repoCheck{}, fmt.Errorf("couldn't read %s from %s through provider %s (check the URL and push the project first, or try again later if the provider is rate limiting): %w", templates.AnswersPath, repoURL, provider, readErr)
	}
	if err := compareAnswers(b, p); err != nil {
		return repoCheck{}, err
	}
	return repoCheck{verified: true, note: "checked: " + repoURL + "'s " + templates.AnswersPath + " matches the draft (provider " + provider + ")"}, nil
}

// FixedByNewPreview reports whether err, from Create or Deliver, is one a
// new preview fixes: the name was taken, the template or its build changed,
// the preview is unreadable, or its provider or template is no longer
// offered. A download link's caller is then told to preview again; any
// other failure (a provider outage) may pass on a retry of the same link.
func FixedByNewPreview(err error) bool {
	for _, stale := range []error{ErrNameTaken, ErrTemplateChanged, ErrBadPreview, ErrUnknownProvider, ErrNotAllowed} {
		if errors.Is(err, stale) {
			return true
		}
	}
	return false
}
