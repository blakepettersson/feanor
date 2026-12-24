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
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/blakepettersson/feanor/internal/catalog"
	"github.com/blakepettersson/feanor/internal/gitprovider"
	"github.com/blakepettersson/feanor/internal/templates"
	"github.com/blakepettersson/feanor/internal/untrusted"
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
// provider's plan for it. Text the template's author or the caller wrote is
// cleaned for showing (untrusted.Text); files whose name or shown content
// held hidden characters are named in a warning, since the project itself
// keeps them.
func newPreview(id string, r *templates.Rendered, providerName string, dest gitprovider.Destination) *Preview {
	warnings := append([]string{}, dest.Warnings...)
	repo := r.Repo
	repo.Description = untrusted.Line(repo.Description, templates.MaxStringInput)
	repo.Topics = make([]string, len(r.Repo.Topics))
	for i, t := range r.Repo.Topics {
		repo.Topics[i] = untrusted.Line(t, templates.MaxStringInput)
	}
	inputs, _ := untrusted.Value(r.Inputs, templates.MaxStringInput).(map[string]any)
	p := &Preview{
		PreviewID: id, Template: r.Template, Version: r.Version, Digest: r.Digest,
		Inputs: inputs, Repo: repo, KeyFiles: map[string]string{},
		Provider: providerName, Destination: untrusted.Line(dest.Location, maxShownPath),
		ArchiveDigest: dest.ArchiveDigest,
	}
	var hidden []string
	for _, f := range r.Files {
		p.Files = append(p.Files, FileInfo{Path: untrusted.Line(f.Path, maxShownPath), Bytes: len(f.Content)})
		n := untrusted.Count(f.Path)
		for _, k := range keyFiles {
			if f.Path == k && len(f.Content) <= maxKeyFile {
				p.KeyFiles[k] = untrusted.Text(string(f.Content), maxKeyFile)
				n += untrusted.CountFile(string(f.Content))
			}
		}
		if n > 0 {
			hidden = append(hidden, p.Files[len(p.Files)-1].Path)
		}
	}
	// Validation refuses control characters in inputs but not format ones
	// (category Cf), which still reach files the preview doesn't show.
	for _, k := range slices.Sorted(maps.Keys(r.Inputs)) {
		if s, ok := r.Inputs[k].(string); ok && untrusted.Count(s) > 0 {
			hidden = append(hidden, "input "+untrusted.Line(k, templates.MaxStringInput))
		}
	}
	if n := untrusted.Count(r.Repo.Description) + untrusted.Count(strings.Join(r.Repo.Topics, "")); n > 0 {
		hidden = append(hidden, "the repository's description or topics")
	}
	// The destination holds the caller's directory (a client provider checks
	// only for control characters), which the user confirms by sight.
	if untrusted.Count(dest.Location) > 0 {
		hidden = append(hidden, "the destination")
	}
	if len(hidden) > 0 {
		warnings = append(warnings, "invisible or control characters (such as bidirectional overrides or zero-width characters) were left out of this preview but are in the project: "+
			strings.Join(hidden, ", ")+". Show the user this warning before they confirm.")
	}
	p.Warnings = warnings
	return p
}

// maxKeyFile bounds a key file shown inline in a preview.
const maxKeyFile = 4096

// maxShownPath bounds a file path in a preview: PATH_MAX on Linux.
const maxShownPath = 4096

// templateInfo is what list_templates shows of a loaded template, its
// author's text cleaned and bounded (the limits Check holds authors to).
func templateInfo(t *templates.Template, isDefault bool) TemplateInfo {
	m := t.Manifest
	inputs := make([]templates.Input, len(m.Inputs))
	for i, in := range m.Inputs {
		in.Description = untrusted.Line(in.Description, templates.MaxInputDescription)
		in.Example = untrusted.Value(in.Example, templates.MaxStringInput)
		// The default, pattern and enum values are rules the server applies to
		// what the agent sends, so one that cleaning would change (hidden
		// characters, a line separator, over the bound) is left out rather
		// than shown as something else: the server still applies it. Check
		// refuses hidden characters, but a package published unvalidated can
		// hold them.
		unchanged := func(s string) bool { return untrusted.Text(s, templates.MaxStringInput) == s }
		var notes []string
		if d, ok := in.Default.(string); ok && !unchanged(d) {
			in.Default = nil
			// ResolveInputs refuses an over-long default or one with a control
			// character, as it would a given value, so only promise the rest.
			if len(d) > templates.MaxStringInput || strings.ContainsFunc(d, unicode.IsControl) {
				notes = append(notes, "(Its default isn't shown: it holds invisible characters or is too long. It isn't valid, so give a value.)")
			} else {
				notes = append(notes, "(Its default isn't shown: it holds invisible characters or is too long. It still applies when no value is given.)")
			}
		}
		if !unchanged(in.Pattern) {
			in.Pattern = ""
			notes = append(notes, "(Its pattern isn't shown: it holds invisible characters or is too long.)")
		}
		if in.Enum != nil {
			in.Enum = make([]string, 0, len(m.Inputs[i].Enum))
			for _, e := range m.Inputs[i].Enum {
				if unchanged(e) {
					in.Enum = append(in.Enum, e)
				}
			}
			switch {
			case len(in.Enum) == 0 && len(m.Inputs[i].Enum) > 0:
				notes = append(notes, "(Its allowed values aren't listed: they hold invisible characters or are too long.)")
			case len(in.Enum) < len(m.Inputs[i].Enum):
				notes = append(notes, "(Some allowed values aren't listed: they hold invisible characters or are too long.)")
			}
		}
		if len(notes) > 0 {
			// The description is cut to make room, so a long one can't push
			// the notes past the bound and out of sight.
			note := strings.Join(notes, " ")
			in.Description = strings.TrimSpace(untrusted.Line(in.Description, max(0, templates.MaxInputDescription-len(note)-1)) + " " + note)
		}
		inputs[i] = in
	}
	return TemplateInfo{
		Name: m.Name, Version: m.Version,
		Title:       untrusted.Line(m.Title, templates.MaxTitle),
		Description: untrusted.Text(m.Description, templates.MaxDescription),
		Digest:      t.Digest, Inputs: inputs,
		Default: isDefault, Loaded: true,
	}
}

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
