# Forge

An AI-native internal developer portal whose main interface is MCP. Ask your agent for a new service; Forge previews it from a standard template, creates the repo when you confirm, and keeps a catalog of what it created.

> Status: early MVP scaffold. No authentication yet: run it locally, or in-cluster without public exposure.

## Quick start

Requires Go 1.25+.

```sh
go mod tidy
make test
```

### Use it from Claude Code (local, no tokens)

```sh
make build
claude mcp add --transport stdio forge -- \
  "$PWD/bin/forge" -templates "$PWD/templates" -out "$PWD/out"
```

Then ask: *"Create a new Go service called billing-api owned by payments."* Forge lists templates, shows a preview, and after you confirm writes the project to `./out/billing-api`.

### Create real GitHub repos

```sh
export GITHUB_TOKEN=...   # needs permission to create repos in the org
claude mcp add --transport stdio --env GITHUB_TOKEN="$GITHUB_TOKEN" forge -- \
  "$PWD/bin/forge" -templates "$PWD/templates" -provider github -github-org your-org
```

### Persist the catalog

```sh
export DATABASE_URL=postgres://forge:forge@localhost:5432/forge
```

Without `DATABASE_URL` the catalog is in memory and is lost on restart.

## Tools

| Tool | Purpose |
| --- | --- |
| `list_templates` | Standard templates and their inputs |
| `preview_project` | Render a template; returns repo settings, files, key files and a `preview_id`. Writes nothing |
| `create_project` | Create the repo from a `preview_id` and register it |
| `list_projects` | Filter the catalog by owner, template, template version or name |
| `get_project` | One project, with the template version and inputs it came from |
| `get_context_for` | Map a repo URL or name to its project and owner |

## Writing a template

```
templates/my-template/
  forge.json        name, version, inputs, repo settings, conditions
  files/            project files; *.tmpl files are rendered, others copied verbatim
```

Templates use Go `text/template` with [Sprig](https://pkg.go.dev/github.com/Masterminds/sprig/v3)'s hermetic functions. See `templates/go-service` for a complete example.

## Flags

| Flag | Default | |
| --- | --- | --- |
| `-transport` | `stdio` | `stdio` or `http` (Streamable HTTP at `/mcp`) |
| `-addr` | `:8080` | listen address for `http` |
| `-templates` | `./templates` | template directory |
| `-allow` | | comma-separated template allow-list |
| `-provider` | `local` | `local` (writes to `-out`) or `github` |
| `-out` | `./out` | output directory for `local` |
| `-github-org` | | org for `github`; empty uses the token's user |
| `-github-api` | `https://api.github.com` | set for GitHub Enterprise |
