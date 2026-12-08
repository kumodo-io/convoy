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
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	corev1alpha1 "github.com/kumodo-io/convoy/api/core/v1alpha1"
	fakeclient "github.com/kumodo-io/convoy/api/generated/clientset/versioned/fake"
	corelisters "github.com/kumodo-io/convoy/api/generated/listers/core/v1alpha1"
	"github.com/kumodo-io/convoy/internal/controller/base"
)

const (
	cachedVersion     = 7
	statusSubresource = "status"
)

func TestPendingWrites(t *testing.T) {
	at := time.Date(2026, 6, 25, 12, 0, 0, 0, time.UTC)
	p := newPendingWrites()

	p.record("ns/a", "9", at)
	if !p.pending("ns/a", at) {
		t.Fatal("pending = false after record, want true")
	}
	p.observed("ns/a", "8")
	if !p.pending("ns/a", at) {
		t.Error("pending = false after the cache showed 8, want true (8 is older than the write)")
	}
	p.observed("ns/a", "9")
	if p.pending("ns/a", at) {
		t.Error("pending = true after the cache showed 9, want false")
	}

	p.record("ns/a", "10", at)
	if p.pending("ns/a", at.Add(pendingWriteTTL+time.Second)) {
		t.Error("pending = true after the TTL, want false")
	}
	if p.pending("ns/a", at) {
		t.Error("pending = true after the TTL dropped the write, want false")
	}

	p.record("ns/a", "11", at)
	p.forget("ns/a")
	if p.pending("ns/a", at) {
		t.Error("pending = true after forget, want false")
	}
}

// cachedReleases replaces the lister of c with one over a store the test controls.
func cachedReleases(t *testing.T, c *Controller, rel *corev1alpha1.Release) cache.Indexer {
	t.Helper()
	idx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	if err := idx.Add(rel); err != nil {
		t.Fatalf("seeding release cache: %v", err)
	}
	c.releaseLister = corelisters.NewReleaseLister(idx)
	return idx
}

// showInCache puts rel in the cache and sends the informer event for it.
func showInCache(t *testing.T, c *Controller, idx cache.Indexer, rel *corev1alpha1.Release) {
	t.Helper()
	if err := idx.Update(rel); err != nil {
		t.Fatalf("updating release cache: %v", err)
	}
	c.observeRelease(rel)
}

// serverVersions makes the fake API server give each Release update and status write a
// new resourceVersion after start, as a real server does. With bumpStatus false, a
// status write keeps the version of the written object.
func serverVersions(client *fakeclient.Clientset, start int, bumpStatus bool) {
	next := start
	client.PrependReactor("update", "releases", func(a clienttesting.Action) (bool, runtime.Object, error) {
		obj := a.(clienttesting.UpdateAction).GetObject().(*corev1alpha1.Release).DeepCopy()
		next++
		obj.ResourceVersion = strconv.Itoa(next)
		return true, obj, nil
	})
	client.PrependReactor("patch", "releases", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != statusSubresource {
			return false, nil, nil
		}
		if bumpStatus {
			next++
		}
		return true, &corev1alpha1.Release{Name: "r1", Namespace: "ns", ResourceVersion: strconv.Itoa(next)}, nil
	})
}

func statusWrites(actions []clienttesting.Action) int {
	n := 0
	for _, a := range actions {
		if a.Matches("patch", "releases") && a.GetSubresource() == statusSubresource {
			n++
		}
	}
	return n
}

func atNextVersion(rel *corev1alpha1.Release) *corev1alpha1.Release {
	out := rel.DeepCopy()
	out.ResourceVersion = strconv.Itoa(cachedVersion + 1)
	return out
}

func cachedRelease() *corev1alpha1.Release {
	rel := manifestsRelease()
	rel.Finalizers = []string{releaseFinalizer}
	rel.ResourceVersion = strconv.Itoa(cachedVersion)
	return rel
}

func TestPendingWrite_SkipsUntilCacheShowsTheWrite(t *testing.T) {
	rel := cachedRelease()
	deployer := &fakeDeployer{}
	c, client := newTestController(t, rel, reachableCluster(), readyCoordinator(), deployer)
	idx := cachedReleases(t, c, rel)
	serverVersions(client, cachedVersion, true) // status write → 8

	if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
		t.Fatalf("first syncHandler: %v", err)
	}
	if err := c.syncHandler(context.Background(), "ns/r1"); !errors.Is(err, base.ErrSkippedReconciliation) {
		t.Fatalf("syncHandler before the cache shows the write = %v, want ErrSkippedReconciliation", err)
	}
	if len(deployer.waveCalls) != 1 || statusWrites(client.Actions()) != 1 {
		t.Errorf("deploys = %d, status writes = %d after the skip, want 1 and 1", len(deployer.waveCalls), statusWrites(client.Actions()))
	}

	showInCache(t, c, idx, atNextVersion(rel))
	if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
		t.Fatalf("syncHandler after the cache showed the write: %v", err)
	}
	if len(deployer.waveCalls) != 2 {
		t.Errorf("deploys = %d after the cache showed the write, want 2", len(deployer.waveCalls))
	}
}

// TestPendingWrite_SkipsOnWriteOfAnotherManager: another field manager writes between the
// read and the status write (7 → 8 → 9). A cache at 8 does not show the write.
func TestPendingWrite_SkipsOnWriteOfAnotherManager(t *testing.T) {
	rel := cachedRelease()
	c, client := newTestController(t, rel, reachableCluster(), readyCoordinator(), &fakeDeployer{})
	idx := cachedReleases(t, c, rel)
	serverVersions(client, cachedVersion+1, true) // another manager wrote 8, status write → 9

	if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
		t.Fatalf("first syncHandler: %v", err)
	}
	showInCache(t, c, idx, atNextVersion(rel))
	if err := c.syncHandler(context.Background(), "ns/r1"); !errors.Is(err, base.ErrSkippedReconciliation) {
		t.Errorf("syncHandler on the write of another manager = %v, want ErrSkippedReconciliation", err)
	}
}

func TestPendingWrite_SkipsBeforeTheFinalizerAndStatusWrites(t *testing.T) {
	rel := manifestsRelease()
	rel.ResourceVersion = strconv.Itoa(cachedVersion)
	c, client := newTestController(t, rel, reachableCluster(), readyCoordinator(), &fakeDeployer{})
	idx := cachedReleases(t, c, rel)
	serverVersions(client, cachedVersion, true) // finalizer update → 8, status write → 9

	if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
		t.Fatalf("first syncHandler: %v", err)
	}
	withFinalizer := atNextVersion(rel)
	withFinalizer.Finalizers = []string{releaseFinalizer}
	showInCache(t, c, idx, withFinalizer)
	if err := c.syncHandler(context.Background(), "ns/r1"); !errors.Is(err, base.ErrSkippedReconciliation) {
		t.Errorf("syncHandler on the finalizer update = %v, want ErrSkippedReconciliation", err)
	}
}

func TestPendingWrite_EventBeforeRecord(t *testing.T) {
	rel := cachedRelease()
	deployer := &fakeDeployer{}
	c, client := newTestController(t, rel, reachableCluster(), readyCoordinator(), deployer)
	idx := cachedReleases(t, c, rel)
	written := atNextVersion(rel)
	client.PrependReactor("patch", "releases", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != statusSubresource {
			return false, nil, nil
		}
		showInCache(t, c, idx, written)
		return true, written, nil
	})

	if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
		t.Fatalf("first syncHandler: %v", err)
	}
	if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
		t.Errorf("syncHandler after the event came before the record = %v, want nil", err)
	}
}

func TestPendingWrite_ExpiresAfterTTL(t *testing.T) {
	rel := cachedRelease()
	deployer := &fakeDeployer{}
	c, client := newTestController(t, rel, reachableCluster(), readyCoordinator(), deployer)
	cachedReleases(t, c, rel)
	serverVersions(client, cachedVersion, true)

	if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
		t.Fatalf("first syncHandler: %v", err)
	}
	later := metav1.NewTime(c.now().Add(pendingWriteTTL + time.Second))
	c.now = func() metav1.Time { return later }
	if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
		t.Fatalf("syncHandler after the TTL = %v, want nil", err)
	}
	if len(deployer.waveCalls) != 2 {
		t.Errorf("deploys = %d after the TTL, want 2", len(deployer.waveCalls))
	}
}

// TestPendingWrite_KeepsLastSuccessful: a reconcile on a cache without the last write
// builds the status from old data. Its write must not remove lastSuccessful.
func TestPendingWrite_KeepsLastSuccessful(t *testing.T) {
	rel := cachedRelease()
	deployer := &fakeDeployer{}
	c, client := newTestController(t, rel, reachableCluster(), readyCoordinator(), deployer)
	cachedReleases(t, c, rel)
	serverVersions(client, cachedVersion, true)

	if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
		t.Fatalf("first syncHandler: %v", err)
	}
	if got := statusUpdate(client.Actions()); got == nil || got.Status.LastSuccessful == nil {
		t.Fatal("first reconcile did not record lastSuccessful")
	}
	writes := statusWrites(client.Actions())
	deployer.err = errors.New("apply failed")

	_ = c.syncHandler(context.Background(), "ns/r1")
	if statusWrites(client.Actions()) > writes {
		if got := statusUpdate(client.Actions()); got.Status.LastSuccessful == nil {
			t.Error("stale reconcile wrote a status without lastSuccessful")
		}
	}
}

func TestPendingWrite_UnchangedVersionIsNotPending(t *testing.T) {
	rel := cachedRelease()
	deployer := &fakeDeployer{}
	c, client := newTestController(t, rel, reachableCluster(), readyCoordinator(), deployer)
	cachedReleases(t, c, rel)
	serverVersions(client, cachedVersion, false)

	for i := range 2 {
		if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
			t.Fatalf("syncHandler %d: %v", i, err)
		}
	}
	if len(deployer.waveCalls) != 2 {
		t.Errorf("deploys = %d, want 2 (a write that kept the version is not pending)", len(deployer.waveCalls))
	}
}

func TestPendingWrite_ForgetsDeletedAndForeignReleases(t *testing.T) {
	tests := []struct {
		name  string
		leave func(c *Controller, idx cache.Indexer, rel *corev1alpha1.Release)
	}{
		{name: "deleted", leave: func(_ *Controller, idx cache.Indexer, rel *corev1alpha1.Release) { _ = idx.Delete(rel) }},
		{name: "foreign shard", leave: func(c *Controller, _ cache.Indexer, _ *corev1alpha1.Release) {
			c.owns = func(string, string) bool { return false }
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rel := cachedRelease()
			c, client := newTestController(t, rel, reachableCluster(), readyCoordinator(), &fakeDeployer{})
			idx := cachedReleases(t, c, rel)
			serverVersions(client, cachedVersion, true)
			if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
				t.Fatalf("first syncHandler: %v", err)
			}
			if len(c.pendingWrites.writes) != 1 {
				t.Fatalf("pending writes = %v after a write, want one key", c.pendingWrites.writes)
			}

			tt.leave(c, idx, rel)
			if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
				t.Fatalf("syncHandler: %v", err)
			}
			if len(c.pendingWrites.writes) != 0 {
				t.Errorf("pending writes = %v, want none", c.pendingWrites.writes)
			}
		})
	}
}

func TestPendingWrite_SkipsAfterDeletionBlockedWrite(t *testing.T) {
	rel := deletingRelease(false, false)
	rel.Spec.SyncPolicy.Prune.IncludeNamespaces = true
	rel.ResourceVersion = strconv.Itoa(cachedVersion)
	deployer := &fakeDeployer{blockers: map[string][]string{teamA: {"ConfigMap team-a/other"}}}
	c, client := newTestController(t, rel, reachableCluster(), readyCoordinator(), deployer)
	putInv(t, c, cmRef("cm"), teamANS)
	cachedReleases(t, c, rel)
	serverVersions(client, cachedVersion, true)

	if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
		t.Fatalf("first syncHandler: %v", err)
	}
	if statusWrites(client.Actions()) != 1 {
		t.Fatalf("status writes = %d, want 1 (DeletionBlocked)", statusWrites(client.Actions()))
	}
	if err := c.syncHandler(context.Background(), "ns/r1"); !errors.Is(err, base.ErrSkippedReconciliation) {
		t.Errorf("syncHandler before the cache shows the write = %v, want ErrSkippedReconciliation", err)
	}
}
