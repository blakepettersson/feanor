// Command forge runs the Forge MCP server.
//
//	forge -transport stdio                 # for a local MCP client (Claude Code, Cursor, ...)
//	forge -transport http -addr :8080      # in-cluster, Streamable HTTP at /mcp
//
// Environment:
//
//	DATABASE_URL   Postgres connection string. Unset: in-memory catalog (lost on restart).
//	GITHUB_TOKEN   Token for -provider github.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Masterminds/sprig/v3"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/blakepettersson/forge/internal/catalog"
	"github.com/blakepettersson/forge/internal/catalog/postgres"
	"github.com/blakepettersson/forge/internal/gitprovider"
	"github.com/blakepettersson/forge/internal/mcpserver"
	"github.com/blakepettersson/forge/internal/principal"
	"github.com/blakepettersson/forge/internal/scaffold"
	"github.com/blakepettersson/forge/internal/templates"
)

var version = "dev" // set with -ldflags "-X main.version=..."

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "forge:", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		transport    = flag.String("transport", "stdio", "stdio or http")
		addr         = flag.String("addr", ":8080", "listen address for -transport http")
		templatesDir = flag.String("templates", "./templates", "directory of templates (one per subdirectory)")
		allowed      = flag.String("allow", "", "comma-separated template allow-list (empty allows all)")
		provider     = flag.String("provider", "local", "local or github")
		outDir       = flag.String("out", "./out", "output directory for -provider local")
		githubOrg    = flag.String("github-org", "", "GitHub org to create repos in (empty: the token's user)")
		githubAPI    = flag.String("github-api", "https://api.github.com", "GitHub API base URL (set for GitHub Enterprise)")
	)
	flag.Parse()

	// stdout belongs to the MCP protocol under stdio, so log to stderr.
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var store catalog.Store
	if url := os.Getenv("DATABASE_URL"); url != "" {
		pg, err := postgres.Open(ctx, url)
		if err != nil {
			return err
		}
		defer pg.Close()
		store = pg
		log.Info("catalog: postgres")
	} else {
		store = catalog.NewMemoryStore()
		log.Warn("catalog: in-memory (set DATABASE_URL to persist)")
	}

	var gp gitprovider.Provider
	switch *provider {
	case "local":
		gp = gitprovider.Local{Root: *outDir}
		log.Info("provider: local", "out", *outDir)
	case "github":
		gp = gitprovider.GitHub{BaseURL: *githubAPI, Token: os.Getenv("GITHUB_TOKEN"), Org: *githubOrg}
		log.Info("provider: github", "org", *githubOrg)
	default:
		return fmt.Errorf("unknown -provider %q", *provider)
	}

	svc := &scaffold.Service{
		Templates: templates.DirSource{Root: *templatesDir},
		Catalog:   store,
		Provider:  gp,
		// Hermetic: no time, randomness or env lookups, so renders are
		// reproducible and templates cannot read the server's environment.
		Funcs:   sprig.HermeticTxtFuncMap(),
		Allowed: splitList(*allowed),
	}

	// MVP: no authentication. Under stdio the caller is the local user.
	resolver := principal.StubResolver{}
	if *transport == "stdio" {
		resolver.Default = os.Getenv("USER")
	}

	newServer := func() *mcp.Server {
		return mcpserver.New(mcpserver.Deps{Scaffold: svc, Catalog: store, Principals: resolver, Version: version})
	}

	switch *transport {
	case "stdio":
		return newServer().Run(ctx, &mcp.StdioTransport{})
	case "http":
		server := newServer()
		mux := http.NewServeMux()
		mux.Handle("/mcp", mcp.NewStreamableHTTPHandler(
			func(*http.Request) *mcp.Server { return server },
			&mcp.StreamableHTTPOptions{Stateless: true},
		))
		mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
		srv := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
		go func() {
			<-ctx.Done()
			shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutdown)
		}()
		log.Warn("MVP: no authentication; do not expose this endpoint publicly", "addr", *addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	default:
		return fmt.Errorf("unknown -transport %q", *transport)
	}
}

func splitList(s string) []string {
	var out []string
	for p := range strings.SplitSeq(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
