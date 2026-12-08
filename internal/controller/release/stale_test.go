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

func TestStaleVersions(t *testing.T) {
	s := newStaleVersions()

	s.record("ns/a", "9", "7", "8")
	for _, rv := range []string{"7", "8"} {
		if !s.stale("ns/a", rv) {
			t.Errorf("stale(%s) = false, want true (replaced by the write)", rv)
		}
	}
	if s.stale("ns/a", "9") {
		t.Error("stale(9) = true, want false (the written version)")
	}
	if s.stale("ns/a", "7") {
		t.Error("stale(7) = true after the cache showed 9, want false (key forgotten)")
	}

	s.record("ns/a", "7", "7")
	if s.stale("ns/a", "7") {
		t.Error("stale(7) = true after a write that kept 7, want false (nothing replaced)")
	}

	s.record("ns/a", "9", "8")
	s.forget("ns/a")
	if s.stale("ns/a", "8") {
		t.Error("stale(8) = true after forget, want false")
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

// serverVersions makes the fake API server give each Release update and status write a
// new resourceVersion after cachedVersion, as a real server does. With bumpStatus false, a
// status write keeps the version of the written object.
func serverVersions(client *fakeclient.Clientset, bumpStatus bool) {
	next := cachedVersion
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

func withVersion(rel *corev1alpha1.Release, rv string) *corev1alpha1.Release {
	out := rel.DeepCopy()
	out.ResourceVersion = rv
	return out
}

func TestStaleCache_SkipsUntilCacheShowsTheWrite(t *testing.T) {
	rel := manifestsRelease()
	rel.Finalizers = []string{releaseFinalizer}
	rel.ResourceVersion = strconv.Itoa(cachedVersion)
	deployer := &fakeDeployer{}
	c, client := newTestController(t, rel, reachableCluster(), readyCoordinator(), deployer)
	idx := cachedReleases(t, c, rel)
	serverVersions(client, true)

	if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
		t.Fatalf("first syncHandler: %v", err)
	}
	if err := c.syncHandler(context.Background(), "ns/r1"); !errors.Is(err, base.ErrSkippedReconciliation) {
		t.Fatalf("syncHandler on the replaced version = %v, want ErrSkippedReconciliation", err)
	}
	if len(deployer.waveCalls) != 1 || statusWrites(client.Actions()) != 1 {
		t.Errorf("deploys = %d, status writes = %d after the skip, want 1 and 1", len(deployer.waveCalls), statusWrites(client.Actions()))
	}

	if err := idx.Update(withVersion(rel, "8")); err != nil {
		t.Fatalf("updating release cache: %v", err)
	}
	if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
		t.Fatalf("syncHandler on the written version: %v", err)
	}
	if len(deployer.waveCalls) != 2 {
		t.Errorf("deploys = %d after the cache showed the write, want 2", len(deployer.waveCalls))
	}
}

func TestStaleCache_SkipsEveryVersionBeforeTheStatusWrite(t *testing.T) {
	rel := manifestsRelease()
	rel.ResourceVersion = strconv.Itoa(cachedVersion)
	c, client := newTestController(t, rel, reachableCluster(), readyCoordinator(), &fakeDeployer{})
	idx := cachedReleases(t, c, rel)
	serverVersions(client, true) // finalizer update → 8, status write → 9

	if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
		t.Fatalf("first syncHandler: %v", err)
	}
	withFinalizer := withVersion(rel, "8")
	withFinalizer.Finalizers = []string{releaseFinalizer}
	for _, cached := range []*corev1alpha1.Release{rel, withFinalizer} {
		if err := idx.Update(cached); err != nil {
			t.Fatalf("updating release cache: %v", err)
		}
		if err := c.syncHandler(context.Background(), "ns/r1"); !errors.Is(err, base.ErrSkippedReconciliation) {
			t.Errorf("syncHandler on version %s = %v, want ErrSkippedReconciliation", cached.ResourceVersion, err)
		}
	}
}

// TestStaleCache_KeepsLastSuccessful: a reconcile on a cached object older than the last
// write builds the status from old data. Its write must not remove lastSuccessful.
func TestStaleCache_KeepsLastSuccessful(t *testing.T) {
	rel := manifestsRelease()
	rel.Finalizers = []string{releaseFinalizer}
	rel.ResourceVersion = strconv.Itoa(cachedVersion)
	deployer := &fakeDeployer{}
	c, client := newTestController(t, rel, reachableCluster(), readyCoordinator(), deployer)
	cachedReleases(t, c, rel)
	serverVersions(client, true)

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

func TestStaleCache_UnchangedVersionIsNotStale(t *testing.T) {
	rel := manifestsRelease()
	rel.Finalizers = []string{releaseFinalizer}
	rel.ResourceVersion = strconv.Itoa(cachedVersion)
	deployer := &fakeDeployer{}
	c, client := newTestController(t, rel, reachableCluster(), readyCoordinator(), deployer)
	cachedReleases(t, c, rel)
	serverVersions(client, false)

	for i := range 2 {
		if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
			t.Fatalf("syncHandler %d: %v", i, err)
		}
	}
	if len(deployer.waveCalls) != 2 {
		t.Errorf("deploys = %d, want 2 (a write that kept the version replaced nothing)", len(deployer.waveCalls))
	}
}

func TestStaleCache_ForgetsDeletedAndForeignReleases(t *testing.T) {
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
			rel := manifestsRelease()
			rel.Finalizers = []string{releaseFinalizer}
			rel.ResourceVersion = strconv.Itoa(cachedVersion)
			c, client := newTestController(t, rel, reachableCluster(), readyCoordinator(), &fakeDeployer{})
			idx := cachedReleases(t, c, rel)
			serverVersions(client, true)
			if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
				t.Fatalf("first syncHandler: %v", err)
			}
			if len(c.staleVersions.rvs) != 1 {
				t.Fatalf("stale versions = %v after a write, want one key", c.staleVersions.rvs)
			}

			tt.leave(c, idx, rel)
			if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
				t.Fatalf("syncHandler: %v", err)
			}
			if len(c.staleVersions.rvs) != 0 {
				t.Errorf("stale versions = %v, want none", c.staleVersions.rvs)
			}
		})
	}
}

func TestStaleCache_SkipsAfterDeletionBlockedWrite(t *testing.T) {
	rel := deletingRelease(false, false)
	rel.Spec.SyncPolicy.Prune.IncludeNamespaces = true
	rel.ResourceVersion = strconv.Itoa(cachedVersion)
	deployer := &fakeDeployer{blockers: map[string][]string{teamA: {"ConfigMap team-a/other"}}}
	c, client := newTestController(t, rel, reachableCluster(), readyCoordinator(), deployer)
	putInv(t, c, cmRef("cm"), teamANS)
	cachedReleases(t, c, rel)
	serverVersions(client, true)

	if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
		t.Fatalf("first syncHandler: %v", err)
	}
	if statusWrites(client.Actions()) != 1 {
		t.Fatalf("status writes = %d, want 1 (DeletionBlocked)", statusWrites(client.Actions()))
	}
	if err := c.syncHandler(context.Background(), "ns/r1"); !errors.Is(err, base.ErrSkippedReconciliation) {
		t.Errorf("syncHandler on the replaced version = %v, want ErrSkippedReconciliation", err)
	}
}
