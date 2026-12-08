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

package sharding

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

func newTestCoordinatorWith(client *fake.Clientset, clk *testClock, id string, shards int, lease, renew time.Duration) *Coordinator {
	c := NewCoordinator(client, Config{
		Component:     "test",
		ReplicaID:     id,
		Namespace:     testLeaseNamespace,
		Shards:        shards,
		LeaseDuration: lease,
		RenewInterval: renew,
	})
	c.now = clk.now
	return c
}

// failLeaseWrites makes updates of the named leases fail with err.
func failLeaseWrites(client *fake.Clientset, err error, names ...string) {
	client.PrependReactor("update", "leases", func(a clienttesting.Action) (bool, runtime.Object, error) {
		lease := a.(clienttesting.UpdateAction).GetObject().(*coordinationv1.Lease)
		if slices.Contains(names, lease.Name) {
			return true, nil, err
		}
		return false, nil, nil
	})
}

func failLeaseList(client *fake.Clientset) {
	client.PrependReactor("list", "leases", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("connection refused")
	})
}

func getLease(t *testing.T, client *fake.Clientset, name string) *coordinationv1.Lease {
	t.Helper()
	l, err := client.CoordinationV1().Leases(testLeaseNamespace).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting lease %s: %v", name, err)
	}
	return l
}

// within fails the test when fn does not return within d.
func within(t *testing.T, d time.Duration, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		fn()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s did not return within %s", what, d)
	}
}

func TestConfig_Validate(t *testing.T) {
	tests := []struct {
		name         string
		lease, renew time.Duration
		ok           bool
	}{
		{name: "defaults", lease: 30 * time.Second, renew: 10 * time.Second, ok: true},
		{name: "zero values take the defaults", ok: true},
		{name: "lease above 2.5 renew intervals", lease: 26 * time.Second, renew: 10 * time.Second, ok: true},
		{name: "lease of 2.5 renew intervals", lease: 25 * time.Second, renew: 10 * time.Second},
		{name: "lease of 2 renew intervals", lease: 20 * time.Second, renew: 10 * time.Second},
		{name: "lease below one second", lease: 900 * time.Millisecond, renew: 100 * time.Millisecond},
		{name: "lease rounded down to whole seconds", lease: 2900 * time.Millisecond, renew: time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Config{LeaseDuration: tt.lease, RenewInterval: tt.renew}.Validate()
			if (err == nil) != tt.ok {
				t.Errorf("Validate() = %v, want ok=%v", err, tt.ok)
			}
		})
	}
}

func TestClientRateLimits(t *testing.T) {
	tests := []struct {
		name  string
		cfg   Config
		qps   float32
		burst int
	}{
		{name: "defaults keep the client-go floor", cfg: Config{}, qps: 5, burst: 10},
		{name: "32 shards every 10s", cfg: Config{Shards: 32, RenewInterval: 10 * time.Second}, qps: 13.4, burst: 67},
		{name: "8 shards every 2s", cfg: Config{Shards: 8, RenewInterval: 2 * time.Second}, qps: 19, burst: 19},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			qps, burst := ClientRateLimits(tt.cfg)
			if burst != tt.burst || qps < tt.qps-0.01 || qps > tt.qps+0.01 {
				t.Errorf("ClientRateLimits() = %v, %d, want %v, %d (a tick fits in the burst)", qps, burst, tt.qps, tt.burst)
			}
		})
	}
}

func TestClientRateLimits_BurstHoldsASteadyTick(t *testing.T) {
	client := fake.NewSimpleClientset()
	clk := &testClock{t: time.Unix(1_700_000_000, 0)}
	ctx := context.Background()
	c := newTestCoordinator(client, clk, "r1", 32)
	c.tick(ctx)

	clk.advance(10 * time.Second)
	client.ClearActions()
	c.tick(ctx)
	_, burst := ClientRateLimits(c.cfg)
	if n := len(client.Actions()); n > burst {
		t.Errorf("a steady tick of 32 owned shards makes %d requests, burst = %d", n, burst)
	}
}

func TestCoordinator_OwnershipLapsesWithoutTick(t *testing.T) {
	client := fake.NewSimpleClientset()
	clk := &testClock{t: time.Unix(1_700_000_000, 0)}
	c := newTestCoordinator(client, clk, "r1", 2)

	c.tick(context.Background())
	clk.advance(24 * time.Second)
	if !c.Owns(0) {
		t.Fatal("shard 0 lapsed before lease duration - renew interval/2 (25s)")
	}
	clk.advance(2 * time.Second)
	if c.Owns(0) || len(c.OwnedShards()) != 0 {
		t.Errorf("Owns(0) = %v, OwnedShards = %v 26s after the last renewal, want no shards", c.Owns(0), c.OwnedShards())
	}
}

func TestCoordinator_ListFailureRenewsOwnedShards(t *testing.T) {
	client := fake.NewSimpleClientset()
	clk := &testClock{t: time.Unix(1_700_000_000, 0)}
	ctx := context.Background()
	c1 := newTestCoordinator(client, clk, "r1", 2)
	c2 := newTestCoordinator(client, clk, "r2", 2)
	converge(ctx, c1, c2)
	c2.release(ctx, 1)
	failLeaseList(client)

	clk.advance(20 * time.Second)
	c1.tick(ctx)
	if renew := getLease(t, client, c1.shardLeaseName(0)).Spec.RenewTime; renew == nil || !renew.Time.Equal(clk.now()) {
		t.Errorf("shard 0 renew time = %v, want %v (renewed although the member list failed)", renew, clk.now())
	}
	if c1.Owns(1) {
		t.Error("took free shard 1 without a member list")
	}
	clk.advance(20 * time.Second)
	if !c1.Owns(0) {
		t.Error("shard 0 lapsed 20s after a renewal")
	}
}

func TestCoordinator_TransientRenewErrorKeepsShardUntilValidity(t *testing.T) {
	client := fake.NewSimpleClientset()
	clk := &testClock{t: time.Unix(1_700_000_000, 0)}
	ctx := context.Background()
	c := newTestCoordinator(client, clk, "r1", 1)
	c.tick(ctx)
	failLeaseWrites(client, errors.New("connection refused"), c.shardLeaseName(0))

	clk.advance(10 * time.Second)
	c.tick(ctx)
	if !c.Owns(0) {
		t.Error("shard 0 dropped on a failed renewal while still valid")
	}
	clk.advance(16 * time.Second)
	c.tick(ctx)
	if c.Owns(0) {
		t.Error("shard 0 still owned 26s after the last successful renewal")
	}
}

func TestCoordinator_LostShardDropsAtOnce(t *testing.T) {
	tests := []struct {
		name string
		lose func(t *testing.T, client *fake.Clientset, c *Coordinator, now time.Time)
	}{
		{name: "another holder", lose: func(t *testing.T, client *fake.Clientset, c *Coordinator, now time.Time) {
			l := getLease(t, client, c.shardLeaseName(0))
			l.Spec.HolderIdentity = new("r2")
			l.Spec.RenewTime = new(metav1.NewMicroTime(now))
			if _, err := client.CoordinationV1().Leases(testLeaseNamespace).Update(context.Background(), l, metav1.UpdateOptions{}); err != nil {
				t.Fatalf("taking over shard 0: %v", err)
			}
		}},
		{name: "conflict", lose: func(_ *testing.T, client *fake.Clientset, c *Coordinator, _ time.Time) {
			gr := schema.GroupResource{Group: "coordination.k8s.io", Resource: "leases"}
			failLeaseWrites(client, apierrors.NewConflict(gr, c.shardLeaseName(0), errors.New("changed")), c.shardLeaseName(0))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := fake.NewSimpleClientset()
			clk := &testClock{t: time.Unix(1_700_000_000, 0)}
			ctx := context.Background()
			c := newTestCoordinator(client, clk, "r1", 1)
			c.tick(ctx)

			clk.advance(10 * time.Second)
			tt.lose(t, client, c, clk.now())
			c.tick(ctx)
			if c.Owns(0) {
				t.Error("shard 0 still owned after another replica took it")
			}
		})
	}
}

func TestCoordinator_ReleaseDropsAtOnce(t *testing.T) {
	client := fake.NewSimpleClientset()
	clk := &testClock{t: time.Unix(1_700_000_000, 0)}
	ctx := context.Background()
	c1 := newTestCoordinator(client, clk, "r1", 2)
	c2 := newTestCoordinator(client, clk, "r2", 2)
	c1.tick(ctx)
	c2.tick(ctx)
	failLeaseWrites(client, errors.New("connection refused"), c1.shardLeaseName(1))

	c1.tick(ctx) // r2 joined: shard 1 moves to r2, and its release fails
	if c1.Owns(1) {
		t.Error("shard 1 still owned after its release failed")
	}
	if !c1.Owns(0) {
		t.Error("shard 0 lost during the rebalance")
	}
}

func TestCoordinator_ClaimUsesHolderLeaseDuration(t *testing.T) {
	client := fake.NewSimpleClientset()
	clk := &testClock{t: time.Unix(1_700_000_000, 0)}
	ctx := context.Background()
	holder := newTestCoordinatorWith(client, clk, "r1", 2, 30*time.Second, 10*time.Second)
	claimant := newTestCoordinatorWith(client, clk, "r2", 2, 20*time.Second, 5*time.Second)
	holder.tick(ctx)
	clk.advance(time.Second)
	holder.tick(ctx)

	clk.advance(25 * time.Second) // past 20s of the claimant, within 30s of the holder
	claimant.tick(ctx)
	if got := claimant.OwnedShards(); len(got) != 0 {
		t.Errorf("claimant owns %v while the holder's 30s leases are valid", got)
	}
	members, err := claimant.liveMembers(ctx)
	if err != nil || len(members) != 2 {
		t.Errorf("claimant members = %v (err %v), want r1 and r2", members, err)
	}
}

func TestCoordinator_CallbacksDoNotBlockTick(t *testing.T) {
	client := fake.NewSimpleClientset()
	clk := &testClock{t: time.Unix(1_700_000_000, 0)}
	ctx := t.Context()
	c := newTestCoordinator(client, clk, "r1", 2)
	entered, release := make(chan struct{}, 1), make(chan struct{})
	defer close(release)
	c.OnChange(func() {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
	})
	go c.runCallbacks(ctx)

	within(t, 2*time.Second, "first tick", func() { c.tick(ctx) })
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("callback did not run")
	}
	clk.advance(10 * time.Second)
	within(t, 2*time.Second, "tick during a blocked callback", func() { c.tick(ctx) })
	if renew := getLease(t, client, c.shardLeaseName(0)).Spec.RenewTime; renew == nil || !renew.Time.Equal(clk.now()) {
		t.Errorf("shard 0 renew time = %v, want %v", renew, clk.now())
	}
}

func TestCoordinator_CallbacksCoalesce(t *testing.T) {
	c := newTestCoordinator(fake.NewSimpleClientset(), &testClock{t: time.Unix(1_700_000_000, 0)}, "r1", 1)
	ctx := t.Context()
	var calls atomic.Int32
	entered, release := make(chan struct{}, 1), make(chan struct{})
	c.OnChange(func() {
		if calls.Add(1) == 1 {
			entered <- struct{}{}
			<-release
		}
	})
	go c.runCallbacks(ctx)

	c.notify()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("callback did not run")
	}
	for range 3 {
		c.notify()
	}
	close(release)
	time.Sleep(200 * time.Millisecond)
	if got := calls.Load(); got != 2 {
		t.Errorf("callback calls = %d, want 2 (the three changes during the first call coalesce)", got)
	}
}

func TestCoordinator_RenewsOwnedShardsFirst(t *testing.T) {
	client := fake.NewSimpleClientset()
	clk := &testClock{t: time.Unix(1_700_000_000, 0)}
	ctx := context.Background()
	c1 := newTestCoordinator(client, clk, "r1", 4)
	c2 := newTestCoordinator(client, clk, "r2", 4)
	converge(ctx, c1, c2)

	clk.advance(31 * time.Second) // r2 is dead: its leases expire
	client.ClearActions()
	c1.tick(ctx)

	lastRenew, firstClaim := -1, -1
	for i, a := range client.Actions() {
		u, ok := a.(clienttesting.UpdateAction)
		if !ok {
			continue
		}
		switch u.GetObject().(*coordinationv1.Lease).Name {
		case c1.shardLeaseName(0), c1.shardLeaseName(2):
			lastRenew = i
		case c1.shardLeaseName(1), c1.shardLeaseName(3):
			if firstClaim < 0 {
				firstClaim = i
			}
		}
	}
	if lastRenew < 0 || firstClaim < 0 || lastRenew > firstClaim {
		t.Errorf("last renewal at action %d, first claim at action %d, want every renewal before the claims", lastRenew, firstClaim)
	}
}

// pendingNotices reports whether an OnChange run is pending, and clears it.
func pendingNotices(c *Coordinator) int {
	select {
	case <-c.changed:
		return 1
	default:
		return 0
	}
}

// slowLease makes a request of the given verb on the named lease take d of test time.
func slowLease(client *fake.Clientset, clk *testClock, verb, name string, d time.Duration) {
	client.PrependReactor(verb, "leases", func(a clienttesting.Action) (bool, runtime.Object, error) {
		var got string
		switch a := a.(type) {
		case clienttesting.GetAction:
			got = a.GetName()
		case clienttesting.UpdateAction:
			got = a.GetObject().(*coordinationv1.Lease).Name
		}
		if got == name {
			clk.advance(d)
		}
		return false, nil, nil
	})
}

func TestCoordinator_NotifiesWhenAShardExpiresDuringASlowRenewal(t *testing.T) {
	client := fake.NewSimpleClientset()
	clk := &testClock{t: time.Unix(1_700_000_000, 0)}
	ctx := context.Background()
	c := newTestCoordinator(client, clk, "r1", 1)
	c.tick(ctx)
	pendingNotices(c)

	clk.advance(24 * time.Second)
	slowLease(client, clk, "update", c.shardLeaseName(0), 2*time.Second) // succeeds 1s after the end of the validity
	c.tick(ctx)
	if n := pendingNotices(c); n != 1 {
		t.Errorf("notices = %d, want 1 (the shard was not owned for 1s, so its reconciles must run again)", n)
	}
}

func TestCoordinator_NotifiesWhenAnExpiredShardIsDropped(t *testing.T) {
	client := fake.NewSimpleClientset()
	clk := &testClock{t: time.Unix(1_700_000_000, 0)}
	ctx := context.Background()
	c := newTestCoordinator(client, clk, "r1", 1)
	c.tick(ctx)
	pendingNotices(c)
	failLeaseWrites(client, errors.New("connection refused"), c.shardLeaseName(0))

	clk.advance(26 * time.Second)
	if c.Owns(0) {
		t.Fatal("shard 0 owned after its validity")
	}
	c.tick(ctx)
	if n := pendingNotices(c); n != 1 {
		t.Errorf("notices = %d, want 1 (the shard-scoped caches must drop the shard)", n)
	}
}

func TestCoordinator_NotifiesOnceForAShardKeptUntilItsValidity(t *testing.T) {
	client := fake.NewSimpleClientset()
	clk := &testClock{t: time.Unix(1_700_000_000, 0)}
	ctx := context.Background()
	c := newTestCoordinator(client, clk, "r1", 2)
	c.tick(ctx)
	if err := client.CoordinationV1().Leases(testLeaseNamespace).Delete(ctx, c.shardLeaseName(1), metav1.DeleteOptions{}); err != nil {
		t.Fatalf("deleting shard 1 lease: %v", err)
	}
	c.setOwned(map[int]time.Time{0: c.ownedSnapshot()[0]}) // r1 holds shard 0 only
	pendingNotices(c)
	failLeaseWrites(client, errors.New("connection refused"), c.shardLeaseName(0))

	// Shard 1 is held by a live r2 without a member lease, and reading it is slow: the
	// tick keeps shard 0 after its failed renewal, then passes its validity.
	clk.advance(24 * time.Second)
	other := &coordinationv1.Lease{
		Name: c.shardLeaseName(1), Namespace: testLeaseNamespace,
		Spec: coordinationv1.LeaseSpec{
			HolderIdentity: new("r2"), LeaseDurationSeconds: new(int32(30)),
			RenewTime: new(metav1.NewMicroTime(clk.now())),
		},
	}
	if _, err := client.CoordinationV1().Leases(testLeaseNamespace).Create(ctx, other, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating shard 1 lease: %v", err)
	}
	slowLease(client, clk, "get", c.shardLeaseName(1), 2*time.Second)
	c.tick(ctx)
	notices := pendingNotices(c)
	clk.advance(10 * time.Second)
	c.tick(ctx) // drops shard 0
	notices += pendingNotices(c)
	if notices != 1 {
		t.Errorf("notices = %d over both ticks, want 1 (the drop)", notices)
	}
}
