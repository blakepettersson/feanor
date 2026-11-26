# Local dev harness: `tilt up` (or `make dev`).
#
# Everything runs as local processes; no cluster is needed.
# - An in-memory OCI registry (go-containerregistry's, via `go run`) at
#   localhost:5001 holds packages you push yourself (`feanor templates push
#   DIR localhost:5001/feanor/NAME:dev --packages .dev/packages.yaml`, which
#   lists it for feanor to pick up within seconds; in dev mode the entry
#   stays across restarts).
# - feanor runs as a local binary serving MCP over HTTP, with the packages
#   listed in .dev/packages.yaml. The catalog is in memory unless
#   DATABASE_URL is set. Editing Go code rebuilds and restarts it.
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
# FEANOR_DEV_PROVIDER picks where projects go: client (the default) hands
# the caller a download link, as a server on another machine must; local
# writes them to .dev/out.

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
provider = os.getenv('FEANOR_DEV_PROVIDER', 'client')
if provider not in ['client', 'local']:
    fail('FEANOR_DEV_PROVIDER is %r; use client or local' % provider)
release = os.getenv('FEANOR_DEV_RELEASE', '')  # empty: the latest release
verify = os.getenv('FEANOR_DEV_VERIFY', '') == '1'
if verify and packages != 'release':
    fail('FEANOR_DEV_VERIFY=1 needs FEANOR_DEV_PACKAGES=release: the dev packages are unsigned')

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
    # the file, and entries you added yourself are kept.
    local_resource(
        'templates-dev',
        cmd=' && '.join(['mkdir -p .dev'] + [
            './bin/feanor templates push templates/%s %s/feanor/%s:dev --packages %s --tag-only' % (name, registry, name, packages_file)
            for name in templates]),
        deps=['templates/' + name for name in templates],
        resource_deps=['build', 'registry'],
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
            'cp .dev/release/packages.yaml ' + packages_file,
        ]),
        deps=['deploy/k8s/feanor.yaml'],
        labels=['packages'],
    )
    package_deps = ['packages-release']

# --- feanor -----------------------------------------------------------------

local_resource(
    'feanor',
    serve_cmd=' '.join([
        './bin/feanor serve --transport http --addr ' + addr,
        '--packages ' + packages_file,
        # Re-pushes move dev tags; pick them up quickly.
        '--template-resolve-interval 5s',
        '--trust-policy .dev/trust.yaml' if verify else '--allow-unsigned',
    ] + ([
        # Plain HTTP is fine: the address is loopback.
        '--provider client --public-url http://%s --insecure-public-url' % addr,
    ] if provider == 'client' else ['--out .dev/out'])),
    serve_env=dict({
        # Empty keeps the catalog in memory.
        'DATABASE_URL': os.getenv('DATABASE_URL', ''),
    }, **({} if packages == 'dev' else {
        # No credentials: the release packages are public, and a cluster
        # pulls them without any, so a stale GHCR login here can't refuse
        # them or hide a package that has turned private.
        'DOCKER_CONFIG': '.dev/docker-anonymous',
    })),
    deps=['bin/feanor'],
    # After the packages: the registry starts empty, and a package that
    # isn't there yet is only retried after a back-off.
    resource_deps=['build', 'registry'] + package_deps,
    readiness_probe=probe(period_secs=2, http_get=http_get_action(port=int(addr.split(':')[-1]), path='/healthz')),
    links=[link('http://%s/mcp' % addr, 'MCP endpoint')],
    labels=['feanor'],
)
