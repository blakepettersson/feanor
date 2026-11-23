// Command forge runs the Forge MCP server.
//
//	forge serve                                     # stdio, for a local MCP client (Claude Code, Cursor, ...)
//	forge serve --transport http --addr :8080       # in-cluster, Streamable HTTP at /mcp
//	forge serve --template-ref ghcr.io/acme/templates/go-service:1.0 --trust-policy trust.yaml  # templates from OCI, verified
//	forge serve --template-ref ghcr.io/acme/templates/go-service:1.0 --allow-unsigned           # ... or unverified
//	forge templates push templates/go-service ghcr.io/acme/templates/go-service       # publish one
//	forge version
//
// Environment:
//
//	DATABASE_URL   Postgres connection string. Unset: in-memory catalog (lost on restart).
//	GITHUB_TOKEN   Token for --provider github.
//	DOCKER_CONFIG  Directory of the Docker config holding registry credentials for --template-ref
//	               and templates push (default ~/.docker).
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
		fmt.Fprintln(os.Stderr, "forge:", err)
		os.Exit(1)
	}
}

func newRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:     "forge",
		Short:   "Forge: an AI-native internal developer portal, served over MCP",
		Version: version,
		// main prints errors once. Usage would go to stdout, which is the MCP
		// stream under stdio, and the errors say what to fix anyway.
		SilenceErrors: true,
		SilenceUsage:  true,
		// ArbitraryArgs routes "forge -transport stdio" (single-dash server
		// flags without `serve`, as in older MCP client configs) to the flag
		// error below, which points at `forge serve`; cobra's default would
		// report `unknown command "stdio"`.
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				err := fmt.Errorf("unknown command %q; see forge --help", args[0])
				if s := cmd.SuggestionsFor(args[0]); len(s) > 0 {
					err = fmt.Errorf("unknown command %q (did you mean %q?)", args[0], s[0])
				}
				return err
			}
			// An MCP client that runs a bare `forge` must get an error on
			// stderr: help would go to stdout, the protocol stream.
			return errors.New("no command given: run `forge serve` to start the MCP server, or see forge --help")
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
				return fmt.Errorf("%w (server flags belong to the serve command: forge serve --%s ...)", err, name)
			}
		case len(group) > 1 && cmd.Flags().Lookup(group) != nil:
			return fmt.Errorf("%w (did you mean --%s?)", err, group)
		}
		return err
	})
	root.AddCommand(newServeCmd(), newTemplatesCmd(), newVersionCmd())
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
