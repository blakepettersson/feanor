# Feanor

An AI-native internal developer portal whose main interface is MCP. Ask your agent for a new service; Feanor previews it from a standard template, creates the repo when you confirm, and keeps a catalog of what it created.

> Status: early MVP scaffold. No authentication yet: run it locally, or in-cluster without public exposure.

## Quick start

Requires Go 1.27.4+ (an older Go fetches it on its own, with the default GOTOOLCHAIN=auto).

```sh
go mod tidy
make test
```

See [Development](#development) for the e2e tests and linting.

### Use it from Claude Code (local, no tokens)

```sh
make build
claude mcp add --transport stdio feanor -- \
  "$PWD/bin/feanor" serve --templates "$PWD/templates" --out "$PWD/out"
```

Then ask: *"Create a new Go service called billing-api owned by payments."* Feanor lists templates, shows a preview, and after you confirm writes the project to `./out/billing-api`.

### Create real GitHub repos

```sh
export GITHUB_TOKEN=...   # needs permission to create repos in the org, push their files, and read and grant access to its teams (classic: repo, read:org; fine-grained: owned by the org with access to all repositories, Administration and Contents write, org Members read)
claude mcp add --transport stdio --env GITHUB_TOKEN="$GITHUB_TOKEN" feanor -- \
  "$PWD/bin/feanor" serve --templates "$PWD/templates" --provider github --github-org your-org
```

### Persist the catalog

```sh
export DATABASE_URL='postgres://feanor:feanor@localhost:5432/feanor?sslmode=disable'
```

Without `DATABASE_URL` the catalog is in memory and is lost on restart. Feanor connects with TLS and checks the server's certificate (`sslmode=verify-full`) unless the URL or `PGSSLMODE` sets `sslmode`, or a pg service is named (`PGSERVICE`, `service=`), whose file should then set `sslmode` (left unset there, `PGSSLMODE` applies, or else pgx's default `prefer`, which checks no certificate); a local Postgres without TLS needs `sslmode=disable`, as above. For a server with a private CA (CloudNativePG's), add `sslrootcert=<path to ca.crt>`, as `deploy/k8s` does.

With it, Feanor applies any pending schema migrations on start ([goose](https://github.com/pressly/goose), embedded in the binary). Several replicas can start at once: a Postgres advisory lock lets one migrate while the others wait.

### Discover existing repositories

```sh
export FEANOR_DISCOVERY_TOKEN=...   # read-only: fine-grained, owned by the org, Metadata and Contents read on all repositories
feanor serve --discover github,org=acme,org=acme-labs   # scans now, then every 30m (--discover-interval)
feanor discover github,org=acme                         # or one scan into DATABASE_URL's catalog, then exit
```

Discovery lists every repository in the orgs and records what GitHub says about each (name, URL, description, language, topics, archived) as claims, beside what Feanor itself recorded, so `list_projects` and `get_context_for` know the repositories that already exist. For each repository whose default branch moved since the last scan, it also reads `.feanor/answers.json` (the template, version and inputs, which outrank what Feanor recorded at creation, so an upgrade merged in the repository shows) and `CODEOWNERS` (its catch-all rule as the owner, and every rule for owners by path; a team of the scanned org by its bare name, `@acme/payments` as `payments`). A repository pushed from a client provider's delivery claims its draft when its `answers.json` matches, so `link_repo` isn't needed. A repository Feanor created is matched to its project, a rename keeps the project, and one missing from two complete scans in a row is marked gone and hidden, never deleted. Forks are left out unless `forks=true`; private repositories are included unless `private=false`, and every caller sees what the token sees, so keep the endpoint internal. With Postgres one replica scans at a time; in memory, the first scan after each start rebuilds the catalog.

## Tools

| Tool | Purpose |
| --- | --- |
| `list_templates` | Standard templates and their inputs: one entry per version, each template's `default` (what a bare name gets) first. From the database's list, a version that isn't its template's default has `loaded: false` (no digest or inputs yet) until a request names it (`name@version`), which loads it. When the server serves the package list in its database, `package_list_revision` is the revision served (`feanor packages history` describes it). With a package list (in the database or a `--packages` file), an empty list comes with a `note` saying why (a list naming no packages, its templates still loading, failed to load or not allowed, or the list unreadable) |
| `list_providers` | Where projects can be created (each `--provider`), default first |
| `preview_project` | Render a template (`name`, `name@version`, or `name@sha256:…` with the digest from `list_templates`) for a `provider` (default: the first) and, for a local or client one, a `directory` (the parent: the project goes in a `<repo name>` subdirectory of it); returns repo settings, the destination, warnings, files, key files, `archive_digest` (client provider) and a `preview_id`, creatable for an hour. Creates nothing; the preview itself is stored, so any replica can create it |
| `create_project` | Create the repo from a `preview_id` and register it; `warnings` lists anything not applied (team access in a user account or with the local provider). A client provider returns no `project`, but `download_url` (single use), `archive_digest`, `command` (run it on the caller's machine: download, check, unpack, commit) and `expires_at`; the completed download registers the project as a draft (`state: client`, no `repo_url`) |
| `list_projects` | Search the catalog (`query`: every word in the name, description, language, owner or a topic) and filter by owner, template, template version, language or name. Drafts show `state: client` and `draft_expires_at` |
| `link_repo` | Claim a draft once it's pushed: records its `repo_url`. When a configured provider can read the repository, its `.feanor/answers.json` must match (`verified`); otherwise the URL is recorded as given, and `note` says so |
| `get_project` | One project, with the template version and inputs it came from, each source's claims about it, and where sources disagree on owner or template |
| `get_context_for` | Map a repo URL, git remote (https, ssh or `git@host:owner/repo`), `owner/repo` or name to its project and owner; with `path`, that file's owners by `CODEOWNERS` |
| `templatise_instructions` | The steps for making a template from an existing project (`instructions`): the `templatise` prompt's text, as a tool, since an agent can't start a prompt itself. Optional `source` and `name` |

## Prompts

| Prompt | Purpose |
| --- | --- |
| `templatise` | Walks the agent through making a template from an existing project with the `feanor` CLI on the user's machine: installing the CLI at the server's version (from the release, checked against its signed checksums) if needed, choosing inputs (`--replace`, or `--input` for one with no value in the project), `templates init`, leaving files out with `--exclude`, fixing leaks with `--spelling` / `--keep` / `--literal`, finishing the manifest, `render --compare`, and publishing with `push --packages`. Arguments: `source` (a directory or git URL) and `name`, both optional. Agents get the same text from the `templatise_instructions` tool |

## Writing a template

```
templates/my-template/
  feanor.yaml        name, version, inputs, repo settings, conditions
  files/            project files; *.tmpl files are rendered, others copied verbatim
```

```sh
feanor templates validate ./templates                                  # check every template
feanor templates render templates/go-service --set name=demo --set owner=platform --out ./out
```

**[docs/templates.md](docs/templates.md)** is the full guide: the manifest reference, the template language, validating and rendering, versions and publishing. `templates/go-service` and `templates/python-service` are complete examples.

## Commands and flags

```sh
feanor serve [flags]                     # run the MCP server
feanor discover CONNECTOR...             # scan git hosts once into the Postgres catalog (DATABASE_URL), e.g. github,org=acme
feanor templates validate [DIR...]       # check templates (see docs/templates.md)
feanor templates render DIR --set k=v    # render one with inputs
feanor templates render DIR --set k=v --compare SRC  # check it reproduces SRC, the project it came from
feanor templates init SRC OUT --name N --replace VALUE=INPUT  # make a template from an existing project
feanor templates schema                  # JSON Schema for feanor.yaml (editor completion)
feanor templates push DIR REF            # publish one as an OCI template package (--publish: add it to the database's package list)
feanor packages import FILE [--if-empty] # replace the package list in Postgres (DATABASE_URL) with a packages file's
feanor packages add REF                  # add a version of a template, as its default
feanor packages remove NAME[@VERSION]    # revoke a version, or a whole template, at once
feanor packages default NAME VERSION     # point a template's default at another listed version
feanor packages list|history|export      # the list now (or --revision N), its revisions, or it as a packages file
feanor packages rollback N               # write a revision restoring revision N's list
feanor version
```

`feanor serve` flags:

| Flag | Default | |
| --- | --- | --- |
| `--transport` | `stdio` | `stdio` or `http` (Streamable HTTP at `/mcp`). Over HTTP there is no authentication yet: a caller may name itself for the audit log and the projects it creates with an `X-Feanor-User` header holding a login or email (letters, digits and `._@+-`, at most 128 bytes); any other value is ignored, and the caller is `anonymous` |
| `--addr` | `127.0.0.1:8080` | listen address for `http`; `:8080` listens on all interfaces (as in the container image), which a template directory and `local` providers allow only with `--allow-local-on-network` |
| `--templates` | `./templates` | template directory: a local, unsigned dev mode, allowed over `stdio` or on a loopback `--addr` (or with `--allow-local-on-network`); a server others reach serves packages. The default without `DATABASE_URL`: with it, and no source flag, templates come from the package list in the database (needs `--trust-policy` or `--allow-unsigned`), checked for a new revision when a request needs templates, at most every 3s |
| `--packages` | | packages file listing the OCI template packages to serve instead of `--templates` (`packages: [{ref: …}]`; see `docs/templates.md`), read when a request needs templates, at most every 3s: changes take effect while running, and a broken edit is logged while the last good set keeps serving |
| `--template-ref` | | OCI template package to serve instead of `--templates` (repeatable), e.g. `ghcr.io/acme/templates/go-service:1.0`; pin with `@sha256:…` |
| `--trust-policy` | | YAML file of signers whose Sigstore signatures (cosign v3) every template package (the database's package list, `--packages` or `--template-ref`) must carry; see `docs/templates.md` |
| `--allow-unsigned` | `false` | serve template packages without checking signatures; with the database's package list (`DATABASE_URL` and no source flag), `--packages` or `--template-ref`, exactly one of this and `--trust-policy` is required |
| `--cache-dir` | user cache directory | where template packages (the database's package list, `--packages` or `--template-ref`) are cached on disk, in its `feanor` subdirectory (mode 0700; skipped, with a warning, if another user owns it or others can open it); falls back to the temp directory where there is no home. A restart starts warm, a registry outage serves what was cached, and every cached package is checked against its digest and the trust policy when loaded |
| `--no-cache` | `false` | keep template packages in memory only |
| `--allow` | | template allow-list, comma-separated or repeated |
| `--provider` | `local` | where projects can be created, as `[name=]kind[,key=value...]`; repeat for several, the first is the default. `local`: a git repository with one commit under `--out` or a directory the caller picks under a `--local-root` (plain files, with a warning, if git isn't installed or fails). `github`: settings `org`, `api` and `token-env` (the variable holding its token; default `GITHUB_TOKEN`), defaulting to `--github-org` and `--github-api`. `client`: the project goes to the caller's own machine through a single-use link and a command they run (needs `--transport http` and `--public-url`). E.g. `--provider local --provider work=github,org=acme` |
| `--out` | `./out` | default directory for `local` providers (projects go to `<out>/<name>`); always allowed |
| `--public-url` | | the address callers reach this server at, e.g. `https://feanor.corp.example`; client providers' links are `<public-url>/deliveries/<handle>`. Must be https |
| `--insecure-public-url` | | allow a plain http `--public-url` (local setups and tests) |
| `--allowed-host` | | a host name `--transport http` answers to, besides loopback names and `--public-url`'s host (repeatable), e.g. the Service name in-cluster. Requests naming any other host get 403, which stops a web page from reaching the server by pointing its own name at it (DNS rebinding). `*` answers to any host, without that protection |
| `--delivery-ttl` | `1h` | how long a client provider's download link stays valid |
| `--draft-ttl` | `720h` | how long a delivered project stays a draft, holding its name, unless claimed with `link_repo`. Only with a client provider |
| `--max-deliveries` | `1000` | how many download links may exist before they expire (used ones count until they expire), across all callers; over it, `create_project` refuses. Only with a client provider |
| `--allow-local-on-network` | | allow `local` providers and a template directory while `--transport http` listens beyond loopback. Refused otherwise: a local provider writes callers' projects to this machine's disk, and a template directory is unsigned and unpinned, both wrong for a shared server. For a server only you reach, e.g. a container whose port is published to localhost |
| `--local-root` | | a further directory callers may ask a `local` provider to create projects under (repeatable; needs a `local` provider); nothing outside these and `--out` is written |
| `--github-org` | | org for `github`; empty uses the token's user |
| `--github-api` | `https://api.github.com` | set for GitHub Enterprise; must be `https` (`http` only for localhost) |
| `--discover` | | git host to discover existing repositories in (repeatable): `[name=]github,org=ORG[,org=...]`, with settings `api` (GitHub Enterprise's REST URL, `https`), `token-env` (default `FEANOR_DISCOVERY_TOKEN`), `forks` (default `false`) and `private` (default `true`) |
| `--discover-interval` | `30m` | how often `--discover` scans (at least `1m`), or `once` for one scan at startup; a scan that outlasts it stops, and the next one starts with the orgs scanned least recently |

Environment: `DATABASE_URL` (Postgres catalog, and with no source flag the template package list, which `feanor packages` and `templates push --publish` write; unset keeps the catalog in memory; verified TLS unless it or `PGSSLMODE` sets `sslmode`, or a pg service is named, whose file should then set it), `GITHUB_TOKEN` (for `--provider github`), `FEANOR_DISCOVERY_TOKEN` (read-only, for `--discover` and `feanor discover`), `USER` (who a `feanor packages` write is recorded as, unless `--as` says) and `DOCKER_CONFIG` (where registry credentials for template packages, from the database's package list, `--packages` or `--template-ref`, are read; default `~/.docker`).

## Development

| Command | |
| --- | --- |
| `make test` | Unit tests. Hermetic: no Docker, network or Postgres |
| `make test-e2e` | Needs Docker. Starts Postgres with [testcontainers](https://golang.testcontainers.org/), tests the store and migrations, and drives the built `feanor` binary over MCP (stdio and HTTP) |
| `make lint` | [golangci-lint](https://golangci-lint.run/) v2 with `.golangci.yml`, over both modules |
| `make fmt` | gofumpt + goimports |
| `make release-snapshot` | The release build: [goreleaser](https://goreleaser.com), at the version `tools/go.mod` pins (run with `go tool`), into `dist/` without publishing or signing; refuses an existing `dist/` |

The e2e tests live in `e2e/`, a separate Go module, so testcontainers stays out of the main `go.mod`.

### Releases

Pushing a version tag on `main` (`git tag v0.4.0 && git push origin v0.4.0`) runs `.github/workflows/release.yml`:

1. `make test`.
2. The bundled templates are pushed to `ghcr.io/blakepettersson/feanor-templates/<name>`, each under its own `version`, and signed keyless with [cosign](https://docs.sigstore.dev/) by the release workflow, unless that workflow signed the same digest before. A template whose files changed without a version bump is refused, which stops the release before the GitHub release is made (templates pushed earlier in that run stay pushed and signed; a later tag pushes them again unchanged).
3. [goreleaser](https://goreleaser.com) (`.goreleaser.yaml`) builds the binaries, writes `checksums.txt` and signs it the same way, and publishes a GitHub release with them and `packages.yaml`: a packages file listing the templates, pinned to the digests just signed, with its own signature bundle.

A tag with a suffix (`v0.4.0-rc.1`) makes a pre-release; the template versions it publishes are released like any other, so a later fix needs another version bump. GHCR makes a new package private: after a template's first release, make it public once in its package settings, so servers can pull it without credentials. Protect `v*` tags with a repository ruleset too: the trust policy `deploy/k8s` ships accepts whatever `release.yml` signs on any `v*` tag, so whoever can push one can sign packages servers trust.

To install the bundled templates in a cluster, verified against the trust policy `deploy/k8s` ships (only this repository's release workflow may sign them), work from a checkout of the same tag (its `deploy/k8s` holds the trust policy that release expects). Download and check the release's `packages.yaml`, then edit `deploy/k8s/feanor.yaml`: the image (the Deployment's and the `feanor-packages-import` Job's), `DATABASE_URL` and `--github-org`, and paste `packages.yaml` in as the `feanor-packages` ConfigMap's `packages.yaml`. Then apply it once. The server serves the package list in the database, and the `feanor-packages-import` Job seeds that list from the ConfigMap (`feanor packages import --if-empty`) unless the database already has one. The server verifies each package's signature, which needs egress to the public Sigstore TUF repository:

```sh
v=v0.4.0; base=https://github.com/blakepettersson/feanor/releases/download/$v
curl -fsSL -O "$base/packages.yaml" -O "$base/packages.yaml.sigstore.json"
cosign verify-blob packages.yaml --bundle packages.yaml.sigstore.json \
  --certificate-identity-regexp '^https://github\.com/blakepettersson/feanor/\.github/workflows/release\.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
# edit deploy/k8s/feanor.yaml, pasting packages.yaml into the feanor-packages ConfigMap
kubectl apply -f deploy/k8s/feanor.yaml
kubectl wait --for=condition=complete job/feanor-packages-import --timeout=5m
kubectl logs job/feanor-packages-import   # revision 1 (import), and what it lists
```

A ConfigMap listing nothing seeds nothing, so if you applied it before pasting, paste and run the Job again (`kubectl delete job feanor-packages-import`, then apply). The Job's pod template can't change in place, so applying a new image within the hour a finished Job is kept fails for the Job alone; delete it first. An install from before the database served the list (the server given `--packages`) moves to it the same way: paste the list it serves into the ConfigMap before applying, or the server comes up serving no templates (or keep `--packages` and the mount, as the ConfigMap's comment says). Once the database has a list, editing the ConfigMap changes nothing. Change the list with `feanor packages` (or `feanor templates push --publish`) wherever `DATABASE_URL` reaches the database, for instance in a server pod, which has it and egress to the registries. There is no `USER` there, so say who you are with `--as`:

```sh
kubectl exec deploy/feanor -- /feanor packages add ghcr.io/acme/feanor-templates/web:1.2.0 --as alice --reason "web 1.2: faster CI"
kubectl exec deploy/feanor -- /feanor packages history
kubectl exec deploy/feanor -- /feanor packages rollback 1 --as alice --reason "web 1.2 broke CI"
```

Each change is a revision that every replica serves within seconds of its next request. To keep the list in Git instead (a packages file promoted by GitOps), see the comment on the `feanor-packages` ConfigMap in `deploy/k8s/feanor.yaml`.

To install the binary and check it:

```sh
v=v0.4.0; os=darwin; arch=arm64   # or linux with arm64 or amd64; windows amd64 (.exe)
base=https://github.com/blakepettersson/feanor/releases/download/$v
curl -fsSL -O "$base/feanor_${v}_${os}_${arch}" -O "$base/checksums.txt" -O "$base/checksums.txt.sigstore.json"
cosign verify-blob checksums.txt --bundle checksums.txt.sigstore.json \
  --certificate-identity-regexp '^https://github\.com/blakepettersson/feanor/\.github/workflows/release\.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
grep " feanor_${v}_${os}_${arch}\$" checksums.txt | shasum -a 256 -c -
chmod +x "feanor_${v}_${os}_${arch}" && mv "feanor_${v}_${os}_${arch}" ~/bin/feanor
```

### Local harness

`make dev` (`tilt up`, needs [Tilt](https://tilt.dev)) runs Feanor the way it runs in a cluster, but as local processes and without Docker:

- **An in-memory OCI registry** on `localhost:5001` holds the bundled templates as packages tagged `dev`, and any you push yourself (`feanor templates push DIR localhost:5001/feanor/NAME:dev --packages .dev/packages.yaml`, which lists it too).
- **Feanor** runs as a local binary with `--packages .dev/packages.yaml` (or the database's package list, with `FEANOR_DEV_LIST=database`) and `--allow-unsigned`, serving MCP at `http://127.0.0.1:8090/mcp` with the client provider (download links, as a server on another machine gives). The catalog is in memory unless `FEANOR_DEV_DB` says otherwise (below).

Editing Go code rebuilds and restarts Feanor; editing a template re-pushes it, and Feanor serves the new build within seconds. Point an MCP client at it with `claude mcp add --transport http feanor-dev http://127.0.0.1:8090/mcp`. `FEANOR_DEV_ADDR` and `FEANOR_DEV_REGISTRY_PORT` move the ports. Other switches:

| Variable | Effect |
| --- | --- |
| `FEANOR_DEV_PROVIDER=local` | write projects to `.dev/out` instead of handing back a download link |
| `FEANOR_DEV_PACKAGES=release` | serve a release's `packages.yaml` (`FEANOR_DEV_RELEASE=v0.1.2`, default the latest; downloaded with `gh`): the published packages on GHCR, pulled anonymously as a cluster does |
| `FEANOR_DEV_DB=container` | keep the catalog in Postgres in Docker (`127.0.0.1:5433`, `FEANOR_DEV_DB_PORT` to move it; user, password and database `feanor`), the version the e2e tests use. Its data lives in the `feanor-dev-pgdata` volume, so it survives restarts; the manual `db-reset` resource empties it and restarts Feanor. `docker volume rm feanor-dev-pgdata` after `make dev-down` removes it |
| `FEANOR_DEV_DB=host` | keep the catalog in your own Postgres at `DATABASE_URL` (the default when that is set). Feanor verifies TLS unless the URL says otherwise, so a local one without TLS needs `?sslmode=disable` |
| `FEANOR_DEV_LIST=database` | serve the package list in the catalog's database instead of `.dev/packages.yaml`, as a cluster does; needs `FEANOR_DEV_DB=container` or `host`. The dev templates are pushed with `--publish` (a revision whenever a template's build changes), a release's `packages.yaml` is imported, and `db-reset` lists them again. `DATABASE_URL=… feanor packages history` shows the revisions |
| `FEANOR_DEV_VERIFY=1` | with `release`: check `packages.yaml` with cosign and serve with `deploy/k8s`'s trust policy, so Feanor verifies every package's signature, as in-cluster (unsigned ones, your own included, are refused) |
 `make dev-down` stops it.

Schema changes go in a new file in `internal/catalog/postgres/migrations/` (the next number, `NNNNN_<name>.sql`, starting with `-- +goose Up`). Migrations are forward-only: no Down sections, and never edit one that has been applied.
