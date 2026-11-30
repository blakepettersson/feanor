# Development

Working on Feanor itself. Contributors and agents should read [AGENTS.md](../AGENTS.md) first: the layout, the decisions already made, and the conventions.

## Build and test

Requires Go 1.27.4+ (an older Go fetches it on its own, with the default `GOTOOLCHAIN=auto`).

```sh
go install github.com/blakepettersson/feanor/cmd/feanor@latest   # just the binary, from source (reports version "dev")

git clone https://github.com/blakepettersson/feanor && cd feanor
make build                # bin/feanor
claude mcp add --transport stdio feanor -- "$PWD/bin/feanor" serve --templates "$PWD/templates" --out "$PWD/out"
```

| Command | |
| --- | --- |
| `make test` | Unit tests. Hermetic: no Docker, network or Postgres |
| `make test-e2e` | Needs Docker. Starts Postgres with [testcontainers](https://golang.testcontainers.org/), tests the stores and migrations, and drives the built `feanor` binary over MCP (stdio and HTTP) |
| `make lint` | [golangci-lint](https://golangci-lint.run/) v2 with `.golangci.yml`, over both modules |
| `make fmt` | gofumpt + goimports |
| `make schema` | regenerate `templates/feanor.schema.json` from `templates.Manifest` |
| `make release-snapshot` | The release build: [goreleaser](https://goreleaser.com), at the version `tools/go.mod` pins (run with `go tool`), into `dist/` without publishing or signing; refuses an existing `dist/` |

The e2e tests live in `e2e/`, a separate Go module, so testcontainers stays out of the main `go.mod`.

Schema changes go in a new file in `internal/catalog/postgres/migrations/` (the next number, `NNNNN_<name>.sql`, starting with `-- +goose Up`). Migrations are forward-only: no Down sections, and never edit one that has been applied.

## Local harness

`make dev` (`tilt up`, needs [Tilt](https://tilt.dev)) runs Feanor the way it runs in a cluster, but as local processes and without Docker:

- **An in-memory OCI registry** on `localhost:5001` holds the bundled templates as packages tagged `dev`, and any you push yourself (`feanor templates push DIR localhost:5001/feanor/NAME:dev --packages .dev/packages.yaml`, which lists it too).
- **Feanor** runs as a local binary with `--packages .dev/packages.yaml` (or the database's package list, with `FEANOR_DEV_LIST=database`) and `--allow-unsigned`, serving MCP at `http://127.0.0.1:8090/mcp` with the client provider (download links, as a server on another machine gives). The catalog is in memory unless `FEANOR_DEV_DB` says otherwise (below).

Editing Go code rebuilds and restarts Feanor; editing a template re-pushes it, and Feanor serves the new build within seconds. Point an MCP client at it with `claude mcp add --transport http feanor-dev http://127.0.0.1:8090/mcp`. `FEANOR_DEV_ADDR` and `FEANOR_DEV_REGISTRY_PORT` move the ports. `make dev-down` stops it. Other switches:

| Variable | Effect |
| --- | --- |
| `FEANOR_DEV_PROVIDER=local` | write projects to `.dev/out` instead of handing back a download link |
| `FEANOR_DEV_PACKAGES=release` | serve a release's `packages.yaml` (`FEANOR_DEV_RELEASE=v0.1.2`, default the latest; downloaded with `gh`): the published packages on GHCR, pulled anonymously as a cluster does |
| `FEANOR_DEV_DB=container` | keep the catalog in Postgres in Docker (`127.0.0.1:5433`, `FEANOR_DEV_DB_PORT` to move it; user, password and database `feanor`), the version the e2e tests use. Its data lives in the `feanor-dev-pgdata` volume, so it survives restarts; the manual `db-reset` resource empties it and restarts Feanor. `docker volume rm feanor-dev-pgdata` after `make dev-down` removes it |
| `FEANOR_DEV_DB=host` | keep the catalog in your own Postgres at `DATABASE_URL` (the default when that is set). Feanor verifies TLS unless the URL says otherwise, so a local one without TLS needs `?sslmode=disable` |
| `FEANOR_DEV_LIST=database` | serve the package list in the catalog's database instead of `.dev/packages.yaml`, as a cluster does; needs `FEANOR_DEV_DB=container` or `host`. The dev templates are pushed with `--publish` (a revision whenever a template's build changes), a release's `packages.yaml` is imported, and `db-reset` lists them again. `DATABASE_URL=… feanor packages history` shows the revisions |
| `FEANOR_DEV_VERIFY=1` | with `release`: check `packages.yaml` with cosign and serve with `deploy/k8s`'s trust policy, so Feanor verifies every package's signature, as in-cluster (unsigned ones, your own included, are refused) |

## Releases

Before tagging, set the new version in the install and deploy examples (`v=…` in `README.md` and `docs/reference.md`; `TestReadme` checks they agree), in the commit the tag points at, so the docs at that tag name it. Pushing a version tag on `main` (`git tag v0.4.0 && git push origin v0.4.0`) then runs `.github/workflows/release.yml`:

1. `make test`.
2. The bundled templates are pushed to `ghcr.io/blakepettersson/feanor-templates/<name>`, each under its own `version`, and signed keyless with [cosign](https://docs.sigstore.dev/) by the release workflow, unless that workflow signed the same digest before. A template whose files changed without a version bump is refused, which stops the release before the GitHub release is made (templates pushed earlier in that run stay pushed and signed; a later tag pushes them again unchanged).
3. [goreleaser](https://goreleaser.com) (`.goreleaser.yaml`) builds the binaries, writes `checksums.txt` and signs it the same way, and publishes a GitHub release with them and `packages.yaml`: a packages file listing the templates, pinned to the digests just signed, with its own signature bundle.

A tag with a suffix (`v0.4.0-rc.1`) makes a pre-release; the template versions it publishes are released like any other, so a later fix needs another version bump. GHCR makes a new package private: after a template's first release, make it public once in its package settings, so servers can pull it without credentials. Protect `v*` tags with a repository ruleset too: the trust policy `deploy/k8s` ships accepts whatever `release.yml` signs on any `v*` tag, so whoever can push one can sign packages servers trust.

Installing a release, and deploying its templates to a cluster, are in the [reference](reference.md#installing-a-release).
