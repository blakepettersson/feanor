package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/blakepettersson/feanor/internal/catalog/postgres"
	"github.com/blakepettersson/feanor/internal/discovery"
)

// discoverSpec is one connector: [name=]github,org=acme[,org=...][,key=value...].
type discoverSpec struct {
	name, kind    string
	orgs          []string
	api, tokenEnv string
	filter        discovery.Filter
}

// defaultDiscoveryTokenEnv holds discovery's read-only token: never the
// token that creates repositories.
const defaultDiscoveryTokenEnv = "FEANOR_DISCOVERY_TOKEN"

// parseDiscoverSpec reads "github,org=acme,org=acme-labs" or
// "ghe=github,org=platform,api=https://ghe.example/api/v3,token-env=GHE_TOKEN,forks=true,private=false".
// Like --provider, it names the variable holding the token, never the token.
func parseDiscoverSpec(s string) (discoverSpec, error) {
	head, rest, _ := strings.Cut(s, ",")
	d := discoverSpec{api: "https://api.github.com", tokenEnv: defaultDiscoveryTokenEnv}
	if name, kind, ok := strings.Cut(head, "="); ok {
		d.name, d.kind = name, kind
	} else {
		d.name, d.kind = head, head
	}
	if !providerNameRe.MatchString(d.name) {
		return d, fmt.Errorf("--discover %q: the name %q must be lowercase letters, digits and dashes", s, d.name)
	}
	if d.kind != "github" {
		return d, fmt.Errorf("--discover %q: unknown kind %q, want github", s, d.kind)
	}
	for kv := range strings.SplitSeq(rest, ",") {
		if kv == "" {
			continue
		}
		k, v, ok := strings.Cut(kv, "=")
		if !ok || v == "" {
			return d, fmt.Errorf("--discover %q: %q isn't key=value; a github connector takes org (repeatable), api, token-env, forks and private", s, kv)
		}
		var err error
		switch k {
		case "org":
			if slices.Contains(d.orgs, v) {
				return d, fmt.Errorf("--discover %q: org %s is listed twice", s, v)
			}
			d.orgs = append(d.orgs, v)
		case "api":
			d.api = v
		case "token-env":
			d.tokenEnv = v
		case "forks":
			d.filter.Forks, err = strconv.ParseBool(v)
		case "private":
			var private bool
			private, err = strconv.ParseBool(v)
			d.filter.SkipPrivate = !private
		default:
			return d, fmt.Errorf("--discover %q: %q isn't a setting; a github connector takes org (repeatable), api, token-env, forks and private", s, k)
		}
		if err != nil {
			return d, fmt.Errorf("--discover %q: %s=%s: want true or false", s, k, v)
		}
	}
	if len(d.orgs) == 0 {
		return d, fmt.Errorf("--discover %q: name at least one org, e.g. %s,org=acme", s, head)
	}
	return d, nil
}

// discoverSpecs parses and checks every --discover value; getenv reads the
// variables holding connectors' tokens.
func discoverSpecs(values []string, getenv func(string) string) ([]discoverSpec, error) {
	var specs []discoverSpec
	var errs []error
	seen := map[string]bool{}
	for _, v := range values {
		d, err := parseDiscoverSpec(v)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if seen[d.name] {
			errs = append(errs, fmt.Errorf("--discover %q: the name %q is used twice; name one with name=github", v, d.name))
			continue
		}
		seen[d.name] = true
		if getenv(d.tokenEnv) == "" {
			errs = append(errs, fmt.Errorf("discovery %s needs %s set to a read-only token (Metadata and Contents read on the org's repositories)", d.name, d.tokenEnv))
		}
		// The token goes in every request, so never over plain HTTP to a remote host.
		if !secureAPI(d.api) {
			errs = append(errs, fmt.Errorf("discovery %s: api %q must be https (http only for localhost)", d.name, d.api))
		}
		specs = append(specs, d)
	}
	return specs, errors.Join(errs...)
}

func connectors(specs []discoverSpec, getenv func(string) string) []discovery.Connector {
	out := make([]discovery.Connector, 0, len(specs))
	for _, d := range specs {
		out = append(out, discovery.GitHub{ConnectorName: d.name, API: d.api, Token: getenv(d.tokenEnv), Orgs: d.orgs, Filter: d.filter})
	}
	return out
}

// minDiscoverInterval keeps scheduled scans from spending the token's
// GraphQL budget faster than repositories change.
const minDiscoverInterval = time.Minute

// parseDiscoverInterval reads --discover-interval: a duration, or "once"
// (0) for one scan at startup.
func parseDiscoverInterval(s string) (time.Duration, error) {
	if s == "once" {
		return 0, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < minDiscoverInterval {
		return 0, fmt.Errorf("--discover-interval %q: want a duration of at least %s (e.g. 30m), or once", s, minDiscoverInterval)
	}
	return d, nil
}

func newDiscoverCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "discover CONNECTOR...",
		Short: "Scan git hosts once and record their repositories in the catalog",
		Long: `Scan git hosts once, record their repositories in the Postgres catalog
(DATABASE_URL), and exit: a first import, or a scan run from a scheduler,
without a long-running server. Each CONNECTOR is what feanor serve
--discover takes, e.g.

  feanor discover github,org=acme,org=acme-labs

The token is read from FEANOR_DISCOVERY_TOKEN, or the variable a connector's
token-env names. It exits non-zero if a scan ended early, or if a server is
scanning the same catalog right now.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			specs, err := discoverSpecs(args, os.Getenv)
			if err != nil {
				return err
			}
			dbURL := os.Getenv("DATABASE_URL")
			if dbURL == "" {
				return errors.New("feanor discover records into Postgres: set DATABASE_URL (without a database, run feanor serve --discover, which scans into its in-memory catalog)")
			}
			return runDiscover(cmd.Context(), dbURL, specs, cmd.OutOrStdout())
		},
	}
}

func runDiscover(ctx context.Context, dbURL string, specs []discoverSpec, out io.Writer) error {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	pg, err := postgres.Open(ctx, dbURL)
	if err != nil {
		return err
	}
	defer pg.Close()
	ctx, cancel := context.WithTimeout(ctx, discovery.OnceLimit)
	defer cancel()
	cs := connectors(specs, os.Getenv)
	results, err := discovery.Scanner{Store: pg, Connectors: cs, Log: log}.ScanOnce(ctx)
	if err != nil {
		return err
	}
	namespaces := 0
	for _, c := range cs {
		namespaces += len(c.Namespaces())
	}
	return reportScans(out, results, namespaces)
}

// reportScans prints each scan's result and fails unless all namespaces
// were scanned to the end. A scan cut short by its time limit returns no
// result for the namespaces it never reached, so they count as unfinished.
func reportScans(out io.Writer, results []discovery.Result, namespaces int) error {
	incomplete := 0
	for _, r := range results {
		state := "complete"
		switch {
		case !r.Complete:
			state, incomplete = "incomplete: "+r.Err.Error(), incomplete+1
		case r.Err != nil:
			// Listed in full, but recording the scan (and marking gone) failed.
			state, incomplete = "not recorded: "+r.Err.Error(), incomplete+1
		}
		_, _ = fmt.Fprintf(out, "%s/%s: %d listed, %d read, %d skipped, %d linked, %d gone, cost %d, %s\n", r.Connector, r.Namespace, r.Listed, r.Read, r.Skipped, r.Linked, r.Gone, r.Cost, state)
	}
	unreached := max(namespaces-len(results), 0)
	if incomplete+unreached > 0 {
		return fmt.Errorf("%d of %d namespaces ended early, weren't reached or weren't recorded; run again to finish (nothing is marked gone on an incomplete scan)", incomplete+unreached, namespaces)
	}
	return nil
}
