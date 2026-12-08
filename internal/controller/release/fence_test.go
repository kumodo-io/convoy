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
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	corev1alpha1 "github.com/kumodo-io/convoy/api/core/v1alpha1"
	"github.com/kumodo-io/convoy/internal/inventory"
)

// shardLoser is a Deployer that moves the shard to another replica after its first
// call of the given kind.
type shardLoser struct {
	*fakeDeployer
	onPrune bool
	owned   *bool
}

func (d *shardLoser) Deploy(ctx context.Context, cluster *corev1alpha1.Cluster, objects []*unstructured.Unstructured) ([]inventory.Ref, error) {
	refs, err := d.fakeDeployer.Deploy(ctx, cluster, objects)
	if !d.onPrune {
		*d.owned = false
	}
	return refs, err
}

func (d *shardLoser) Prune(ctx context.Context, cluster *corev1alpha1.Cluster, refs []inventory.Ref) error {
	err := d.fakeDeployer.Prune(ctx, cluster, refs)
	if d.onPrune {
		*d.owned = false
	}
	return err
}

// lastPutLoser is an inventory store that moves the shard to another replica on the
// given Put.
type lastPutLoser struct {
	inventory.Store
	puts, at int
	owned    *bool
}

func (s *lastPutLoser) Put(ctx context.Context, namespace, name string, refs []inventory.Ref) error {
	s.puts++
	if s.puts == s.at {
		*s.owned = false
	}
	return s.Store.Put(ctx, namespace, name, refs)
}

func ownedWhile(owned *bool) func(string, string) bool {
	return func(string, string) bool { return *owned }
}

func TestFence_ShardLostDuringSync(t *testing.T) {
	rel := gatedRelease()
	owned := true
	deployer := &shardLoser{fakeDeployer: &fakeDeployer{}, owned: &owned}
	c, client := newTestController(t, rel, reachableCluster(), gatedCoordinator(""), deployer)
	c.owns = ownedWhile(&owned)

	if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
		t.Fatalf("syncHandler = %v, want nil (another replica owns the release now)", err)
	}
	if n := len(deployer.waveCalls); n != 1 {
		t.Errorf("Deploy calls = %d, want 1 (no wave after the shard moved)", n)
	}
	if inv := getInv(t, c); len(inv) != 0 {
		t.Errorf("inventory = %+v, want none written after the shard moved", inv)
	}
	if got := statusUpdate(client.Actions()); got != nil {
		t.Errorf("status written after the shard moved: %+v", got.Status)
	}
}

func TestFence_ShardLostBeforeStatusWrite(t *testing.T) {
	rel := manifestsRelease()
	owned := true
	c, client := newTestController(t, rel, reachableCluster(), readyCoordinator(), &fakeDeployer{})
	c.owns = ownedWhile(&owned)
	c.inventory = fencedInventory{&lastPutLoser{Store: c.inventory.Store, at: 2, owned: &owned}} // the final Put of a one-wave sync

	if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
		t.Fatalf("syncHandler = %v, want nil", err)
	}
	if got := statusUpdate(client.Actions()); got != nil {
		t.Errorf("status written after the shard moved: %+v", got.Status)
	}
}

func TestFence_ShardLostDuringFinalize(t *testing.T) {
	owned := true
	deployer := &shardLoser{fakeDeployer: &fakeDeployer{}, onPrune: true, owned: &owned}
	c, client := newTestController(t, deletingRelease(false, false), reachableCluster(), readyCoordinator(), deployer)
	c.owns = ownedWhile(&owned)
	putInv(t, c, cmRef("cm"))

	if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
		t.Fatalf("syncHandler = %v, want nil", err)
	}
	if upd := releaseUpdate(client.Actions()); upd != nil {
		t.Errorf("finalizer removed after the shard moved: %+v", upd.Finalizers)
	}
	if inv := getInv(t, c); len(inv) == 0 {
		t.Error("inventory deleted after the shard moved")
	}
}

func TestCheckOwner(t *testing.T) {
	c, _ := newTestController(t, manifestsRelease(), reachableCluster(), readyCoordinator(), &fakeDeployer{})
	if err := c.checkOwner("ns", dummyCluster); err != nil {
		t.Errorf("checkOwner without sharding = %v, want nil", err)
	}
	c.owns = func(string, string) bool { return false }
	if err := c.checkOwner("ns", dummyCluster); !errors.Is(err, errNotOwned) {
		t.Errorf("checkOwner on a foreign shard = %v, want errNotOwned", err)
	}
}

// ownedCtx is the context of a test that calls a write path without syncHandler.
func ownedCtx() context.Context {
	return withOwnerCheck(context.Background(), func() error { return nil })
}
