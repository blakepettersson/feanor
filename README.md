# Feanor

An AI-native internal developer portal whose main interface is MCP. Ask your agent for a new service: Feanor previews it from one of your organisation's templates, creates the repo when you confirm, and keeps a catalog of what exists.

> Status: early. No authentication yet: run it locally, or in-cluster without public exposure.

This page gets you from nothing to a project made from your own template in a few minutes. Everything else is in the [reference](docs/reference.md), the [template guide](docs/templates.md) and the [development notes](docs/development.md).

## 1. Install

Download the binary for your platform (`darwin` or `linux`, `arm64` or `amd64`) from the [latest release](https://github.com/blakepettersson/feanor/releases/latest) and put it on your `PATH`:

<!-- readme-test: install -->
```sh
v=v0.4.0; os=darwin; arch=arm64
curl -fsSLo feanor "https://github.com/blakepettersson/feanor/releases/download/$v/feanor_${v}_${os}_${arch}"
chmod +x feanor && mkdir -p ~/bin && mv feanor ~/bin/
export PATH="$HOME/bin:$PATH"   # if ~/bin isn't on it yet; add this to your shell's profile to keep it
```

Each release's checksums are signed; [checking them](docs/reference.md#installing-a-release) takes a few more lines, and covers Windows (`windows_amd64.exe`).

## 2. Start Feanor and connect your agent

In one terminal, start the server and leave it running:

<!-- readme-test: serve -->
```sh
mkdir -p ~/feanor/templates && cd ~/feanor
feanor serve --transport http --templates templates --out out
```

It listens on `127.0.0.1:8080` only, keeps its catalog in memory until it stops, serves the templates in `templates/` (re-read on every call, so new or edited ones show up at once), and writes the projects it creates under `out/`. Its log shows how it's set up, and why a template fails to load.

In another, point your agent at it:

<!-- readme-test: connect -->
```sh
claude mcp add --transport http feanor http://127.0.0.1:8080/mcp --header "X-Feanor-User: $USER"
```

Any MCP client that speaks Streamable HTTP works. The header says who you are, for the projects you create; without it you're `anonymous`. If port 8080 is taken, add `--addr 127.0.0.1:8081` and change the URL to match.

## 3. Have your agent make a template

Pick a repository you'd like new services to start from, and ask:

> *Turn ~/src/billing-api into a Feanor template called go-api, in ~/feanor/templates. The name and the owning team should be inputs.*

- it runs `feanor templates init`, which copies the project's tracked files, turns every spelling of each chosen value into an input, and refuses likely secrets;
- it fixes what init's checks report, until rendering the template with the original values gives back the original project;
- it writes the descriptions in `feanor.yaml` that agents read when they help someone choose;
- it renders a sample with new values and shows you the files.

To do it by hand instead, `feanor templates init --help` and the [template guide](docs/templates.md#start-from-an-existing-project) have the commands. No suitable project? Copy one of the examples in [`templates/`](templates).

## 4. Create a project from it

Ask: *"Create a new go-api called orders owned by checkout."*

The agent lists the templates, asks for any input it can't work out, and shows a preview: the files, the key files and the repo settings. When you confirm, Feanor writes the project to `~/feanor/out/orders` as a git repository with one commit. *"What projects do we have?"* lists what it has created.

## 5. Share it with your team

So far everything runs on your machine. To create real GitHub repositories, stop the server and start it again with a token ([the permissions it needs](docs/reference.md#creating-github-repositories)) and an org:

<!-- readme-test: github -->
```sh
GITHUB_TOKEN=... feanor serve --transport http --templates templates --provider github --github-org your-org
```

To serve templates to a team, publish them as OCI packages to a registry and run one shared server, reachable only inside your network. The agent can publish for you (*"publish go-api to ghcr.io/your-org/feanor-templates"*), or, after `docker login`:

<!-- readme-test: team -->
```sh
feanor templates push ~/feanor/templates/go-api ghcr.io/your-org/feanor-templates/go-api --packages packages.yaml
GITHUB_TOKEN=... feanor serve --transport http --addr :8080 --allowed-host feanor.internal \
  --packages packages.yaml --allow-unsigned --provider github --github-org your-org
```

Teammates add it with `claude mcp add --transport http feanor http://feanor.internal:8080/mcp`. Editing `packages.yaml` (another `push`, or by hand) changes what the server offers while it runs.

For signing (`--trust-policy`), keeping the list of templates in Postgres with history and rollback (`feanor packages`), discovering the org's existing repositories, and deploying to a cluster (`deploy/k8s`), see the [reference](docs/reference.md).

## License

[Apache License 2.0](LICENSE). See [NOTICE](NOTICE) for third-party attributions.
