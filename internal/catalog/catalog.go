// Package catalog stores the projects Feanor knows about and an append-only
// audit log.
//
// Every fact about a project is a claim with its source, observed time and
// confidence (claims.go); a project's fields are resolved from its claims.
// Today the only source writing claims is Feanor itself; discovery adds the
// git providers' repositories.
package catalog

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"time"
)

// StateClient marks a draft: a project a client provider handed to a
// caller, which lives on their machine until it is pushed and claimed
// (link_repo, or discovery). It has no repo URL, and it disappears at
// DraftExpiresAt unless claimed, freeing its name.
const StateClient = "client"

// StateArchived is a repository archived in its git host: read-only, kept in
// the catalog.
const StateArchived = "archived"

// StateGone is a discovered repository missing from two complete scans in a
// row: deleted, moved out of reach, or no longer in scope. It is never
// deleted from the catalog, so its history stays; lists hide it unless asked.
const StateGone = "gone"

// Where a project record came from.
const (
	SourceFeanor     = "feanor"     // created through Feanor
	SourceDiscovered = "discovered" // found by a connector (Discovery phase)
)

var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("conflict")
)

// Project is one catalog entry.
type Project struct {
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
	CreatedAt       time.Time      `json:"created_at"`
	// State is empty for a project with a live repository, or one of
	// StateClient (a draft), StateArchived or StateGone.
	State string `json:"state,omitempty"`
	// Namespace is the org or group a discovered repository is in; empty
	// for projects Feanor created and discovery hasn't seen.
	Namespace string `json:"namespace,omitempty"`
	// ExternalID is the repository's own ID in its git host
	// ("github.com:R_kgDO..."), which survives renames and transfers.
	ExternalID  string   `json:"external_id,omitempty"`
	Description string   `json:"description,omitempty"`
	Language    string   `json:"language,omitempty"`
	Topics      []string `json:"topics,omitempty"`
	// DraftExpiresAt is when an unclaimed draft is dropped; nil otherwise.
	DraftExpiresAt *time.Time `json:"draft_expires_at,omitempty"`
}

// Expired reports whether p is a draft past its expiry. Stores hide
// expired drafts and free their names.
func (p Project) Expired(now time.Time) bool {
	return p.DraftExpiresAt != nil && !now.Before(*p.DraftExpiresAt)
}

// Filter narrows ListProjects. Empty fields match everything.
type Filter struct {
	Name            string // exact, case-insensitive (like repo names)
	NameContains    string // case-insensitive substring
	Owner           string
	TemplateName    string
	TemplateVersion string
	Language        string // exact, ignoring ASCII case (FoldASCII)
	// Query is free text: every word in it must appear, ignoring ASCII case
	// (FoldASCII), in the project's name, description, language, owner or
	// one of its topics.
	Query string
	// IncludeGone also lists StateGone projects, which are hidden otherwise.
	IncludeGone bool
	Limit       int
}

const (
	defaultLimit = 50
	maxLimit     = 500
)

// EffectiveLimit clamps Limit to a sane range.
func (f Filter) EffectiveLimit() int {
	switch {
	case f.Limit <= 0:
		return defaultLimit
	case f.Limit > maxLimit:
		return maxLimit
	}
	return f.Limit
}

// Bounds on Query, which callers write: a few words find a project, and
// each word is another condition in the store's query.
const (
	MaxQueryBytes = 256
	MaxQueryTerms = 8
)

// Terms is Query's words, folded (FoldASCII).
func (f Filter) Terms() []string { return strings.Fields(FoldASCII(f.Query)) }

// FoldASCII lowers A to Z only: the fold Postgres's lower() makes under
// COLLATE "C" whatever the database's own collation, so query and language
// match alike in both stores. Other letters match only in the same case.
func FoldASCII(s string) string {
	return strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, s)
}

// Matches reports whether p passes the filter (used by MemoryStore).
func (f Filter) Matches(p Project) bool {
	terms := f.Terms()
	return (f.Name == "" || strings.EqualFold(p.Name, f.Name)) &&
		(f.NameContains == "" || strings.Contains(strings.ToLower(p.Name), strings.ToLower(f.NameContains))) &&
		(f.Owner == "" || p.Owner == f.Owner) &&
		(f.TemplateName == "" || p.TemplateName == f.TemplateName) &&
		(f.TemplateVersion == "" || p.TemplateVersion == f.TemplateVersion) &&
		(f.Language == "" || FoldASCII(p.Language) == FoldASCII(f.Language)) &&
		!slices.ContainsFunc(terms, func(t string) bool { return !p.mentions(t) }) &&
		(f.IncludeGone || p.State != StateGone)
}

// mentions reports whether term (folded, FoldASCII) is in one of the fields Query
// searches.
func (p Project) mentions(term string) bool {
	has := func(s string) bool { return strings.Contains(FoldASCII(s), term) }
	return has(p.Name) || has(p.Description) || has(p.Language) || has(p.Owner) || slices.ContainsFunc(p.Topics, has)
}

// AuditEvent records who did what. Principal is unverified in the MVP.
type AuditEvent struct {
	At        time.Time      `json:"at"`
	Principal string         `json:"principal"`
	Client    string         `json:"client,omitempty"`
	Action    string         `json:"action"`
	Subject   string         `json:"subject,omitempty"`
	Details   map[string]any `json:"details,omitempty"`
}

// Store is the catalog's persistence. Implementations: MemoryStore (tests,
// quick local runs) and postgres.Store. Expired drafts are invisible to
// every read, and PutProject removes them, so their names are free again.
type Store interface {
	// PutProject inserts or updates by ID, recording p's fields as Feanor's
	// claims (PutProjectClaims): the project stored is p resolved from all of
	// its claims. A different project with the same name returns
	// ErrConflict, unless it is an expired draft.
	PutProject(ctx context.Context, p Project) error
	GetProject(ctx context.Context, id string) (Project, error)
	// Claims returns a project's current claims, by attribute then
	// precedence; none for a project that doesn't exist.
	Claims(ctx context.Context, projectID string) ([]Claim, error)
	// ListProjects returns matches, newest first.
	ListProjects(ctx context.Context, f Filter) ([]Project, error)
	AppendAudit(ctx context.Context, e AuditEvent) error
}

// NewID returns a random project ID.
func NewID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return "prj_" + hex.EncodeToString(b[:])
}
