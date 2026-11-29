# Feanor

Feanor is an open-source, AI-native internal developer portal whose primary interface is an MCP server. v1 does two jobs:

1. **Create a project from a standard template** (preview, confirm, create repo, register).
2. **List the projects in the organisation** (a thin catalog, filled by projects Feanor creates; discovery of existing repos comes next).

Design doc: https://claude.ai/artifact/2CEsNUgWmCnB56NQzjuHbh (summary in `docs/design.md`). Read it before making architectural changes.

## Primary user

The developer starting a project. Success = from "I need a new service" to a working repo, registered in the catalog, in one short conversation with their agent. Optimise for that path first.

## Layout

```
cmd/feanor/                 cobra CLI: `serve` (flags, wiring, stdio or Streamable HTTP), `discover`, `packages import|add|remove|default|list|history|rollback|export` (the package list in Postgres), `templates validate|render|schema|push|init` (`render --compare`, `push --publish`), `version`
internal/templates/        manifest parsing (YAML), input validation, deterministic rendering, Check, template sources
internal/templates/oci/    OCI template packages: Source (background refresh, resolve, verify, pull, unpack with limits, cache by digest in memory and on disk, GetBuild), Push, the packages file (parse, edit, follow)
internal/preview/           stored previews: the record, the pure rules (IDs, the hour a preview lasts, the bound, the sweep), the Store interface and MemoryStore; storetest/ is the suite every Store passes (Postgres in e2e)
internal/templates/packagelist/ the package list as append-only revisions in a database: the pure core (validation, what each kind of write makes of the list, diffs), the Store interface and MemoryStore; storetest/ is the suite every Store passes (Postgres in e2e)
internal/templatise/       templates made from, and checked against, an existing project: source selection (git tracked files or a walk), init's rewrite plan, secret detection (gitleaks' rules, embedded as gitleaks.json), round trip, leak check
internal/scaffold/         the use case: ListTemplates, Preview, Create
internal/catalog/          Project, Store interface, MemoryStore, audit events; claims (what each source says, with observed time and confidence) and the resolver that turns them into projects
internal/catalog/postgres/ Postgres Store (pgx), and the package list's (PackageList); goose migrations in migrations/, embedded and applied on start
internal/discovery/        repositories that already exist: connectors (GitHub GraphQL, stdlib only) list a host's repositories as observations, and the scanner records them on a schedule under the store's scan lease
internal/delivery/         the client provider: single-use download links (Store, MemoryStore; Postgres in catalog/postgres), the download handler, and the one-liner callers run
internal/bundle/           reproducible tar.gz of a rendered project, validated for unpacking on a caller's machine (client provider)
internal/gitprovider/      Provider interface; Local (writes to ./out) and GitHub (REST, stdlib only)
internal/principal/        identity seam; StubResolver for the MVP
internal/safehttp/         what clients of credentialed APIs share: redirects kept on the token's host and https, error bodies quoted in part
internal/mcpserver/        the ONLY package importing the MCP SDK; tool definitions and DTOs, and prompts (templatise)
scripts/                   dev-only tools, not built into feanor (gitleaks-rules.py: gitleaks' TOML rules to the JSON templatise embeds)
templates/                 bundled example templates (one per directory), and feanor.schema.json generated from templates.Manifest (`make schema`)
deploy/k8s/                minimal in-cluster manifests (serving the database's package list, seeded by an import Job)
e2e/                       separate Go module: Docker-backed tests (testcontainers Postgres, the feanor binary over MCP stdio and HTTP)
tools/                     separate Go module for dev tools run with `go tool -modfile=tools/go.mod` (goreleaser), so their dependencies stay out of feanor's go.mod
```

Dependency direction: `mcpserver` → `scaffold` → `templates`, `catalog`, `gitprovider`, `principal`, `preview`; `templatise` → `templates`, `bundle`; `delivery` → `gitprovider`, `bundle` (wired in by `cmd/feanor`, so `scaffold` never imports it), and `catalog/postgres` → `delivery`, `preview` and `templates/packagelist` for its stores; `discovery` → `catalog` (wired in by `cmd/feanor`). Core packages must not import the MCP SDK.

## Commands

```sh
go mod tidy                 # first run: resolves and verifies deps, writes go.sum
make test                   # go test ./... (hermetic: no Docker, network or Postgres)
make test-e2e               # needs Docker: Postgres store tests and the full create flow through bin/feanor
make lint                   # golangci-lint (.golangci.yml) over both modules; `make fmt` applies gofumpt + goimports
make schema                 # regenerate templates/feanor.schema.json from templates.Manifest
make secret-rules           # refresh internal/templatise/gitleaks.json from a gitleaks release (GITLEAKS_VERSION; needs Python 3.11+)
make release-snapshot       # goreleaser (tools/go.mod, .goreleaser.yaml) into dist/ without publishing or signing; refuses an existing dist/. A v* tag releases (.github/workflows/release.yml): the bundled templates as signed packages plus packages.yaml, then the binaries
make run                    # stdio server with local provider and in-memory catalog
make run-http               # Streamable HTTP on :8080/mcp
make dev                    # Tilt harness, no cluster: in-memory registry, .dev/packages.yaml, feanor at :8090/mcp (Tiltfile; FEANOR_DEV_PACKAGES=release [FEANOR_DEV_VERIFY=1] serves the released, signed packages; FEANOR_DEV_LIST=database with FEANOR_DEV_DB=container serves the list from Postgres)
make build && claude mcp add --transport stdio feanor -- "$PWD/bin/feanor" serve --templates "$PWD/templates" --out "$PWD/out"
```

## Decisions already made (don't relitigate without asking)

- **Go**, MCP Go SDK v1.8.x (`github.com/modelcontextprotocol/go-sdk/mcp`). TypeScript only for future MCP Apps UI bundles.
- **Templates**: Go `text/template` + **Sprig hermetic** functions (less the ones that aren't, `templates.notHermetic`, and with size-building ones bounded; `TestFuncsAreReviewed` lists every function served), plus Feanor's own `goinitialisms`, all from `templates.Funcs()`: the one function map, used by the server, the CLI and templatise. A function added there needs every server upgraded before a template uses it. No Jinja. Only files ending `.tmpl` are rendered (suffix stripped); everything else is copied verbatim, so `${{ }}` in GitHub Actions needs no escaping. Paths may contain `{{ }}`. `conditions` in `feanor.yaml` (`feanor.json` still accepted) include or skip files. The author guide is `docs/templates.md`.
- **Rendering must stay deterministic.** Previews are stored (`internal/preview`): `preview_id` is an opaque key for an immutable record of the exact build (repository and manifest digest), the inputs and the destination, in the catalog's database when there is one, so any replica can create it. A preview is creatable for an hour (a download link keeps it for the link's lifetime); `create_project` re-renders and refuses if the digest changed. Never add non-hermetic functions.
- Every generated project gets `.feanor/answers.json` (template, version, digest, inputs). It powers upgrades and rediscovery.
- **Storage**: Postgres (CloudNativePG in-cluster). `DATABASE_URL` unset → in-memory store for local dev.
- **Migrations**: goose v3, SQL files in `internal/catalog/postgres/migrations/` (`NNNNN_name.sql`), applied by every replica on start under a Postgres advisory lock. Forward-only: no `-- +goose Down`, and never edit an applied migration; add a new one. `TestMigrationFiles` enforces the naming and Up-only rules.
- **No Kubernetes API.** Feanor runs in a cluster but never calls it: no CRDs, no client-go, no service account token. Configuration is files (a ConfigMap in-cluster), so the same deployment works on any host.
- **OCI for anything authored** (templates, later policies/prompts). `templates.Source` is the seam: `oci.Source` pulls packages and, with `--trust-policy`, verifies their Sigstore signatures; `DirSource` reads a directory, a local, unsigned dev mode that `serve` allows only over stdio or on loopback (or with `--allow-local-on-network`). Anything real serves packages, even from a local registry; the image holds no templates. Signing is optional, never required: the server either verifies against a trust policy or, with an explicit `--allow-unsigned`, serves packages unverified. The packages to serve are listed in Postgres, as append-only revisions (`internal/templates/packagelist`; the default source when `DATABASE_URL` is set and no source flag is), or in a packages file (`--packages`: a list of references, each optionally pinned by digest, promoted by GitOps; a ConfigMap in-cluster). `deploy/k8s` serves the database's list, seeded from its `feanor-packages` ConfigMap by a Job running `feanor packages import --if-empty`. Either is checked when a request needs templates, at most every few seconds (nothing polls), a broken edit or an unreadable database keeps the last good set, a template may list several versions with one default, and the server resolves each reference to a digest once, and verifies and pulls that same digest itself; templates are not mounted as image volumes, because a pod's volumes are fixed at start and one failed pull blocks the pod.
- **Template identity**: `Template.Digest` is the content digest and stays the same whatever source served the files. A package's manifest digest (what cosign signs) is recorded beside it in `Template.Origin` and the create audit event, never in its place. A package's manifest `name` must match its repository's last path segment.
- **No authn/authz in the MVP.** All identity goes through `principal.Resolver`; tools never read credentials. The HTTP endpoint must not be exposed publicly; it listens on loopback by default, rejects cross-origin browser requests, and answers only to loopback names, `--public-url`'s host and `--allowed-host` (against DNS rebinding). Repos are created with one configured token (personal locally, bot in-cluster).
- **Out of scope for v1**: operational actions (restart, scale, provision DBs), approvals, policy engine, scorecards.

## Conventions

### General

- Standard library first; add a dependency only when it clearly pays for itself. Check `go list -deps ./cmd/feanor` to see what actually lands in the binary.
- Interfaces live with their consumer; keep them small.
- **Functional core, imperative shell**, where feasible: decisions are pure functions over plain values (parse, plan, check, format), and effects (git, the file system, network, clocks, output) sit in a thin shell that gathers facts for the core and carries out what it decides. Test the core directly, without fakes; cover the shell with a few real end-to-end cases. `internal/templatise` is the example: `select.go` and `write.go` are its only shell. `internal/templates/oci` is another: `state.go` decides what a refresh does, and `Source` carries it out.
- Before writing a helper, search for an existing one (the package you're in, then `internal/`). Only add one when it removes real duplication.
- Log with `log/slog` to stderr only: stdout is the MCP stream under stdio.
- `make lint` must pass. depguard enforces the SDK and Docker boundaries above. A `//nolint` needs a specific linter and a reason.

### Go idioms

- Use the modern standard library (`slices`, `maps`, `strings.Cut*`, `for i := range n`, `min`/`max`); the `modernize` linter flags the rest.
- Match errors with `errors.Is`/`errors.As`, not by string, and wrap with `%w`. The exception is an upstream that gives nothing better (the GitHub 422 body); say so in a comment.
- Give magic numbers a named constant or a comment saying where the value comes from.
- Functions returning three or more values usually want a struct.
- Work that must finish after the caller may have gone (audit writes, cleanup) uses `context.WithoutCancel(ctx)` plus its own `context.WithTimeout`, since `WithoutCancel` also drops the deadline.

### Comments

Comments are for a future reader who has only this repository.

- Explain **why**, not what; state the invariant the code relies on. One or two lines is usually enough.
- No history ("previously…", "changed to fix…"); that goes in the commit message. No references to conversations or plans.
- Update or delete comments your change made wrong. Keep existing "why" comments that are still true.

### MCP tools

- Errors returned from tool handlers become MCP tool errors the agent reads, so make them actionable (say what to fix or which tool to call). `templates.InputError` lists every problem at once.
- Tool errors may include upstream messages (GitHub's error text) but never credentials, tokens or connection strings.
- Tool outputs are structured (typed Out structs). Keep field names snake_case and stable; avoid nil slices in outputs. The e2e tests decode outputs by wire name, so a rename fails there.
- **Bound everything a caller controls**: list limits (`catalog.Filter.EffectiveLimit`), sizes returned inline (key files ≤ 4 KiB), retries and timeouts on outbound calls.

### Security

- Filesystem access goes through `os.Root` (`os.OpenRoot`) scoped to the directory being read or written, never string-prefix checks on joined paths.
- Templates are read once into memory (`templates.LoadDir`), so the digest covers exactly what gets rendered.
- Validate every input at the boundary and bound its size (see `templates.MaxStringInput`). Inputs are data, never template code.
- Never send `GITHUB_TOKEN` (or any credential) over plain HTTP to a non-loopback host.

### Database

- No queries in loops: batch, or use `= ANY($1)`.
- Queries that page or limit need a total order: end `ORDER BY` with a unique column.
- Run every query in a transaction on the transaction, not the pool.

### Compatibility

There are two replicas in-cluster, so a rolling deploy runs old and new binaries side by side, and a rollback leaves the newer schema in place.

- A migration must work with the previous release's binary: add columns nullable or with defaults; rename or drop in a later release, once nothing reads the old shape (expand, then contract).
- Existing data must keep working. Before tightening validation (template manifests, inputs, names), check what existing templates and catalog rows look like, and say in the commit what breaks.
- `preview_id` is versioned by its prefix (`pv3_`, a stored preview's key; `pv1_` and `pv2_` encoded the preview). A format change bumps the version, and old IDs fail with an error that says to preview again; `pv2_` IDs are still accepted, while their build is current, for one release.
- Tool names and output fields are an API agents depend on: add fields freely, but don't rename or remove them.

## Testing

All changes need tests, and tests must be able to fail: use distinct values per case, include negative cases, and go through the production code path rather than a shape production can't produce. When it isn't obvious that a test would catch the bug, break the code briefly and watch it fail.

- Table-driven tests with the standard library `testing` package (no testify).
- Core packages are tested without the SDK, Postgres or network (`httptest` for GitHub, `MemoryStore` for the catalog).
- Anything needing Docker goes in `e2e/`, whose own `go.mod` keeps testcontainers out of the main module. Each test gets a fresh database from `newDB(t)`.
- Changes to SQL, migrations, tool inputs/outputs or the create flow need e2e coverage (`make test-e2e`); a new tool needs an e2e test through the binary.

## Commits

- Commit straight to `main` until the repo has a remote; after that, branch and open PRs.
- Messages follow [Conventional Commits](https://www.conventionalcommits.org/): `type(scope): summary`, where type is `feat`, `fix`, `refactor`, `test`, `docs`, `build`, `ci` or `chore`, and scope is the package or area (`templates`, `catalog`, `mcpserver`, `e2e`). Mark breaking changes with `!` (`feat(templates)!: …`) and a `BREAKING CHANGE:` footer.
- Keep a commit to one change. The body says what changed, why, and how it was verified.

## After changing X, also do Y

| You changed | Then |
| --- | --- |
| The schema | Add a new `NNNNN_name.sql` migration (never edit an applied one); `make test-e2e` |
| SQL queries in `catalog/postgres` | Same behaviour in `MemoryStore` (`catalog.Filter.Matches`); `make test-e2e` |
| A tool, its inputs or outputs | The README tools table; the e2e decode structs in `e2e/mcp_test.go` |
| A prompt | The README prompts table; an e2e test that gets it through the binary (`e2e/mcp_test.go`) |
| The manifest format or template rules | `docs/templates.md`; `templates.Check` if `validate` should catch it; `make schema` if `templates.Manifest` (fields, `jsonschema` tags or `inputDescriptions`) changed, plus a case in `TestSchemaAgreesWithLoader` |
| A flag or env var | The README flags table, the doc comment at the top of `cmd/feanor/main.go` and `feanor serve`'s help text; `deploy/k8s/feanor.yaml` and the `Dockerfile` CMD if in-cluster needs it |
| A bundled template | Bump its `version` (semver); the digest changes, so earlier previews stop being creatable. `feanor templates validate` (also run by `TestTemplatesValidate`) |
| Dependencies | `make tidy` (all three modules) |
| The Go version | `go.mod` in all three modules (the root, `e2e/`, `tools/`), the `Dockerfile` base image (its tag and digest: `docker buildx imagetools inspect golang:<version>`), and the README |

## Before you finish

- [ ] `make lint` and `make test` pass; `make test-e2e` too if the change touches `catalog`, `mcpserver`, `cmd/feanor` or the create flow
- [ ] New code has tests that can fail
- [ ] Follow-ups from the "After changing X" table are done
- [ ] Comments you added explain why and contain no history

If a test fails in code you didn't touch, carry on with the work, but tell the user and resolve it before calling the task done.

When a task produced a diff, ask the user once, briefly, whether to run a code review (the `/code-review` skill) before wrapping up. Don't run it automatically, and skip this for read-only work or if the user already declined in this session.

## Next steps (in build-plan order)

1. **OCI template source** (design doc: "Template packages in the server"): done. `oci.Source` refreshes in the background, resolves tags to digests, verifies keyless Sigstore bundles with `--trust-policy` (`--allow-unsigned` stays a permanent mode), and records the package in the create audit event. Packages come from a packages file (`--packages`, followed as it changes) or `--template-ref`. Possibly later: reporting each package's state through MCP (`list_templates`); key-based signatures; the overlay `base` field; a signed CI run proving keyless verification end to end.
2. **GitHub polish**: branch protection, team permissions from the `owner` input, a GitHub App token source.
3. **Discovery**: claims and their resolution, and the GitHub connector (`--discover`, `feanor discover`; archived, gone, the scan lease; `.feanor/answers.json` and `CODEOWNERS` read when a repository's head moves; drafts claimed by their pushed repository; `list_projects` search, `get_context_for` with a path, and claims and conflicts in `get_project`): done. Next: team owners (GitHub Teams), then `catalog-info.yaml`. GitLab after.
4. **Drift and upgrades**: `propose_upgrade` (re-render old and new versions with stored inputs, open the diff as a PR). Re-rendering the old version needs its exact package: store the package repository and manifest digest per project (a catalog column and/or `.feanor/answers.json`, keeping previews deterministic) so the build can be fetched again.
5. **MCP Apps** UI resources (template picker form, project list) and the tasks extension for long creates.
6. **Auth**: an OAuth-backed `principal.Resolver`; create repos with the caller's identity.
