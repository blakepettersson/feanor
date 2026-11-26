# Local dev harness: `tilt up` (or `make dev`).
#
# Everything runs as local processes; Tilt only sets up the cluster side.
# - The local Kubernetes cluster gets the Package CRD, a feanor-dev
#   namespace and one Package per bundled template.
# - feanor runs as a local binary, outside the cluster, watching those
#   Packages and serving MCP over HTTP. The catalog is in memory unless
#   DATABASE_URL is set. Editing Go code rebuilds and restarts it.
#
# An in-memory OCI registry (go-containerregistry's, via `go run`) at
# localhost:5001 holds packages you push yourself (`feanor templates push
# DIR localhost:5001/feanor/NAME:dev`, plus a Package pointing at it).
# feanor serves packages unsigned unless FEANOR_DEV_VERIFY=1.
#
# FEANOR_DEV_PACKAGES picks where the bundled templates' Packages point:
# - dev (the default): the local registry, pushed as packages tagged dev.
#   Editing a template re-pushes it, and feanor picks up the new build
#   within a few seconds.
# - release: a release's packages.yaml (FEANOR_DEV_RELEASE, default the
#   latest; downloaded with gh), so the Packages are the published ones on
#   GHCR, pinned by digest. Local edits to the bundled templates change
#   nothing here. With FEANOR_DEV_VERIFY=1, cosign checks packages.yaml's
#   signature and feanor verifies every package with the trust policy
#   deploy/k8s/feanor.yaml installs, as it does in-cluster, refusing
#   unsigned ones (your own pushes too).
#
# FEANOR_DEV_PROVIDER picks where projects go: client (the default) hands
# the caller a download link, as a server on another machine must; local
# writes them to .dev/out.
#
# The cluster is your current kube context, as long as it's local (see
# is_local below); FEANOR_DEV_CONTEXT=<name> picks another. feanor gets a
# kubeconfig holding only that context, so switching contexts elsewhere
# can't point it at another cluster.

ctx = os.getenv('FEANOR_DEV_CONTEXT', k8s_context())
kubectl = 'kubectl --context=%s' % shlex.quote(ctx)

def is_local(ctx):
    """A context is local if its name is a local tool's or its API server is
    on this machine, which covers plain k3s (context "default")."""
    if any([ctx.startswith(p) for p in ['k3d-', 'kind-', 'minikube', 'orbstack', 'docker-desktop', 'rancher-desktop', 'colima']]):
        return True
    server = str(local('%s config view --minify -o jsonpath={.clusters[0].cluster.server}' % kubectl, quiet=True)).strip()
    host = server.split('://')[-1].split('/')[0].rsplit(':', 1)[0].strip('[]')
    return host in ['127.0.0.1', 'localhost', '::1', '0.0.0.0']

if not is_local(ctx):
    fail("kube context %r isn't a local cluster; this harness writes a CRD and Packages to it. " % ctx +
         "Switch to a local one, or name it with FEANOR_DEV_CONTEXT.")

namespace = 'feanor-dev'
registry_port = os.getenv('FEANOR_DEV_REGISTRY_PORT', '5001')  # 5000 is AirPlay on macOS
registry = 'localhost:' + registry_port
# Keep it on loopback: feanor refuses its local provider on a non-loopback
# address unless --allow-local-on-network is passed.
addr = os.getenv('FEANOR_DEV_ADDR', '127.0.0.1:8090')
kubeconfig = '.dev/kubeconfig'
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

# --- cluster ----------------------------------------------------------------

local_resource(
    'cluster',
    cmd=' && '.join([
        'mkdir -p .dev',
        '%s config view --minify --flatten > %s' % (kubectl, kubeconfig),
        '%s apply -f deploy/k8s/crd-package.yaml' % kubectl,
        '%s wait --for=condition=established --timeout=60s crd/packages.feanor.blakepettersson.github.io' % kubectl,
        '%s create namespace %s --dry-run=client -o yaml | %s apply -f -' % (kubectl, namespace, kubectl),
    ]),
    deps=['deploy/k8s/crd-package.yaml'],
    labels=['cluster'],
)

# --- packages ---------------------------------------------------------------

local_resource(
    'build',
    cmd='make build',
    deps=['cmd', 'internal', 'go.mod', 'go.sum'],
    labels=['feanor'],
)

# In memory: restarting it empties it. Packages that then fail to load say
# so in their status; re-run the template resources to push them again.
local_resource(
    'registry',
    serve_cmd='go run github.com/google/go-containerregistry/cmd/registry@v0.22.1 -port ' + registry_port,
    readiness_probe=probe(period_secs=2, http_get=http_get_action(port=int(registry_port), path='/v2/')),
    labels=['packages'],
)

package_deps = []
if packages == 'dev':
    # Each bundled template is pushed as an unsigned package tagged dev, and a
    # Package points at that tag; a re-push moves the tag.
    for name in templates:
        ref = '%s/feanor/%s:dev' % (registry, name)
        package = '\n'.join([
            'apiVersion: feanor.blakepettersson.github.io/v1alpha1',
            'kind: Package',
            'metadata: {name: %s, namespace: %s}' % (name, namespace),
            'spec: {type: template, ref: "%s"}' % ref,
        ])
        local_resource(
            'template-' + name,
            cmd='./bin/feanor templates push templates/%s %s && printf %%s %s | %s apply -f -' % (
                name, ref, shlex.quote(package), kubectl),
            deps=['templates/' + name],
            resource_deps=['build', 'registry', 'cluster'],
            labels=['packages'],
        )
    package_deps = ['template-' + name for name in templates]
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
            # The dev Packages have the same names, so this replaces them.
            '%s apply -n %s -f .dev/release/packages.yaml' % (kubectl, namespace),
        ]),
        deps=['deploy/k8s/feanor.yaml'],
        resource_deps=['cluster'],
        labels=['packages'],
    )
    package_deps = ['packages-release']

# --- feanor -----------------------------------------------------------------

local_resource(
    'feanor',
    serve_cmd=' '.join([
        './bin/feanor serve --transport http --addr ' + addr,
        '--watch-packages --packages-namespace ' + namespace,
        # Re-pushes move dev tags; pick them up quickly.
        '--template-resolve-interval 5s',
        '--trust-policy .dev/trust.yaml' if verify else '--allow-unsigned',
    ] + ([
        # Plain HTTP is fine: the address is loopback.
        '--provider client --public-url http://%s --insecure-public-url' % addr,
    ] if provider == 'client' else ['--out .dev/out'])),
    serve_env=dict({
        'KUBECONFIG': kubeconfig,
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
    resource_deps=['build', 'cluster', 'registry'] + package_deps,
    readiness_probe=probe(period_secs=2, http_get=http_get_action(port=int(addr.split(':')[-1]), path='/healthz')),
    links=[link('http://%s/mcp' % addr, 'MCP endpoint')],
    labels=['feanor'],
)
