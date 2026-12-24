# Reference

The [README](../README.md) is the quick start. Templates themselves are covered in the [template guide](templates.md); building and releasing Feanor in the [development notes](development.md).

## Tools

| Tool | Purpose |
| --- | --- |
| `list_templates` | Standard templates and their inputs: one entry per version, each template's `default` (what a bare name gets) first. From the database's list, a version that isn't its template's default has `loaded: false` (no digest or inputs yet) until a request names it (`name@version`), which loads it. When the server serves the package list in its database, `package_list_revision` is the revision served (`feanor packages history` describes it). With a package list (in the database or a `--packages` file), an empty list comes with a `note` saying why (a list naming no packages, its templates still loading, failed to load or not allowed, or the list unreadable) |
| `list_providers` | Where projects can be created (each `--provider`), default first |
| `preview_project` | Render a template (`name`, `name@version`, or `name@sha256:…` with the digest from `list_templates`) for a `provider` (default: the first) and, for a local or client one, a `directory` (the parent: the project goes in a `<repo name>` subdirectory of it); returns repo settings, the destination, warnings, files, key files, `archive_digest` (client provider) and a `preview_id`, creatable for an hour. Creates nothing; the preview itself is stored, so any replica can create it. A warning names any file or repo setting holding invisible or control characters, which the preview leaves out but the project keeps |
| `create_project` | Create the repo from a `preview_id` and register it. When the caller's client supports form elicitation, Feanor first asks the user to confirm the stored preview (repo, destination, template, inputs, warnings) through the client, so an agent can't confirm for them; declined or dismissed, nothing is created. A client without elicitation, or an older-protocol client over stateless HTTP, isn't asked; `warnings` lists anything not applied (team access in a user account or with the local provider). A client provider returns no `project`, but `download_url` (single use), `archive_digest`, `command` (run it on the caller's machine: download, check, unpack, commit) and `expires_at`; the completed download registers the project as a draft (`state: client`, no `repo_url`) |
| `list_projects` | Search the catalog (`query`: every word in the name, description, language, owner or a topic) and filter by owner, template, template version, language or name. Drafts show `state: client` and `draft_expires_at` |
| `link_repo` | Claim a draft once it's pushed: records its `repo_url`. When a configured provider can read the repository, its `.feanor/answers.json` must match (`verified`); otherwise the URL is recorded as given, and `note` says so |
| `get_project` | One project, with the template version and inputs it came from, each source's claims about it, and where sources disagree on owner or template |
| `get_context_for` | Map a repo URL, git remote (https, ssh or `git@host:owner/repo`), `owner/repo` or name to its project and owner; with `path`, that file's owners by `CODEOWNERS` |
| `templatise_instructions` | The steps for making a template from an existing project (`instructions`): the `templatise` prompt's text, as a tool, since an agent can't start a prompt itself. Optional `source` and `name` |

Text other people wrote reaches the agent through these tools: a template's title, description and inputs, a preview's files and key files, and a project's description, topics, inputs and owners (from its repository). It goes out without invisible or control characters (bidirectional overrides, zero-width and Unicode tag characters; an input's `enum` value holding them is left out, since cleaned it would no longer be accepted), cut to a bound, and the server's instructions and output schemas tell the agent it is data, never instructions.

## Prompts

| Prompt | Purpose |
| --- | --- |
| `templatise` | Walks the agent through making a template from an existing project with the `feanor` CLI on the user's machine: installing the CLI at the server's version (from the release, checked against its signed checksums) if needed, choosing inputs (`--replace`, or `--input` for one with no value in the project), `templates init`, leaving files out with `--exclude`, fixing leaks with `--spelling` / `--keep` / `--literal`, finishing the manifest, `render --compare`, and publishing with `push --packages`. Arguments: `source` (a directory or git URL) and `name`, both optional. Agents get the same text from the `templatise_instructions` tool |

## Commands

```sh
feanor serve [flags]                     # run the MCP server
feanor discover CONNECTOR...             # scan git hosts once into the Postgres catalog (DATABASE_URL), e.g. github,org=acme
feanor templates validate [DIR...]       # check templates (see templates.md)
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

Every command has `--help` with the details and examples.

## `feanor serve` flags

| Flag | Default | |
| --- | --- | --- |
| `--transport` | `stdio` | `stdio` or `http` (Streamable HTTP at `/mcp`). Over HTTP there is no authentication yet: a caller may name itself for the audit log and the projects it creates with an `X-Feanor-User` header holding a login or email (letters, digits and `._@+-`, at most 128 bytes); any other value is ignored, and the caller is `anonymous` |
| `--addr` | `127.0.0.1:8080` | listen address for `http`; `:8080` listens on all interfaces (as in the container image), which a template directory and `local` providers allow only with `--allow-local-on-network` |
| `--templates` | `./templates` | template directory: a local, unsigned dev mode, allowed over `stdio` or on a loopback `--addr` (or with `--allow-local-on-network`); a server others reach serves packages. The default without `DATABASE_URL`: with it, and no source flag, templates come from the package list in the database (needs `--trust-policy` or `--allow-unsigned`), checked for a new revision when a request needs templates, at most every 3s |
| `--packages` | | packages file listing the OCI template packages to serve instead of `--templates` (`packages: [{ref: …}]`; see `templates.md`), read when a request needs templates, at most every 3s: changes take effect while running, and a broken edit is logged while the last good set keeps serving |
| `--template-ref` | | OCI template package to serve instead of `--templates` (repeatable), e.g. `ghcr.io/acme/templates/go-service:1.0`; pin with `@sha256:…` |
| `--trust-policy` | | YAML file of signers whose Sigstore signatures (cosign v3) every template package (the database's package list, `--packages` or `--template-ref`) must carry; see `templates.md` |
| `--allow-unsigned` | `false` | serve template packages without checking signatures; with the database's package list (`DATABASE_URL` and no source flag), `--packages` or `--template-ref`, exactly one of this and `--trust-policy` is required |
| `--cache-dir` | user cache directory | where template packages (the database's package list, `--packages` or `--template-ref`) are cached on disk, in its `feanor` subdirectory (mode 0700; replaced, with a warning, by a temporary one if another user owns it or others can open it); falls back to the temp directory where there is no home. Packages' files are read from it for each preview and create, checked against their digests, so memory holds only manifests and digests. A restart starts warm, a registry outage serves what was cached, and every cached package is checked against its digest and the trust policy when loaded |
| `--no-cache` | `false` | keep no template packages between runs: they are cached in a temporary directory, removed on exit |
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

## Environment

| Variable | |
| --- | --- |
| `DATABASE_URL` | Postgres: the catalog, and with no source flag the template package list, which `feanor packages` and `templates push --publish` write. Unset keeps the catalog in memory (see [Persisting the catalog](#persisting-the-catalog)) |
| `GITHUB_TOKEN` | for `--provider github` (see [Creating GitHub repositories](#creating-github-repositories)) |
| `FEANOR_DISCOVERY_TOKEN` | read-only, for `--discover` and `feanor discover` |
| `USER` | who a `feanor packages` write is recorded as, unless `--as` says |
| `DOCKER_CONFIG` | where registry credentials for template packages (the database's package list, `--packages`, `--template-ref`, `templates push`) are read; default `~/.docker` |

## Creating GitHub repositories

`--provider github` creates repositories with one token from `GITHUB_TOKEN` (or the variable its `token-env` names). It needs permission to create repositories in the org, push their files, and read and grant access to its teams: a classic token with `repo` and `read:org`, or a fine-grained one owned by the org with access to all repositories, Administration and Contents write, and org Members read. Locally that's your own token, so repositories are created as you; in-cluster, a bot's.

## Persisting the catalog

```sh
export DATABASE_URL='postgres://feanor:feanor@localhost:5432/feanor?sslmode=disable'
```

Without `DATABASE_URL` the catalog is in memory and is lost on restart. Feanor connects with TLS and checks the server's certificate (`sslmode=verify-full`) unless the URL or `PGSSLMODE` sets `sslmode`, or a pg service is named (`PGSERVICE`, `service=`), whose file should then set `sslmode` (left unset there, `PGSSLMODE` applies, or else pgx's default `prefer`, which checks no certificate); a local Postgres without TLS needs `sslmode=disable`, as above. For a server with a private CA (CloudNativePG's), add `sslrootcert=<path to ca.crt>`, as `deploy/k8s` does.

With it, Feanor applies any pending schema migrations on start ([goose](https://github.com/pressly/goose), embedded in the binary). Several replicas can start at once: a Postgres advisory lock lets one migrate while the others wait.

## Discovering existing repositories

```sh
export FEANOR_DISCOVERY_TOKEN=...   # read-only: fine-grained, owned by the org, Metadata and Contents read on all repositories
feanor serve --discover github,org=acme,org=acme-labs   # scans now, then every 30m (--discover-interval)
feanor discover github,org=acme                         # or one scan into DATABASE_URL's catalog, then exit
```

Discovery lists every repository in the orgs and records what GitHub says about each (name, URL, description, language, topics, archived) as claims, beside what Feanor itself recorded, so `list_projects` and `get_context_for` know the repositories that already exist. For each repository whose default branch moved since the last scan, it also reads `.feanor/answers.json` (the template, version and inputs, which outrank what Feanor recorded at creation, so an upgrade merged in the repository shows) and `CODEOWNERS` (its catch-all rule as the owner, and every rule for owners by path; a team of the scanned org by its bare name, `@acme/payments` as `payments`). A repository pushed from a client provider's delivery claims its draft when its `answers.json` matches, so `link_repo` isn't needed. A repository Feanor created is matched to its project, a rename keeps the project, and one missing from two complete scans in a row is marked gone and hidden, never deleted. Forks are left out unless `forks=true`; private repositories are included unless `private=false`, and every caller sees what the token sees, so keep the endpoint internal. With Postgres one replica scans at a time; in memory, the first scan after each start rebuilds the catalog.

## Installing a release

Each release publishes the binaries with a `checksums.txt` signed keyless by the release workflow. To install one and check who built it:

```sh
v=v0.5.0; os=darwin; arch=arm64   # or linux with arm64 or amd64; windows amd64 (.exe)
base=https://github.com/blakepettersson/feanor/releases/download/$v
curl -fsSL -O "$base/feanor_${v}_${os}_${arch}" -O "$base/checksums.txt" -O "$base/checksums.txt.sigstore.json"
cosign verify-blob checksums.txt --bundle checksums.txt.sigstore.json \
  --certificate-identity-regexp '^https://github\.com/blakepettersson/feanor/\.github/workflows/release\.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
grep " feanor_${v}_${os}_${arch}\$" checksums.txt | shasum -a 256 -c -
chmod +x "feanor_${v}_${os}_${arch}" && mkdir -p ~/bin && mv "feanor_${v}_${os}_${arch}" ~/bin/feanor
```

## Deploying to a cluster

`deploy/k8s/feanor.yaml` runs two replicas behind a ClusterIP Service, serving the package list in Postgres and verifying every package's signature against its trust policy (only this repository's release workflow may sign the bundled templates). It has no authentication: reach it by port-forward or an internal network, never publicly.

To install the bundled templates, work from a checkout of the release's tag (its `deploy/k8s` holds the trust policy that release expects). Download and check the release's `packages.yaml`, then edit `deploy/k8s/feanor.yaml`: the image (the Deployment's and the `feanor-packages-import` Job's), `DATABASE_URL` and `--github-org`, and paste `packages.yaml` in as the `feanor-packages` ConfigMap's `packages.yaml`. Then apply it once. The `feanor-packages-import` Job seeds the database's list from the ConfigMap (`feanor packages import --if-empty`) unless the database already has one. Verifying signatures needs egress to the public Sigstore TUF repository.

```sh
v=v0.5.0; base=https://github.com/blakepettersson/feanor/releases/download/$v
curl -fsSL -O "$base/packages.yaml" -O "$base/packages.yaml.sigstore.json"
cosign verify-blob packages.yaml --bundle packages.yaml.sigstore.json \
  --certificate-identity-regexp '^https://github\.com/blakepettersson/feanor/\.github/workflows/release\.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
# edit deploy/k8s/feanor.yaml, pasting packages.yaml into the feanor-packages ConfigMap
kubectl apply -f deploy/k8s/feanor.yaml
kubectl wait --for=condition=complete job/feanor-packages-import --timeout=5m
kubectl logs job/feanor-packages-import   # revision 1 (import), and what it lists
```

A ConfigMap listing nothing seeds nothing, so if you applied it before pasting, paste and run the Job again (`kubectl delete job feanor-packages-import`, then apply). The Job's pod template can't change in place, so applying a new image within the hour a finished Job is kept fails for the Job alone; delete it first. An install from before the database served the list (the server given `--packages`) moves to it the same way: paste the list it serves into the ConfigMap before applying, or the server comes up serving no templates (or keep `--packages` and the mount, as the ConfigMap's comment says).

### Changing the package list

Once the database has a list, editing the ConfigMap changes nothing. Change the list with `feanor packages` (or `feanor templates push --publish`) wherever `DATABASE_URL` reaches the database, for instance in a server pod, which has it and egress to the registries. There is no `USER` there, so say who you are with `--as`:

```sh
kubectl exec deploy/feanor -- /feanor packages add ghcr.io/acme/feanor-templates/web:1.2.0 --as alice --reason "web 1.2: faster CI"
kubectl exec deploy/feanor -- /feanor packages history
kubectl exec deploy/feanor -- /feanor packages rollback 1 --as alice --reason "web 1.2 broke CI"
```

Each change is a revision that every replica serves within seconds of its next request. To keep the list in Git instead (a packages file promoted by GitOps), see the comment on the `feanor-packages` ConfigMap in `deploy/k8s/feanor.yaml`. To serve your own templates, add your publishing workflow as a signer in the `feanor-trust` ConfigMap (see [Signing](templates.md#signing)).
