// Package gitprovider creates repositories from rendered files.
package gitprovider

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/blakepettersson/feanor/internal/templates"
)

// ErrRepoExists is returned when the target repository already exists.
var ErrRepoExists = errors.New("repository already exists")

// ErrTeamNotFound is returned, before anything is created, when a team the
// template gives access to doesn't exist.
var ErrTeamNotFound = errors.New("no such GitHub team")

// Repository is a created repository.
type Repository struct {
	FullName string `json:"full_name"`
	URL      string `json:"url"`
	// Warnings are parts of the spec that weren't applied, for the agent
	// to pass on (teams for a repository in a user account, say).
	Warnings []string `json:"warnings,omitempty"`
}

// Provider creates a repository and pushes the initial commit.
type Provider interface {
	CreateRepository(ctx context.Context, spec templates.RepoSpec, files []templates.File) (Repository, error)
}

// Local writes projects into Root/<name>. It is the default for local
// development: no tokens, nothing leaves the machine.
type Local struct {
	Root string
}

func (l Local) CreateRepository(_ context.Context, spec templates.RepoSpec, files []templates.File) (Repository, error) {
	if err := os.MkdirAll(l.Root, 0o755); err != nil { //nolint:gosec // the output folder holds source checkouts, readable like any clone
		return Repository{}, err
	}
	abs, err := filepath.Abs(l.Root)
	if err != nil {
		return Repository{}, err
	}
	// os.Root refuses any path (including through symlinks) that leaves Root.
	root, err := os.OpenRoot(abs)
	if err != nil {
		return Repository{}, err
	}
	defer func() { _ = root.Close() }()

	dir := filepath.Join(abs, spec.Name)
	// Mkdir fails if the directory exists, so check and create can't race.
	if err := root.Mkdir(spec.Name, 0o755); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return Repository{}, fmt.Errorf("%w: %s", ErrRepoExists, dir)
		}
		return Repository{}, err
	}
	// From here on dir exists, so errors return repo to report a half-written project.
	repo := Repository{FullName: spec.Name, URL: "file://" + filepath.ToSlash(dir)}
	if len(spec.Teams) > 0 {
		repo.Warnings = append(repo.Warnings, "team access ("+templates.TeamList(spec.Teams)+") is not applied by the local provider; it only writes files")
	}
	project, err := root.OpenRoot(spec.Name)
	if err != nil {
		return repo, err
	}
	defer func() { _ = project.Close() }()
	for _, f := range files {
		name := filepath.FromSlash(f.Path)
		if err := project.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			return repo, err
		}
		mode := os.FileMode(0o644)
		if f.Executable {
			mode = 0o755
		}
		if err := project.WriteFile(name, f.Content, mode); err != nil {
			return repo, fmt.Errorf("write %s: %w", f.Path, err)
		}
	}
	return repo, nil
}
