package kube

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/blakepettersson/feanor/internal/templates/oci"
)

func pkg(namespace, name, typ, ref string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": Group + "/" + Version,
		"kind":       "Package",
		"metadata":   map[string]any{"name": name, "namespace": namespace},
		"spec":       map[string]any{"type": typ, "ref": ref},
	}}
	return u
}

// recorder keeps every set of refs the watch publishes.
type recorder struct {
	mu   sync.Mutex
	sets [][]oci.Ref
}

func (r *recorder) set(refs []oci.Ref) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sets = append(r.sets, refs)
	return nil
}

func (r *recorder) waitFor(t *testing.T, want []oci.Ref) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		r.mu.Lock()
		var last []oci.Ref
		n := len(r.sets)
		if n > 0 {
			last = r.sets[n-1]
		}
		r.mu.Unlock()
		if n > 0 && slices.Equal(last, want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("refs = %v (after %d publishes), want %v", last, n, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestWatchPackages(t *testing.T) {
	scheme := runtime.NewScheme()
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme,
		map[schema.GroupVersionResource]string{PackagesGVR: "PackageList"},
		pkg("feanor", "go-service", TypeTemplate, "reg.test/t/go-service:1"),
		pkg("feanor", "a-policy", "policy", "reg.test/p/a:1"),               // not a template
		pkg("elsewhere", "intruder", TypeTemplate, "reg.test/t/intruder:1"), // another namespace
	)
	rec := &recorder{}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- WatchPackages(ctx, &Connection{Client: client, Namespace: "feanor"}, rec.set) }()

	// The initial list: only templates, only this namespace.
	rec.waitFor(t, []oci.Ref{{Ref: "reg.test/t/go-service:1", Name: "go-service"}})

	res := client.Resource(PackagesGVR).Namespace("feanor")
	if _, err := res.Create(ctx, pkg("feanor", "billing", TypeTemplate, "reg.test/t/billing:2"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	rec.waitFor(t, []oci.Ref{
		{Ref: "reg.test/t/billing:2", Name: "billing"},
		{Ref: "reg.test/t/go-service:1", Name: "go-service"},
	})

	if _, err := res.Update(ctx, pkg("feanor", "go-service", TypeTemplate, "reg.test/t/go-service:1@sha256:abc"), metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	rec.waitFor(t, []oci.Ref{
		{Ref: "reg.test/t/billing:2", Name: "billing"},
		{Ref: "reg.test/t/go-service:1@sha256:abc", Name: "go-service"},
	})

	if err := res.Delete(ctx, "billing", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	rec.waitFor(t, []oci.Ref{{Ref: "reg.test/t/go-service:1@sha256:abc", Name: "go-service"}})

	// A change in another namespace publishes nothing new.
	if _, err := client.Resource(PackagesGVR).Namespace("elsewhere").Create(ctx, pkg("elsewhere", "more", TypeTemplate, "reg.test/t/more:1"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	rec.waitFor(t, []oci.Ref{{Ref: "reg.test/t/go-service:1@sha256:abc", Name: "go-service"}})

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("WatchPackages after cancel: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("WatchPackages did not return after its context ended")
	}
}

// With no Packages at all, the watch still publishes once, so the template
// source knows the (empty) set is complete instead of waiting forever.
func TestWatchPackagesPublishesAnEmptySet(t *testing.T) {
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{PackagesGVR: "PackageList"})
	published := make(chan []oci.Ref, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		_ = WatchPackages(ctx, &Connection{Client: client, Namespace: "feanor"}, func(refs []oci.Ref) error {
			select {
			case published <- refs:
			default:
			}
			return nil
		})
	}()
	select {
	case refs := <-published:
		if len(refs) != 0 {
			t.Errorf("refs = %v, want none", refs)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no publish for an empty namespace")
	}
}

// SetRefs errors (a Package with a bad ref) don't stop the watch.
func TestWatchPackagesContinuesAfterSetError(t *testing.T) {
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{PackagesGVR: "PackageList"},
		pkg("feanor", "bad", TypeTemplate, "no tag"))
	rec := &recorder{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		_ = WatchPackages(ctx, &Connection{Client: client, Namespace: "feanor"}, func(refs []oci.Ref) error {
			_ = rec.set(refs)
			return fmt.Errorf("bad ref")
		})
	}()
	rec.waitFor(t, []oci.Ref{{Ref: "no tag", Name: "bad"}})
	if _, err := client.Resource(PackagesGVR).Namespace("feanor").Create(ctx, pkg("feanor", "good", TypeTemplate, "reg.test/t/good:1"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	rec.waitFor(t, []oci.Ref{{Ref: "no tag", Name: "bad"}, {Ref: "reg.test/t/good:1", Name: "good"}})
}

// The Package UID is passed on, so the source can tell a recreated Package
// from the one it replaced.
func TestTemplateRefsCarryTheUID(t *testing.T) {
	p := pkg("feanor", "svc", TypeTemplate, "reg.test/t/svc:1")
	p.SetUID("8f0c-uid")
	refs := templateRefs([]runtime.Object{p})
	if len(refs) != 1 || refs[0].ID != "8f0c-uid" {
		t.Errorf("refs = %+v, want ID 8f0c-uid", refs)
	}
}
