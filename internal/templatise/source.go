// Package templatise makes templates from existing projects (init) and
// checks a template against the project it came from: the round trip
// (rendering with the project's own values reproduces it) and the leak
// check (rendering with other values leaves none of them behind).
// `feanor templates init` and `render --compare` use it.
//
// The package is a functional core with a thin shell: Select (select.go)
// and WritePlan (write.go) are the only code that touches git or the file
// system. Select gathers plain facts, and every decision about them (what
// to read or skip and why, limits, executable bits), the rewrite plan and
// the checks are pure functions.
package templatise

import (
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/blakepettersson/feanor/internal/bundle"
)

// The limits a template package and a delivered bundle share
// (internal/templates/oci, internal/bundle), so a source over them could never
// be served.
const (
	maxFiles      = bundle.MaxFiles
	maxTotalBytes = bundle.MaxBytes
)

// maxAnswersBytes bounds the .feanor/answers.json read for suggestions: it
// is outside the package limits, being skipped from Files, and Feanor's own
// is a few hundred bytes of inputs.
const maxAnswersBytes = 1 << 20

// excluded are skipped wherever they appear when the source isn't a git
// repository: version control, dependencies and build output that a
// repository wouldn't track either.
var excluded = []string{".git", "node_modules", "dist", ".venv", "__pycache__", ".DS_Store"}

// metadataDir holds Feanor's own files; a template generates them anew.
const metadataDir = ".feanor"

// Git index modes: an executable file, and entries that aren't regular files.
const (
	modeExecutable = "100755"
	modeSymlink    = "120000"
	modeSubmodule  = "160000"
)

// File is one source file.
type File struct {
	Content    []byte
	Executable bool
}

// Skip is a file left out of the comparison, and why.
type Skip struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// Source is the files of a source tree, as a template made from it should
// reproduce them.
type Source struct {
	// Git is true when the files are the repository's tracked files, and
	// false when every file was walked, minus the built-in excludes.
	Git     bool
	Files   map[string]File
	Skipped []Skip
	// Answers is the source's .feanor/answers.json, when Feanor made it:
	// skipped from Files, but read for init's suggestions.
	Answers []byte
}

// entry is a path the shell found, with what it learnt about it before
// reading anything.
type entry struct {
	path string
	mode string // git's index mode, or "" when walked
	stat stat
}

// stat is what an lstat of an entry said.
type stat struct {
	missing, symlink, regular, executable bool
	size                                  int64
	err                                   string // why lstat failed, other than not existing
}

// excludedName reports whether a walk leaves out a file or directory with
// this base name.
func excludedName(name string) bool { return slices.Contains(excluded, name) }

// insideWorkTree reads `git rev-parse --is-inside-work-tree`. Any failure
// means not a repository, or no git, and the source is walked instead.
func insideWorkTree(out []byte, err error) bool {
	return err == nil && strings.TrimSpace(string(out)) == "true"
}

// parseLsFiles reads `git ls-files -z -s`: "<mode> <object> <stage>\t<path>"
// records, NUL-terminated, paths unquoted. A path with a conflict is listed
// once per stage; it is kept once.
func parseLsFiles(out []byte) ([]entry, error) {
	var entries []entry
	for rec := range strings.SplitSeq(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		if rec == "" {
			continue
		}
		meta, p, ok := strings.Cut(rec, "\t")
		if !ok {
			return nil, fmt.Errorf("git ls-files: unexpected line %q", rec)
		}
		mode, _, _ := strings.Cut(meta, " ")
		if len(entries) > 0 && entries[len(entries)-1].path == p {
			continue
		}
		entries = append(entries, entry{path: p, mode: mode})
	}
	return entries, nil
}

// skipReason says why e can't be compared, or "" when it can.
func skipReason(e entry) string {
	switch {
	case e.path == metadataDir || strings.HasPrefix(e.path, metadataDir+"/"):
		return "Feanor's own metadata; a template writes it anew"
	case e.mode == modeSymlink, e.stat.symlink:
		return "symlink; templates can't hold one"
	case e.mode == modeSubmodule:
		return "submodule; its files belong to another repository"
	case e.stat.missing:
		return "tracked, but missing from the working tree"
	case e.stat.err != "":
		return e.stat.err
	case !e.stat.regular:
		return "not a regular file"
	}
	return ""
}

// CheckExcludes refuses an --exclude pattern path.Match can't use, before
// anything is read. Source paths are clean and relative, so a pattern that
// isn't ("scripts/", "./scripts", "/scripts"), or names SRC itself or what is
// above it (".", "../x"), would match nothing, silently; "**" would too,
// since path.Match's "*" never crosses a "/".
func CheckExcludes(patterns []string) error {
	for _, pat := range patterns {
		_, err := path.Match(pat, "")
		outside := pat == "." || pat == ".." || strings.HasPrefix(pat, "../")
		if err != nil || pat == "" || outside || path.Clean(pat) != pat || path.IsAbs(pat) || strings.Contains(pat, "**") {
			return fmt.Errorf("--exclude %q: bad path pattern (a glob on SRC paths relative to SRC, no trailing / or **, such as docs/*.png or scripts)", pat)
		}
	}
	return nil
}

// excludedBy is the pattern that excludes p, or "": one matching p itself
// or a directory above it, so "docs" excludes everything under docs/.
func excludedBy(patterns []string, p string) string {
	for _, pat := range patterns {
		for dir := p; dir != "."; dir = path.Dir(dir) {
			if ok, _ := path.Match(pat, dir); ok {
				return pat
			}
		}
	}
	return ""
}

// planned is what plan decided: the entries to read, and the ones skipped.
type planned struct {
	read    []entry
	skipped []Skip
}

// plan decides which entries to read and which to skip, within the package
// limits; excluded entries are skipped before anything else, so they count
// towards no limit. The executable bit comes from git's index when there is
// one: that is what a clone gets, whatever core.fileMode left on disk.
func plan(entries []entry, exclude []string) (planned, error) {
	var p planned
	var total int64
	for _, e := range entries {
		if pat := excludedBy(exclude, e.path); pat != "" {
			p.skipped = append(p.skipped, Skip{Path: e.path, Reason: fmt.Sprintf("excluded (--exclude %s)", pat)})
			continue
		}
		if reason := skipReason(e); reason != "" {
			p.skipped = append(p.skipped, Skip{Path: e.path, Reason: reason})
			continue
		}
		if len(p.read) == maxFiles {
			return planned{}, fmt.Errorf("has more than %d files, the most a template package may hold", maxFiles)
		}
		if total += e.stat.size; total > maxTotalBytes {
			return planned{}, fmt.Errorf("holds more than %d MiB, the most a template package may hold", maxTotalBytes/(1024*1024))
		}
		if e.mode != "" {
			e.stat.executable = e.mode == modeExecutable
		}
		p.read = append(p.read, e)
	}
	return p, nil
}
