// Package catalog stores the projects Feanor knows about and an append-only
// audit log.
//
// MVP: a thin catalog filled by projects created through Feanor. The Discovery
// phase adds projects found in the git provider and the claims model from the
// design doc (every attribute value carries source, observed_at and confidence).
package catalog

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"time"
)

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
}

// Filter narrows ListProjects. Empty fields match everything.
type Filter struct {
	Name            string // exact, case-insensitive (like repo names)
	NameContains    string // case-insensitive substring
	Owner           string
	TemplateName    string
	TemplateVersion string
	Limit           int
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

// Matches reports whether p passes the filter (used by MemoryStore).
func (f Filter) Matches(p Project) bool {
	return (f.Name == "" || strings.EqualFold(p.Name, f.Name)) &&
		(f.NameContains == "" || strings.Contains(strings.ToLower(p.Name), strings.ToLower(f.NameContains))) &&
		(f.Owner == "" || p.Owner == f.Owner) &&
		(f.TemplateName == "" || p.TemplateName == f.TemplateName) &&
		(f.TemplateVersion == "" || p.TemplateVersion == f.TemplateVersion)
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
// quick local runs) and postgres.Store.
type Store interface {
	// PutProject inserts or updates by ID. A different project with the same
	// name returns ErrConflict.
	PutProject(ctx context.Context, p Project) error
	GetProject(ctx context.Context, id string) (Project, error)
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
