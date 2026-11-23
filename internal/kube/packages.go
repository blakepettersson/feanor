// Package kube watches Package resources and feeds the template packages
// they name to the OCI template source. It is the only package that imports
// the Kubernetes client.
//
// A Package installs one package: spec.ref is its OCI reference (a tag,
// optionally pinned by digest) and metadata.name is the template name the
// package must declare. Only Packages in one namespace, the server's own,
// are read, so other namespaces can't add templates.
package kube

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/blakepettersson/feanor/internal/templates/oci"
)

// The Package resource; deploy/k8s/crd-package.yaml defines it.
const (
	Group    = "feanor.blakepettersson.github.io"
	Version  = "v1alpha1"
	Resource = "packages"
	// TypeTemplate is the only spec.type so far; others are ignored, so a
	// newer CRD can add package types without breaking an older server.
	TypeTemplate = "template"
)

// initialSyncTimeout bounds the initial list. Check has already shown the
// API is reachable, so a minute only runs out when something is wrong.
const initialSyncTimeout = time.Minute

// checkTimeout bounds Check's one list call, since the client has no
// timeout of its own: a hung API server fails startup instead of hanging it.
const checkTimeout = 30 * time.Second

// PackagesGVR identifies the Package resource.
var PackagesGVR = schema.GroupVersionResource{Group: Group, Version: Version, Resource: Resource}

// Connection is a client and the namespace whose Packages it reads.
type Connection struct {
	Client    dynamic.Interface
	Namespace string
}

// Connect uses the in-cluster service account, or outside a cluster the
// kubeconfig ($KUBECONFIG or ~/.kube/config). The namespace is namespace if
// set, else the pod's own (or the kubeconfig context's).
func Connect(namespace string) (*Connection, error) {
	cfg := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{})
	rest, err := cfg.ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("kubernetes config: %w", err)
	}
	if namespace == "" {
		if namespace, _, err = cfg.Namespace(); err != nil {
			return nil, fmt.Errorf("kubernetes namespace: %w", err)
		}
	}
	client, err := dynamic.NewForConfig(rest)
	if err != nil {
		return nil, err
	}
	return &Connection{Client: client, Namespace: namespace}, nil
}

// Check lists Packages once, so a missing CRD or missing permission fails at
// startup with a clear error, rather than as an informer retrying forever
// while templates never load.
func Check(ctx context.Context, c *Connection) error {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	_, err := c.Client.Resource(PackagesGVR).Namespace(c.Namespace).List(ctx, metav1.ListOptions{Limit: 1})
	if err != nil {
		return fmt.Errorf("can't list Package resources in namespace %q (is deploy/k8s/crd-package.yaml applied, and may this identity list packages.%s?): %w", c.Namespace, Group, err)
	}
	return nil
}

// WatchPackages calls set with the template refs of every Package in the
// namespace: once when the initial list has loaded, then whenever a Package
// is added, changed or removed. It returns when ctx ends, or with an error
// if the initial list can't be loaded.
func WatchPackages(ctx context.Context, c *Connection, set func([]oci.Ref) error) error {
	factory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(c.Client, 0, c.Namespace, nil)
	informer := factory.ForResource(PackagesGVR)
	changed := make(chan struct{}, 1)
	notify := func(any) {
		select {
		case changed <- struct{}{}:
		default: // a publish is already pending; it reads the latest state
		}
	}
	if _, err := informer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    notify,
		UpdateFunc: func(_, obj any) { notify(obj) },
		DeleteFunc: notify,
	}); err != nil {
		return err
	}
	factory.Start(ctx.Done())
	defer factory.Shutdown()
	// Publishing before the initial list has loaded would serve a partial
	// set of templates as if it were complete. The informer retries forever,
	// so bound the wait: failing lets the server exit and be restarted.
	syncCtx, cancel := context.WithTimeout(ctx, initialSyncTimeout)
	synced := cache.WaitForCacheSync(syncCtx.Done(), informer.Informer().HasSynced)
	cancel()
	if !synced {
		if ctx.Err() != nil {
			return nil // a normal shutdown, not a failure
		}
		return fmt.Errorf("the Package resources in namespace %q didn't load within %s; check the API server and that this identity may list and watch packages.%s", c.Namespace, initialSyncTimeout, Group)
	}
	slog.Info("watching Package resources", "namespace", c.Namespace)
	for {
		objs, err := informer.Lister().ByNamespace(c.Namespace).List(labels.Everything())
		if err != nil {
			return err
		}
		refs := templateRefs(objs)
		// SetRefs reports bad references, but keeps them so that tool calls
		// can say what is wrong; log and carry on.
		if err := set(refs); err != nil {
			slog.Warn("Package resources with unusable references", "err", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-changed:
		}
	}
}

// templateRefs turns Packages into refs, sorted by name so the same set of
// Packages always gives the same list.
func templateRefs(objs []runtime.Object) []oci.Ref {
	var refs []oci.Ref
	for _, o := range objs {
		u, ok := o.(*unstructured.Unstructured)
		if !ok {
			continue
		}
		typ, _, _ := unstructured.NestedString(u.Object, "spec", "type")
		if typ != TypeTemplate {
			continue
		}
		ref, _, _ := unstructured.NestedString(u.Object, "spec", "ref")
		// The UID tells a recreated Package from the one it replaced, even
		// when one list never saw the gap between them.
		refs = append(refs, oci.Ref{Ref: ref, Name: u.GetName(), ID: string(u.GetUID())})
	}
	slices.SortFunc(refs, func(a, b oci.Ref) int { return strings.Compare(a.Name, b.Name) })
	return refs
}
