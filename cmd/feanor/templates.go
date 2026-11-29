package main

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/mod/semver"

	"github.com/blakepettersson/feanor/internal/catalog/postgres"
	"github.com/blakepettersson/feanor/internal/gitprovider"
	"github.com/blakepettersson/feanor/internal/templates"
	"github.com/blakepettersson/feanor/internal/templates/oci"
	"github.com/blakepettersson/feanor/internal/templates/packagelist"
)

func newTemplatesCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "templates",
		Short: "Validate, render and publish project templates",
		Long:  "Tools for template authors. See docs/templates.md.",
	}
	cmd.AddCommand(newTemplatesValidateCmd(), newTemplatesRenderCmd(), newTemplatesSchemaCmd(), newTemplatesPushCmd(), newTemplatesInitCmd())
	return cmd
}

func newTemplatesSchemaCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "schema",
		Short: "Print the JSON Schema for feanor.yaml",
		Long: `Print the JSON Schema for feanor.yaml, for editor completion and inline
errors. Save it in your templates directory and point your editor at it, e.g.
with a first line in each feanor.yaml of
"# yaml-language-server: $schema=../feanor.schema.json" (relative to feanor.yaml).

The schema is a guide: "feanor templates validate" checks more.`,
		Example: `  feanor templates schema > feanor.schema.json`,
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			b, err := templates.ManifestSchema()
			if err != nil {
				return err
			}
			_, err = cmd.OutOrStdout().Write(b)
			return err
		},
	}
}

func newTemplatesValidateCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "validate [DIR...]",
		Short: "Check templates the way the server loads them",
		Long: `Each DIR is a template (it has a feanor.yaml) or a directory of templates;
the default is ./templates.

Each template is loaded as the server loads it, then rendered with sample
inputs: a required input's default or example (it needs one of them);
optional inputs are left out, as they usually are.
That catches syntax errors, unknown functions, misspelt input names and
anything preview_project would reject. Use "feanor templates render" to try
other inputs.

Duplicate name@version pairs are checked across all the DIRs given, so
validate one server's templates directory per run.

Exits non-zero if any template fails, so it can run in CI.`,
		Example: `  feanor templates validate
  feanor templates validate ./my-templates/python-service`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				args = []string{"./templates"}
			}
			var dirs []string
			listed := map[string]bool{}
			add := func(d string) {
				if d = filepath.Clean(d); !listed[d] {
					listed[d] = true
					dirs = append(dirs, d)
				}
			}
			for _, a := range args {
				if templates.HasManifest(a) {
					add(a)
					continue
				}
				before := len(listed)
				if fi, err := os.Stat(a); err == nil && !fi.IsDir() {
					return fmt.Errorf("%s is a file: pass the template's directory", a)
				}
				entries, err := os.ReadDir(a)
				if err != nil {
					return err
				}
				for _, e := range entries {
					if d := filepath.Join(a, e.Name()); e.IsDir() && templates.HasManifest(d) {
						add(d)
					}
				}
				if len(listed) == before {
					return fmt.Errorf("no templates in %s: a template is a directory with a %s", a, templates.ManifestFile)
				}
			}

			out := cmd.OutOrStdout()
			seen := map[string]string{} // name@version -> dir; the server can't tell duplicates apart
			failed := 0
			for _, dir := range dirs {
				t, err := templates.LoadDir(dir)
				if err == nil {
					// The server loads templates without Check, so a duplicate is
					// ambiguous there whatever Check says. Compared the way the
					// server resolves versions (build metadata ignored).
					key := t.Manifest.Name + "@" + semver.Canonical("v"+strings.TrimPrefix(t.Manifest.Version, "v"))
					if other, dup := seen[key]; dup {
						err = fmt.Errorf("%s is also defined in %s; bump one version", t.Ref(), other)
					}
					seen[key] = dir
				}
				if err == nil {
					err = templates.Check(t, templates.Funcs())
				}
				if err != nil {
					failed++
					_, _ = fmt.Fprintf(out, "FAIL %s\n", dir)
					for line := range strings.SplitSeq(err.Error(), "\n") {
						_, _ = fmt.Fprintf(out, "     %s\n", line)
					}
					continue
				}
				_, _ = fmt.Fprintf(out, "ok   %s  %s  %s\n", dir, t.Ref(), t.Digest)
				for _, w := range templates.Warnings(t, templates.Funcs()) {
					_, _ = fmt.Fprintf(out, "     warning: %s\n", w)
				}
			}
			if failed > 0 {
				return fmt.Errorf("%d of %d templates failed validation", failed, len(dirs))
			}
			return nil
		},
	}
}

func newTemplatesRenderCmd() *cobra.Command {
	var sets, samples, keeps, excludes, literals []string
	var outDir, compare string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "render DIR",
		Short: "Render a template with inputs, as preview_project does",
		Long: `Render the template in DIR with the given inputs and list the repo settings
and files. With --out, also write the project to <out>/<repo name>, the way
"feanor serve --provider local" does. Nothing is registered in a catalog.

With --compare SRC, check the template against the project it was made from,
instead of listing files. The --set values are the ones in SRC.
  round trip   rendering with them must reproduce SRC: the same files,
               contents and executable bits (.feanor/answers.json aside).
               In a git repository SRC means its tracked files; otherwise,
               or when none are tracked, every file except .git, node_modules, dist, .venv,
               __pycache__ and .DS_Store. Either way, less any --exclude
               GLOB, and those init recorded beside DIR.
  leak check   rendering with other values (--sample, or a made-up value
               per string and int input) must leave none of them behind,
               in any spelling: as given, snake_case, CamelCase, camelCase
               or UPPER_SNAKE. Digits inside a hex run (a SHA or digest)
               don't count; --keep VALUE:PATH acknowledges one left on
               purpose. Bool and enum inputs keep their values.
It exits non-zero when either check fails.`,
		Example: `  feanor templates render templates/go-service --set name=demo --set owner=platform
  feanor templates render templates/go-service --set name=demo --set owner=platform --set with_docker=false --out ./out
  feanor templates render ./billing-service --set name=billing-api --set owner=payments --compare ~/src/billing-api`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if compare == "" && (len(samples) > 0 || len(keeps) > 0 || len(excludes) > 0 || len(literals) > 0 || asJSON) {
				return errors.New("--sample, --keep, --exclude, --literal and --json need --compare")
			}
			if compare != "" && outDir != "" {
				return errors.New("--compare checks the template and writes nothing; drop --out")
			}
			inputs := map[string]any{}
			for _, s := range sets {
				k, v, ok := strings.Cut(s, "=")
				if !ok || k == "" {
					return fmt.Errorf("--set %q: want key=value", s)
				}
				inputs[k] = v // strings are converted to each input's type
			}
			t, err := templates.LoadDir(args[0])
			if err != nil {
				return err
			}
			if compare != "" {
				return runCompare(cmd, compareArgs{t: t, dir: args[0], inputs: inputs, src: compare, samples: samples, keeps: keeps, excludes: excludes, literals: literals, json: asJSON})
			}
			r, err := templates.Render(t, inputs, templates.Funcs())
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			visibility := "public"
			if r.Repo.Private {
				visibility = "private"
			}
			_, _ = fmt.Fprintf(out, "%s@%s  %s\n", r.Template, r.Version, r.Digest)
			_, _ = fmt.Fprintf(out, "repo:   %s (%s)\n", r.Repo.Name, visibility)
			if r.Repo.Description != "" {
				_, _ = fmt.Fprintf(out, "        %s\n", r.Repo.Description)
			}
			if len(r.Repo.Topics) > 0 {
				_, _ = fmt.Fprintf(out, "topics: %s\n", strings.Join(r.Repo.Topics, ", "))
			}
			if len(r.Repo.Teams) > 0 {
				_, _ = fmt.Fprintf(out, "teams:  %s\n", templates.TeamList(r.Repo.Teams))
			}
			_, _ = fmt.Fprintln(out, "files:")
			for _, f := range r.Files {
				mode := ""
				if f.Executable {
					mode = "  (executable)"
				}
				_, _ = fmt.Fprintf(out, "  %-40s %6d B%s\n", f.Path, len(f.Content), mode)
			}

			if outDir != "" {
				repo, err := gitprovider.Local{Root: outDir}.CreateRepository(cmd.Context(), r.Repo, r.Files, gitprovider.Options{})
				if err != nil && repo.URL != "" {
					return fmt.Errorf("%s was only partly written; delete it before retrying: %w", repo.URL, err)
				}
				if err != nil {
					return err
				}
				_, _ = fmt.Fprintf(out, "wrote %s\n", repo.URL)
				for _, w := range repo.Warnings {
					_, _ = fmt.Fprintf(out, "warning: %s\n", w)
				}
			}
			return nil
		},
	}
	// StringArray, not StringSlice: a value may contain commas.
	cmd.Flags().StringArrayVar(&sets, "set", nil, "input value as key=value (repeatable)")
	cmd.Flags().StringVar(&outDir, "out", "", "also write the project, as a git repository, to <out>/<repo name>")
	cmd.Flags().StringVar(&compare, "compare", "", "check the template against SRC, the project it was made from, whose values --set gives")
	cmd.Flags().StringArrayVar(&samples, "sample", nil, "with --compare, the value the leak check renders an input with, as key=value (repeatable)")
	cmd.Flags().StringArrayVar(&keeps, "keep", nil, "with --compare, a value left in a file on purpose, as VALUE:PATH (a glob on SRC paths; repeatable)")
	cmd.Flags().StringArrayVar(&excludes, "exclude", nil, "with --compare, a SRC path left out of the comparison, as a glob matching it or a directory above it (repeatable)")
	cmd.Flags().StringArrayVar(&literals, "literal", nil, "with --compare, text SRC keeps as it is, whose values the leak check doesn't count (repeatable)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "with --compare, print the report as JSON")
	return cmd
}

func newTemplatesPushCmd() *cobra.Command {
	var packagesFile, reason, as string
	var tagOnly, force, publish bool
	cmd := &cobra.Command{
		Use:   "push DIR REF",
		Short: "Validate a template and publish it as an OCI template package",
		Long: `Validate the template in DIR as "feanor templates validate" does, then push it
to REF (registry/path/name[:tag]) as an OCI template package. The tag defaults
to the template's version, and the last path segment of REF must be the
template's name. Prints the pinned reference, ready for "feanor serve
--template-ref".

A released version is never replaced: when the tag is the template's version,
or the version of the build it names now, and it already names a different
build, push refuses. Bump version in feanor.yaml, or push a new version to its
own tag (or pass --force). Pushing the same template again is fine, and other
tags, such as dev, move as usual.

With --packages FILE, it also sets the template's entry in that packages file
(as "feanor serve --packages" reads), pinned to the digest it pushed
(--tag-only leaves the digest out: a server resolves the tag when it first
reads the entry, and again only after a restart, so replicas started at
different times can serve different builds): the
template's existing entry is replaced, or one is added, and a missing file is
created. Commit it to the repository your deployment reads it from.

With --publish, it also adds the pushed version to the package list in the
database (DATABASE_URL), pinned to the digest it pushed, as its template's
default: an add revision, as "feanor packages add" writes.

Registry credentials come from the Docker config ("docker login" or
"oras login"). Registries on localhost are reached over plain HTTP.

The package is not signed; sign it with cosign separately, before a server
with a trust policy is given it.`,
		Example: `  feanor templates push templates/go-service ghcr.io/acme/feanor-templates/go-service
  feanor templates push templates/go-service ghcr.io/acme/feanor-templates/go-service --packages deploy/packages.yaml
  feanor templates push templates/go-service ghcr.io/acme/feanor-templates/go-service --publish --reason "1.3: faster CI"
  feanor templates push templates/go-service localhost:5000/templates/go-service:0.1`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if tagOnly && packagesFile == "" {
				return errors.New("--tag-only needs --packages")
			}
			if !publish && (reason != "" || as != "") {
				return errors.New("--reason and --as need --publish")
			}
			// Opened before pushing, so a database that can't be reached
			// doesn't leave a pushed package unpublished.
			var list packagelist.Store
			var who string
			if publish {
				var err error
				if who, err = recordedAs(as, reason); err != nil {
					return err
				}
				dbURL := os.Getenv("DATABASE_URL")
				if dbURL == "" {
					return errors.New("--publish adds to the package list in Postgres: set DATABASE_URL")
				}
				pg, err := postgres.Open(cmd.Context(), dbURL)
				if err != nil {
					return err
				}
				defer pg.Close()
				list = pg.PackageList()
			}
			// Before pushing, so a file that can't be updated doesn't leave a
			// pushed package missing from it.
			var listed []byte
			if packagesFile != "" {
				var err error
				if listed, err = readPackagesFile(packagesFile); err != nil {
					return err
				}
			}
			t, err := templates.LoadDir(args[0])
			if err != nil {
				return err
			}
			if err := templates.Check(t, templates.Funcs()); err != nil {
				return fmt.Errorf("%s does not validate:\n%w", args[0], err)
			}
			if publish {
				// The list's bounds, before pushing: a push the list would
				// then refuse would be left unpublished.
				cur, err := list.Latest(cmd.Context())
				if err != nil && !errors.Is(err, packagelist.ErrNoRevision) {
					return err
				}
				if err := packagelist.CanAdd(cur.Entries, t.Manifest.Name, t.Manifest.Version); err != nil {
					return fmt.Errorf("--publish: %w", err)
				}
				if n := pinnedRefLen(args[1], t.Manifest.Version); n > packagelist.MaxRefBytes {
					return fmt.Errorf("--publish: %s pinned by digest is %d bytes; the package list's limit is %d", args[1], n, packagelist.MaxRefBytes)
				}
			}
			if packagesFile != "" {
				// A missing directory is made, as for a new deployment
				// repository; only once the template is known good, so a
				// failed check leaves no empty directory.
				if err := os.MkdirAll(filepath.Dir(packagesFile), 0o755); err != nil { //nolint:gosec // G301: a directory in a deployment repository, readable like the rest of it
					return fmt.Errorf("--packages %s: %w", packagesFile, err)
				}
			}
			open, err := oci.Remote()
			if err != nil {
				return err
			}
			pushed, err := oci.PushRef(cmd.Context(), t, args[1], open, oci.PushOptions{Force: force})
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(out, "pushed %s  %s\n%s\n", t.Ref(), t.Digest, pushed.Ref)
			// The file first: a publish that fails then still leaves the
			// package listed somewhere.
			if packagesFile != "" {
				ref := pushed.Ref
				if tagOnly {
					ref = pushed.Repository + ":" + pushed.Tag
				}
				b, err := oci.SetPackage(listed, ref)
				if err != nil {
					return fmt.Errorf("pushed, but updating %s failed: %w", packagesFile, err)
				}
				if err := os.WriteFile(packagesFile, b, 0o644); err != nil { //nolint:gosec // G306: a config file for a deployment repository, meant to be read
					return fmt.Errorf("pushed, but updating %s failed: %w", packagesFile, err)
				}
				_, _ = fmt.Fprintf(out, "wrote %s\n", packagesFile)
			}
			if publish {
				p := packageCLI{store: list, out: out, errOut: cmd.ErrOrStderr(), who: who, reason: reason}
				e := packagelist.Entry{Template: t.Manifest.Name, Version: t.Manifest.Version, Ref: pushed.Ref, Digest: pushed.Digest}
				if err := p.publish(cmd.Context(), e); err != nil {
					return fmt.Errorf("pushed, but publishing to the package list failed: %w", err)
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&packagesFile, "packages", "", "also set the template's entry in this packages file (created if missing), pinned to the pushed digest")
	cmd.Flags().BoolVar(&tagOnly, "tag-only", false, "with --packages, reference the tag alone, resolved when a server first reads the entry")
	cmd.Flags().BoolVar(&force, "force", false, "move the version tag even if it already names a different build")
	cmd.Flags().BoolVar(&publish, "publish", false, "also add the pushed version to the package list in the database (DATABASE_URL) as its template's default")
	cmd.Flags().StringVar(&reason, "reason", "", "with --publish: why, recorded with the revision")
	cmd.Flags().StringVar(&as, "as", "", "with --publish: who to record the change as (default $USER)")
	return cmd
}

// sha256HexLen is the length of a sha256 digest's hex encoding.
const sha256HexLen = 64

// pinnedRefLen is how long the ref push records for raw is
// (raw[:tag]@sha256:…, oci.Pushed.Ref), the tag defaulting to version.
func pinnedRefLen(raw, version string) int {
	n := len(raw) + len("@"+templates.DigestPrefix) + sha256HexLen
	if !strings.Contains(path.Base(raw), ":") {
		n += len(":" + version)
	}
	return n
}

// readPackagesFile reads the packages file push is to update: empty if it
// doesn't exist yet, refused if it is a directory or doesn't parse, since
// push would otherwise fail only after pushing.
func readPackagesFile(path string) ([]byte, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: the path is the caller's own --packages flag
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case err != nil:
		if info, statErr := os.Stat(path); statErr == nil && info.IsDir() {
			return nil, fmt.Errorf("--packages %s is a directory; name the file to update, e.g. %s", path, filepath.Join(path, "packages.yaml"))
		}
		return nil, fmt.Errorf("--packages %s: %w", path, err)
	}
	if len(bytes.TrimSpace(b)) > 0 {
		if _, err := oci.ParsePackages(b); err != nil {
			return nil, fmt.Errorf("--packages %s: %w", path, err)
		}
	}
	return b, nil
}
