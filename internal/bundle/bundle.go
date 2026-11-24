// Package bundle packs a rendered project into a reproducible tar.gz, the
// archive a client provider serves for the caller to unpack on their own
// machine.
//
// Reproducible means the same files always give the same bytes, whatever
// order they come in and whichever replica builds them, so the digest shown
// at preview pins the archive itself and a re-render can be streamed instead
// of stored. The bytes depend only on the files and on Go's archive/tar and
// compress/gzip; a Go upgrade that changes their output changes digests too
// (TestDigestIsStable catches that).
package bundle

import (
	"archive/tar"
	"bytes"
	"cmp"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strings"
	"time"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"github.com/blakepettersson/feanor/internal/templates"
)

const (
	// MaxFiles counts files (not their directories) and MaxBytes their
	// content before compression. The values are those an OCI template
	// package may unpack to (internal/templates/oci), which counts
	// directories too, so a package that loads fits unless rendering grows it.
	MaxFiles = 10_000
	MaxBytes = 64 * 1024 * 1024
	// MaxDirs bounds the directories the files imply, which become archive
	// entries too; like MaxFiles, it is the OCI package's entry limit.
	MaxDirs = 10_000
	// MaxPath bounds each path in bytes: Linux's PATH_MAX. Checking is linear
	// in a path's depth times its length, so this also keeps that cheap.
	MaxPath = 4096
	// MaxName bounds each file or directory name in bytes: NAME_MAX on Linux
	// and macOS, past which tar can't create it on the caller's machine.
	MaxName = 255
	// shownPath is how many bytes of an over-long path an error quotes.
	shownPath = 64
)

// ErrInvalid marks files that can't be bundled; the error lists every
// problem.
var ErrInvalid = errors.New("files can't be bundled")

// Archive is a built bundle.
type Archive struct {
	Bytes []byte
	// Digest is "sha256:<hex>" of Bytes, the form `sha256sum -c` checks
	// once the prefix is stripped.
	Digest string
}

// epoch is every entry's modification time. Any constant would do; the
// client unpacks with tar -m, so files get the time they were written.
var epoch = time.Unix(0, 0)

// Build validates files and packs them. Entries are the files plus every
// parent directory, sorted bytewise by path, with fixed modes (0644, or 0755
// for executables and directories), owner 0 and no names, and the epoch as
// their time; gzip runs at a fixed level with no name or timestamp.
func Build(files []templates.File) (Archive, error) {
	if err := validate(files); err != nil {
		return Archive{}, err
	}
	type entry struct {
		name string
		file *templates.File
	}
	dirs := map[string]bool{}
	entries := make([]entry, 0, len(files))
	for i := range files {
		f := &files[i]
		entries = append(entries, entry{f.Path, f})
		// A known directory's parents are known too, so stop there.
		for d := path.Dir(f.Path); d != "." && !dirs[d]; d = path.Dir(d) {
			dirs[d] = true
			entries = append(entries, entry{d, nil})
		}
	}
	// A parent is a prefix of its children, so it sorts before them.
	slices.SortFunc(entries, func(a, b entry) int { return strings.Compare(a.name, b.name) })

	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return Archive{}, err
	}
	tw := tar.NewWriter(zw)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, ModTime: epoch, Format: tar.FormatPAX}
		switch {
		case e.file == nil:
			h.Typeflag, h.Name, h.Mode = tar.TypeDir, e.name+"/", 0o755
		case e.file.Executable:
			h.Typeflag, h.Mode, h.Size = tar.TypeReg, 0o755, int64(len(e.file.Content))
		default:
			h.Typeflag, h.Mode, h.Size = tar.TypeReg, 0o644, int64(len(e.file.Content))
		}
		if err := tw.WriteHeader(h); err != nil {
			return Archive{}, fmt.Errorf("bundle %s: %w", e.name, err)
		}
		if e.file != nil {
			if _, err := tw.Write(e.file.Content); err != nil {
				return Archive{}, fmt.Errorf("bundle %s: %w", e.name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		return Archive{}, err
	}
	if err := zw.Close(); err != nil {
		return Archive{}, err
	}
	sum := sha256.Sum256(buf.Bytes())
	return Archive{Bytes: buf.Bytes(), Digest: "sha256:" + hex.EncodeToString(sum[:])}, nil
}

// validate refuses anything that could land outside the project directory
// or clash once unpacked. Render already keeps paths inside the project and
// out of .git; this checks again, since the archive is what leaves the
// server, and adds what only matters on the caller's machine: names that
// differ only in case collide on macOS and Windows, and a path can't be
// both a file and a directory. See fold for what counts as the same name.
func validate(files []templates.File) error {
	// Checked first, and alone, so the error list stays bounded.
	if len(files) > MaxFiles {
		return fmt.Errorf("%w: %d files, more than %d", ErrInvalid, len(files), MaxFiles)
	}
	var errs []error
	bad := func(p, why string) { errs = append(errs, fmt.Errorf("%q: %s", p, why)) }
	total := 0
	caser := cases.Fold()         // not safe for concurrent use, so one per call
	folded := map[string]string{} // folded file path → path
	// clash is set when the first file to reach a directory found one of
	// its parents spelled another way; any later file reaching it with the
	// same spelling is under that parent too.
	type dir struct{ spelling, clash string }
	dirs := map[string]dir{} // folded directory path → first spelling seen
	var added []string       // folded directories the current file added
	for _, f := range files {
		p := f.Path
		total += len(f.Content)
		switch {
		case len(p) > MaxPath:
			bad(p[:shownPath]+"…", fmt.Sprintf("is %d bytes long, more than %d", len(p), MaxPath))
			continue
		case !fs.ValidPath(p) || p == ".":
			bad(p, "not a clean relative path")
			continue
		case strings.ContainsFunc(p, func(r rune) bool { return r == '\\' || unicode.IsControl(r) }):
			bad(p, "holds a backslash or control character")
			continue
		case slices.ContainsFunc(strings.Split(p, "/"), func(e string) bool { return len(e) > MaxName }):
			bad(p, fmt.Sprintf("has a name longer than %d bytes", MaxName))
			continue
		}
		key := fold(caser, p)
		elems := strings.Split(key, "/")
		// An element that folds to nothing ("...", " ", U+200B) has no name
		// of its own on the caller's machine, and would also leave key
		// starting with "/", where path.Dir never reaches ".".
		if slices.Contains(elems, "") {
			bad(p, "has a name made only of dots, spaces or invisible characters")
			continue
		}
		// Folded, since .GIT, .git. and .g<ZWNJ>it are all .git somewhere.
		if slices.Contains(elems, ".git") {
			bad(p, "is inside .git")
			continue
		}
		if other, ok := folded[key]; ok {
			if other == p {
				bad(p, "appears twice")
			} else {
				bad(p, fmt.Sprintf("is the same file as %q on macOS or Windows", other))
			}
			continue
		}
		folded[key] = p
		// Parents spelled two ways ("A/x", "a/y") are one directory on macOS
		// and two on Linux, so the project would differ by platform. fold
		// works element by element and keeps every "/", so the folded parent
		// is the prefix of key with as many elements as the parent in p.
		added, clash := added[:0], ""
		for d, dk := path.Dir(p), path.Dir(key); d != "."; d, dk = path.Dir(d), path.Dir(dk) {
			other, ok := dirs[dk]
			if !ok {
				dirs[dk] = dir{spelling: d}
				added = append(added, dk)
				continue
			}
			if other.spelling != d {
				clash = fmt.Sprintf("is under %q, the same directory as %q on macOS or Windows", d, other.spelling)
			} else {
				clash = other.clash
			}
			break // its parents were recorded with it
		}
		if clash != "" {
			bad(p, clash)
			for _, dk := range added {
				dirs[dk] = dir{dirs[dk].spelling, clash}
			}
		}
		// Checked here, so a flood of directories stops before it costs more.
		if len(dirs) > MaxDirs {
			return fmt.Errorf("%w: more than %d directories", ErrInvalid, MaxDirs)
		}
	}
	// under maps each folded directory to the deepest file among it and its
	// parents; parents are shorter, so sorting by length fills them first.
	keys := slices.SortedFunc(maps.Keys(dirs), func(a, b string) int { return cmp.Compare(len(a), len(b)) })
	under := make(map[string]string, len(keys))
	for _, dk := range keys {
		if file, ok := folded[dk]; ok {
			under[dk] = file
		} else if file, ok := under[path.Dir(dk)]; ok {
			under[dk] = file
		}
	}
	for key, p := range folded {
		if file, ok := under[path.Dir(key)]; ok {
			bad(p, fmt.Sprintf("needs %q to be a directory, but it is a file", file))
		}
	}
	if total > MaxBytes {
		errs = append(errs, fmt.Errorf("%d bytes in all, more than %d", total, MaxBytes))
	}
	if len(errs) == 0 {
		return nil
	}
	// Map order made the list random; sort it so the error reads the same each time.
	slices.SortFunc(errs, func(a, b error) int { return strings.Compare(a.Error(), b.Error()) })
	return fmt.Errorf("%w: %w", ErrInvalid, errors.Join(errs...))
}

// fold maps p to the name a case-insensitive filesystem sees: format
// characters dropped (HFS+ ignores some, such as U+200C), then Unicode case
// folding between NFC passes (APFS and HFS+ ignore normalization), then
// trailing dots and spaces trimmed from each element (Windows drops them).
// Format characters go first because one can sit between a letter and its
// combining mark, and only once it is gone does NFC see the pair.
func fold(caser cases.Caser, p string) string {
	p = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, p)
	elems := strings.Split(norm.NFC.String(caser.String(norm.NFC.String(p))), "/")
	for i, e := range elems {
		elems[i] = strings.TrimRight(e, ". ")
	}
	return strings.Join(elems, "/")
}
