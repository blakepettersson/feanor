# Local dev harness: `tilt up` (or `make dev`).
#
# Everything runs as local processes; Tilt only sets up the cluster side.
# - The local Kubernetes cluster gets the Package CRD, a feanor-dev
#   namespace and one Package per bundled template.
# - An in-memory OCI registry (go-containerregistry's, via `go run`) holds
#   the bundled templates as packages tagged dev.
# - feanor runs as a local binary, outside the cluster, watching those
#   Packages and serving MCP over HTTP. The catalog is in memory unless
#   DATABASE_URL is set.
# Editing Go code rebuilds and restarts feanor; editing a template re-pushes
# it, and feanor picks up the new build within a few seconds.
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

# --- registry and packages --------------------------------------------------

# In memory: restarting it empties it. Packages that then fail to load say
# so in their status; re-run the template resources to push them again.
local_resource(
    'registry',
    serve_cmd='go run github.com/google/go-containerregistry/cmd/registry@v0.22.1 -port ' + registry_port,
    readiness_probe=probe(period_secs=2, http_get=http_get_action(port=int(registry_port), path='/v2/')),
    labels=['packages'],
)

local_resource(
    'build',
    cmd='make build',
    deps=['cmd', 'internal', 'go.mod', 'go.sum'],
    labels=['feanor'],
)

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

# --- feanor -----------------------------------------------------------------

local_resource(
    'feanor',
    serve_cmd=' '.join([
        './bin/feanor serve --transport http --addr ' + addr,
        '--watch-packages --packages-namespace ' + namespace,
        '--allow-unsigned',
        # Re-pushes move the dev tag; pick them up quickly.
        '--template-resolve-interval 5s',
        '--out .dev/out',
    ]),
    serve_env={
        'KUBECONFIG': kubeconfig,
        # Empty keeps the catalog in memory.
        'DATABASE_URL': os.getenv('DATABASE_URL', ''),
    },
    deps=['bin/feanor'],
    # After the pushes: the registry starts empty, and a package that isn't
    # there yet is only retried after a back-off.
    resource_deps=['build', 'cluster'] + ['template-' + name for name in templates],
    readiness_probe=probe(period_secs=2, http_get=http_get_action(port=int(addr.split(':')[-1]), path='/healthz')),
    links=[link('http://%s/mcp' % addr, 'MCP endpoint')],
    labels=['feanor'],
)
