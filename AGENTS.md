# Feanor

An open-source, AI-native internal developer portal whose primary interface is an MCP server. v1 does two jobs:

1. **Create a project from a standard template**: preview, confirm, create the repo, register it.
2. **List the organisation's projects**: those Feanor created, plus existing repos found by discovery.

Design: `docs/design.md` (links the design docs). Read it before architectural changes.

**Primary user:** the developer starting a project. Success: "I need a new service" to a working, registered repo in one short conversation. Optimise that path first.

## Layout

```
cmd/feanor/                     cobra CLI: serve, discover, packages (import|add|remove|default|list|history|rollback|export), templates (validate|render|schema|push|init), version
internal/templates/             manifest parsing, input validation, deterministic rendering, Check, sources
internal/templates/oci/         OCI packages: Source (resolve, verify, pull, bounded unpack, cache by digest on disk, files read from it per request, GetBuild), Push, the packages file (parse, edit, follow)
internal/templates/packagelist/ the package list as append-only revisions: pure core, Store, MemoryStore, the database follower; storetest/ (Postgres in e2e)
internal/preview/               stored previews: record, pure rules (IDs, lifetime, bound, sweep), Store, MemoryStore; storetest/
internal/templatise/            templates made from an existing project: source selection, init's rewrite plan, secret detection (gitleaks.json), round trip, leak check
internal/scaffold/              the use case: ListTemplates, Preview, Create
internal/catalog/               Project, Store, MemoryStore, audit events; claims and the resolver that turns them into projects
internal/catalog/postgres/      Postgres stores (pgx); goose migrations in migrations/, applied on start
internal/discovery/             connectors (GitHub GraphQL, stdlib only) and the scanner, under the store's scan lease
internal/delivery/              client provider: single-use download links, the download handler, the one-liner callers run
internal/bundle/                reproducible tar.gz of a rendered project, validated for unpacking
internal/gitprovider/           Provider; Local (./out) and GitHub (REST, stdlib only)
internal/principal/             identity seam; StubResolver for the MVP
internal/safehttp/              shared by credentialed API clients: redirects kept on the token's host and https, error bodies quoted in part
internal/untrusted/             text others wrote (templates, repositories) made safe to show agents: hidden characters removed, bounded
internal/mcpserver/             the ONLY package importing the MCP SDK: tools, DTOs, prompts
scripts/                        dev-only tools (gitleaks-rules.py)
templates/                      bundled templates, and feanor.schema.json (`make schema`)
deploy/k8s/                     minimal manifests: serves the database's package list, seeded by an import Job
e2e/                            separate module: Docker-backed tests (testcontainers Postgres, the binary over stdio and HTTP)
tools/                          separate module for dev tools (`go tool -modfile=tools/go.mod`, goreleaser)
```

Dependencies: `mcpserver` → `scaffold` → `templates`, `catalog`, `gitprovider`, `principal`, `preview`; `templatise` → `templates`, `bundle`; `delivery` → `gitprovider`, `bundle`; `catalog/postgres` → `delivery`, `preview`, `templates/packagelist`; `discovery` → `catalog`. `cmd/feanor` wires `delivery` and `discovery` in. Core packages never import the MCP SDK.

## Commands

```sh
make test              # hermetic: no Docker, network or Postgres
make test-e2e          # needs Docker; builds its own binary. CI also runs `go test -race ./...`
make lint              # both modules; `make fmt` applies gofumpt + goimports
make schema            # templates/feanor.schema.json from templates.Manifest
make secret-rules      # refresh gitleaks.json (GITLEAKS_VERSION; Python 3.11+)
make release-snapshot  # goreleaser into dist/, unsigned. A v* tag releases (release.yml): signed template packages, packages.yaml, binaries
make run | run-http    # stdio | :8080/mcp, local provider, in-memory catalog
make dev               # Tilt, no cluster: in-memory registry, feanor at :8090/mcp (FEANOR_DEV_PACKAGES=release [FEANOR_DEV_VERIFY=1]; FEANOR_DEV_LIST=database FEANOR_DEV_DB=container)
make build && claude mcp add --transport stdio feanor -- "$PWD/bin/feanor" serve --templates "$PWD/templates" --out "$PWD/out"
```

While iterating, run narrow tests; the full targets before finishing:

```sh
go test ./internal/templates/...                       # one package
go test ./internal/scaffold/... -run 'TestPreview' -v  # one test (regex)
(cd e2e && go test -count=1 -run 'TestCreate' ./...)   # one e2e test (separate module, Docker)
```

**Generated files**: never edit by hand; change the source and regenerate. `templates/feanor.schema.json` (`make schema`, from `templates.Manifest`); `internal/templatise/gitleaks.json` and `gitleaks.LICENSE` (`make secret-rules`).

## Decisions (don't relitigate without asking)

- **Go**, MCP Go SDK v1.8.x. TypeScript only for future MCP Apps bundles.
- **Templates**: `text/template` + Sprig's hermetic functions (less `templates.notHermetic`, size-building ones bounded; `TestFuncsAreReviewed` lists all) + `goinitialisms`, all from `templates.Funcs()`, the one map used by server, CLI and templatise. A new function needs every server upgraded before templates use it. No Jinja. Only `.tmpl` files render (suffix stripped); the rest copy verbatim, so `${{ }}` needs no escaping. Paths may contain `{{ }}`. `conditions` in `feanor.yaml` (`feanor.json` still read) include or skip files. Guide: `docs/templates.md`.
- **Deterministic rendering.** Never add non-hermetic functions. Previews are stored (`internal/preview`): `preview_id` keys an immutable record of the build (repository, manifest digest), inputs and destination, in the database when there is one, so any replica can create it, for an hour (a download link: its lifetime). `create_project` re-renders and refuses if the digest changed.
- Every project gets `.feanor/answers.json` (template, version, digest, inputs), for upgrades and rediscovery.
- **Storage**: Postgres (CloudNativePG in-cluster); `DATABASE_URL` unset → in memory.
- **Migrations**: goose v3, `internal/catalog/postgres/migrations/NNNNN_name.sql`, applied by every replica on start under an advisory lock. Forward-only: no Down, never edit an applied one (`TestMigrationFiles`).
- **No Kubernetes API**: no CRDs, client-go or service account token. Configuration is files (ConfigMaps in-cluster).
- **OCI for anything authored.** `templates.Source` is the seam: `oci.Source` serves packages; `DirSource` is unsigned local dev, allowed only over stdio or loopback (or `--allow-local-on-network`). The image holds no templates. Signing is optional: verify against `--trust-policy` (Sigstore) or serve unverified with an explicit `--allow-unsigned`.
  - **The list of packages** is append-only revisions in Postgres (the default with `DATABASE_URL` and no source flag; `feanor packages`, `templates push --publish`) or a packages file (`--packages`, references optionally pinned by digest, promoted by GitOps). `deploy/k8s` seeds the database from a ConfigMap (`packages import --if-empty`).
  - Either list is checked on request, at most every few seconds; a broken edit or unreadable database keeps the last good set. Only the database's list may hold several versions of a template, one the default.
  - The server resolves each reference to a digest and verifies and pulls that digest itself (no image volumes: a pod's are fixed at start, and one failed pull blocks it), into its disk cache (a temporary one with `--no-cache`), which every package's files are read from: memory holds manifests and digests, and files only while a request holds them. A reference is resolved once, when listed; the database's list pins each to the digest recorded at write, so a moved tag changes nothing.
- **Template identity**: `Template.Digest` is the content digest, whatever the source. The manifest digest (what cosign signs) sits beside it in `Template.Origin` and the audit event. A manifest's `name` must match its repository's last path segment.
- **No authn/authz in the MVP.** Identity goes through `principal.Resolver`; tools never read credentials. HTTP is never public: loopback by default, cross-origin requests refused, answers only loopback names, `--public-url`'s host and `--allowed-host`. Repos are created with one token (personal locally, a bot in-cluster).
- **Out of scope for v1**: operational actions, approvals, a policy engine, scorecards.

## Conventions

### General

- Standard library first; a dependency must clearly pay for itself (`go list -deps ./cmd/feanor`).
- Interfaces live with their consumer; keep them small.
- **Functional core, imperative shell** where feasible: decisions are pure functions over plain values; effects (git, files, network, clocks, output) sit in a thin shell. Test the core directly, without fakes; the shell with a few end-to-end cases. Examples: `internal/templatise` (shell: `select.go`, `write.go`), `internal/templates/oci` (`state.go` decides, `Source` acts).
- Search for an existing helper (this package, then `internal/`) before writing one.
- Log with `log/slog` to stderr only: stdout is the MCP stream under stdio.
- `make lint` must pass; depguard enforces the boundaries above. A `//nolint` names the linter and a reason.

### Go

- Modern standard library (`slices`, `maps`, `strings.Cut*`, `for i := range n`, `min`/`max`); `modernize` flags the rest.
- `errors.Is`/`errors.As`, never string matching (except an upstream with nothing better, say so); wrap with `%w`.
- Magic numbers get a named constant or a comment saying where they come from.
- Three or more return values usually want a struct.
- Work that must outlive the caller (audit writes, cleanup): `context.WithoutCancel(ctx)` plus its own `context.WithTimeout`.

### Comments

For a future reader with only this repository: why, not what; the invariant relied on; one or two lines. No history or references to conversations or plans (commit messages hold those). Fix or delete comments your change made wrong.

### MCP tools

- Handler errors reach the agent: make them actionable (what to fix, which tool to call). `templates.InputError` lists every problem at once.
- Errors may quote upstream messages, never credentials, tokens or connection strings.
- Outputs are typed structs: snake_case, stable names, no nil slices. e2e decodes by wire name.
- **Bound everything a caller controls**: list limits (`catalog.Filter.EffectiveLimit`), inline sizes (key files ≤ 4 KiB), outbound retries and timeouts.

### Security

- Filesystem access through `os.Root` scoped to the directory, never prefix checks on joined paths.
- What renders is what the digest covers: a directory's templates are read once into memory (`templates.LoadDir`); a package's files are read from the disk cache for each `Get` or `GetBuild` (shared by requests at the same time), every blob checked against its digest and the files against the content digest.
- Validate and bound every input at the boundary (`templates.MaxStringInput`). Inputs are data, never template code.
- No credential over plain HTTP to a non-loopback host.
- Text others wrote (a template's author, a repository's editors) goes out through `untrusted.Text`/`Line`/`Value`, bounded, with its output field's `jsonschema` saying it is data; `templates.Check` refuses hidden characters in a manifest. `create_project` asks the user directly (an MCP input request) when their client can; keep any new action with outside effects behind the same.

### Database

- No queries in loops: batch, or `= ANY($1)`.
- Paged or limited queries end `ORDER BY` with a unique column.
- Queries run in a transaction, on the transaction.

### Compatibility

Two replicas in-cluster: a rolling deploy runs old and new side by side, and a rollback keeps the newer schema.

- Migrations work with the previous binary: add columns nullable or defaulted; rename or drop a release later (expand, then contract).
- Existing data keeps working: before tightening validation, check existing templates and rows, and say in the commit what breaks.
- `preview_id` is versioned by prefix (`pv3_`: a stored preview's key). A format change bumps it; old IDs fail with "preview again".
- Tool names and output fields are an API: add, never rename or remove.

## Testing

Tests must be able to fail: distinct values per case, negative cases, the production code path. When unsure a test catches the bug, break the code and watch it fail.

- Table-driven, with testify: `require` for what the test can't continue past, `assert` otherwise, expected first, and a message naming the case or step when it isn't obvious. `testifylint` enforces the rest; never `require` in a goroutine.
- Timing-dependent tests run under `testing/synctest`, not real sleeps or polling.
- Core packages without the SDK, Postgres or network (`httptest`, `MemoryStore`).
- Docker only in `e2e/`, a fresh database per test (`newDB(t)`).
- SQL, migrations, tool inputs/outputs and the create flow need e2e coverage; a new tool needs an e2e test through the binary.
- A bug fix comes with a test that fails without the fix: run it against the old code and say so.

### Run it like a user

Passing tests don't show the change does what was meant. For a change an agent or developer would notice (a tool, prompt, flag, template or the create flow), run it: `make run-http` or `make dev`, then call the tools over MCP (an MCP client, or `feanor` registered with `claude mcp add` as above) and walk the path a developer would: `list_templates`, `preview_project`, `create_project`. Reproduce a bug before the fix and confirm it's gone after. A template change: `feanor templates validate` and `templates render` with real inputs.

What counts as proof, for the commit body or PR: the failing-then-passing test for a bug; the tool call and its output for a tool change; the rendered files for a template change. "Tests pass" or "the code looks right" is not proof.

## Ask first

These are public or hard to undo. Prepare them; do them only when the user asks or approves this one:

- Pushing, opening, closing or merging a PR, force-pushing, and comments or reviews on GitHub.
- Tags (a `v*` tag releases and signs), `templates push` to a registry others pull from, and `feanor packages` edits against a shared database.
- Anything against a cluster other than a throwaway one (k3d) the user confirmed, including `kubectl`/`oc` applies and deletes and cluster teardown.
- Changes that break callers: renaming or removing a tool, output field, flag or env var, or tightening validation existing templates or rows fail. Say what breaks in the commit and PR.

## Commits and PRs

Work on a branch. [Conventional Commits](https://www.conventionalcommits.org/): `type(scope): summary`, type one of `feat fix refactor test docs build ci chore`, scope the package or area; breaking changes get `!` and a `BREAKING CHANGE:` footer. One change per commit; the body says what, why and how it was verified (the proof above). A PR title follows the same format; its description says what, why and how verified, and stays accurate as review changes the code.

No invented links, quotes, flags or functions in docs, comments, commits or PRs: check each one exists.

## After changing X, also do Y

| You changed | Then |
| --- | --- |
| The schema | A new migration; `make test-e2e` |
| SQL in `catalog/postgres` | Same behaviour in `MemoryStore` (`catalog.Filter.Matches`); `make test-e2e` |
| A tool, its inputs or outputs | `docs/reference.md` tools table; e2e decode structs (`e2e/mcp_test.go`) |
| A prompt | `docs/reference.md` prompts table; an e2e test through the binary |
| Manifest format or template rules | `docs/templates.md`; `templates.Check` if `validate` should catch it; `make schema` and a `TestSchemaAgreesWithLoader` case if `templates.Manifest` changed |
| A flag or env var | `docs/reference.md` flags and environment tables, `cmd/feanor/main.go`'s doc comment, `serve`'s help; `deploy/k8s/feanor.yaml` and the `Dockerfile` CMD if in-cluster needs it |
| A bundled template | Bump its `version` (earlier previews stop being creatable); `feanor templates validate` |
| Dependencies | `make tidy` (all three modules) |
| The Go version | `go.mod` in all three modules, the `Dockerfile` base image tag and digest (`docker buildx imagetools inspect golang:<version>`), `docs/development.md` |
| `README.md`'s quick start | Keep each runnable shell block marked `<!-- readme-test: NAME -->`; `TestReadme` (`e2e/readme_test.go`) runs them, so a new block needs a step there |
| Architecture or a design decision | This file, `docs/design.md` and the design doc it changes |

## Before you finish

- [ ] `make lint` and `make test` pass; `make test-e2e` too when touching `catalog`, `mcpserver`, `cmd/feanor` or the create flow
- [ ] New code has tests that can fail; a bug fix's test failed without the fix
- [ ] A change users notice was run like a user, and the proof is in the commit body
- [ ] The table above is done
- [ ] New comments explain why, without history

A failing test in code you didn't touch: carry on, tell the user, and resolve it before calling the task done.

After a task that produced a diff, ask once whether to run `/code-review`. Never run it unasked; skip it for read-only work or once declined.

## Next steps (build order)

1. **OCI template source**: done (packages from the database list, a packages file or `--template-ref`; Sigstore verification; `list_templates` reports the revision and why a list is empty; the database list's non-default versions load on first request). Later: evicting idle versions, per-package state through MCP, key-based signatures, overlay `base`, a signed CI run proving keyless verification.
2. **GitHub polish**: branch protection, team permissions from `owner`, a GitHub App token.
3. **Discovery**: done (claims, resolution, the GitHub connector). Next: team owners (GitHub Teams), `catalog-info.yaml`, then GitLab.
4. **Drift and upgrades**: `propose_upgrade` re-renders old and new versions with stored inputs and opens the diff as a PR. Needs each project's package repository and manifest digest stored (catalog and/or `answers.json`) to fetch the old build.
5. **MCP Apps** (template picker, project list) and the tasks extension for long creates.
6. **Auth**: an OAuth-backed `principal.Resolver`; repos created as the caller.
