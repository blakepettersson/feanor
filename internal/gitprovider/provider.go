// Package gitprovider creates repositories from rendered files.
package gitprovider

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/blakepettersson/forge/internal/templates"
)

// ErrRepoExists is returned when the target repository already exists.
var ErrRepoExists = errors.New("repository already exists")

// Repository is a created repository.
type Repository struct {
	FullName string `json:"full_name"`
	URL      string `json:"url"`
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
	root, err := filepath.Abs(l.Root)
	if err != nil {
		return Repository{}, err
	}
	dir := filepath.Join(root, spec.Name)
	if _, err := os.Stat(dir); err == nil {
		return Repository{}, fmt.Errorf("%w: %s", ErrRepoExists, dir)
	}
	repo := Repository{FullName: spec.Name, URL: "file://" + filepath.ToSlash(dir)}
	// partial is returned with errors once dir exists, so the caller can
	// report a half-written directory.
	var partial Repository
	for _, f := range files {
		dst := filepath.Join(dir, filepath.FromSlash(f.Path))
		if !strings.HasPrefix(dst, dir+string(filepath.Separator)) {
			return partial, fmt.Errorf("refusing to write outside %s: %s", dir, f.Path)
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil { //nolint:gosec // a source checkout, readable like any clone
			if _, serr := os.Stat(dir); serr == nil {
				partial = repo
			}
			return partial, err
		}
		partial = repo
		mode := os.FileMode(0o644)
		if f.Executable {
			mode = 0o755
		}
		if err := os.WriteFile(dst, f.Content, mode); err != nil {
			return partial, err
		}
	}
	return repo, nil
}
