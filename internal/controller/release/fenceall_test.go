/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package release

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/klog/v2"

	corev1alpha1 "github.com/kumodo-io/convoy/api/core/v1alpha1"
	fakeclient "github.com/kumodo-io/convoy/api/generated/clientset/versioned/fake"
	"github.com/kumodo-io/convoy/internal/blobstore"
	"github.com/kumodo-io/convoy/internal/inventory"
	"github.com/kumodo-io/convoy/internal/render"
	"github.com/kumodo-io/convoy/internal/renderstore"
)

// writeLog counts the writes that reach the fakes. The shard moves to another
// replica right after write number lostAfter (at once for 0).
type writeLog struct {
	writes    []string
	lostAfter int
	owned     bool
}

func newWriteLog(lostAfter int) *writeLog {
	return &writeLog{lostAfter: lostAfter, owned: lostAfter != 0}
}

func (l *writeLog) wrote(kind string) {
	l.writes = append(l.writes, kind)
	if len(l.writes) == l.lostAfter {
		l.owned = false
	}
}

type recDeployer struct {
	Deployer
	log *writeLog
}

func (d recDeployer) Deploy(ctx context.Context, cluster *corev1alpha1.Cluster, objects []*unstructured.Unstructured) ([]inventory.Ref, error) {
	defer d.log.wrote("deploy")
	return d.Deployer.Deploy(ctx, cluster, objects)
}

func (d recDeployer) Prune(ctx context.Context, cluster *corev1alpha1.Cluster, refs []inventory.Ref) error {
	defer d.log.wrote("prune")
	return d.Deployer.Prune(ctx, cluster, refs)
}

type recHooks struct {
	HookRunner
	log *writeLog
}

func (h recHooks) Create(ctx context.Context, cluster *corev1alpha1.Cluster, w *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	defer h.log.wrote("hook create")
	return h.HookRunner.Create(ctx, cluster, w)
}

func (h recHooks) Delete(ctx context.Context, cluster *corev1alpha1.Cluster, gvk schema.GroupVersionKind, namespace, name string) error {
	defer h.log.wrote("hook delete")
	return h.HookRunner.Delete(ctx, cluster, gvk, namespace, name)
}

func (h recHooks) DeleteMatching(ctx context.Context, cluster *corev1alpha1.Cluster, gvk schema.GroupVersionKind, namespace, selector string) error {
	defer h.log.wrote("hook delete matching")
	return h.HookRunner.DeleteMatching(ctx, cluster, gvk, namespace, selector)
}

type recInventory struct {
	inventory.Store
	log *writeLog
}

func (s recInventory) Put(ctx context.Context, namespace, name string, refs []inventory.Ref) error {
	defer s.log.wrote("inventory put")
	return s.Store.Put(ctx, namespace, name, refs)
}

func (s recInventory) PutHooks(ctx context.Context, namespace, name string, hooks []inventory.HookRef) error {
	defer s.log.wrote("inventory put hooks")
	return s.Store.PutHooks(ctx, namespace, name, hooks)
}

func (s recInventory) Delete(ctx context.Context, namespace, name string) error {
	defer s.log.wrote("inventory delete")
	return s.Store.Delete(ctx, namespace, name)
}

type recRenders struct {
	*renderstore.RenderStore
	log *writeLog
}

func (r recRenders) PutRender(ctx context.Context, namespace, name, renderRef string, content []byte) error {
	defer r.log.wrote("render put")
	return r.RenderStore.PutRender(ctx, namespace, name, renderRef, content)
}

func (r recRenders) AppendHistory(ctx context.Context, namespace, name string, entry renderstore.HistoryEntry) error {
	defer r.log.wrote("history append")
	return r.RenderStore.AppendHistory(ctx, namespace, name, entry)
}

func (r recRenders) GC(ctx context.Context, namespace, name string, keepHistory int, protectedRefs ...string) error {
	defer r.log.wrote("render gc")
	return r.RenderStore.GC(ctx, namespace, name, keepHistory, protectedRefs...)
}

func (r recRenders) DeleteRelease(ctx context.Context, namespace, name string) error {
	defer r.log.wrote("render delete release")
	return r.RenderStore.DeleteRelease(ctx, namespace, name)
}

// fenceDeps are the fakes behind the recording wrappers of one scenario.
type fenceDeps struct {
	deployer *fakeDeployer
	hooks    *fakeHookRunner
	store    inventory.Store
	renders  *renderstore.RenderStore
}

func newFenceController(t *testing.T, rel *corev1alpha1.Release, coord *fakeCoordinator, d fenceDeps, log *writeLog) (*Controller, *fakeclient.Clientset) {
	t.Helper()
	c, client := newTestController(t, rel, reachableCluster(), coord, recDeployer{Deployer: d.deployer, log: log})
	c.inventory = fencedInventory{recInventory{Store: d.store, log: log}}
	if d.hooks != nil {
		c.hookRunner = &fencedHooks{recHooks{HookRunner: d.hooks, log: log}}
	}
	if d.renders != nil {
		c.renderStore = &fencedRenders{recRenders{RenderStore: d.renders, log: log}}
	}
	c.owns = func(string, string) bool { return log.owned }
	client.PrependReactor("*", "releases", func(a clienttesting.Action) (bool, runtime.Object, error) {
		switch a.GetVerb() {
		case "create", "update", "patch", "delete":
			log.wrote("release " + a.GetVerb() + " " + a.GetSubresource())
		}
		return false, nil, nil
	})
	return c, client
}

// captureErrorLogs sends the klog output of the test to a buffer, and returns a
// function that reads the error lines from it.
func captureErrorLogs(t *testing.T) func() []string {
	t.Helper()
	var buf bytes.Buffer
	klog.LogToStderr(false)
	klog.SetOutput(&buf)
	t.Cleanup(func() {
		klog.Flush()
		klog.SetOutput(os.Stderr)
		klog.LogToStderr(true)
	})
	return func() []string {
		klog.Flush()
		var lines []string
		sc := bufio.NewScanner(bytes.NewReader(buf.Bytes()))
		for sc.Scan() {
			if strings.HasPrefix(sc.Text(), "E") {
				lines = append(lines, sc.Text())
			}
		}
		return lines
	}
}

func lastHealthyRender(t *testing.T) *renderstore.RenderStore {
	t.Helper()
	lh := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", kindKey: configMapKind,
		"metadata": map[string]any{"name": lhCMName, "namespace": "ns"},
	}}
	manifest, err := render.MarshalManifest([]*unstructured.Unstructured{lh})
	if err != nil {
		t.Fatalf("MarshalManifest: %v", err)
	}
	rs := renderstore.New(blobstore.NewMemory())
	if err := rs.PutRender(context.Background(), "ns", "r1", lastHealthyRef, manifest); err != nil {
		t.Fatalf("PutRender: %v", err)
	}
	return rs
}

type fenceScenario struct {
	name  string
	build func(t *testing.T, log *writeLog) *Controller
}

func fenceScenarios() []fenceScenario {
	return []fenceScenario{
		{name: "sync", build: func(t *testing.T, log *writeLog) *Controller {
			d := fenceDeps{deployer: &fakeDeployer{}, store: inventory.NewMemoryStore(), renders: renderstore.New(blobstore.NewMemory())}
			c, _ := newFenceController(t, gatedRelease(), gatedCoordinator(""), d, log)
			return c
		}},
		{name: "rollback", build: func(t *testing.T, log *writeLog) *Controller {
			rel := manifestsRelease()
			rel.Finalizers = []string{releaseFinalizer}
			withFailurePolicy(rel, corev1alpha1.RollbackPolicyOnReleaseFailure)
			rel.Status.LastHealthy = &corev1alpha1.LastHealthy{RenderRef: lastHealthyRef}
			rel.Status.Rollout = &corev1alpha1.RolloutStatus{State: corev1alpha1.RolloutStateRolledBack, RenderRef: probeRenderRef(t), StartedAt: pastStart}
			d := fenceDeps{deployer: &fakeDeployer{}, store: inventory.NewMemoryStore(), renders: lastHealthyRender(t)}
			c, _ := newFenceController(t, rel, readyCoordinator(), d, log)
			return c
		}},
		{name: "preSync hook", build: func(t *testing.T, log *writeLog) *Controller {
			rel := manifestsRelease()
			rel.Finalizers = []string{releaseFinalizer}
			rel.Lifecycle = &corev1alpha1.ReleaseLifecycle{PreSync: []corev1alpha1.LifecycleHookSpec{
				podHookSpec("migrate", 0, "", corev1alpha1.LifecycleHookOnFailureActionFail, corev1alpha1.LifecycleHookCleanupNever),
			}}
			d := fenceDeps{deployer: &fakeDeployer{}, hooks: &fakeHookRunner{resolveNS: appName}, store: inventory.NewMemoryStore()}
			c, _ := newFenceController(t, rel, readyCoordinator(), d, log)
			return c
		}},
		{name: "syncFailed hook", build: func(t *testing.T, log *writeLog) *Controller {
			rel := manifestsRelease()
			rel.Finalizers = []string{releaseFinalizer}
			rel.Lifecycle = &corev1alpha1.ReleaseLifecycle{SyncFailed: []corev1alpha1.LifecycleHookSpec{
				podHookSpec("notify", 0, "", corev1alpha1.LifecycleHookOnFailureActionContinue, corev1alpha1.LifecycleHookCleanupNever),
			}}
			d := fenceDeps{deployer: &fakeDeployer{err: errors.New("apply failed")}, hooks: &fakeHookRunner{resolveNS: appName}, store: inventory.NewMemoryStore()}
			c, _ := newFenceController(t, rel, readyCoordinator(), d, log)
			return c
		}},
		{name: "finalize", build: func(t *testing.T, log *writeLog) *Controller {
			store := inventory.NewMemoryStore()
			if err := store.Put(context.Background(), "ns", "r1", []inventory.Ref{cmRef("cm")}); err != nil {
				t.Fatalf("seeding inventory: %v", err)
			}
			d := fenceDeps{deployer: &fakeDeployer{}, store: store, renders: renderstore.New(blobstore.NewMemory())}
			c, _ := newFenceController(t, deletingRelease(false, false), readyCoordinator(), d, log)
			return c
		}},
		{name: "deletion blocked", build: func(t *testing.T, log *writeLog) *Controller {
			rel := deletingRelease(false, false)
			rel.Spec.SyncPolicy.Prune.IncludeNamespaces = true
			store := inventory.NewMemoryStore()
			if err := store.Put(context.Background(), "ns", "r1", []inventory.Ref{cmRef("cm"), teamANS}); err != nil {
				t.Fatalf("seeding inventory: %v", err)
			}
			d := fenceDeps{deployer: &fakeDeployer{blockers: map[string][]string{teamA: {"ConfigMap team-a/other"}}}, store: store}
			c, _ := newFenceController(t, rel, readyCoordinator(), d, log)
			return c
		}},
	}
}

// TestFence_EveryWriteStopsAfterTheShardMoves moves the shard after each write of
// each scenario in turn. No write may follow, and nothing may log an error.
func TestFence_EveryWriteStopsAfterTheShardMoves(t *testing.T) {
	for _, sc := range fenceScenarios() {
		t.Run(sc.name, func(t *testing.T) {
			full := newWriteLog(-1)
			_ = sc.build(t, full).syncHandler(context.Background(), "ns/r1")
			if len(full.writes) == 0 {
				t.Fatal("scenario writes nothing")
			}
			for k := range len(full.writes) {
				log := newWriteLog(k)
				c := sc.build(t, log)
				errorLines := captureErrorLogs(t)
				err := c.syncHandler(context.Background(), "ns/r1")
				if len(log.writes) != k {
					t.Errorf("shard moved after %d writes %v: then wrote %v", k, full.writes[:k], log.writes[k:])
				}
				if err != nil {
					t.Errorf("shard moved after %d writes: syncHandler = %v, want nil", k, err)
				}
				if lines := errorLines(); len(lines) > 0 {
					t.Errorf("shard moved after %d writes: error logs %v", k, lines)
				}
			}
		})
	}
}
