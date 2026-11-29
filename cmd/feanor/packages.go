package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/blakepettersson/feanor/internal/catalog/postgres"
	"github.com/blakepettersson/feanor/internal/templates/oci"
	"github.com/blakepettersson/feanor/internal/templates/packagelist"
)

// writeAttempts bounds how often a write is remade from a newer revision
// when another write lands first.
const writeAttempts = 3

// writesAnnotation marks the packages commands that write a revision, and so
// need someone to record it as.
const writesAnnotation = "feanor/writes"

// recordedAs is who a write is recorded as: --as, else $USER, which a
// container (a seeding Job) often doesn't set. It and the reason are checked
// before any work, so a write isn't refused only after reading every
// reference, or after pushing.
func recordedAs(as, reason string) (string, error) {
	if len(reason) > packagelist.MaxReason {
		return "", fmt.Errorf("--reason is %d bytes; the limit is %d", len(reason), packagelist.MaxReason)
	}
	if as != "" && strings.TrimSpace(as) == "" {
		return "", errors.New("--as is blank; say who to record the change as")
	}
	who := strings.TrimSpace(cmp.Or(as, os.Getenv("USER")))
	if who == "" {
		return "", errors.New("say who to record the change as with --as (USER is unset)")
	}
	if len(who) > packagelist.MaxCreatedBy {
		return "", fmt.Errorf("--as is %d bytes; the limit is %d", len(who), packagelist.MaxCreatedBy)
	}
	return who, nil
}

func newPackagesCmd() *cobra.Command {
	var reason, as string
	cmd := &cobra.Command{
		Use:   "packages",
		Short: "Read and write the template package list in the database",
		Long: `Read and write the template package list that "feanor serve" serves when
DATABASE_URL is set and no source flag is given. The list is kept as numbered,
append-only revisions: every write records the whole list, who made it and
why, and can be undone with rollback. A write reads each reference from its
registry to record the version and digest it names, so it needs registry read
access (credentials from the Docker config, as for "templates push").

Only remove revokes: previews already made of a version that import or
rollback drops stay creatable for up to an hour.`,
	}
	cmd.PersistentFlags().StringVar(&reason, "reason", "", "why: recorded with the revision a write makes")
	cmd.PersistentFlags().StringVar(&as, "as", "", "who to record a write as (default $USER)")
	run := func(f func(ctx context.Context, p packageCLI) error) func(*cobra.Command, []string) error {
		return func(cmd *cobra.Command, _ []string) error {
			// Only writes record an author; reads refuse the flags rather
			// than ignore them (history --as bob doesn't filter).
			writes := cmd.Annotations[writesAnnotation] != ""
			if !writes && (cmd.Flags().Changed("as") || cmd.Flags().Changed("reason")) {
				return errors.New("--as and --reason apply only to commands that write a revision")
			}
			dbURL := os.Getenv("DATABASE_URL")
			if dbURL == "" {
				return errors.New("feanor packages reads and writes the package list in Postgres: set DATABASE_URL")
			}
			who, err := recordedAs(as, reason)
			if err != nil && writes {
				return err
			}
			pg, err := postgres.Open(cmd.Context(), dbURL)
			if err != nil {
				return err
			}
			defer pg.Close()
			// Once, however many references an import reads.
			remote := sync.OnceValues(oci.Remote)
			p := packageCLI{
				store: pg.PackageList(), out: cmd.OutOrStdout(), errOut: cmd.ErrOrStderr(),
				who: who, reason: reason,
				// Credentials are read only by commands that read a
				// registry, so a broken Docker config doesn't stop history.
				inspect: func(ctx context.Context, ref string) (oci.Inspected, error) {
					open, err := remote()
					if err != nil {
						return oci.Inspected{}, err
					}
					return oci.Inspect(ctx, ref, open)
				},
			}
			return f(cmd.Context(), p)
		}
	}

	var ifEmpty bool
	importCmd := &cobra.Command{
		Annotations: map[string]string{writesAnnotation: "true"},
		Use:         "import FILE",
		Short:       "Replace the list with a packages file's",
		Long: `Replace the list with the packages a packages file lists (as "feanor serve
--packages" reads one): each becomes its template's only version, and its
default. The file is refused whole on any problem. An identical list writes
nothing, so running it twice is harmless. With --if-empty it writes only when
the database has no list yet, and the file lists something, so a Job can seed
a new database.`,
		Args: cobra.ExactArgs(1),
	}
	importCmd.RunE = func(cmd *cobra.Command, args []string) error {
		return run(func(ctx context.Context, p packageCLI) error { return p.importFile(ctx, args[0], ifEmpty) })(cmd, args)
	}
	importCmd.Flags().BoolVar(&ifEmpty, "if-empty", false, "write only when the database has no list yet and the file lists something")

	addCmd := &cobra.Command{
		Annotations: map[string]string{writesAnnotation: "true"},
		Use:         "add REF",
		Short:       "Add a version of a template and make it the default",
		Args:        cobra.ExactArgs(1),
	}
	addCmd.RunE = func(cmd *cobra.Command, args []string) error {
		return run(func(ctx context.Context, p packageCLI) error { return p.add(ctx, args[0]) })(cmd, args)
	}

	removeCmd := &cobra.Command{
		Annotations: map[string]string{writesAnnotation: "true"},
		Use:         "remove NAME[@VERSION]",
		Short:       "Revoke one version, or the whole template",
		Long: `Remove one version of a template, or the whole template. Previews already
made of it are refused at once, on every replica: removal is the kill switch
for a bad release. A template's default can't be removed while other versions
stay listed; point the default elsewhere first.`,
		Args: cobra.ExactArgs(1),
	}
	removeCmd.RunE = func(cmd *cobra.Command, args []string) error {
		return run(func(ctx context.Context, p packageCLI) error { return p.remove(ctx, args[0]) })(cmd, args)
	}

	defaultCmd := &cobra.Command{
		Annotations: map[string]string{writesAnnotation: "true"},
		Use:         "default NAME VERSION",
		Short:       "Point a template's default at another listed version",
		Args:        cobra.ExactArgs(2),
	}
	defaultCmd.RunE = func(cmd *cobra.Command, args []string) error {
		return run(func(ctx context.Context, p packageCLI) error { return p.setDefault(ctx, args[0], args[1]) })(cmd, args)
	}

	var listRevision int64
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "Print the current list, or a past one",
		Args:  cobra.NoArgs,
	}
	listCmd.RunE = func(cmd *cobra.Command, args []string) error {
		return run(func(ctx context.Context, p packageCLI) error { return p.list(ctx, listRevision) })(cmd, args)
	}
	listCmd.Flags().Int64Var(&listRevision, "revision", 0, "a past revision (default: the latest)")

	var limit int
	historyCmd := &cobra.Command{
		Use:   "history",
		Short: "Print revisions, newest first, with what each changed",
		Args:  cobra.NoArgs,
	}
	historyCmd.RunE = func(cmd *cobra.Command, args []string) error {
		// The store would read --limit 0 or 500 as its maximum; say so instead.
		if limit < 1 || limit > packagelist.MaxHistory {
			return fmt.Errorf("--limit %d: want 1 to %d", limit, packagelist.MaxHistory)
		}
		return run(func(ctx context.Context, p packageCLI) error { return p.history(ctx, limit) })(cmd, args)
	}
	historyCmd.Flags().IntVar(&limit, "limit", 20, fmt.Sprintf("how many revisions (at most %d)", packagelist.MaxHistory))

	rollbackCmd := &cobra.Command{
		Annotations: map[string]string{writesAnnotation: "true"},
		Use:         "rollback N",
		Short:       "Write a revision that restores revision N's list",
		Long: `Write a revision restoring the list revision N held. History stays whole, and
a rollback can itself be rolled back. A version it drops stays creatable
through previews already made of it (use remove to stop one at once); a
version it restores that a remove took out makes the previews that remove
revoked creatable again.`,
		Args: cobra.ExactArgs(1),
	}
	rollbackCmd.RunE = func(cmd *cobra.Command, args []string) error {
		n, err := strconv.ParseInt(args[0], 10, 64)
		if err != nil || n < 1 {
			return fmt.Errorf("revision %q: want a revision number (feanor packages history lists them)", args[0])
		}
		return run(func(ctx context.Context, p packageCLI) error { return p.rollback(ctx, n) })(cmd, args)
	}

	var exportRevision int64
	exportCmd := &cobra.Command{
		Use:   "export",
		Short: "Print a list as a packages file: each template's default",
		Long: `Print the list (or a past one) as a packages file, listing each template's
default version, to return to "feanor serve --packages" or review in Git. The
history stays in the database.`,
		Args: cobra.NoArgs,
	}
	exportCmd.RunE = func(cmd *cobra.Command, args []string) error {
		return run(func(ctx context.Context, p packageCLI) error { return p.export(ctx, exportRevision) })(cmd, args)
	}
	exportCmd.Flags().Int64Var(&exportRevision, "revision", 0, "a past revision (default: the latest)")

	cmd.AddCommand(importCmd, addCmd, removeCmd, defaultCmd, listCmd, historyCmd, rollbackCmd, exportCmd)
	return cmd
}

// packageCLI is what the packages commands run against: the store, a way
// to read what a reference names, and where to print.
type packageCLI struct {
	store       packagelist.Store
	inspect     func(ctx context.Context, ref string) (oci.Inspected, error)
	out, errOut io.Writer
	who, reason string
}

// change is what a write records: a list made from the latest revision.
type change struct {
	kind         packagelist.Kind
	rolledBackTo int64
	entries      []packagelist.Entry
	warnings     []string
	// skip, when set, says why nothing is written.
	skip string
}

// write records the change made from the latest revision, remaking it from
// the new latest when another write lands first. A change identical to the
// latest list writes nothing.
func (p packageCLI) write(ctx context.Context, next func(cur packagelist.Revision) (change, error)) error {
	for range writeAttempts {
		cur, err := p.store.Latest(ctx)
		if err != nil && !errors.Is(err, packagelist.ErrNoRevision) {
			return err
		}
		ch, err := next(cur)
		if err != nil {
			return err
		}
		if ch.skip == "" && cur.Number > 0 && packagelist.Equal(cur.Entries, ch.entries) {
			ch.skip = fmt.Sprintf("unchanged: revision %d already lists this", cur.Number)
		}
		if ch.skip != "" {
			_, _ = fmt.Fprintln(p.out, ch.skip)
			return nil
		}
		r, err := p.store.Write(ctx, packagelist.Write{
			BasedOn: cur.Number, Kind: ch.kind, CreatedBy: p.who, Reason: p.reason,
			RolledBackTo: ch.rolledBackTo, Entries: ch.entries,
		})
		if errors.Is(err, packagelist.ErrStale) {
			continue
		}
		if err != nil {
			return err
		}
		for _, w := range ch.warnings {
			_, _ = fmt.Fprintln(p.errOut, "warning:", w)
		}
		_, _ = fmt.Fprintf(p.out, "revision %d (%s)\n", r.Number, r.Kind)
		printDiff(p.out, packagelist.Diff(cur.Entries, r.Entries))
		return nil
	}
	return fmt.Errorf("%w (%d attempts)", packagelist.ErrStale, writeAttempts)
}

// entry is the list entry for what ref names now.
func (p packageCLI) entry(ctx context.Context, ref string) (packagelist.Entry, error) {
	in, err := p.inspect(ctx, ref)
	if err != nil {
		return packagelist.Entry{}, err
	}
	return packagelist.Entry{Template: in.Template, Version: in.Version, Ref: ref, Digest: in.Digest.String()}, nil
}

func (p packageCLI) importFile(ctx context.Context, path string, ifEmpty bool) error {
	refs, _, err := oci.ReadPackages(path)
	if err != nil {
		return err
	}
	// A seeding Job runs on every deploy: once a list exists it writes
	// nothing, so it shouldn't need the registry. The check in the write
	// still stands, for a list written meanwhile.
	if ifEmpty {
		n, err := p.store.LatestNumber(ctx)
		if err != nil {
			return err
		}
		if n > 0 {
			_, _ = fmt.Fprintf(p.out, "the database already has a package list (revision %d); nothing imported\n", n)
			return nil
		}
		// An empty first revision serves no more than none, but would make
		// every later seed a no-op: a ConfigMap applied before it was filled
		// in would stop the real list from ever being imported.
		if len(refs) == 0 {
			_, _ = fmt.Fprintf(p.out, "%s lists no packages; nothing imported\n", path)
			return nil
		}
	}
	// Read before the write's attempts, which only recompute the list.
	file := make([]packagelist.Entry, 0, len(refs))
	for _, ref := range refs {
		e, err := p.entry(ctx, ref)
		if err != nil {
			return err
		}
		file = append(file, e)
	}
	return p.write(ctx, func(cur packagelist.Revision) (change, error) {
		if ifEmpty && cur.Number > 0 {
			return change{skip: fmt.Sprintf("the database already has a package list (revision %d); nothing imported", cur.Number)}, nil
		}
		next := packagelist.Import(file)
		return change{kind: packagelist.KindImport, entries: next, warnings: packagelist.Dropped(cur.Entries, next)}, nil
	})
}

func (p packageCLI) add(ctx context.Context, ref string) error {
	e, err := p.entry(ctx, ref)
	if err != nil {
		return err
	}
	return p.publish(ctx, e)
}

// publish adds e, whose version and digest are already known, as its
// template's default.
func (p packageCLI) publish(ctx context.Context, e packagelist.Entry) error {
	return p.write(ctx, func(cur packagelist.Revision) (change, error) {
		ed := packagelist.Add(cur.Entries, e)
		return change{kind: packagelist.KindAdd, entries: ed.Entries, warnings: append(ed.Warnings, packagelist.Dropped(cur.Entries, ed.Entries)...)}, nil
	})
}

func (p packageCLI) remove(ctx context.Context, arg string) error {
	template, version, hasVersion := strings.Cut(arg, "@")
	// "web@" (an empty shell variable, say) must not remove every version.
	if template == "" || (hasVersion && version == "") {
		return fmt.Errorf("%q: want NAME to remove a whole template or NAME@VERSION to remove one version", arg)
	}
	return p.write(ctx, func(cur packagelist.Revision) (change, error) {
		next, err := packagelist.Remove(cur.Entries, template, version)
		if err != nil {
			return change{}, err
		}
		return change{kind: packagelist.KindRemove, entries: next}, nil
	})
}

func (p packageCLI) setDefault(ctx context.Context, template, version string) error {
	return p.write(ctx, func(cur packagelist.Revision) (change, error) {
		ed, err := packagelist.SetDefault(cur.Entries, template, version)
		if err != nil {
			return change{}, err
		}
		return change{kind: packagelist.KindDefault, entries: ed.Entries, warnings: ed.Warnings}, nil
	})
}

func (p packageCLI) rollback(ctx context.Context, n int64) error {
	restored, err := p.store.Revision(ctx, n)
	if err != nil {
		return fmt.Errorf("revision %d: %w (feanor packages history lists them)", n, err)
	}
	return p.write(ctx, func(cur packagelist.Revision) (change, error) {
		next := packagelist.Rollback(restored)
		warnings := packagelist.Dropped(cur.Entries, next)
		var since []packagelist.Revision
		for _, c := range packagelist.Diff(cur.Entries, next) {
			// A listed version put back on another build can revive that
			// build's revoked previews as much as a version listed again.
			moved := c.Op == "changed" && c.FromDigest != c.ToDigest
			if c.Op != "added" && !moved {
				continue
			}
			// Only a remove revoked previews; a version an import or a
			// rollback dropped is merely listed again.
			if since == nil {
				var err error
				if since, err = p.store.Since(ctx, n); err != nil {
					return change{}, err
				}
			}
			switch revoked := packagelist.Revoked(since, c.Template, c.Version, c.ToDigest); {
			case moved && len(since) > packagelist.MaxSince:
				warnings = append(warnings, fmt.Sprintf("restores %s@%s's build %s; if a remove took it out, previews that remove revoked are creatable again", c.Template, c.Version, c.ToDigest))
			case moved && revoked:
				warnings = append(warnings, fmt.Sprintf("restores %s@%s's build %s, which a remove took out since revision %d; previews that remove revoked are creatable again", c.Template, c.Version, c.ToDigest, n))
			case moved:
				// Another build of a listed version: nothing to warn of.
			case len(since) > packagelist.MaxSince:
				// History cut short: a later remove may be unread, so say so
				// rather than promise nothing is revived.
				warnings = append(warnings, fmt.Sprintf("restores %s@%s, which revision %d doesn't list; if a remove took it out, previews that remove revoked are creatable again", c.Template, c.Version, cur.Number))
			case revoked:
				warnings = append(warnings, fmt.Sprintf("restores %s@%s, which a remove took out since revision %d; previews that remove revoked are creatable again", c.Template, c.Version, n))
			default:
				warnings = append(warnings, fmt.Sprintf("restores %s@%s, which revision %d doesn't list", c.Template, c.Version, cur.Number))
			}
		}
		return change{kind: packagelist.KindRollback, rolledBackTo: n, entries: next, warnings: warnings}, nil
	})
}

// revision is revision n, or the latest when n is 0.
func (p packageCLI) revision(ctx context.Context, n int64) (packagelist.Revision, error) {
	if n == 0 {
		r, err := p.store.Latest(ctx)
		if errors.Is(err, packagelist.ErrNoRevision) {
			return r, errors.New("the database has no package list yet; feanor packages import seeds one")
		}
		return r, err
	}
	r, err := p.store.Revision(ctx, n)
	if err != nil {
		return r, fmt.Errorf("revision %d: %w", n, err)
	}
	return r, nil
}

func (p packageCLI) list(ctx context.Context, n int64) error {
	r, err := p.revision(ctx, n)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(p.out, "revision %d\n", r.Number)
	tw := tabwriter.NewWriter(p.out, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "TEMPLATE\tVERSION\tDEFAULT\tREF\tDIGEST")
	for _, e := range r.Entries {
		def := ""
		if e.Default {
			def = "*"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", e.Template, e.Version, def, e.Ref, e.Digest)
	}
	return tw.Flush()
}

func (p packageCLI) history(ctx context.Context, limit int) error {
	revs, err := p.store.History(ctx, limit)
	if err != nil {
		return err
	}
	if len(revs) == 0 {
		_, _ = fmt.Fprintln(p.out, "the database has no package list yet")
		return nil
	}
	// The revision before the oldest shown, to say what the oldest changed.
	var before []packagelist.Entry
	if oldest := revs[len(revs)-1]; oldest.BasedOn > 0 {
		b, err := p.store.Revision(ctx, oldest.BasedOn)
		if err != nil {
			return err
		}
		before = b.Entries
	}
	for i, r := range revs {
		prev := before
		if i+1 < len(revs) {
			prev = revs[i+1].Entries
		}
		kind := string(r.Kind)
		if r.Kind == packagelist.KindRollback {
			kind = fmt.Sprintf("rollback to %d", r.RolledBackTo)
		}
		_, _ = fmt.Fprintf(p.out, "%d  %s  %s  %s", r.Number, r.CreatedAt.UTC().Format(time.RFC3339), r.CreatedBy, kind)
		if r.Reason != "" {
			_, _ = fmt.Fprintf(p.out, "  %q", r.Reason)
		}
		_, _ = fmt.Fprintln(p.out)
		printDiff(p.out, packagelist.Diff(prev, r.Entries))
	}
	return nil
}

func (p packageCLI) export(ctx context.Context, n int64) error {
	r, err := p.revision(ctx, n)
	if err != nil {
		return err
	}
	var refs []string
	for _, e := range r.Entries {
		if e.Default {
			refs = append(refs, e.Ref)
		}
	}
	b, err := oci.FormatPackages(refs)
	if err != nil {
		return err
	}
	_, err = p.out.Write(b)
	return err
}

// printDiff prints what a revision changed, one line per version.
func printDiff(out io.Writer, changes []packagelist.Change) {
	for _, c := range changes {
		switch c.Op {
		case "added":
			def := ""
			if c.Default {
				def = "  (the default)"
			}
			_, _ = fmt.Fprintf(out, "  + %s@%s  %s%s\n", c.Template, c.Version, c.To, def)
		case "removed":
			_, _ = fmt.Fprintf(out, "  - %s@%s  %s\n", c.Template, c.Version, c.From)
		case "changed":
			from, to := c.From, c.To
			if from == to {
				// The same tag on another build: say which builds.
				from, to = c.From+" ("+c.FromDigest+")", c.To+" ("+c.ToDigest+")"
			}
			_, _ = fmt.Fprintf(out, "  ~ %s@%s  %s -> %s\n", c.Template, c.Version, from, to)
		case "default":
			_, _ = fmt.Fprintf(out, "  * %s@%s is the default\n", c.Template, c.Version)
		}
	}
}
