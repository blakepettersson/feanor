package kube

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"time"
	"unicode/utf8"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"

	"github.com/blakepettersson/feanor/internal/templates/oci"
)

const (
	// leaseName is the Lease the replicas compete for; its holder writes
	// Package status, so two replicas never write conflicting status.
	leaseName = "feanor-package-status"
	// client-go's customary election timings: a crashed leader is replaced
	// within about leaseDuration.
	leaseDuration = 15 * time.Second
	renewDeadline = 10 * time.Second
	retryPeriod   = 2 * time.Second
	// statusResync re-checks every Package while leading, so a failed write
	// is retried even if nothing else changes.
	statusResync = 30 * time.Second
	// statusRequestTimeout bounds the read and write of one Package's status:
	// the client has no timeout of its own, and a hung request would stall
	// every other Package's status until leadership is lost.
	statusRequestTimeout = 10 * time.Second
	// maxMessage bounds a condition message; registry errors can be long.
	maxMessage = 1024
)

// Ready condition reasons.
const (
	ReasonVerified = "Verified" // serving a build whose signature verified
	ReasonLoaded   = "Loaded"   // serving a build, unsigned packages allowed
	ReasonStale    = "Stale"    // serving the last good build; the latest attempt failed
	ReasonUpdating = "Updating" // serving the build of the previous ref while the new one is fetched
	ReasonLoading  = "Loading"  // the first fetch hasn't finished
	ReasonFailed   = "Failed"   // no build: the package can't be resolved, verified or loaded
)

// Publish records the template source's latest results (oci.Options.
// OnPublish) and wakes the status writer. It never blocks.
func (p *Packages) Publish(statuses []oci.RefStatus) {
	latest := map[string]oci.RefStatus{}
	for _, st := range statuses {
		if st.Ref.ID != "" { // only Packages have status; flags don't
			latest[st.Ref.Name] = st
		}
	}
	p.mu.Lock()
	p.latest = latest
	p.mu.Unlock()
	p.wake()
}

// WriteStatus competes for the Lease, and while it holds it writes each
// Package's status. It returns when ctx ends.
func (p *Packages) WriteStatus(ctx context.Context, identity string) error {
	elector, err := leaderelection.NewLeaderElector(leaderelection.LeaderElectionConfig{
		Lock: &resourcelock.LeaseLock{
			LeaseMeta:  metav1.ObjectMeta{Name: leaseName, Namespace: p.conn.Namespace},
			Client:     p.conn.Leases,
			LockConfig: resourcelock.ResourceLockConfig{Identity: identity},
		},
		LeaseDuration: leaseDuration,
		RenewDeadline: renewDeadline,
		RetryPeriod:   retryPeriod,
		// Not ReleaseOnCancel: client-go allows it only if the guarded work has
		// stopped before release, and the writer runs in its own goroutine.
		// Without it, a new leader takes over within leaseDuration.
		Name: leaseName,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(ctx context.Context) {
				slog.Info("writing Package status", "lease", leaseName, "identity", identity)
				p.writeWhileLeading(ctx)
			},
			OnStoppedLeading: func() {},
		},
	})
	if err != nil {
		return err
	}
	// Run returns when leadership is lost; stand for election again.
	for ctx.Err() == nil {
		elector.Run(ctx)
	}
	return nil
}

func (p *Packages) writeWhileLeading(ctx context.Context) {
	select {
	case <-p.synced:
	case <-ctx.Done():
		return
	}
	ticker := time.NewTicker(statusResync)
	defer ticker.Stop()
	for {
		p.writeOnce(ctx, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-p.kick:
		case <-ticker.C:
		}
	}
}

// writeOnce brings every Package's status up to date with the latest
// results. The watch cache only says which Packages may need a write: it
// can lag behind this leader's own writes, so each write is decided on the
// Package as the API server has it now, and the patch is conditional on that
// resourceVersion. Writes are rare, so the extra read costs little, and cache
// lag can't cause a repeated write or a wrong lastTransitionTime. A lagging
// cache that happens to show the wanted status only delays the write: the
// cache catching up wakes the writer again.
func (p *Packages) writeOnce(ctx context.Context, now time.Time) {
	p.mu.Lock()
	latest := maps.Clone(p.latest)
	p.mu.Unlock()
	objs, err := p.lister.List(labels.Everything())
	if err != nil {
		slog.Warn("can't list Packages to write status", "err", err)
		return
	}
	for _, o := range objs {
		// Leadership lost or shutting down: every request would fail.
		if ctx.Err() != nil {
			return
		}
		u, ok := o.(*unstructured.Unstructured)
		if !ok {
			continue
		}
		st, ok := latest[u.GetName()]
		if !ok || !p.needsStatus(u, st, now) {
			continue
		}
		p.writeFresh(ctx, u.GetName(), st, now)
	}
}

// writeFresh reads the Package from the API server and writes its status if
// it still needs one.
func (p *Packages) writeFresh(ctx context.Context, name string, st oci.RefStatus, now time.Time) {
	ctx, cancel := context.WithTimeout(ctx, statusRequestTimeout)
	defer cancel()
	fresh, err := p.conn.Client.Resource(PackagesGVR).Namespace(p.conn.Namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return // deleted since the cache listed it: nothing to describe
	}
	if err != nil {
		slog.Warn("can't read Package to write status", "package", name, "err", err)
		return
	}
	if !p.needsStatus(fresh, st, now) {
		return
	}
	current, _, _ := unstructured.NestedMap(fresh.Object, "status")
	err = p.patchStatus(ctx, fresh, statusFor(st, fresh.GetGeneration(), current, now))
	// Changed since the read (a spec edit, or another writer during a leader
	// handover): the change wakes the writer, which decides again.
	if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
		return
	}
	if err != nil {
		slog.Warn("can't write Package status", "package", name, "err", err)
	}
}

// needsStatus reports whether u's status differs from what st says it
// should be, and st describes u at all.
func (p *Packages) needsStatus(u *unstructured.Unstructured, st oci.RefStatus, now time.Time) bool {
	// Only template Packages are served. One whose type just changed still
	// has results from when it was a template until the source catches up;
	// writing them would describe a build no longer served.
	if typ, _, _ := unstructured.NestedString(u.Object, "spec", "type"); typ != TypeTemplate {
		return false
	}
	ref, _, _ := unstructured.NestedString(u.Object, "spec", "ref")
	// Results for another Package of this name (deleted and recreated), or
	// for a ref the spec has since moved away from, describe something else;
	// wait for the source to catch up.
	if st.Ref.ID != string(u.GetUID()) || st.Ref.Ref != ref {
		return false
	}
	current, _, _ := unstructured.NestedMap(u.Object, "status")
	return !equalStatus(current, statusFor(st, u.GetGeneration(), current, now))
}

// patchStatus replaces the status of u. The UID and resourceVersion in the
// patch are preconditions: a Package recreated or changed since u was read
// is left alone, since the status was decided on u.
func (p *Packages) patchStatus(ctx context.Context, u *unstructured.Unstructured, status map[string]any) error {
	body, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"uid": string(u.GetUID()), "resourceVersion": u.GetResourceVersion()},
		"status":   status,
	})
	if err != nil {
		return err
	}
	_, err = p.conn.Client.Resource(PackagesGVR).Namespace(p.conn.Namespace).
		Patch(ctx, u.GetName(), types.MergePatchType, body, metav1.PatchOptions{}, "status")
	return err
}

// statusFor is the status a Package should have for st. Fields that no
// longer apply are set to nil, which a merge patch deletes. The Ready
// condition keeps its lastTransitionTime while its status doesn't change.
func statusFor(st oci.RefStatus, generation int64, current map[string]any, now time.Time) map[string]any {
	status, reason, message := readiness(st)
	transition := now.UTC().Format(time.RFC3339)
	if prev := readyCondition(current); prev != nil && prev["status"] == status {
		if t, ok := prev["lastTransitionTime"].(string); ok {
			transition = t
		}
	}
	out := map[string]any{
		"observedGeneration": generation,
		"manifestDigest":     nil,
		"contentDigest":      nil,
		"version":            nil,
		"signer":             nil,
		"conditions": []any{map[string]any{
			"type":               "Ready",
			"status":             status,
			"reason":             reason,
			"message":            message,
			"lastTransitionTime": transition,
			"observedGeneration": generation,
		}},
	}
	if t := st.Template; t != nil {
		out["manifestDigest"] = t.Origin.ManifestDigest
		out["contentDigest"] = t.Digest
		out["version"] = t.Manifest.Version
		if t.Origin.Signer != "" {
			out["signer"] = t.Origin.Signer
		}
	}
	return out
}

func readiness(st oci.RefStatus) (status, reason, message string) {
	t := st.Template
	switch {
	case t != nil && st.Pending:
		// Unknown, not True: Ready describes the current spec, and status
		// tools (kstatus, behind Flux and Argo CD health checks) read True at
		// the new generation as "rolled out". The previous build is still
		// served meanwhile, as the message says.
		return "Unknown", ReasonUpdating, truncate(fmt.Sprintf("serving %s from the previous ref while fetching %s", t.Ref(), st.Ref.Ref))
	case t != nil && st.Err != nil:
		return "True", ReasonStale, truncate(fmt.Sprintf("serving %s; the latest attempt failed: %v", t.Ref(), st.Err))
	case t != nil && t.Origin.Signer != "":
		return "True", ReasonVerified, fmt.Sprintf("serving %s, signed by %s", t.Ref(), t.Origin.Signer)
	case t != nil:
		return "True", ReasonLoaded, fmt.Sprintf("serving %s (signatures not checked)", t.Ref())
	case st.Err != nil:
		return "False", ReasonFailed, truncate(st.Err.Error())
	default:
		return "Unknown", ReasonLoading, "fetching the package"
	}
}

func truncate(s string) string {
	if len(s) <= maxMessage {
		return s
	}
	// Cut on a rune boundary: half a multi-byte character isn't valid UTF-8.
	cut := maxMessage - len("…")
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

func readyCondition(status map[string]any) map[string]any {
	conds, _ := status["conditions"].([]any)
	for _, c := range conds {
		if m, ok := c.(map[string]any); ok && m["type"] == "Ready" {
			return m
		}
	}
	return nil
}

// equalStatus compares a Package's status with the one wanted, treating a
// nil (to be deleted) as absent. Both go through JSON, so numbers compare
// alike whichever side they came from.
func equalStatus(current, want map[string]any) bool {
	norm := func(m map[string]any) any {
		clean := map[string]any{}
		for k, v := range m {
			if v != nil {
				clean[k] = v
			}
		}
		b, _ := json.Marshal(clean)
		var out any
		_ = json.Unmarshal(b, &out)
		return out
	}
	return reflect.DeepEqual(norm(current), norm(want))
}
