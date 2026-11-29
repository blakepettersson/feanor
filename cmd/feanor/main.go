// Command feanor runs the Feanor MCP server.
//
//	feanor serve                                     # stdio, for a local MCP client (Claude Code, Cursor, ...)
//	feanor serve --transport http --addr :8080 --allowed-host feanor --trust-policy trust.yaml --provider github  # in-cluster (DATABASE_URL set: the package list in the database), Streamable HTTP at /mcp, answering to the Service name
//	feanor serve --transport http                    # on this machine only (127.0.0.1:8080); a template directory and local providers need loopback
//	feanor serve --provider local --local-root ~/code --provider work=github,org=acme  # callers choose where
//	feanor serve --transport http --addr :8080 --trust-policy trust.yaml --provider client --public-url https://feanor.corp.example  # projects go to callers' machines
//	feanor serve --template-ref ghcr.io/acme/templates/go-service:1.0 --trust-policy trust.yaml  # templates from OCI, verified
//	feanor serve --template-ref ghcr.io/acme/templates/go-service:1.0 --allow-unsigned           # ... or unverified
//	feanor serve --packages packages.yaml --trust-policy trust.yaml   # templates listed in a packages file, followed as it changes
//	feanor serve --packages packages.yaml --trust-policy trust.yaml --cache-dir /cache  # cached on disk there (default: the user cache directory; --no-cache for none)
//	feanor templates push templates/go-service ghcr.io/acme/templates/go-service --packages packages.yaml  # publish one, and list it
//	feanor templates push templates/go-service ghcr.io/acme/templates/go-service --publish  # ... or add it to the database's package list
//	feanor packages import packages.yaml --if-empty   # seed the package list in DATABASE_URL from a packages file
//	feanor packages history                           # who changed the package list, when and why; rollback N undoes
//	feanor serve --discover github,org=acme --discover-interval 30m  # also list the repositories acme already has
//	feanor discover github,org=acme,org=acme-labs   # one scan into DATABASE_URL's catalog, then exit
//	feanor version
//
// Environment:
//
//	DATABASE_URL   Postgres connection string: the catalog and, with no --templates, --packages
//	               or --template-ref, the template package list (needs --trust-policy or
//	               --allow-unsigned). Unset: in-memory catalog (lost on restart), templates from ./templates.
//	               Verified TLS (sslmode=verify-full) unless it or PGSSLMODE sets sslmode,
//	               or a pg service is named (PGSERVICE, service=), whose file should then
//	               set sslmode (unset there, PGSSLMODE applies, or else pgx's default
//	               prefer, which checks no certificate).
//	GITHUB_TOKEN   Token for --provider github.
//	FEANOR_DISCOVERY_TOKEN  Read-only token for --discover and feanor discover (a connector's token-env can name another).
//	DOCKER_CONFIG  Directory of the Docker config holding registry credentials for the package list
//	               (database or --packages), --template-ref, templates push and feanor packages writes (default ~/.docker).
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

var version = "dev" // set with -ldflags "-X main.version=..."

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := newRootCmd().ExecuteContext(ctx)
	// Stopping by signal cancels ctx, and the stdio server returns that as an error.
	if errors.Is(err, context.Canceled) && ctx.Err() != nil {
		err = nil
	}
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "feanor:", err)
		os.Exit(1)
	}
}

func newRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:     "feanor",
		Short:   "Feanor: an AI-native internal developer portal, served over MCP",
		Version: version,
		// main prints errors once. Usage would go to stdout, which is the MCP
		// stream under stdio, and the errors say what to fix anyway.
		SilenceErrors: true,
		SilenceUsage:  true,
		// ArbitraryArgs routes "feanor -transport stdio" (single-dash server
		// flags without `serve`, as in older MCP client configs) to the flag
		// error below, which points at `feanor serve`; cobra's default would
		// report `unknown command "stdio"`.
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				err := fmt.Errorf("unknown command %q; see feanor --help", args[0])
				if s := cmd.SuggestionsFor(args[0]); len(s) > 0 {
					err = fmt.Errorf("unknown command %q (did you mean %q?)", args[0], s[0])
				}
				return err
			}
			// An MCP client that runs a bare `feanor` must get an error on
			// stderr: help would go to stdout, the protocol stream.
			return errors.New("no command given: run `feanor serve` to start the MCP server, or see feanor --help")
		},
	}
	root.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		// pflag reads "-transport" as the shorthands -t -r -a ...; point at
		// the long flag that was probably meant.
		var nf *pflag.NotExistError
		if !errors.As(err, &nf) {
			return err
		}
		group := nf.GetSpecifiedShortnames() // "transport" for -transport; "" for --x
		switch {
		case !cmd.HasParent():
			name := group
			if name == "" {
				name = nf.GetSpecifiedName()
			}
			if newServeCmd().Flags().Lookup(name) != nil {
				return fmt.Errorf("%w (server flags belong to the serve command: feanor serve --%s ...)", err, name)
			}
		case len(group) > 1 && cmd.Flags().Lookup(group) != nil:
			return fmt.Errorf("%w (did you mean --%s?)", err, group)
		}
		return err
	})
	root.AddCommand(newServeCmd(), newDiscoverCmd(), newPackagesCmd(), newTemplatesCmd(), newVersionCmd())
	return root
}

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the version",
		Args:  cobra.NoArgs,
		Run: func(cmd *cobra.Command, _ []string) {
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), version)
		},
	}
}
