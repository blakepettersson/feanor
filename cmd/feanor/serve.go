package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"

	"github.com/blakepettersson/feanor/internal/catalog"
	"github.com/blakepettersson/feanor/internal/catalog/postgres"
	"github.com/blakepettersson/feanor/internal/delivery"
	"github.com/blakepettersson/feanor/internal/discovery"
	"github.com/blakepettersson/feanor/internal/mcpserver"
	"github.com/blakepettersson/feanor/internal/preview"
	"github.com/blakepettersson/feanor/internal/principal"
	"github.com/blakepettersson/feanor/internal/safehttp"
	"github.com/blakepettersson/feanor/internal/scaffold"
	"github.com/blakepettersson/feanor/internal/templates"
	"github.com/blakepettersson/feanor/internal/templates/oci"
	"github.com/blakepettersson/feanor/internal/templates/packagelist"
)

type serveOptions struct {
	transport    string
	addr         string
	templatesDir string
	// templatesSet is whether --templates was given, since it has a default.
	templatesSet   bool
	templateRefs   []string
	packagesFile   string
	trustPolicy    string
	allowUnsigned  bool
	cacheDir       string
	noCache        bool
	allowed        []string
	providers      []string
	localRoots     []string
	allowNetLocal  bool
	publicURL      string
	insecurePublic bool
	allowedHosts   []string
	// deliverySet is whether --delivery-ttl, --max-deliveries or
	// --draft-ttl was given, since all have defaults.
	deliverySet   bool
	deliveryTTL   time.Duration
	maxDeliveries int
	draftTTL      time.Duration
	outDir        string
	githubOrg     string
	githubAPI     string
	discover      []string
	// discoverInterval is --discover-interval: a duration, or "once".
	discoverInterval string
	// getenv reads the tokens providers and connectors name; nil means the
	// process environment. Tests set it, so checking flags needs no
	// environment changes.
	getenv func(string) string
}

// env is the value of the environment variable key, through getenv.
func (o *serveOptions) env(key string) string {
	if o.getenv != nil {
		return o.getenv(key)
	}
	return os.Getenv(key)
}

func newServeCmd() *cobra.Command {
	o := serveOptions{}
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the MCP server",
		Long: `Run the MCP server over stdio (for a local MCP client) or Streamable HTTP at /mcp.

Templates come from OCI template packages, listed in a packages file
(--packages, followed as it changes) or named by --template-ref, or, for
local development, from a directory (--templates): a local, unsigned dev mode,
allowed only over stdio or on a loopback --addr (or with
--allow-local-on-network, for a server only you can reach). Registry
credentials come from the Docker config, as written by "docker login" or
"oras login". Packages are either verified against --trust-policy (Sigstore
signatures made with cosign v3) or explicitly served unverified with
--allow-unsigned.

DATABASE_URL selects the Postgres catalog; unset, the catalog is in memory.
The connection uses TLS and checks the server's certificate unless the URL
or PGSSLMODE sets sslmode (sslmode=disable for a local Postgres without TLS),
or a pg service is named (PGSERVICE, service=), whose file should then set
sslmode (unset there, PGSSLMODE applies, or else pgx's default, prefer,
which checks no certificate).
GITHUB_TOKEN is the token for a github provider, unless its token-env names
another variable.

--discover scans git hosts for the repositories that already exist and
records them in the catalog, every --discover-interval (or once). It reads
with its own read-only token, FEANOR_DISCOVERY_TOKEN unless a connector's
token-env names another variable. With Postgres one replica scans at a time;
in memory, the first scan after each start rebuilds the catalog.

A local provider writes callers' projects to this machine's disk, so with
--transport http it needs a loopback --addr (the default), or
--allow-local-on-network for a server only you can reach. On a shared
server, a client provider puts projects on the caller's own machine instead:
create_project returns a single-use link (under --public-url, served at
/deliveries/) and a command that downloads, checks and unpacks it.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			o.templatesSet = cmd.Flags().Changed("templates")
			o.deliverySet = cmd.Flags().Changed("delivery-ttl") || cmd.Flags().Changed("max-deliveries") || cmd.Flags().Changed("draft-ttl")
			if err := o.validate(); err != nil {
				return err
			}
			return o.run(cmd.Context())
		},
	}
	f := cmd.Flags()
	f.StringVar(&o.transport, "transport", "stdio", "stdio or http")
	f.StringVar(&o.addr, "addr", "127.0.0.1:8080", "listen address for --transport http (use :8080 to listen on all interfaces, e.g. in a container; a template directory or local providers then need --allow-local-on-network)")
	f.StringVar(&o.templatesDir, "templates", "./templates", "directory of templates (one per subdirectory): a local, unsigned dev mode, for stdio or a loopback --addr; a server others reach serves packages. The default without DATABASE_URL; with it, and no source flag, templates come from the package list in the database")
	f.StringVar(&o.packagesFile, "packages", "", "packages file listing the OCI template packages to serve instead of --templates (packages: [{ref: ...}]); re-read when it changes")
	f.StringArrayVar(&o.templateRefs, "template-ref", nil, "OCI template package to serve instead of --templates, e.g. ghcr.io/acme/templates/go-service:1.0 (repeat for more; pin with @sha256:…)")
	f.StringVar(&o.trustPolicy, "trust-policy", "", "YAML file of signers whose Sigstore signatures template packages (the database's package list, --packages or --template-ref) must carry")
	f.BoolVar(&o.allowUnsigned, "allow-unsigned", false, "serve template packages (the database's package list, --packages or --template-ref) without checking signatures (instead of --trust-policy)")
	f.StringVar(&o.cacheDir, "cache-dir", "", "where template packages (the database's package list, --packages or --template-ref) are cached on disk, in its feanor subdirectory (default: the user cache directory, else the temp directory); a restart starts warm, and a registry outage serves what was cached")
	f.BoolVar(&o.noCache, "no-cache", false, "keep no template packages between runs: they are cached in a temporary directory, removed on exit")
	f.StringSliceVar(&o.allowed, "allow", nil, "template allow-list, comma-separated or repeated (empty allows all)")
	f.StringArrayVar(&o.providers, "provider", []string{"local"}, "where projects can be created, as [name=]kind[,key=value...]: local, or github (settings org, api, token-env). Repeat for more; the first is the default. E.g. --provider local --provider work=github,org=acme")
	f.StringVar(&o.outDir, "out", "./out", "default directory for local providers (projects go to <out>/<name>)")
	f.BoolVar(&o.allowNetLocal, "allow-local-on-network", false, "allow local providers and a template directory while --transport http listens beyond loopback; local providers write callers' projects to this machine's disk and a template directory is unsigned, so only for a server you alone reach (e.g. a container whose port is published to localhost)")
	f.StringArrayVar(&o.localRoots, "local-root", nil, "a further directory local providers may create projects under, when a caller names one (repeatable); --out is always allowed")
	f.StringVar(&o.publicURL, "public-url", "", "the address callers reach this server at, e.g. https://feanor.corp.example; client providers' download links start with it")
	f.BoolVar(&o.insecurePublic, "insecure-public-url", false, "allow a plain http --public-url (local setups and tests); links then travel unencrypted")
	f.StringArrayVar(&o.allowedHosts, "allowed-host", nil, "a host name --transport http answers to, besides loopback names and --public-url's host (repeatable), e.g. the Service name in-cluster; requests naming any other host are refused, which stops DNS rebinding. * answers to any")
	f.DurationVar(&o.deliveryTTL, "delivery-ttl", time.Hour, "how long a client provider's download link stays valid")
	f.DurationVar(&o.draftTTL, "draft-ttl", scaffold.DefaultDraftTTL, "how long a project a client provider delivered stays a draft in the catalog, holding its name, unless claimed with link_repo")
	f.IntVar(&o.maxDeliveries, "max-deliveries", 1000, "how many client provider download links may exist before they expire, used or not, across all callers")
	f.StringVar(&o.githubOrg, "github-org", "", "GitHub org to create repos in (empty: the token's user)")
	f.StringVar(&o.githubAPI, "github-api", "https://api.github.com", "GitHub API base URL (set for GitHub Enterprise)")
	f.StringArrayVar(&o.discover, "discover", nil, "git host to discover existing repositories in, as [name=]github,org=ORG[,org=...][,api=URL][,token-env=VAR][,forks=true][,private=false] (repeatable)")
	f.StringVar(&o.discoverInterval, "discover-interval", "30m", "how often --discover scans: a duration (at least 1m), or once for one scan at startup")
	return cmd
}

// databaseMode reports whether templates come from the package list in the
// database: DATABASE_URL is set and no source flag chose another.
func (o *serveOptions) databaseMode() bool {
	return o.env("DATABASE_URL") != "" && !o.templatesSet && len(o.templateRefs) == 0 && o.packagesFile == ""
}

// validate checks flags before anything connects, so a typo fails fast.
func (o *serveOptions) validate() error {
	sources := 0
	for _, set := range []bool{o.templatesSet, len(o.templateRefs) > 0, o.packagesFile != ""} {
		if set {
			sources++
		}
	}
	if sources > 1 {
		return errors.New("choose one template source: --templates, --packages or --template-ref, not more")
	}
	packages := len(o.templateRefs) > 0 || o.packagesFile != "" || o.databaseMode()
	if !packages && (o.trustPolicy != "" || o.allowUnsigned) {
		return errors.New("--trust-policy and --allow-unsigned apply only to template packages: the database's package list (DATABASE_URL and no source flag), --packages or --template-ref")
	}
	if packages && (o.trustPolicy == "") == !o.allowUnsigned {
		if o.databaseMode() {
			return errors.New("with DATABASE_URL and no source flag, templates come from the package list in the database, which needs one of --trust-policy (verify Sigstore signatures) or --allow-unsigned (serve packages unverified); pass --templates DIR to serve a directory instead")
		}
		return errors.New("template packages need one of --trust-policy (verify Sigstore signatures) or --allow-unsigned (serve packages unverified)")
	}
	if !packages && (o.cacheDir != "" || o.noCache) {
		return errors.New("--cache-dir and --no-cache apply only to template packages: the database's package list, --packages or --template-ref")
	}
	if o.cacheDir != "" && o.noCache {
		return errors.New("choose one: --cache-dir or --no-cache")
	}
	switch o.transport {
	case "stdio", "http":
	default:
		return fmt.Errorf("unknown --transport %q: want stdio or http", o.transport)
	}
	specs, err := o.providerSpecs()
	if err != nil {
		return err
	}
	hasLocal := hasKind(specs, "local")
	if len(o.localRoots) > 0 && !hasLocal {
		return errors.New("--local-root needs a local provider (--provider local)")
	}
	if o.transport == "http" {
		if _, _, err := net.SplitHostPort(o.addr); err != nil {
			return fmt.Errorf("--addr %q: want host:port, e.g. 127.0.0.1:8080 or :8080: %w", o.addr, err)
		}
		if _, err := newHostPolicy(o.allowedHosts, ""); err != nil {
			return err
		}
	} else if len(o.allowedHosts) > 0 {
		return errors.New("--allowed-host applies only with --transport http")
	}
	// A template directory is a local, unsigned dev mode: what a shared
	// server serves comes from packages, pinned by digest and verifiable.
	dirTemplates := !packages
	if o.allowNetLocal && ((!hasLocal && !dirTemplates) || o.transport != "http") {
		return errors.New("--allow-local-on-network applies only with --transport http to a local provider or a template directory")
	}
	if dirTemplates && o.transport == "http" && !o.allowNetLocal && !listensOnLoopback(o.addr) {
		// With no template flag at all, say the directory is the default, or
		// the refusal names a flag the caller never passed.
		dir := "--templates " + o.templatesDir
		if !o.templatesSet {
			dir = "the default, " + dir
		}
		return fmt.Errorf("--addr %s listens beyond loopback, and a template directory (%s) is a local, unsigned dev mode: "+
			"serve template packages instead (the package list in the database with DATABASE_URL, --packages or --template-ref, with a registry, even a local one), listen on 127.0.0.1, "+
			"or pass --allow-local-on-network if only you can reach this server", o.addr, dir)
	}
	// A local provider writes to this machine's disk, which is wrong for a
	// shared server: callers' projects would land on the server, and with no
	// authentication anyone who can reach it could fill that disk.
	if hasLocal && o.transport == "http" && !o.allowNetLocal && !listensOnLoopback(o.addr) {
		return fmt.Errorf("--addr %s listens beyond loopback, and a local provider would write callers' projects to this machine's disk: "+
			"listen on 127.0.0.1, use only github providers, or pass --allow-local-on-network if only you can reach this server", o.addr)
	}
	if err := o.validateClient(hasKind(specs, "client")); err != nil {
		return err
	}
	// pflag's CSV parsing keeps spaces and empty entries ("a, b", "a,"), and a
	// list holding only "" would refuse every template.
	allowed := o.allowed[:0]
	for _, a := range o.allowed {
		if a = strings.TrimSpace(a); a != "" {
			allowed = append(allowed, a)
		}
	}
	o.allowed = allowed
	if len(o.discover) > 0 {
		if _, err := discoverSpecs(o.discover, o.env); err != nil {
			return err
		}
		if _, err := parseDiscoverInterval(o.discoverInterval); err != nil {
			return err
		}
	}
	return nil
}

// validateClient checks the settings of client providers: their links are
// served over HTTP at --public-url, which carries a live link, so it must
// be https unless explicitly allowed.
func (o *serveOptions) validateClient(hasClient bool) error {
	if !hasClient {
		if o.publicURL != "" || o.insecurePublic || o.deliverySet {
			return errors.New("--public-url, --insecure-public-url, --delivery-ttl, --max-deliveries and --draft-ttl apply only to a client provider (--provider client)")
		}
		return nil
	}
	if o.transport != "http" {
		return errors.New("a client provider serves its download links over HTTP: use --transport http")
	}
	if o.publicURL == "" {
		return errors.New("a client provider needs --public-url, the address callers reach this server at (e.g. https://feanor.corp.example)")
	}
	u, err := url.Parse(o.publicURL)
	switch {
	case err != nil || u.Host == "" || u.RawQuery != "" || u.Fragment != "":
		return fmt.Errorf("--public-url %q must be an absolute URL with no query, e.g. https://feanor.corp.example", o.publicURL)
	case u.Scheme == "http" && !o.insecurePublic:
		return fmt.Errorf("--public-url %q is plain http, which sends live download links unencrypted: use https, or pass --insecure-public-url", o.publicURL)
	case u.Scheme != "https" && u.Scheme != "http":
		return fmt.Errorf("--public-url %q must be https", o.publicURL)
	case u.Scheme == "https" && o.insecurePublic:
		return errors.New("--insecure-public-url applies only to an http --public-url")
	case o.deliveryTTL <= 0 || o.maxDeliveries <= 0 || o.draftTTL <= 0:
		return errors.New("--delivery-ttl, --max-deliveries and --draft-ttl must be positive")
	}
	return nil
}

func (o *serveOptions) run(ctx context.Context) error {
	// stdout belongs to the MCP protocol under stdio, so log to stderr.
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	slog.SetDefault(log)

	var store catalog.Store
	var deliveries delivery.Store
	var scans discovery.Store
	var previews preview.Store
	var pg *postgres.Store
	// o.env, as databaseMode reads it, so the two can't disagree.
	if url := o.env("DATABASE_URL"); url != "" {
		var err error
		if pg, err = postgres.Open(ctx, url); err != nil {
			return err
		}
		defer pg.Close()
		store, deliveries, scans, previews = pg, pg, pg, pg
		log.Info("catalog: postgres")
	} else {
		mem := catalog.NewMemoryStore()
		store, deliveries, scans, previews = mem, delivery.NewMemoryStore(), mem, preview.NewMemoryStore()
		log.Warn("catalog: in-memory (set DATABASE_URL to persist)")
	}
	specs, err := o.providerSpecs()
	if err != nil {
		return err
	}
	providers, defaultProvider := o.buildProviders(specs, deliveries)
	if o.insecurePublic {
		log.Warn("--insecure-public-url: download links are served over plain http", "public_url", o.publicURL)
	}
	for _, name := range slices.Sorted(maps.Keys(providers)) {
		d := providers[name].Describe()
		log.Info("provider", "name", name, "kind", d.Kind, "where", d.Where, "default", name == defaultProvider)
	}

	var src templates.Source = templates.DirSource{Root: o.templatesDir}
	// Set only once there is a list (a packages file or the database), so
	// a nil interface means none.
	var packageList scaffold.PackageList
	if len(o.templateRefs) > 0 || o.packagesFile != "" || o.databaseMode() {
		opts := oci.Options{
			Refs: o.templateRefs, AllowUnsigned: o.allowUnsigned,
		}
		if !o.noCache {
			// A cache that can't be used (a read-only home, a directory
			// another user owns) costs only warm restarts, so it doesn't
			// stop the server: a temporary one serves instead.
			root := cmp.Or(o.cacheDir, oci.DefaultCacheRoot())
			if c, err := oci.OpenDiskCache(root); err != nil {
				log.Warn("template package disk cache unusable; using a temporary one, removed on exit", "root", root, "err", err)
			} else {
				opts.Cache = c
				log.Info("template package disk cache", "dir", c.Dir())
			}
		}
		if opts.Cache == nil {
			// Packages' files are only ever read from a disk cache.
			c, remove, err := oci.OpenTempDiskCache()
			if err != nil {
				return fmt.Errorf("template packages are served from a disk cache, and no temporary directory could hold one (set TMPDIR, or --cache-dir, to a writable directory): %w", err)
			}
			defer remove()
			opts.Cache = c
			log.Info("template package disk cache, temporary", "dir", c.Dir())
		}
		// Read before anything starts, so a missing or broken file fails
		// startup; once running, a bad edit keeps the last good set.
		var listed []string
		var listedBytes []byte
		if o.packagesFile != "" {
			var err error
			if listed, listedBytes, err = oci.ReadPackages(o.packagesFile); err != nil {
				return err
			}
			if len(listed) == 0 {
				log.Warn("packages file lists no packages; no templates are served until it does", "path", o.packagesFile)
			}
		}
		if o.trustPolicy != "" {
			p, err := oci.LoadPolicy(o.trustPolicy)
			if err != nil {
				return err
			}
			if opts.Verifier, err = oci.NewVerifier(ctx, p); err != nil {
				return err
			}
			log.Info("templates: OCI packages, verified", "trust_policy", o.trustPolicy)
		} else {
			log.Warn("templates: OCI packages, unsigned (signatures are not checked)")
		}
		s, err := oci.New(opts)
		if err != nil {
			return err
		}
		// Registry calls happen here, in the background, until shutdown.
		go s.Run(ctx)
		src = s
		switch {
		case o.packagesFile != "":
			// ParsePackages has checked every ref, so this can't fail.
			if err := s.SetRefs(listed); err != nil {
				return err
			}
			log.Info("templates: packages file", "path", o.packagesFile, "packages", len(listed))
			f := oci.NewFileFollower(o.packagesFile, s, listed, listedBytes)
			packageList = f
			src = oci.Synced{Source: s, Sync: f.Sync}
		case o.databaseMode():
			f := &packagelist.Follower{Store: pg.PackageList(), Source: s}
			packageList = f
			// Read now, so a fresh database (no revision yet) answers at
			// once that there is nothing to serve, rather than wait.
			f.Sync(ctx)
			switch {
			case !f.Readable():
				log.Warn("templates: the package list in the database can't be read yet; none are served until it can")
			// Latest, not Revision: the Source publishes the list only once
			// Run's first refresh has loaded it.
			case f.Latest() == 0:
				log.Warn("templates: the package list in the database is empty; none are served until one is imported (feanor packages import)")
			default:
				log.Info("templates: the package list in the database", "revision", f.Latest())
			}
			src = oci.Synced{Source: s, Sync: f.Sync}
		}
	} else {
		log.Info("templates: directory", "dir", o.templatesDir)
	}

	svc := &scaffold.Service{
		Templates:       src,
		Catalog:         store,
		Providers:       providers,
		DefaultProvider: defaultProvider,
		// Hermetic: no time, randomness or env lookups, so renders are
		// reproducible and templates cannot read the server's environment.
		Funcs:    templates.Funcs(),
		Allowed:  o.allowed,
		DraftTTL: o.draftTTL,
		Previews: previews,
		Packages: packageList,
	}

	// Discovery starts once the catalog, providers and templates are set
	// up, so a server whose setup fails doesn't scan, and stops before the
	// store closes under it.
	if len(o.discover) > 0 {
		// validate has checked both.
		dspecs, _ := discoverSpecs(o.discover, o.env)
		interval, _ := parseDiscoverInterval(o.discoverInterval)
		for _, d := range dspecs {
			log.Info("discovery", "name", d.name, "orgs", d.orgs, "api", d.api, "interval", o.discoverInterval)
		}
		dctx, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			discovery.Scanner{Store: scans, Connectors: connectors(dspecs, o.env), Log: log}.Run(dctx, interval)
		}()
		defer func() { stop(); <-done }()
	}

	// MVP: no authentication. Under stdio the caller is the local user.
	resolver := principal.StubResolver{}
	if o.transport == "stdio" {
		resolver.Default = os.Getenv("USER")
	}
	server := mcpserver.New(mcpserver.Deps{Scaffold: svc, Catalog: store, Principals: resolver, Version: version})

	if o.transport == "stdio" {
		return server.Run(ctx, &mcp.StdioTransport{})
	}
	var downloads http.Handler
	if o.publicURL != "" {
		replica, _ := os.Hostname()
		downloads = delivery.Handler{
			Store: deliveries,
			Prepare: func(ctx context.Context, previewID, createdBy string) (delivery.Prepared, error) {
				d, err := svc.Deliver(ctx, previewID, createdBy)
				if scaffold.FixedByNewPreview(err) {
					err = fmt.Errorf("%w: %w", delivery.ErrStale, err)
				}
				return delivery.Prepared{Files: d.Files, Register: d.Register}, err
			},
			// The link holder is anonymous; the replica says which pod served it.
			Audit: func(ctx context.Context, action, subject string, details map[string]any) {
				details["replica"] = replica
				ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), downloadAuditTimeout)
				defer cancel()
				if err := store.AppendAudit(ctx, catalog.AuditEvent{At: time.Now().UTC(), Principal: "download link", Action: action, Subject: subject, Details: details}); err != nil {
					log.Error("audit", "action", action, "err", err)
				}
			},
			Log: log,
		}
	}
	hosts, err := newHostPolicy(o.allowedHosts, o.publicURL)
	if err != nil {
		return err
	}
	// A specific address this server listens on is a name callers may
	// use; a rebinding page can't make a browser send an IP as Host.
	hosts, err = hosts.withListenAddr(o.addr)
	if err != nil {
		return err
	}
	if hosts.anyHost {
		log.Warn("--allowed-host *: answering to any host name, so a web page that points its own name at this server (DNS rebinding) can call tools")
	}
	return serveHTTP(ctx, log, httpHandler(server, downloads, hosts), o.addr)
}

// listensOnLoopback reports whether a listen address only accepts
// connections from this machine; an empty host (":8080") means every
// interface.
func listensOnLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	return err == nil && host != "" && safehttp.IsLoopback(host)
}

// shutdownTimeout bounds how long in-flight requests (a create can take
// several GitHub calls) get after SIGTERM. It stays under Kubernetes' default
// 30s grace period so the process exits before it is killed.
const shutdownTimeout = 25 * time.Second

// downloadAuditTimeout bounds recording a download, which runs after the
// link holder may have gone; it matches scaffold's audit writes.
const downloadAuditTimeout = 5 * time.Second

// httpHandler serves MCP at /mcp, and client providers' download links at
// /deliveries/{handle} when downloads is set, both only for the hosts
// allowed; /healthz answers any host, for probes.
func httpHandler(server *mcp.Server, downloads http.Handler, hosts hostPolicy) http.Handler {
	mux := http.NewServeMux()
	// There is no authentication yet, so a web page in a browser that can reach
	// this server must not be able to call tools; MCP clients send no Origin.
	mux.Handle("/mcp", hosts.handler(http.NewCrossOriginProtection().Handler(mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true},
	))))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	if downloads != nil {
		mux.Handle("GET /deliveries/{handle}", hosts.handler(downloads))
	}
	return mux
}

// serveHTTP serves handler on addr until ctx is done.
func serveHTTP(ctx context.Context, log *slog.Logger, handler http.Handler, addr string) error {
	// Read timeouts stop slow or idle clients from holding connections; 10s and
	// 30s are generous for JSON-RPC bodies (capped at 4 MiB by the SDK). No
	// WriteTimeout: a create makes several GitHub calls and can take a while.
	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	// Cancelled on return too, so the goroutine below exits if Listen fails.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	shutdownDone := make(chan error, 1)
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
		defer cancel()
		shutdownDone <- srv.Shutdown(shutdown)
	}()
	log.Warn("MVP: no authentication; do not expose this endpoint publicly", "addr", addr)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	// ListenAndServe returns as soon as Shutdown starts; wait for in-flight
	// requests before the caller closes the catalog.
	return <-shutdownDone
}
