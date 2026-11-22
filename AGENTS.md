# Forge

Forge is an open-source, AI-native internal developer portal whose primary interface is an MCP server. v1 does two jobs:

1. **Create a project from a standard template** (preview, confirm, create repo, register).
2. **List the projects in the organisation** (a thin catalog, filled by projects Forge creates; discovery of existing repos comes next).

Design doc: https://claude.ai/artifact/2CEsNUgWmCnB56NQzjuHbh (summary in `docs/design.md`). Read it before making architectural changes.

## Primary user

The developer starting a project. Success = from "I need a new service" to a working repo, registered in the catalog, in one short conversation with their agent. Optimise for that path first.

## Layout

```
cmd/forge/                 main: flags, wiring, stdio or Streamable HTTP transport
internal/templates/        manifest parsing, input validation, deterministic rendering, template sources
internal/scaffold/         the use case: ListTemplates, Preview, Create
internal/catalog/          Project, Store interface, MemoryStore, audit events
internal/catalog/postgres/ Postgres Store (pgx); goose migrations in migrations/, embedded and applied on start
internal/gitprovider/      Provider interface; Local (writes to ./out) and GitHub (REST, stdlib only)
internal/principal/        identity seam; StubResolver for the MVP
internal/mcpserver/        the ONLY package importing the MCP SDK; tool definitions and DTOs
templates/                 bundled example templates (one per directory)
deploy/k8s/                minimal in-cluster manifests
e2e/                       separate Go module: Docker-backed tests (testcontainers Postgres, the forge binary over MCP stdio and HTTP)
```

Dependency direction: `mcpserver` → `scaffold` → `templates`, `catalog`, `gitprovider`, `principal`. Core packages must not import the MCP SDK.

## Commands

```sh
go mod tidy                 # first run: resolves and verifies deps, writes go.sum
make test                   # go test ./... (hermetic: no Docker, network or Postgres)
make test-e2e               # needs Docker: Postgres store tests and the full create flow through bin/forge
make lint                   # golangci-lint (.golangci.yml) over both modules; `make fmt` applies gofmt + goimports
make run                    # stdio server with local provider and in-memory catalog
make run-http               # Streamable HTTP on :8080/mcp
make build && claude mcp add --transport stdio forge -- "$PWD/bin/forge" -templates "$PWD/templates" -out "$PWD/out"
```

## Decisions already made (don't relitigate without asking)

- **Go**, MCP Go SDK v1.8.x (`github.com/modelcontextprotocol/go-sdk/mcp`). TypeScript only for future MCP Apps UI bundles.
- **Templates**: Go `text/template` + **Sprig hermetic** functions (`sprig.HermeticTxtFuncMap()`). No Jinja. Only files ending `.tmpl` are rendered (suffix stripped); everything else is copied verbatim, so `${{ }}` in GitHub Actions needs no escaping. Paths may contain `{{ }}`. `conditions` in `forge.json` include or skip files.
- **Rendering must stay deterministic.** Previews are stateless: `preview_id` encodes template name, version, digest and inputs; `create_project` re-renders and refuses if the digest changed. Never add non-hermetic functions.
- Every generated project gets `.forge/answers.json` (template, version, digest, inputs). It powers upgrades and rediscovery.
- **Storage**: Postgres (CloudNativePG in-cluster). `DATABASE_URL` unset → in-memory store for local dev.
- **Migrations**: goose v3, SQL files in `internal/catalog/postgres/migrations/` (`NNNNN_name.sql`), applied by every replica on start under a Postgres advisory lock. Forward-only: no `-- +goose Down`, and never edit an applied migration; add a new one. `TestMigrationFiles` enforces the naming and Up-only rules.
- **OCI for anything authored** (templates, later policies/prompts). `templates.Source` is the seam; `DirSource` is the MVP, an OCI source is next.
- **No authn/authz in the MVP.** All identity goes through `principal.Resolver`; tools never read credentials. The HTTP endpoint must not be exposed publicly. Repos are created with one configured token (personal locally, bot in-cluster).
- **Out of scope for v1**: operational actions (restart, scale, provision DBs), approvals, policy engine, scorecards.

## Conventions

- Standard library first; add a dependency only when it clearly pays for itself.
- Errors returned from tool handlers become MCP tool errors the agent reads, so make them actionable (say what to fix or which tool to call). `templates.InputError` lists every problem at once.
- Tool outputs are structured (typed Out structs). Keep field names snake_case and stable; avoid nil slices in outputs.
- Interfaces live with their consumer; keep them small.
- Table-driven tests; core packages are tested without the SDK, Postgres or network (`httptest` for GitHub). Anything needing Docker goes in `e2e/`, whose own `go.mod` keeps testcontainers out of the main module.
- Log to stderr only: stdout is the MCP stream under stdio.
- `make lint` must pass. depguard enforces the SDK and Docker boundaries above. A `//nolint` needs a specific linter and a reason.

## Next steps (in build-plan order)

1. **OCI template source**: `templates.Source` backed by oras-go; verify cosign signatures; resolve tags to digests; cache by digest. Then a `Package` CRD + small operator.
2. **GitHub polish**: branch protection, team permissions from the `owner` input, a GitHub App token source.
3. **Discovery**: a GitHub/GitLab connector that imports existing repos (read `.forge/answers.json` when present), the claims model (source, observed_at, confidence), `search`, richer `get_context_for`.
4. **Drift and upgrades**: `propose_upgrade` (re-render old and new versions with stored inputs, open the diff as a PR).
5. **MCP Apps** UI resources (template picker form, project list) and the tasks extension for long creates.
6. **Auth**: an OAuth-backed `principal.Resolver`; create repos with the caller's identity.
