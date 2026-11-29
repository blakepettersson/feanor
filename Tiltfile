# Local dev harness: `tilt up` (or `make dev`).
#
# Everything runs as local processes; no cluster is needed.
# - An in-memory OCI registry (go-containerregistry's, via `go run`) at
#   localhost:5001 holds packages you push yourself (`feanor templates push
#   DIR localhost:5001/feanor/NAME:dev --packages .dev/packages.yaml`, which
#   lists it for feanor to pick up within seconds; in dev mode the entry
#   stays across restarts).
# - feanor runs as a local binary serving MCP over HTTP, with the packages
#   listed in .dev/packages.yaml, keeping its catalog where FEANOR_DEV_DB
#   says (below). Editing Go code rebuilds and restarts it.
# feanor serves packages unsigned unless FEANOR_DEV_VERIFY=1.
#
# FEANOR_DEV_PACKAGES picks which packages .dev/packages.yaml lists:
# - dev (the default): the bundled templates in the local registry, pushed
#   as packages tagged dev. Editing a template re-pushes it, and feanor
#   picks up the new build within a few seconds.
# - release: a release's packages.yaml (FEANOR_DEV_RELEASE, default the
#   latest; downloaded with gh), so the packages are the published ones on
#   GHCR, pinned by digest. Local edits to the bundled templates change
#   nothing here. With FEANOR_DEV_VERIFY=1, cosign checks packages.yaml's
#   signature and feanor verifies every package with the trust policy
#   deploy/k8s/feanor.yaml installs, as it does in-cluster, refusing
#   unsigned ones (your own pushes too).
#
# FEANOR_DEV_LIST picks where feanor reads that list from:
# - file (the default): .dev/packages.yaml, re-read as it changes.
# - database: the package list in the catalog's database, as a cluster
#   serves it, so it needs FEANOR_DEV_DB=container or host. dev pushes each
#   template with --publish, writing a revision whenever its build changes;
#   release imports the release's packages.yaml (replacing the list).
#   `feanor packages history` (with the DATABASE_URL below) shows them.
#
# FEANOR_DEV_PROVIDER picks where projects go: client (the default) hands
# the caller a download link, as a server on another machine must; local
# writes them to .dev/out.
#
# FEANOR_DEV_DB picks where the catalog is kept:
# - memory (the default unless DATABASE_URL is set): in feanor's process,
#   empty after every restart.
# - container: Postgres in Docker on 127.0.0.1:FEANOR_DEV_DB_PORT (5433),
#   the version the e2e tests use, its data in the feanor-dev-pgdata volume
#   so it survives restarts (of feanor, the container and Tilt). The db-reset
#   resource (manual) empties it. Needs Docker.
# - host: a Postgres you run, at DATABASE_URL (the default when that is
#   set). feanor verifies TLS unless the URL says otherwise, so a local one
#   without TLS needs ?sslmode=disable.

registry_port = os.getenv('FEANOR_DEV_REGISTRY_PORT', '5001')  # 5000 is AirPlay on macOS
registry = 'localhost:' + registry_port
# Keep it on loopback: feanor refuses its local provider on a non-loopback
# address unless --allow-local-on-network is passed.
addr = os.getenv('FEANOR_DEV_ADDR', '127.0.0.1:8090')
packages_file = '.dev/packages.yaml'
templates = ['go-service', 'python-service']

packages = os.getenv('FEANOR_DEV_PACKAGES', 'dev')
if packages not in ['dev', 'release']:
    fail('FEANOR_DEV_PACKAGES is %r; use dev or release' % packages)
list_from = os.getenv('FEANOR_DEV_LIST', 'file')
if list_from not in ['file', 'database']:
    fail('FEANOR_DEV_LIST is %r; use file or database' % list_from)
provider = os.getenv('FEANOR_DEV_PROVIDER', 'client')
if provider not in ['client', 'local']:
    fail('FEANOR_DEV_PROVIDER is %r; use client or local' % provider)
db = os.getenv('FEANOR_DEV_DB', 'host' if os.getenv('DATABASE_URL', '') else 'memory')
if db not in ['memory', 'container', 'host']:
    fail('FEANOR_DEV_DB is %r; use memory, container or host' % db)
db_port = os.getenv('FEANOR_DEV_DB_PORT', '5433')  # 5432 is a host Postgres's
db_container = 'feanor-dev-postgres'
if db == 'container':
    database_url = 'postgres://feanor:feanor@127.0.0.1:%s/feanor?sslmode=disable' % db_port
elif db == 'host':
    database_url = os.getenv('DATABASE_URL', '')
    if not database_url:
        fail('FEANOR_DEV_DB=host needs DATABASE_URL, e.g. postgres://user:pass@localhost:5432/feanor?sslmode=disable')
    if 'sslmode=' not in database_url and 'service=' not in database_url:
        print('DATABASE_URL has no sslmode: feanor will require verified TLS; add ?sslmode=disable for a local Postgres without it')
else:
    database_url = ''
    if list_from == 'database':
        fail('FEANOR_DEV_LIST=database needs a database: set FEANOR_DEV_DB=container (or host, with DATABASE_URL)')
release = os.getenv('FEANOR_DEV_RELEASE', '')  # empty: the latest release
verify = os.getenv('FEANOR_DEV_VERIFY', '') == '1'
if verify and packages != 'release':
    fail('FEANOR_DEV_VERIFY=1 needs FEANOR_DEV_PACKAGES=release: the dev packages are unsigned')

# --- database ---------------------------------------------------------------

db_deps = []
if db == 'container':
    local_resource(
        'postgres',
        # A container left behind by a crash would hold the name.
        serve_cmd='docker rm -f %s >/dev/null 2>&1; exec docker run --rm --name %s -p 127.0.0.1:%s:5432 -e POSTGRES_USER=feanor -e POSTGRES_PASSWORD=feanor -e POSTGRES_DB=feanor -v feanor-dev-pgdata:/var/lib/postgresql/data postgres:17-alpine' % (
            db_container, db_container, db_port),
        # Over TCP: while the image initialises a new volume, its server
        # listens only on a socket, then restarts.
        readiness_probe=probe(period_secs=2, exec=exec_action(['docker', 'exec', db_container, 'pg_isready', '-h', '127.0.0.1', '-U', 'feanor', '-d', 'feanor'])),
        links=[link('postgres://feanor:feanor@127.0.0.1:%s/feanor' % db_port, 'psql')],
        labels=['database'],
    )
    # Drops the database (disconnecting feanor) and makes it again, then
    # restarts feanor, which migrates the empty one on start. With
    # FEANOR_DEV_LIST=database the package list went with it, so the
    # packages are listed again first.
    tilt_port = os.getenv('TILT_PORT', '10350')  # this session's Tilt, which listens on TILT_PORT when set
    local_resource(
        'db-reset',
        cmd=' && '.join([
            'docker exec %s psql -v ON_ERROR_STOP=1 -U feanor -d postgres -c "DROP DATABASE IF EXISTS feanor WITH (FORCE)" -c "CREATE DATABASE feanor"' % db_container,
        ] + ([
            'tilt trigger %s --port %s' % ('templates-dev' if packages == 'dev' else 'packages-release', tilt_port),
        ] if list_from == 'database' else []) + [
            'tilt trigger feanor --port ' + tilt_port,
        ]),
        trigger_mode=TRIGGER_MODE_MANUAL,
        auto_init=False,
        resource_deps=['postgres'],
        labels=['database'],
    )
    db_deps = ['postgres']

# --- packages ---------------------------------------------------------------

local_resource(
    'build',
    cmd='make build',
    deps=['cmd', 'internal', 'go.mod', 'go.sum'],
    labels=['feanor'],
)

# In memory: restarting it empties it. Packages that then fail to load are
# logged by feanor; re-run templates-dev to push them again.
local_resource(
    'registry',
    serve_cmd='go run github.com/google/go-containerregistry/cmd/registry@v0.22.1 -port ' + registry_port,
    readiness_probe=probe(period_secs=2, http_get=http_get_action(port=int(registry_port), path='/v2/')),
    labels=['packages'],
)

package_deps = []
if packages == 'dev':
    # Each bundled template is pushed as an unsigned package tagged dev, and
    # push sets its entry in the packages file; a re-push moves the tag. One
    # resource, so the pushes run one at a time instead of racing to edit
    # the file, and entries you added yourself are kept. In the database,
    # each push is pinned by digest, so a revision is written only when a
    # template's build changes.
    if list_from == 'database':
        list_flags = '--publish --as tilt --reason ' + shlex.quote('tilt: templates-dev')
    else:
        list_flags = '--packages %s --tag-only' % packages_file
    local_resource(
        'templates-dev',
        cmd=' && '.join(['mkdir -p .dev'] + [
            './bin/feanor templates push templates/%s %s/feanor/%s:dev %s' % (name, registry, name, list_flags)
            for name in templates]),
        env={'DATABASE_URL': database_url} if list_from == 'database' else {},
        deps=['templates/' + name for name in templates],
        resource_deps=['build', 'registry'] + (db_deps if list_from == 'database' else []),
        labels=['packages'],
    )
    package_deps = ['templates-dev']
else:
    # The signer the in-cluster deployment trusts, so this checks exactly
    # what a cluster would.
    trust = [d for d in read_yaml_stream('deploy/k8s/feanor.yaml')
             if d['kind'] == 'ConfigMap' and d['metadata']['name'] == 'feanor-trust'][0]['data']['trust.yaml']
    signer = decode_yaml(trust)['signers'][0]
    local_resource(
        'packages-release',
        cmd=' && '.join([
            'mkdir -p .dev/release .dev/docker-anonymous',
            # No tag: gh downloads the latest release's files.
            'gh release download %s--repo blakepettersson/feanor --pattern "packages.yaml*" --dir .dev/release --clobber' % (
                shlex.quote(release) + ' ' if release else ''),
        ] + ([
            "command -v cosign >/dev/null || { echo 'FEANOR_DEV_VERIFY=1 needs cosign to check packages.yaml (brew install cosign)' >&2; exit 1; }",
            'cosign verify-blob .dev/release/packages.yaml --bundle .dev/release/packages.yaml.sigstore.json --certificate-identity-regexp %s --certificate-oidc-issuer %s' % (
                shlex.quote(signer['subjectRegExp']), shlex.quote(signer['issuer'])),
            'printf %%s %s > .dev/trust.yaml' % shlex.quote(trust),
        ] if verify else []) + [
            # Releases before packages files shipped Package resources.
            "if grep -q '^kind: Package' .dev/release/packages.yaml; then echo 'this release predates packages files (its packages.yaml holds Package resources); set FEANOR_DEV_RELEASE to a newer one' >&2; exit 1; fi",
        ] + ([
            # Replaces the list; an unchanged one writes nothing.
            './bin/feanor packages import .dev/release/packages.yaml --as tilt --reason ' + shlex.quote('tilt: packages-release ' + (release or 'latest')),
        ] if list_from == 'database' else [
            'cp .dev/release/packages.yaml ' + packages_file,
        ])),
        env=dict({
            # Read anonymously, as feanor pulls them (below).
            'DOCKER_CONFIG': '.dev/docker-anonymous',
        }, **({'DATABASE_URL': database_url} if list_from == 'database' else {})),
        deps=['deploy/k8s/feanor.yaml'],
        resource_deps=(['build'] + db_deps) if list_from == 'database' else [],
        labels=['packages'],
    )
    package_deps = ['packages-release']

# --- feanor -----------------------------------------------------------------

local_resource(
    'feanor',
    serve_cmd=' '.join([
        './bin/feanor serve --transport http --addr ' + addr,
    ] + ([] if list_from == 'database' else [
        '--packages ' + packages_file,
    ]) + [
        # Re-pushes move dev tags; pick them up quickly.
        '--template-resolve-interval 5s',
        '--trust-policy .dev/trust.yaml' if verify else '--allow-unsigned',
    ] + ([
        # Plain HTTP is fine: the address is loopback.
        '--provider client --public-url http://%s --insecure-public-url' % addr,
    ] if provider == 'client' else ['--out .dev/out'])),
    serve_env=dict({
        # Empty keeps the catalog in memory.
        'DATABASE_URL': database_url,
    }, **({} if packages == 'dev' else {
        # No credentials: the release packages are public, and a cluster
        # pulls them without any, so a stale GHCR login here can't refuse
        # them or hide a package that has turned private.
        'DOCKER_CONFIG': '.dev/docker-anonymous',
    })),
    deps=['bin/feanor'],
    # After the packages: the registry starts empty, and a package that
    # isn't there yet is only retried after a back-off.
    resource_deps=['build', 'registry'] + package_deps + db_deps,
    readiness_probe=probe(period_secs=2, http_get=http_get_action(port=int(addr.split(':')[-1]), path='/healthz')),
    links=[link('http://%s/mcp' % addr, 'MCP endpoint')],
    labels=['feanor'],
)
