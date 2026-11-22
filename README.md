# Forge

An AI-native internal developer portal whose main interface is MCP. Ask your agent for a new service; Forge previews it from a standard template, creates the repo when you confirm, and keeps a catalog of what it created.

> Status: early MVP scaffold. No authentication yet: run it locally, or in-cluster without public exposure.

## Quick start

Requires Go 1.27+.

```sh
go mod tidy
make test
```

See [Development](#development) for the e2e tests and linting.

### Use it from Claude Code (local, no tokens)

```sh
make build
claude mcp add --transport stdio forge -- \
  "$PWD/bin/forge" serve --templates "$PWD/templates" --out "$PWD/out"
```

Then ask: *"Create a new Go service called billing-api owned by payments."* Forge lists templates, shows a preview, and after you confirm writes the project to `./out/billing-api`.

### Create real GitHub repos

```sh
export GITHUB_TOKEN=...   # needs permission to create repos in the org
claude mcp add --transport stdio --env GITHUB_TOKEN="$GITHUB_TOKEN" forge -- \
  "$PWD/bin/forge" serve --templates "$PWD/templates" --provider github --github-org your-org
```

### Persist the catalog

```sh
export DATABASE_URL=postgres://forge:forge@localhost:5432/forge
```

Without `DATABASE_URL` the catalog is in memory and is lost on restart.

With it, Forge applies any pending schema migrations on start ([goose](https://github.com/pressly/goose), embedded in the binary). Several replicas can start at once: a Postgres advisory lock lets one migrate while the others wait.

## Tools

| Tool | Purpose |
| --- | --- |
| `list_templates` | Standard templates and their inputs |
| `preview_project` | Render a template; returns repo settings, files, key files and a `preview_id`. Writes nothing |
| `create_project` | Create the repo from a `preview_id` and register it |
| `list_projects` | Filter the catalog by owner, template, template version or name |
| `get_project` | One project, with the template version and inputs it came from |
| `get_context_for` | Map a repo URL, git remote (https, ssh or `git@host:owner/repo`), `owner/repo` or name to its project and owner |

## Writing a template

```
templates/my-template/
  forge.json        name, version, inputs, repo settings, conditions
  files/            project files; *.tmpl files are rendered, others copied verbatim
```

Templates use Go `text/template` with [Sprig](https://pkg.go.dev/github.com/Masterminds/sprig/v3)'s hermetic functions. See `templates/go-service` for a complete example.

- `version` must be semver (`1.2.0`; a leading `v` is optional).
- Several versions of a template can sit side by side in different directories. `name@version` picks one exactly; a bare `name` picks the highest stable version.
- Symlinks under a template are rejected: the template digest must cover everything that gets rendered.
- A template that fails to load is left out of `list_templates`; asking for it by name returns the load error.
- String inputs are single-line and at most 1 KiB. Rendered paths may not enter `.git`.
- Never declare an input for a secret: inputs are stored in the catalog and committed to `.forge/answers.json` in every generated repo.

## Commands and flags

```sh
forge serve [flags]   # run the MCP server
forge version
```

`forge serve` flags:

| Flag | Default | |
| --- | --- | --- |
| `--transport` | `stdio` | `stdio` or `http` (Streamable HTTP at `/mcp`) |
| `--addr` | `127.0.0.1:8080` | listen address for `http`; `:8080` listens on all interfaces (as in the container image) |
| `--templates` | `./templates` | template directory |
| `--allow` | | template allow-list, comma-separated or repeated |
| `--provider` | `local` | `local` (writes to `--out`) or `github` |
| `--out` | `./out` | output directory for `local` |
| `--github-org` | | org for `github`; empty uses the token's user |
| `--github-api` | `https://api.github.com` | set for GitHub Enterprise; must be `https` (`http` only for localhost) |

Environment: `DATABASE_URL` (Postgres catalog; unset keeps it in memory) and `GITHUB_TOKEN` (for `--provider github`).

## Development

| Command | |
| --- | --- |
| `make test` | Unit tests. Hermetic: no Docker, network or Postgres |
| `make test-e2e` | Needs Docker. Starts Postgres with [testcontainers](https://golang.testcontainers.org/), tests the store and migrations, and drives the built `forge` binary over MCP (stdio and HTTP) |
| `make lint` | [golangci-lint](https://golangci-lint.run/) v2 with `.golangci.yml`, over both modules |
| `make fmt` | gofmt + goimports |

The e2e tests live in `e2e/`, a separate Go module, so testcontainers stays out of the main `go.mod`.

Schema changes go in a new file in `internal/catalog/postgres/migrations/` (`00002_<name>.sql`, starting with `-- +goose Up`). Migrations are forward-only: no Down sections, and never edit one that has been applied.
