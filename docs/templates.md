# Writing templates

A template is what Feanor turns into a new repository. Developers never see it directly: they ask their agent for "a new Go service called billing-api", the agent previews it from your template, and Feanor creates the repo when they confirm. Your job as a template author is to make that one conversation produce a repo your organisation is happy with.

## Quick start

Build the `feanor` binary first, from a checkout of this repository: `make build` puts it in `./bin/feanor` (add `./bin` to your `PATH`, or call it as `./bin/feanor`), and `go install ./cmd/feanor` puts it in your Go bin directory.

```sh
mkdir -p my-templates
cp -r templates/python-service my-templates/my-service    # start from a bundled example
$EDITOR my-templates/my-service/feanor.yaml                # rename it (name: my-service), then make it yours
feanor templates schema > my-templates/feanor.schema.json  # editor completion (see Editor support)
feanor templates validate my-templates                      # catches mistakes without inputs
feanor templates render my-templates/my-service \
  --set name=demo --set owner=platform --out ./out         # look at a real result
```

`templates/python-service` and `templates/go-service` are complete examples; rename the copy, since two templates can't share a name and version.

Or start from a project you already have: see [Start from an existing project](#start-from-an-existing-project).

Then try it with an agent (see [Try it with an agent](#try-it-with-an-agent)).

## Layout

```
python-service/
  feanor.yaml              the manifest: name, version, inputs, repo settings, conditions
  files/                  everything that ends up in the new repo
    README.md.tmpl        rendered (".tmpl" is dropped from the name)
    pyproject.toml.tmpl
    src/{{ snakecase .name }}/__init__.py    a templated path
    .github/workflows/ci.yml       copied as is
```

A templated path is rendered like file contents. Two things to watch: the name must suit the language (`billing-api` isn't a valid Python package, so `snakecase` makes it `billing_api`), and the path must be a valid file name on every system your authors use, so call functions directly (`{{ snakecase .name }}`) rather than piping (`{{ .name | snakecase }}`): `|` and `"` aren't allowed in Windows file names. Give a string input used in a path a `pattern` or `enum`; `feanor templates validate` warns about one without. Rendering refuses a path that leaves the project or reaches `.git`, but anything else a caller sends becomes part of the file name, and a `/` makes directories.

## The manifest: `feanor.yaml`

```yaml
name: python-service
version: 1.0.0
title: Python service
description: FastAPI service with CI and an optional Dockerfile.

inputs:
  - name: name
    type: string
    description: "Repository and service name: lowercase letters, digits and dashes."
    required: true
    pattern: "^[a-z][a-z0-9-]{1,38}[a-z0-9]$"
    example: billing-api
  - name: owner
    type: string
    description: Owning team, as a GitHub team slug such as platform or payments.
    required: true
    pattern: "^[a-z0-9][a-z0-9-]*$"
    example: payments
  - name: tier
    type: string
    description: Support tier.
    enum: ["1", "2", "3"]
    default: "3"
  - name: with_docker
    type: bool
    description: Include a Dockerfile.
    default: true

repo:
  name: "{{ .name }}"
  description: "{{ .name }}, owned by {{ .owner }}"
  private: true
  topics: [python, "team-{{ .owner }}"]
  teams:
    - name: "{{ .owner }}"
      permission: maintain

conditions:
  Dockerfile.tmpl: "{{ .with_docker }}"
```

A `feanor.json` with the same fields also works (YAML is a superset of JSON), but not both in one template. Feanor reads YAML 1.2, so `on`, `off`, `yes` and `no` are plain text. Unknown keys are errors (keys are lowercase, exactly as shown, so `Title:` is unknown too), and so are duplicate keys, so a misspelt or repeated key fails loudly instead of being ignored. One manifest is one YAML document: a second, non-empty `---` document is an error.

### Editor support

A JSON Schema for `feanor.yaml` gives you completion, descriptions on hover and errors as you type. It lives next to the bundled templates at [`templates/feanor.schema.json`](../templates/feanor.schema.json); `feanor templates schema > feanor.schema.json` writes a copy into your own templates directory, so the same `../feanor.schema.json` reference works there.

- **VS Code** (with the Red Hat YAML extension) and other editors using `yaml-language-server`: put this on the first line of `feanor.yaml`, with the path relative to the file:

  ```yaml
  # yaml-language-server: $schema=../feanor.schema.json
  ```

  or map it once in your workspace settings, with the path relative to the workspace root: `"yaml.schemas": {"./templates/feanor.schema.json": "**/feanor.yaml"}`.
- **JetBrains IDEs**: Settings → Languages & Frameworks → Schemas and DTDs → JSON Schema Mappings, add the file and the pattern `feanor.yaml`.

The schema catches most mistakes, but `feanor templates validate` is the final word: it also checks that defaults and examples match their `pattern` and `enum`, that patterns are valid regular expressions, that input names are unique, that `int` values fit, and everything about the files.

### Top-level fields

| Field | Required | |
| --- | --- | --- |
| `name` | yes | Lowercase letters, digits and dashes. What developers and agents ask for. |
| `version` | yes | Semver (`1.2.0`; a leading `v` is optional). See [Versions](#versions). |
| `title`, `description` | no | Shown by `list_templates`; write them for the developer choosing a template. At most 200 bytes and 2 KiB. |
| `inputs` | no | What the developer provides. |
| `repo` | yes | The repository's settings. `repo.name` is required. |
| `conditions` | no | Files to include only sometimes. |

### Inputs

| Field | |
| --- | --- |
| `name` | Lowercase letters, digits and `_`, starting with a letter (`module_prefix`, not `module-prefix`). This is the name you use in templates: `{{ .module_prefix }}`. |
| `type` | `string` (the default), `int` or `bool`. Values are converted, so `"8080"` works for an `int` and `"false"` for a `bool`. An `int` is from -1,000,000 to 1,000,000, and a `string` at most 1 KiB. |
| `description` | The agent shows this to the developer, so say what the input is for and what a good value looks like. At most 1 KiB, on one line as shown. |
| `required` | The developer must give a value. An empty string doesn't count. |
| `default` | Used when no value is given. It must itself satisfy `pattern` and `enum`. |
| `example` | A realistic value. It is never filled in for the developer; agents see it in `list_templates`. Every required input without a default or `enum` needs one: `feanor templates validate` renders with it. Like `default`, it must satisfy `type`, `pattern` and `enum`. |
| `pattern` | A Go regular expression the value must match. Anchor it (`^…$`): unanchored patterns match any value containing a match. Not applied to an empty optional value. |
| `enum` | The allowed values (strings). Not applied to an empty optional value. |

Every problem with the inputs is reported at once, so the agent can fix them all in one go.

Things to know:

- **Declare an `owner` input.** It becomes the project's owner in the catalog, which is what `list_projects` filters on and `get_context_for` reports. Without it, the owner is whoever created the project.
- **Inputs end up in the repo and the catalog.** They're recorded in `.feanor/answers.json` (committed to every generated repo) and stored in the catalog. Never declare an input for a password, token or other secret.
- **String inputs are single-line and at most 1 KiB.** Control characters such as newlines are rejected, so a value can't add lines of its own to `go.mod`, `CODEOWNERS` or a workflow.

### `repo`

| Field | Default | |
| --- | --- | --- |
| `name` | | The repository name. Usually `"{{ .name }}"`. Must be a valid GitHub name (letters, digits, `.`, `_`, `-`; at most 100 characters) and not already in the catalog. |
| `description` | | One line. GitHub limits it to 350 characters. |
| `private` | `true` | Repositories are private unless you say otherwise. |
| `topics` | | GitHub topics. A topic that renders empty is dropped. |
| `teams` | | GitHub teams given access, each a `name` (the team's slug, usually `"{{ .owner }}"`) and a `permission`: `pull`, `triage`, `push`, `maintain` or `admin`. Applied in an org (a github provider's `org`, or `--github-org`); in a user account, which has no teams, or with the local provider, the repo is created without them and `preview_project` and `create_project` return a warning. A team whose name renders empty is dropped. `create_project` checks every team exists before creating anything, so a typo in the owner fails cleanly instead of leaving a half-set-up repo. |

All of these except `private` and a team's `permission` can use template expressions.

### `conditions`

Maps a path under `files/` to an expression. The file is included only when the expression renders to `true`; `false` or an empty result skips it, anything else is an error.

```yaml
conditions:
  Dockerfile.tmpl: "{{ .with_docker }}"
  .github/workflows/deploy.yml: '{{ eq .tier "1" }}'
```

### YAML pitfalls

- **Quote anything that starts with `{{`.** Unquoted, YAML reads `{` as the start of a map: `name: {{ .name }}` is a parse error; `name: "{{ .name }}"` works.
- **Quote numbers and `true`/`false` when you mean text.** `1.10` is a number and `true` is a boolean. Where Feanor expects text, that's an error naming the field (`version: want string, got number; quote the value`), never a silent `"1.1"`. Write `version: "1.10"` and `enum: ["true", "false"]`; `version: 1.10.0` is fine as it is. A `default` has no fixed type, so quote it when it's text that looks like a number or boolean.
- **Quote patterns** so backslashes and `:` survive: `pattern: "^[a-z]+\\d$"`.
- **Quote text containing ` #`.** Unquoted, everything from ` #` on is a comment and silently dropped: `description: Port # to use` gives `Port`.

## Files

- **Files ending in `.tmpl` are rendered**, and the suffix is dropped (`main.go.tmpl` becomes `main.go`).
- **Every other file is copied byte for byte.** GitHub Actions workflows with `${{ github.sha }}` need no escaping, as long as the file doesn't end in `.tmpl`.
- **Paths can be templated:** `src/{{ .name }}/__init__.py`. A path that renders empty is skipped, which is another way to make a file optional.
- **The executable bit is kept.** `chmod +x files/scripts/setup.sh` and the generated file is executable too.
- **Not allowed:** symlinks, paths that escape the project (`../`), paths inside `.git` (in any case, and with trailing dots or spaces, which name `.git` on macOS and Windows), and `.feanor/answers.json` (Feanor writes that one).

## The template language

Templates use Go's [`text/template`](https://pkg.go.dev/text/template) with the [Sprig](https://masterminds.github.io/sprig/) function library, limited to its deterministic ("hermetic") functions: nothing that reads the clock, the time zone, the environment, the host or the network, or generates random values or keys. The same inputs always give the same output, which is what lets Feanor check at create time that the template hasn't changed since the developer saw the preview.

That leaves out some of what Sprig calls hermetic: the date functions (`ago`, `toDate`, `mustToDate`, `durationRound`, `unixEpoch`, `mustDateModify`), `randInt`, `shuffle`, `bcrypt`, `htpasswd`, `encryptAES`, the certificate and key generators (`genPrivateKey`, `genCA`, `genSelfSignedCert`, `genSignedCert` and their `WithKey` forms) and the `os` path functions (`osBase`, `osDir` and the rest: use `base`, `dir`, `ext`, `clean` and `isAbs`). A template that calls one fails `feanor templates validate`.

Rendering is bounded, so inputs can't make a template exhaust the server: `repeat`, `indent` and `nindent` build at most 1 MiB, `join`, `replace`, `wrapWith` and the `regexReplaceAll` functions add at most 1 MiB to what they are given, `until`, `untilStep` and `seq` build at most 100,000 numbers, and a project renders to at most 64 MiB in all, files copied as they are included. Past a bound, rendering fails with an error naming it. A template is still code, though: one written to grow a value in a variable on every pass of a loop can use a lot of memory before it writes anything, so review templates as you would code, and sign the ones you serve.

Feanor adds one function of its own: `goinitialisms` spells a value as an exported Go name, with initialisms in capitals (`{{ goinitialisms .name }}` gives `BillingAPI` for `billing-api`, `UserID` for `user_id`). A template that uses it needs a Feanor server that has it, so upgrade every server before publishing one.

Available data:

| | |
| --- | --- |
| `{{ .name }}`, `{{ .owner }}`, ... | Every input, by name, converted to its type. |
| `{{ ._template.name }}`, `{{ ._template.version }}`, `{{ ._template.digest }}` | The template itself. |

Referring to something that doesn't exist (`{{ .nmae }}`) is an error, not an empty string.

Some patterns:

```
module {{ .module_prefix }}/{{ .name }}

{{- if .with_docker }}
docker: true
{{- end }}

{{ .description | default "No description yet." }}
{{ .name | upper }}   {{ .name | replace "-" "_" }}   {{ .owner | trimPrefix "team-" }}
```

`{{-` and `-}}` trim the whitespace (including newlines) before or after an action, which keeps conditionals from leaving blank lines.

## Every project records where it came from

Feanor adds `.feanor/answers.json` to every project:

```json
{
  "template": "python-service",
  "version": "1.0.0",
  "digest": "sha256:…",
  "inputs": {"name": "billing-api", "owner": "payments", "tier": "3", "with_docker": true}
}
```

It's how Feanor will recognise projects later (upgrades, discovery), so don't remove it from generated repos.

## Validate and render

```sh
feanor templates validate [DIR...]
```

Each DIR is a template or a directory of templates (default `./templates`). It loads every template exactly as the server does, then renders it with the inputs a developer would most likely send: required inputs get their default or `example` (a required input with neither fails validation), and optional inputs are left out, as they usually are, so they get their default if they have one. The render uses values you wrote. That catches:

- YAML and manifest errors, unknown keys, invalid defaults and examples
- template syntax errors, unknown functions and misspelt input names (every template string is tried, and all problems are listed)
- conditions that don't give `true` or `false`, duplicate output paths, paths inside `.git` or escaping the project, an invalid repository name
- symlinks and other files that aren't allowed
- invisible or control characters (bidirectional overrides, zero-width or Unicode tag characters) in the title, descriptions, input values or file names, which would make agents read something other than what users see; a title or description over its limit; and a `pattern`, `enum` value or `default` over 1 KiB or holding a line or paragraph separator (U+2028, U+2029), which `list_templates` would leave out rather than show changed
- two templates with the same name and version

It only tries one set of values, so it can't catch a problem that shows up for other values (an optional input that is given, a condition that breaks for one tier, a path that escapes for some input). Files a render would skip with these values are still checked for syntax. Use `render` to try other values:

```sh
feanor templates render DIR --set name=demo --set owner=platform [--set key=value ...] [--out ./out]
```

It shows the repo settings and file list. With `--out`, it also writes the project to `./out/demo` so you can open it, build it and run its tests. Nothing is registered in a catalog.

### Start from an existing project

`init` turns a project you already have into a template, and checks the result. With an agent, the Feanor server walks it through these steps, from installing the CLI to publishing: ask it to make a template from your project (it calls the `templatise_instructions` tool), or start the server's `templatise` prompt yourself:

```sh
feanor templates init ~/src/billing-api my-templates/billing-service \
  --name billing-service --replace billing-api=name --replace payments=owner --replace 8081=port:int
```

Each `--replace VALUE=INPUT` turns every literal `VALUE` in the project, in file contents and paths, into the input `INPUT` (`{{ .INPUT }}`); add `:int` for a number. One must be for `name`, which becomes the repository's name. A value may contain `=` and `:`, since the flag splits at the last `=`. Values are matched exactly, longest first, so `billing-api` wins over `billing`; digits inside a longer hex run (a SHA pin, an image digest) are left alone.

- Files with a replacement become `.tmpl` files. Any `{{` already in them, as in Helm charts or Go templates, is escaped, and so is a lone `{` right before a replacement, as in `${BILLING_API_URL}`. A file already ending in `.tmpl` becomes `.tmpl.tmpl`.
- Other files are copied as they are, and so are binaries and lockfiles (`go.sum`, `package-lock.json`, `Cargo.lock` and the like): a value replaced inside their hashes would break them. A lockfile that holds a replaced value is listed, since projects made from the template need to regenerate it; the leak check doesn't count values in lockfiles.
- A path a replacement changes is renamed (`base/guestbook-deploy.yaml` becomes `base/{{ .name }}-deploy.yaml`), and the report lists every rename (`renamed` in `--json`), since a short value can rename more than you meant.
- `feanor.yaml` declares one required input per `--replace`, with the project's value as its `example` and a `TODO` description for you to write. `name` and `owner` get the bundled templates' patterns when the project's values fit them, and an `owner` that is a valid GitHub team slug gets `maintain` access.

Anything in the project is copied into every project made from the template, so `init` refuses likely secrets before writing anything. It checks file contents with [gitleaks](https://github.com/gitleaks/gitleaks)' default rules (API keys and tokens, private keys, cloud credentials; skipping binary files and the paths gitleaks skips), and file names that usually hold credentials: `.env` (but not `.env.example` or `.env.local.example`), `*.pem`, `*.key`, keystores, SSH private keys, `.netrc`, `.git-credentials`, `.aws/credentials`, kubeconfig, `credentials*.json`, `terraform.tfstate`, and an `.npmrc`, `.pypirc`, `.yarnrc` or `.yarnrc.yml` with a credential in it (`${NPM_TOKEN}` is fine). It names the file, line and rule, never the secret. Take the file out of what `init` reads (`--exclude PATH`; in a git repository it reads only tracked files), or, for a file meant to be in every project or a false positive, pass `--allow-file PATH`; the report lists what you let through. A `gitleaks:allow` comment lets one line through.

`init` then runs the round trip and the leak check below on the result, and exits non-zero if either fails. It writes the template either way, so you can look at it, change the flags and run `init` again: a rerun replaces the directory, so make hand edits (descriptions, patterns, conditions) after the last one. `init` won't overwrite a directory it didn't make.

`--exclude GLOB` (repeatable) leaves project files out of the template, such as tutorial scripts or screenshots: `--exclude personalize.sh --exclude 'docs/*.png'`. A pattern matches a path or a directory above it, so `--exclude scripts` leaves out everything under `scripts/`; write it relative to the project, without a trailing `/` or `**` (`*` never crosses a `/`). Excluded files are never read, so they aren't checked for secrets either, and the checks below leave them out of the project too.

Beside the template, `billing-service.init.json` records the values and any `--sample`, `--keep`, `--exclude` and `--literal`, so after each hand edit `feanor templates render my-templates/billing-service --compare ~/src/billing-api` repeats the checks with no `--set`.

Each string value is replaced in its other spellings too, written with the matching template function, so a project spells the new name the way the source spelt the old one:

| Form | `billing-api` becomes | Written as | Automatic |
| --- | --- | --- | --- |
| `plain` | `billing-api` | `{{ .name }}` | yes |
| `snake` | `billing_api` | `{{ snakecase .name }}` | yes, unless the value is one word |
| `camel` | `BillingApi` | `{{ camelcase .name }}` | yes, unless the value is one word |
| `lower-camel` | `billingApi` | `{{ untitle (camelcase .name) }}` | yes, unless the value is one word |
| `upper-snake` | `BILLING_API` | `{{ upper (snakecase .name) }}` | yes, unless the value is one word |
| `go-initialisms` | `BillingAPI` | `{{ goinitialisms .name }}` | no |

For a one-word value such as `payments`, the other spellings differ only in case (`Payments`, `PAYMENTS`, or `payments` when the value is `Payments`), which is as often prose or an unrelated constant, so they aren't replaced on their own; `go-initialisms` (Go's `BillingAPI`, `UserID`) never is. The leak check reports any that are left, with the flag that templates it: `--spelling BillingAPI=name:go-initialisms` adds a spelling of an input a `--replace` declared, in a named form, and `init` refuses one the form doesn't make from the value. Use `--keep` instead for a spelling that should stay. Two inputs can't share a spelling you named, with `--replace` or `--spelling`; an automatic spelling that another input also has is left as it is, and `init` warns which.

`--input NAME=VALUE` (or `NAME:int=VALUE`, `NAME:bool=VALUE`; repeatable) declares an input the project has no value to replace for: an `owner` only the catalog uses, or a feature flag that `conditions` will use. It goes into `feanor.yaml` like a `--replace` input, with `VALUE` as its example, and the checks render with `VALUE`, recorded in the sidecar like the others. It replaces nothing, so the leak check doesn't look for it (a `3` or a common word would turn up everywhere). If a string value of four or more characters, in any spelling, is still in the template after the `--replace` values are, `init` warns, since that may be a use the template should print with a `--replace` instead. An `--input` can't have a value that is a spelling of a `--replace`'s (an `owner` that is also the `name`): the checks couldn't tell the two apart, so add such an input to `feanor.yaml` by hand.

When Feanor made the project (it has `.feanor/answers.json`), `init` suggests `--replace` flags from the inputs it was made with, and `--input` for bools: run it without `--replace` to see them, or look for them in the report. Empty values, a value another input already has, and numbers that aren't whole are left to add to `feanor.yaml` by hand.

### Checking a template against the project it came from

When you make a template from an existing project, `--compare` checks your work. `init` runs it for you; to run it yourself, pass the values the project itself uses (or nothing, when `init` left its `.init.json` beside the template):

```sh
feanor templates render my-templates/billing-service \
  --set name=billing-api --set owner=payments --set port=8081 --compare ~/src/billing-api
```

It runs two checks and exits non-zero if either fails:

- **Round trip:** rendering with those values must reproduce the project exactly: the same files, contents and executable bits (`.feanor/answers.json` aside). In a git repository that means its tracked files; otherwise, or when nothing in it is tracked yet, every file except `.git`, `node_modules`, `dist`, `.venv`, `__pycache__` and `.DS_Store`. Symlinks, submodules and tracked files deleted from the working tree are skipped and listed. For each changed file it shows the first line that differs.
- **Leak check:** rendering with other values must leave none of the project's values behind, in any spelling: as given, `snake_case`, `CamelCase`, `camelCase`, `UPPER_SNAKE` or Go's `BillingAPI`. A leak is a spot you forgot to turn into `{{ .input }}`. Each string input gets a made-up value such as `zq-name-id`, and each int input its value plus one; pass `--sample name=other-svc` when a pattern rejects the made-up one. Bool and enum inputs keep their values. Digits inside a longer hex run (a SHA-pinned action, an image digest) don't count.

When a value really belongs in a file, such as `payments` in a log message about payments, acknowledge it with `--keep payments:internal/log/*.go`. That's the value as spelled, a colon, then a glob on the project's paths; it splits at the last colon, so the value may contain colons. `--keep` only quiets the leak check: the value is still replaced wherever it appears.

When a value is also part of text that isn't about the input, such as the GitHub org `akuity` inside the CRD group `kargo.akuity.io`, pass that text with `--literal kargo.akuity.io` (repeatable, to `init` and `render --compare`). Wherever the text appears, in contents or paths, it is copied as it is, so `--replace akuity=github_org` templates `github.com/akuity/…` and `ghcr.io/akuity/…` but leaves the CRD group alone, and the leak check doesn't count the values inside it. Unlike `--keep`, it works per occurrence, so a real leak elsewhere in the same file is still reported. The longest literal at a spot wins, a literal is one line of text, and the report says how many times each was kept (`literals` in `--json`), warning about one kept nowhere or holding no value. The sidecar records them. `--json` prints the report for an agent; each list stops at 20 entries, and `counts` gives the totals.

Run `validate` in CI on your templates repository, with a `feanor` binary built from this repository (`make build`):

```yaml
- run: ./bin/feanor templates validate ./templates
```

## Try it with an agent

```sh
make build
claude mcp add --transport stdio feanor-dev -- "$PWD/bin/feanor" serve \
  --templates "$PWD/my-templates" --out "$PWD/out"
```

Ask: *"Preview a my-service called demo owned by platform."* Then check how the agent explains your inputs to the developer; if it guesses or asks unclear questions, improve the input descriptions. Feanor reloads templates on every call, so edit and ask again without restarting. A template that fails to load is left out of `list_templates`; asking for it by name shows the error.

## Versions

- **Bump `version` on every change.** Previews record the template's digest, and `create_project` uses exactly that build. A directory holds only its current content, so once you edit it, earlier previews can't be created; the agent is told to preview again.
- **Several versions can live side by side**, one per directory with the same `name`:

  ```
  templates/python-service-v1/feanor.yaml    name: python-service, version: 1.4.0
  templates/python-service-v2/feanor.yaml    name: python-service, version: 2.0.0
  ```

  `python-service` picks the highest stable version; `python-service@1.4.0` pins one, and `python-service@sha256:…` (the `digest` from `list_templates`) pins exact content.
- **Pre-releases are opt-in while a stable version exists.** With `2.0.0` and `2.1.0-rc.1` side by side, a bare `python-service` gets `2.0.0`, and only `python-service@2.1.0-rc.1` gets the rc, so a few teams can try it first. A template that only has pre-releases is served for a bare name too.

## Publishing

A server others use serves OCI template packages: listed in its database (`DATABASE_URL` and no source flag, changed with `feanor packages` or `push --publish`, as `deploy/k8s` does), in a packages file (`--packages`, promoted through GitOps) or named by `--template-ref`; pinned by digest and verifiable either way. The image holds no templates.

**A directory** (`--templates`) is for developing templates on your own machine: edit a file and the next preview uses it, with nothing to push. It is a local, unsigned dev mode, so `feanor serve` allows it only over stdio or on a loopback address (or with `--allow-local-on-network`, for a container published to localhost). To run the whole package flow locally, `make dev` pushes the bundled templates to a local registry as you edit them.

**The bundled templates** are published with each Feanor release, as signed packages on GHCR, with a `packages.yaml` listing them pinned by digest; `deploy/k8s` trusts their signer (see [Deploying to a cluster](reference.md#deploying-to-a-cluster)). Your own templates follow the same path from your own pipeline: `push --packages`, `cosign sign`, and your workflow added as a signer in the trust policy.

**Your own OCI template packages** are published independently of Feanor releases:

```sh
feanor templates push templates/python-service ghcr.io/acme/feanor-templates/python-service
# pushed python-service@1.4.0  sha256:…           (the content digest)
# ghcr.io/acme/feanor-templates/python-service:1.4.0@sha256:…
```

`push` validates the template first, tags it with its `version` unless the reference names a tag, and prints a pinned reference.

**A released version is never replaced.** When the tag is the template's `version`, or the version recorded by the build it names now (so `1.0.1` can't be pushed to `:1.0.0`), and it already names a different build, `push` refuses: bump `version` in `feanor.yaml` instead, since previews and pinned packages files name that version's build. Pushing the same template again is fine (packing is reproducible, so it gives the same digest), other tags such as `dev` move as usual, and `--force` moves a version tag anyway (without looking it up, for a registry that refuses the lookup). The check is best-effort: registries can't move a tag only if it is unchanged, so two pushes racing for an unused version can both succeed.

**`--packages FILE`** also sets the template's entry in a packages file (below), pinned to the digest it just pushed, ready to commit to the repository your deployment reads it from: the template's existing entry is replaced, or one is added, keeping the rest of the file and its comments. A missing file (and its directory) is made; one that doesn't parse is refused before anything is pushed. `--tag-only` leaves the digest out: a server resolves the tag when it first reads the entry and keeps that build while the entry stays listed, so pushing again to the same tag reaches it only after a restart, and replicas started at different times can serve different builds (pin anything served by more than one replica):

```sh
feanor templates push templates/python-service ghcr.io/acme/feanor-templates/python-service \
  --packages deploy/feanor/packages.yaml
```

**`--publish`** instead adds the pushed version to the package list in the database (`DATABASE_URL`), as its template's default, for a server in database mode (`DATABASE_URL` and no source flag). The list is managed with `feanor packages`: `import` a packages file, `add`, `remove` (which revokes previews already made of a version at once), `default`, `list`, `history`, `rollback` and `export` back to a packages file. Every change is a numbered revision recording who made it and why (`--reason`, `--as`). A version that isn't its template's default loads only when a request names it (`python-service@1.4.0`), which waits a few seconds for it; until then `list_templates` lists it with `loaded: false`.

```sh
feanor templates push templates/python-service ghcr.io/acme/feanor-templates/python-service --publish --reason "1.4: Python 3.13"
feanor packages history
```

Plain oras produces the same package: `oras push --artifact-type application/vnd.feanor.template.v1 REF python-service/`, run from the directory that contains `python-service/`. (Its manifest records when it was pushed, so its digest differs from `feanor templates push`'s, and a version first published with oras needs `--force` to push again with Feanor. Nor does it record its version, so `push` can't tell that tag is a release when another version is pushed to it by name.) Either way:

- **The repository's last path segment must be the template's `name`.** A package that declares another name is refused, so one repository can't stand in for another template.
- **Serve it** from a packages file with `feanor serve --packages FILE`, plus exactly one of `--trust-policy FILE` (verify signatures, below) or `--allow-unsigned` (don't). (`--template-ref REF`, once per package, serves packages named on the command line instead, for a quick try.) A reference is resolved once, when it is listed: a tag moved later changes nothing until the file names the package anew (as `push --packages` does, pinning each push by digest), and a reference pinned with `@sha256:…` never needs resolving at all. The database's list pins each version to the digest recorded when it was written. Only the build each reference points at now is served for new previews. A preview records the exact build it rendered, so once the list moves off a build, previews already made from it can still be created for the rest of their hour (and a download link made from one works for its lifetime); new previews get the new build. Removing a package from the file revokes its previews at once. Packages are also cached on disk (`--cache-dir`, by default the user cache directory; `--no-cache` for a temporary one, removed on exit; a package's files are always read from it, checked against their digests): a restarted server starts warm, and one that can't reach the registry serves what it cached for each tag until the registry answers, and then the build the tag names. A cached package is checked against its digest and the trust policy every time it is loaded, so the cache is never trusted.

  ```yaml
  # packages.yaml
  packages:
    - ref: ghcr.io/acme/feanor-templates/python-service:1.4.0@sha256:…   # pinned
    - ref: ghcr.io/acme/feanor-templates/go-service:2.1.0               # a tag, resolved once when listed
  ```

  Each template is listed once. Keys Feanor doesn't know are ignored, so a file written for a newer server still works with an older one during a rolling deploy. `push --packages` edits entries in place, so it refuses one written with a YAML alias or merge key; edit those by hand. The server reads the file when a request needs templates, at most every 3 seconds (nothing polls), and serves what it lists as it changes, so adding, removing or promoting a template is an edit to the file: commit it and let your GitOps tool deliver it (in a cluster, as a ConfigMap; mount its directory, not a `subPath`, which the kubelet never updates). `deploy/k8s` instead serves the database's list, seeded once from its ConfigMap by a Job (`feanor packages import --if-empty`), and says how to switch it to file mode. While a promoted ref loads, the template's previous build is still served. A file that can't be read or doesn't parse is logged and ignored, and the last good set keeps serving; at startup, it stops the server. Why a listed package isn't served (it can't be pulled, isn't signed, or declares another name) is logged, and asking for that template (`preview_project`) tells the agent.
- **Credentials** come from the Docker config (`docker login`, `oras login`). Registries on `localhost` are reached over plain HTTP.
- **Limits:** one gzipped tar layer of at most 16 MiB, unpacking to at most 64 MiB and 10,000 entries, holding only regular files and directories.

### Signing

Signing is optional. To require it, sign each package with cosign v3, typically keyless from CI, and give `feanor serve` a trust policy naming who may sign:

```sh
cosign sign ghcr.io/acme/feanor-templates/python-service@sha256:…   # the digest push printed
```

```yaml
# trust.yaml: feanor serve --template-ref … --trust-policy trust.yaml
signers:
  - issuer: https://token.actions.githubusercontent.com
    subjectRegExp: ^https://github\.com/acme/feanor-templates/\.github/workflows/publish\.yml@refs/heads/main$
# trustedRoot: /etc/feanor/trusted_root.json   # a private Sigstore (relative paths: from this file); default: the public instance
```

- **What counts:** a Sigstore bundle attached to the package's manifest digest (cosign v3's default, through the OCI referrers API) whose `cosign sign` statement covers that digest and whose certificate matches a signer. Each signer sets `issuer` or `issuerRegExp`, and `subject` or `subjectRegExp`; regexps aren't anchored unless you write `^…$`. Unknown keys are errors.
- **Not accepted:** cosign v2's `.sig` tags, key-based signatures, and attestations other than `cosign sign` (an SBOM attestation from the same signer doesn't approve a package).
- **When it's checked:** before the package's files are downloaded, once per manifest digest. A refused package is left out of `list_templates`, and asking for it says why.
- **Tags:** a signature covers a manifest, not the tag that names it, so anyone who can push to the registry could move a tag to another signed build, such as an older release. With a trust policy, a reference that follows a tag must use the package's exact version (`:1.4.0`, as `push` tags it, not `:1.4` or `:stable`), and the tag must name a build of that version. A server resolves a tag when the reference is first listed (or at startup), and refuses it then if the tag names another version. To follow any other tag, pin the reference by digest (`:stable@sha256:…`), as `push --packages` and release `packages.yaml` files do. An entry in the database's list that names a tag is held to the same rule, though the server serves it pinned to the digest recorded when it was written.

`feanor serve --allow python-service,go-service` limits which templates are offered, from either source.

## Not supported yet

- Multi-line inputs, list inputs and inputs that depend on other inputs.
- Steps after the repo is created (branch protection, team access, secrets).
- Updating projects when their template changes (planned as `propose_upgrade`).
