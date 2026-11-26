package kube

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"
	"unicode/utf8"

	coordv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	"github.com/blakepettersson/feanor/internal/templates"
	"github.com/blakepettersson/feanor/internal/templates/oci"
)

var t0 = time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)

func build(t *testing.T, version, signer string) *templates.Template {
	t.Helper()
	tpl, err := templates.Load(fstest.MapFS{
		"feanor.yaml":          {Data: []byte("name: svc\nversion: " + version + "\nrepo: {name: x}\n")},
		"files/README.md.tmpl": {Data: []byte(version)},
	})
	if err != nil {
		t.Fatal(err)
	}
	tpl.Origin = templates.Origin{Repository: "reg.test/t/svc", ManifestDigest: "sha256:m" + version, Signer: signer}
	return tpl
}

func TestStatusFor(t *testing.T) {
	ref := oci.Ref{Ref: "reg.test/t/svc:1", Name: "svc", ID: "uid-1"}
	signed, unsigned := build(t, "1.0.0", "https://github.com/acme/ci"), build(t, "1.0.0", "")
	for _, tc := range []struct {
		name           string
		st             oci.RefStatus
		status, reason string
		message        string // substring
		digests        bool
		signer         any
	}{
		{"verified", oci.RefStatus{Ref: ref, Template: signed}, "True", ReasonVerified, "signed by https://github.com/acme/ci", true, "https://github.com/acme/ci"},
		{"unsigned", oci.RefStatus{Ref: ref, Template: unsigned}, "True", ReasonLoaded, "signatures not checked", true, nil},
		{"stale", oci.RefStatus{Ref: ref, Template: signed, Err: errors.New("registry down")}, "True", ReasonStale, "latest attempt failed: registry down", true, "https://github.com/acme/ci"},
		{"loading", oci.RefStatus{Ref: ref}, "Unknown", ReasonLoading, "fetching", false, nil},
		{"ref changed, new one loading", oci.RefStatus{Ref: ref, Template: unsigned, Pending: true}, "Unknown", ReasonUpdating, "from the previous ref while fetching reg.test/t/svc:1", true, nil},
		{"failed", oci.RefStatus{Ref: ref, Err: errors.New("unsigned: no Sigstore bundle")}, "False", ReasonFailed, "no Sigstore bundle", false, nil},
	} {
		got := statusFor(tc.st, 7, nil, t0)
		c := readyCondition(got)
		if c == nil || c["status"] != tc.status || c["reason"] != tc.reason || !strings.Contains(c["message"].(string), tc.message) {
			t.Errorf("%s: Ready = %v", tc.name, c)
			continue
		}
		if got["observedGeneration"] != int64(7) || c["observedGeneration"] != int64(7) {
			t.Errorf("%s: observedGeneration = %v / %v", tc.name, got["observedGeneration"], c["observedGeneration"])
		}
		if (got["manifestDigest"] != nil) != tc.digests || (got["contentDigest"] != nil) != tc.digests {
			t.Errorf("%s: digests = %v, %v", tc.name, got["manifestDigest"], got["contentDigest"])
		}
		if got["signer"] != tc.signer {
			t.Errorf("%s: signer = %v, want %v", tc.name, got["signer"], tc.signer)
		}
	}
}

func TestStatusForKeepsTransitionTimeWhileStatusHolds(t *testing.T) {
	ref := oci.Ref{Ref: "reg.test/t/svc:1", Name: "svc", ID: "uid-1"}
	first := statusFor(oci.RefStatus{Ref: ref, Template: build(t, "1.0.0", "")}, 1, nil, t0)
	// Still True (now Stale), an hour later: the transition time stays.
	later := statusFor(oci.RefStatus{Ref: ref, Template: build(t, "1.0.0", ""), Err: errors.New("x")}, 1, first, t0.Add(time.Hour))
	if readyCondition(later)["lastTransitionTime"] != t0.Format(time.RFC3339) {
		t.Errorf("transition time moved while Ready stayed True: %v", readyCondition(later))
	}
	// Now False: it moves.
	failed := statusFor(oci.RefStatus{Ref: ref, Err: errors.New("x")}, 1, later, t0.Add(2*time.Hour))
	if readyCondition(failed)["lastTransitionTime"] != t0.Add(2*time.Hour).Format(time.RFC3339) {
		t.Errorf("transition time didn't move when Ready became False: %v", readyCondition(failed))
	}
}

func TestStatusMessageIsBounded(t *testing.T) {
	long := strings.Repeat("x", 10*maxMessage)
	for name, st := range map[string]oci.RefStatus{
		"long error":         {Ref: oci.Ref{ID: "u"}, Err: errors.New(long)},
		"updating, long ref": {Ref: oci.Ref{ID: "u", Ref: "reg.test/" + long + ":2"}, Template: build(t, "1.0.0", ""), Pending: true},
	} {
		if m := readyCondition(statusFor(st, 1, nil, t0))["message"].(string); len(m) > maxMessage {
			t.Errorf("%s: message is %d bytes, limit %d", name, len(m), maxMessage)
		}
	}
}

// watched starts Watch on a fake cluster holding objs and waits for its
// initial list, so writeOnce has a lister.
func watched(t *testing.T, objs ...runtime.Object) (*Packages, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{PackagesGVR: "PackageList"}, objs...)
	p := NewPackages(&Connection{Client: client, Namespace: "feanor"})
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	go func() { _ = p.Watch(ctx, func([]oci.Ref) error { return nil }) }()
	select {
	case <-p.synced:
	case <-time.After(5 * time.Second):
		t.Fatal("watch did not sync")
	}
	return p, client
}

func withUID(u *unstructured.Unstructured, uid string, generation int64) *unstructured.Unstructured {
	u.SetUID(types.UID(uid))
	u.SetGeneration(generation)
	return u
}

func statusPatches(client *dynamicfake.FakeDynamicClient) int {
	n := 0
	for _, a := range client.Actions() {
		if a.GetVerb() == "patch" && a.GetSubresource() == "status" {
			n++
		}
	}
	return n
}

func currentStatus(t *testing.T, client *dynamicfake.FakeDynamicClient, name string) map[string]any {
	t.Helper()
	u, err := client.Resource(PackagesGVR).Namespace("feanor").Get(t.Context(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	st, _, _ := unstructured.NestedMap(u.Object, "status")
	return st
}

func TestWriteOnce(t *testing.T) {
	p, client := watched(t,
		withUID(pkg("feanor", "svc", TypeTemplate, "reg.test/t/svc:1"), "uid-1", 3),
		withUID(pkg("feanor", "other", TypeTemplate, "reg.test/t/other:2"), "uid-2", 1),
		withUID(pkg("feanor", "moved", TypeTemplate, "reg.test/t/moved:2"), "uid-3", 2),
	)
	p.Publish([]oci.RefStatus{
		{Ref: oci.Ref{Ref: "reg.test/t/svc:1", Name: "svc", ID: "uid-1"}, Template: build(t, "1.0.0", "")},
		// From a Package that was deleted and recreated: not this one.
		{Ref: oci.Ref{Ref: "reg.test/t/other:2", Name: "other", ID: "uid-old"}, Template: build(t, "2.0.0", "")},
		// For the ref before the spec moved on.
		{Ref: oci.Ref{Ref: "reg.test/t/moved:1", Name: "moved", ID: "uid-3"}, Template: build(t, "1.0.0", "")},
		// From a flag: has no Package.
		{Ref: oci.Ref{Ref: "reg.test/t/flag:1", Name: "flag"}, Template: build(t, "1.0.0", "")},
	})
	p.writeOnce(t.Context(), t0)

	st := currentStatus(t, client, "svc")
	if st["manifestDigest"] != "sha256:m1.0.0" || st["version"] != "1.0.0" || readyCondition(st)["reason"] != ReasonLoaded {
		t.Errorf("svc status = %v", st)
	}
	for _, name := range []string{"other", "moved"} {
		if st := currentStatus(t, client, name); len(st) != 0 {
			t.Errorf("%s got status %v from results meant for something else", name, st)
		}
	}
	if n := statusPatches(client); n != 1 {
		t.Errorf("%d status patches, want 1", n)
	}

	// Unchanged results: no further write once the cache has the new status.
	waitForStatus(t, p, "svc")
	p.writeOnce(t.Context(), t0.Add(time.Minute))
	if n := statusPatches(client); n != 1 {
		t.Errorf("%d status patches after an unchanged check, want 1", n)
	}

	// The build fails to load later: Ready goes False and the digests go.
	p.Publish([]oci.RefStatus{{Ref: oci.Ref{Ref: "reg.test/t/svc:1", Name: "svc", ID: "uid-1"}, Err: errors.New("gone")}})
	p.writeOnce(t.Context(), t0.Add(2*time.Minute))
	st = currentStatus(t, client, "svc")
	if readyCondition(st)["status"] != "False" || st["manifestDigest"] != nil || st["version"] != nil {
		t.Errorf("svc status after failure = %v", st)
	}
}

// waitForStatus waits until the watch's cache shows name with a status, as
// writeOnce compares against the cache.
func waitForStatus(t *testing.T, p *Packages, name string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if o, err := p.lister.Get(name); err == nil {
			if st, _, _ := unstructured.NestedMap(o.(*unstructured.Unstructured).Object, "status"); len(st) > 0 {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("cache never showed %s's status", name)
}

// Only the replica holding the Lease writes status.
func TestWriteStatusOnlyWhileLeading(t *testing.T) {
	results := []oci.RefStatus{{Ref: oci.Ref{Ref: "reg.test/t/svc:1", Name: "svc", ID: "uid-1"}, Template: build(t, "1.0.0", "")}}
	for _, tc := range []struct {
		name  string
		held  bool // another replica holds a current Lease
		wants int
	}{
		{"free lease", false, 1},
		{"held by another replica", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, client := watched(t, withUID(pkg("feanor", "svc", TypeTemplate, "reg.test/t/svc:1"), "uid-1", 1))
			kube := kubefake.NewClientset()
			if tc.held {
				holder, d := "other-replica", int32(3600)
				now := metav1.NewMicroTime(time.Now())
				if _, err := kube.CoordinationV1().Leases("feanor").Create(t.Context(), &coordv1.Lease{
					Name: leaseName, Namespace: "feanor",
					Spec: coordv1.LeaseSpec{HolderIdentity: &holder, LeaseDurationSeconds: &d, AcquireTime: &now, RenewTime: &now},
				}, metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			p.conn.Leases = kube.CoordinationV1()
			p.Publish(results)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			done := make(chan struct{})
			go func() { defer close(done); _ = p.WriteStatus(ctx, "this-replica") }()
			<-done
			if n := statusPatches(client); n != tc.wants {
				t.Errorf("%d status patches, want %d", n, tc.wants)
			}
		})
	}
}

// A Package no longer of type template gets no status from results left over
// from when it was one, and a cancelled writer (leadership lost) patches
// nothing.
func TestWriteOnceSkips(t *testing.T) {
	results := []oci.RefStatus{
		{Ref: oci.Ref{Ref: "reg.test/t/svc:1", Name: "svc", ID: "uid-1"}, Template: build(t, "1.0.0", "")},
		{Ref: oci.Ref{Ref: "reg.test/t/pol:1", Name: "pol", ID: "uid-2"}, Template: build(t, "2.0.0", "")},
	}
	t.Run("not a template", func(t *testing.T) {
		p, client := watched(t,
			withUID(pkg("feanor", "svc", TypeTemplate, "reg.test/t/svc:1"), "uid-1", 1),
			withUID(pkg("feanor", "pol", "policy", "reg.test/t/pol:1"), "uid-2", 2),
		)
		p.Publish(results)
		p.writeOnce(t.Context(), t0)
		if st := currentStatus(t, client, "pol"); len(st) != 0 {
			t.Errorf("non-template Package got status %v", st)
		}
		if st := currentStatus(t, client, "svc"); readyCondition(st) == nil {
			t.Errorf("template Package got no status: %v", st)
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		p, client := watched(t, withUID(pkg("feanor", "svc", TypeTemplate, "reg.test/t/svc:1"), "uid-1", 1))
		p.Publish(results)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		p.writeOnce(ctx, t0)
		if n := statusPatches(client); n != 0 {
			t.Errorf("%d status patches after cancel, want 0", n)
		}
	})
}

// lagging returns Packages whose cache shows only what the test puts in the
// returned indexer, and a client that, like the API server, gives every
// status write a new resourceVersion (the fake client keeps the old one).
func lagging(t *testing.T, obj *unstructured.Unstructured) (*Packages, *dynamicfake.FakeDynamicClient, cache.Indexer) {
	t.Helper()
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{PackagesGVR: "PackageList"}, obj.DeepCopy())
	rv := 100
	client.PrependReactor("patch", "packages", func(a clienttesting.Action) (bool, runtime.Object, error) {
		pa := a.(clienttesting.PatchAction)
		if pa.GetSubresource() != "status" {
			return false, nil, nil
		}
		o, err := client.Tracker().Get(PackagesGVR, pa.GetNamespace(), pa.GetName())
		if err != nil {
			return true, nil, err
		}
		u := o.(*unstructured.Unstructured).DeepCopy()
		var patch struct {
			Metadata struct{ ResourceVersion string }
			Status   map[string]any
		}
		if err := json.Unmarshal(pa.GetPatch(), &patch); err != nil {
			return true, nil, err
		}
		if rv := patch.Metadata.ResourceVersion; rv != "" && rv != u.GetResourceVersion() {
			return true, nil, apierrors.NewConflict(PackagesGVR.GroupResource(), u.GetName(), errors.New("the object has been modified"))
		}
		status, _, _ := unstructured.NestedMap(u.Object, "status")
		if status == nil {
			status = map[string]any{}
		}
		for k, v := range patch.Status { // a merge patch replaces lists whole
			if v == nil {
				delete(status, k)
			} else {
				status[k] = v
			}
		}
		u.Object["status"] = status
		rv++
		u.SetResourceVersion(strconv.Itoa(rv))
		if err := client.Tracker().Update(PackagesGVR, u, pa.GetNamespace()); err != nil {
			return true, nil, err
		}
		return true, u, nil
	})
	p := NewPackages(&Connection{Client: client, Namespace: "feanor"})
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	if err := indexer.Add(obj); err != nil {
		t.Fatal(err)
	}
	p.lister = cache.NewGenericLister(indexer, PackagesGVR.GroupResource()).ByNamespace("feanor")
	return p, client, indexer
}

// While the cache lags behind this leader's writes, writeOnce decides on the
// Package as the API server has it: the same status isn't written twice, and
// a later change that keeps Ready True keeps the transition time it had.
func TestWriteOnceWhileCacheLags(t *testing.T) {
	obj := withUID(pkg("feanor", "svc", TypeTemplate, "reg.test/t/svc:1"), "uid-1", 1)
	obj.SetResourceVersion("5")
	p, client, _ := lagging(t, obj)
	ref := oci.Ref{Ref: "reg.test/t/svc:1", Name: "svc", ID: "uid-1"}

	p.Publish([]oci.RefStatus{{Ref: ref, Template: build(t, "1.0.0", "")}})
	p.writeOnce(t.Context(), t0)
	p.writeOnce(t.Context(), t0.Add(time.Minute))
	if n := statusPatches(client); n != 1 {
		t.Errorf("%d status patches for one unchanged status, want 1", n)
	}

	p.Publish([]oci.RefStatus{{Ref: ref, Template: build(t, "1.0.0", ""), Err: errors.New("registry down")}})
	p.writeOnce(t.Context(), t0.Add(time.Hour))
	c := readyCondition(currentStatus(t, client, "svc"))
	if c["reason"] != ReasonStale || c["lastTransitionTime"] != t0.Format(time.RFC3339) {
		t.Errorf("Ready after going stale = %v, want Stale since %s", c, t0.Format(time.RFC3339))
	}
}

// A Package that changes between the read and the write keeps its status:
// the write was decided on the version read, and the change wakes the
// writer to decide again.
func TestWriteOnceChangedSinceRead(t *testing.T) {
	obj := withUID(pkg("feanor", "svc", TypeTemplate, "reg.test/t/svc:1"), "uid-1", 1)
	obj.SetResourceVersion("5")
	p, client, _ := lagging(t, obj)
	// Every read returns the version before an edit the server already has.
	client.PrependReactor("get", "packages", func(clienttesting.Action) (bool, runtime.Object, error) {
		o, err := client.Tracker().Get(PackagesGVR, "feanor", "svc")
		if err != nil {
			return true, nil, err
		}
		u := o.(*unstructured.Unstructured).DeepCopy()
		u.SetResourceVersion("4")
		return true, u, nil
	})
	p.Publish([]oci.RefStatus{{Ref: oci.Ref{Ref: "reg.test/t/svc:1", Name: "svc", ID: "uid-1"}, Template: build(t, "1.0.0", "")}})
	p.writeOnce(t.Context(), t0)
	if n := statusPatches(client); n != 1 {
		t.Fatalf("%d status patches, want 1 attempt", n)
	}
	if st := currentStatus(t, client, "svc"); len(st) != 0 {
		t.Errorf("status written over a newer version: %v", st)
	}
}

// A lagging cache replays our writes one by one. Showing an earlier write
// (Ready True, Stale) while later ones (False, then True and Loaded) are in
// flight must not rewrite the status with the earlier transition time.
func TestWriteOnceCacheShowsEarlierWrite(t *testing.T) {
	obj := withUID(pkg("feanor", "svc", TypeTemplate, "reg.test/t/svc:1"), "uid-1", 1)
	obj.SetResourceVersion("5")
	p, client, indexer := lagging(t, obj)
	ref := oci.Ref{Ref: "reg.test/t/svc:1", Name: "svc", ID: "uid-1"}
	get := func() *unstructured.Unstructured {
		u, err := client.Resource(PackagesGVR).Namespace("feanor").Get(t.Context(), "svc", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return u
	}

	p.Publish([]oci.RefStatus{{Ref: ref, Template: build(t, "1.0.0", ""), Err: errors.New("registry down")}})
	p.writeOnce(t.Context(), t0)
	first := get() // Ready True since t0
	p.Publish([]oci.RefStatus{{Ref: ref, Err: errors.New("gone")}})
	p.writeOnce(t.Context(), t0.Add(time.Minute))
	p.Publish([]oci.RefStatus{{Ref: ref, Template: build(t, "1.0.0", "")}})
	p.writeOnce(t.Context(), t0.Add(time.Hour))
	want := t0.Add(time.Hour).Format(time.RFC3339)
	if n := statusPatches(client); n != 3 {
		t.Fatalf("%d status patches, want 3", n)
	}

	// The cache now shows the first write; the server has the third.
	if err := indexer.Update(first); err != nil {
		t.Fatal(err)
	}
	p.writeOnce(t.Context(), t0.Add(2*time.Hour))
	if c := readyCondition(currentStatus(t, client, "svc")); c["reason"] != ReasonLoaded || c["lastTransitionTime"] != want {
		t.Errorf("Ready = %v, want Loaded since %s", c, want)
	}
	if n := statusPatches(client); n != 3 {
		t.Errorf("%d status patches, want no more than 3", n)
	}
}

// A cut message stays valid UTF-8 when the limit falls inside a character.
func TestStatusMessageTruncatesOnRuneBoundary(t *testing.T) {
	msg := strings.Repeat("x", maxMessage-len("…")-1) + strings.Repeat("é", maxMessage)
	got := truncate(msg)
	if !utf8.ValidString(got) || len(got) > maxMessage || !strings.HasSuffix(got, "…") {
		t.Errorf("truncate: valid=%v len=%d", utf8.ValidString(got), len(got))
	}
}

// needsStatus without a cluster: only a template Package whose UID and ref
// match the result, and whose status differs from it, needs a write.
func TestNeedsStatus(t *testing.T) {
	now := time.Unix(1000, 0)
	ref := oci.Ref{Ref: "reg.test/t/svc:1", Name: "svc", ID: "uid-1"}
	st := oci.RefStatus{Ref: ref, Template: build(t, "1.0.0", "")}
	pkg := func(typ, uid, specRef string, status map[string]any) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"type": typ, "ref": specRef}}}
		u.SetName("svc")
		u.SetUID(types.UID(uid))
		u.SetGeneration(2)
		if status != nil {
			u.Object["status"] = status
		}
		return u
	}
	written := statusFor(st, 2, nil, now)
	for _, tc := range []struct {
		name string
		u    *unstructured.Unstructured
		want bool
	}{
		{"no status yet", pkg(TypeTemplate, "uid-1", ref.Ref, nil), true},
		{"status already written", pkg(TypeTemplate, "uid-1", ref.Ref, written), false},
		{"status for an older generation", pkg(TypeTemplate, "uid-1", ref.Ref, statusFor(st, 1, nil, now)), true},
		{"not a template", pkg("policy", "uid-1", ref.Ref, nil), false},
		{"recreated under another UID", pkg(TypeTemplate, "uid-2", ref.Ref, nil), false},
		{"spec moved to another ref", pkg(TypeTemplate, "uid-1", "reg.test/t/svc:2", nil), false},
	} {
		if got := needsStatus(tc.u, st, now); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}
