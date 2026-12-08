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
	"fmt"
	"maps"
	"sort"
	"sync"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	coordinationlisters "k8s.io/client-go/listers/coordination/v1"
	"k8s.io/klog/v2"
)

const (
	// labelComponent scopes leases to a sharded component (controller-manager vs
	// observer), so each maintains an independent membership + shard set.
	labelComponent = "sharding.convoy.kumodo.io/component"
	// labelRole distinguishes a per-replica member lease from a shard lease.
	labelRole = "sharding.convoy.kumodo.io/role"

	roleMember = "member"
	roleShard  = "shard"

	// AddressAnnotation on a member lease carries the base URL its replica serves
	// on, so the apiserver can send a Release's subresource calls to its shard owner.
	AddressAnnotation = "sharding.convoy.kumodo.io/address"

	// ObserverComponent names the observer's leases; the apiserver reads them to
	// route the observer subresources.
	ObserverComponent = "convoy-obs"

	// freeHolder is the holder-identity value that marks a shard lease as
	// available. A real holder is always a non-empty replica ID.
	freeHolder = ""

	// memberGCMultiplier sets how far past its validity a dead replica's member
	// lease must be before it is reclaimed: LeaseDuration × this. Comfortably
	// larger than the liveness window so a briefly-partitioned live replica is
	// never GC'd (and if it were, it simply recreates its lease on the next tick).
	memberGCMultiplier = 10
)

// Ownership answers, on the reconcile hot path, whether the local replica owns a
// given shard. Controllers gate their work on Owns; OnChange lets a manager
// re-drive newly-owned work when the assignment shifts.
type Ownership interface {
	// Owns reports whether the local replica currently owns shard.
	Owns(shard int) bool
	// OwnedShards returns the currently-owned shard indices (ascending).
	OwnedShards() []int
	// OnChange registers a callback fired after the owned set changes. Callbacks
	// run one at a time in their own goroutine, so a slow callback never delays a
	// lease renewal. Changes that arrive during a run cause one more run.
	// Callbacks must be registered before Run.
	OnChange(fn func())
}

// Config parameterizes a Coordinator.
type Config struct {
	// Component names the sharded component (e.g. "convoy-cm", "convoy-obs").
	// Leases are labelled and named with it, keeping components independent.
	Component string
	// ReplicaID is this replica's unique holder identity (typically the pod name).
	ReplicaID string
	// Namespace is where member and shard Leases live.
	Namespace string
	// Shards is the fixed shard count S. Must match across the fleet.
	Shards int
	// LeaseDuration is how long a held lease is considered valid without renewal.
	LeaseDuration time.Duration
	// RenewInterval is how often the loop renews leases and re-evaluates ownership.
	RenewInterval time.Duration
	// Address is the base URL this replica serves on, advertised on its member
	// lease. Empty advertises nothing.
	Address string
}

// Validate checks that the lease timing keeps a renewed shard owned until the next
// renewal. Zero durations take the defaults of NewCoordinator.
func (cfg Config) Validate() error {
	cfg = cfg.withDefaults()
	lease := cfg.leaseDuration()
	if lease < time.Second {
		return fmt.Errorf("lease duration %s: must be at least 1s", cfg.LeaseDuration)
	}
	// The next renewal of a shard comes at most one renew interval plus one tick (also
	// at most one renew interval) after the last one.
	if limit := 2*cfg.RenewInterval + cfg.validityMargin(); lease <= limit {
		return fmt.Errorf("lease duration %s: must be more than %s (2.5 renew intervals of %s) in whole seconds", cfg.LeaseDuration, limit, cfg.RenewInterval)
	}
	return nil
}

// ClientRateLimits returns the client-side QPS and burst for the lease client of a
// Coordinator with cfg. The burst holds the requests of one steady tick that owns
// every shard: a get and an update of the member lease, the member list, and a get
// and an update per shard. So a tick never waits for the limiter past its time
// limit. A tick that also deletes the leases of dead members makes more requests.
// These deletes are rare, and the limiter only spreads them out. The QPS is twice
// the mean rate. The client-go defaults are the floor.
func ClientRateLimits(cfg Config) (qps float32, burst int) {
	cfg = cfg.withDefaults()
	burst = max(2*cfg.Shards+3, defaultClientBurst)
	qps = max(float32(2*burst)/float32(cfg.RenewInterval.Seconds()), defaultClientQPS)
	return qps, burst
}

// The client-go defaults for a rest.Config with no limits.
const (
	defaultClientQPS   = 5
	defaultClientBurst = 10
)

func (cfg Config) withDefaults() Config {
	if cfg.Shards < 1 {
		cfg.Shards = 1
	}
	if cfg.LeaseDuration <= 0 {
		cfg.LeaseDuration = 30 * time.Second
	}
	if cfg.RenewInterval <= 0 {
		cfg.RenewInterval = 10 * time.Second
	}
	return cfg
}

// leaseSeconds is the lease duration as the lease stores it: whole seconds.
func (cfg Config) leaseSeconds() int32 {
	return int32(cfg.LeaseDuration / time.Second)
}

func (cfg Config) leaseDuration() time.Duration {
	return time.Duration(cfg.leaseSeconds()) * time.Second
}

// validityMargin ends local ownership before another replica can take the shard,
// for clock skew between replicas and work that started before the end.
func (cfg Config) validityMargin() time.Duration {
	return cfg.RenewInterval / 2
}

// leaseResult is the outcome of a shard lease acquire or renewal.
type leaseResult int

const (
	// leaseHeld: this replica holds the lease, renewed now.
	leaseHeld leaseResult = iota
	// leaseLost: another replica holds the lease, or changed it first.
	leaseLost
	// leaseUnknown: the request failed, so the state of the lease is not known.
	leaseUnknown
)

// Coordinator maintains the local replica's shard ownership via Kubernetes
// Leases: a heartbeated member lease establishes live membership, and shard
// leases enforce exactly-one ownership per shard. It implements Ownership.
type Coordinator struct {
	client  kubernetes.Interface
	cfg     Config
	sharder Sharder
	now     func() time.Time

	mu sync.RWMutex
	// owned maps each owned shard to the end of its local validity: its last renewal
	// plus the lease duration, less validityMargin. Owns checks it, so a shard stops
	// being owned in time also when the renewals fail or a tick hangs.
	owned    map[int]time.Time
	onChange []func()
	// changed has room for one pending change, so changes during a callback run
	// cause one more run.
	changed chan struct{}
}

// NewCoordinator builds a Coordinator. It does not start the loop; call Run.
func NewCoordinator(client kubernetes.Interface, cfg Config) *Coordinator {
	cfg = cfg.withDefaults()
	return &Coordinator{
		client:  client,
		cfg:     cfg,
		sharder: NewSharder(cfg.Shards),
		now:     time.Now,
		owned:   make(map[int]time.Time),
		changed: make(chan struct{}, 1),
	}
}

// Sharder returns the Sharder over this Coordinator's shard count, so callers
// map a work identity to a shard consistently with ownership.
func (c *Coordinator) Sharder() Sharder {
	return c.sharder
}

// Owns implements Ownership.
func (c *Coordinator) Owns(shard int) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	until, ok := c.owned[shard]
	return ok && c.now().Before(until)
}

// OwnedShards implements Ownership.
func (c *Coordinator) OwnedShards() []int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	now := c.now()
	out := make([]int, 0, len(c.owned))
	for s, until := range c.owned {
		if now.Before(until) {
			out = append(out, s)
		}
	}
	sort.Ints(out)
	return out
}

// OnChange implements Ownership.
func (c *Coordinator) OnChange(fn func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onChange = append(c.onChange, fn)
}

// Prime performs one synchronous membership + ownership evaluation. Call it
// before starting informers so the enqueue filters see correct ownership from
// the first event, avoiding a cold-start gap.
func (c *Coordinator) Prime(ctx context.Context) {
	c.tick(ctx)
}

// Run drives the membership + shard-lease loop until ctx is cancelled, then
// releases all held leases so failover is immediate rather than TTL-delayed.
func (c *Coordinator) Run(ctx context.Context) error {
	klog.InfoS("starting sharding coordinator", "component", c.cfg.Component,
		"replicaID", c.cfg.ReplicaID, "shards", c.cfg.Shards)

	go c.runCallbacks(ctx)
	c.tick(ctx)

	ticker := time.NewTicker(c.cfg.RenewInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			c.releaseAll()
			klog.InfoS("stopped sharding coordinator", "component", c.cfg.Component)
			return nil
		case <-ticker.C:
			c.tick(ctx)
		}
	}
}

// tick renews the member lease, recomputes desired shards from live membership,
// and acquires/releases shard leases to match.
func (c *Coordinator) tick(ctx context.Context) {
	// A hung API call must not hold the renewals past the validity of the shards.
	ctx, cancel := context.WithTimeout(ctx, c.cfg.RenewInterval)
	defer cancel()

	if err := c.renewMemberLease(ctx); err != nil {
		klog.ErrorS(err, "renewing member lease", "component", c.cfg.Component)
	}

	prev := c.ownedSnapshot()
	newOwned := make(map[int]time.Time, len(prev))
	members, err := c.liveMembers(ctx)
	if err != nil {
		// Renewing needs no membership, so a failed list does not cost the owned
		// shards. Without membership there is no rebalancing.
		klog.ErrorS(err, "listing members: renewing the owned shards only, rebalancing stopped", "component", c.cfg.Component)
		for _, shard := range sortedKeys(prev) {
			c.renewOwned(ctx, shard, prev[shard], newOwned)
		}
		c.setOwned(newOwned)
		return
	}
	myIndex := indexOf(members, c.cfg.ReplicaID)
	desired := desiredShards(myIndex, len(members), c.cfg.Shards)

	// Renew the owned shards before the claims: if the tick times out, it loses a
	// claim, not an owned shard.
	for i := 0; i < c.cfg.Shards; i++ {
		if until, ok := prev[i]; ok && desired[i] {
			c.renewOwned(ctx, i, until, newOwned)
		}
	}
	for i := 0; i < c.cfg.Shards; i++ {
		_, owned := prev[i]
		switch {
		case desired[i] && !owned:
			if res, until := c.acquireOrRenew(ctx, i); res == leaseHeld {
				newOwned[i] = until
			}
		case !desired[i] && owned:
			// Dropped also when the release fails: the shard now belongs to another replica.
			c.release(ctx, i)
		}
	}
	if ctx.Err() != nil {
		klog.ErrorS(ctx.Err(), "tick ran out of time: some shards were not renewed or claimed", "component", c.cfg.Component, "limit", c.cfg.RenewInterval)
	}
	c.setOwned(newOwned)
}

// renewOwned renews an owned shard into newOwned. After a failed request the lease is
// probably still this replica's, so the shard stays owned until its validity ends.
func (c *Coordinator) renewOwned(ctx context.Context, shard int, until time.Time, newOwned map[int]time.Time) {
	switch res, next := c.acquireOrRenew(ctx, shard); res {
	case leaseHeld:
		newOwned[shard] = next
	case leaseUnknown:
		if c.now().Before(until) {
			newOwned[shard] = until
		}
	case leaseLost:
	}
}

func (c *Coordinator) ownedSnapshot() map[int]time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make(map[int]time.Time, len(c.owned))
	maps.Copy(out, c.owned)
	return out
}

// notify asks runCallbacks for one more run of the OnChange callbacks.
func (c *Coordinator) notify() {
	select {
	case c.changed <- struct{}{}:
	default: // a run is already pending
	}
}

// runCallbacks runs the OnChange callbacks after each ownership change until ctx
// is done.
func (c *Coordinator) runCallbacks(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.changed:
			c.mu.RLock()
			callbacks := c.onChange
			c.mu.RUnlock()
			for _, fn := range callbacks {
				fn()
			}
		}
	}
}

// setOwned swaps the owned set and notifies the OnChange callbacks if it changed.
func (c *Coordinator) setOwned(newOwned map[int]time.Time) {
	c.mu.Lock()
	now := c.now()
	// A shard that expired and was renewed again is a change too: its reconciles
	// stopped while it was not owned, so they must run again.
	changed := !sameKeys(c.owned, newOwned) || !sameKeys(validAt(c.owned, now), validAt(newOwned, now))
	c.owned = newOwned
	c.mu.Unlock()
	if changed {
		klog.InfoS("shard ownership changed", "component", c.cfg.Component,
			"replicaID", c.cfg.ReplicaID, "owned", sortedKeys(newOwned))
		c.notify()
	}
}

// renewMemberLease upserts this replica's member lease with a fresh renew time.
func (c *Coordinator) renewMemberLease(ctx context.Context) error {
	name := c.memberLeaseName()
	leases := c.client.CoordinationV1().Leases(c.cfg.Namespace)
	now := metav1.NewMicroTime(c.now())

	lease, err := leases.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		lease := c.newLease(name, roleMember, c.cfg.ReplicaID, now)
		c.advertise(lease)
		_, cerr := leases.Create(ctx, lease, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(cerr) {
			return nil // created concurrently; next tick renews it
		}
		return cerr
	}
	if err != nil {
		return err
	}
	lease.Spec.HolderIdentity = new(c.cfg.ReplicaID)
	lease.Spec.RenewTime = &now
	lease.Spec.LeaseDurationSeconds = new(c.cfg.leaseSeconds())
	c.advertise(lease)
	_, err = leases.Update(ctx, lease, metav1.UpdateOptions{})
	return err
}

// advertise sets this replica's address on its member lease, or removes a stale one.
func (c *Coordinator) advertise(lease *coordinationv1.Lease) {
	if c.cfg.Address == "" {
		delete(lease.Annotations, AddressAnnotation)
		return
	}
	if lease.Annotations == nil {
		lease.Annotations = make(map[string]string, 1)
	}
	lease.Annotations[AddressAnnotation] = c.cfg.Address
}

// liveMembers returns the sorted, deduplicated holder identities of member
// leases whose renew time is fresh, always including this replica.
func (c *Coordinator) liveMembers(ctx context.Context) ([]string, error) {
	sel := fmt.Sprintf("%s=%s,%s=%s", labelComponent, c.cfg.Component, labelRole, roleMember)
	list, err := c.client.CoordinationV1().Leases(c.cfg.Namespace).
		List(ctx, metav1.ListOptions{LabelSelector: sel})
	if err != nil {
		return nil, err
	}
	set := map[string]bool{c.cfg.ReplicaID: true} // we know we're alive
	for i := range list.Items {
		l := list.Items[i]
		if l.Labels[labelRole] != roleMember || l.Labels[labelComponent] != c.cfg.Component {
			continue // guard against a client that doesn't honor the label selector
		}
		holder := deref(l.Spec.HolderIdentity)
		if holder == freeHolder {
			continue
		}
		if !c.expired(&l) {
			set[holder] = true
			continue
		}
		// Stale for membership. If it's another replica's lease and far past its
		// validity, reclaim it so dead replicas' member leases don't accumulate.
		if holder != c.cfg.ReplicaID && c.memberGCEligible(&l) {
			c.deleteLease(ctx, l.Name)
		}
	}
	members := make([]string, 0, len(set))
	for m := range set {
		members = append(members, m)
	}
	sort.Strings(members)
	return members, nil
}

// acquireOrRenew acquires shard i (creating or taking over a free/expired lease)
// or renews it if already held. When this replica holds the lease after, it also
// returns the end of the local validity of the shard.
func (c *Coordinator) acquireOrRenew(ctx context.Context, shard int) (leaseResult, time.Time) {
	name := c.shardLeaseName(shard)
	leases := c.client.CoordinationV1().Leases(c.cfg.Namespace)
	// The renew time written to the lease: another replica can take the shard only
	// one lease duration after it.
	start := c.now()
	now := metav1.NewMicroTime(start)
	until := start.Add(c.cfg.leaseDuration() - c.cfg.validityMargin())

	lease, err := leases.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, cerr := leases.Create(ctx, c.newLease(name, roleShard, c.cfg.ReplicaID, now), metav1.CreateOptions{})
		switch {
		case cerr == nil:
			return leaseHeld, until
		case apierrors.IsAlreadyExists(cerr):
			return leaseLost, time.Time{} // lost the create race; try next tick
		default:
			klog.ErrorS(cerr, "creating shard lease", "shard", shard)
			return leaseUnknown, time.Time{}
		}
	}
	if err != nil {
		klog.ErrorS(err, "getting shard lease", "shard", shard)
		return leaseUnknown, time.Time{}
	}

	holder := deref(lease.Spec.HolderIdentity)
	switch {
	case holder == c.cfg.ReplicaID:
		lease.Spec.RenewTime = &now
	case holder == freeHolder || c.expired(lease):
		lease.Spec.HolderIdentity = new(c.cfg.ReplicaID)
		lease.Spec.AcquireTime = &now
		lease.Spec.RenewTime = &now
		lease.Spec.LeaseTransitions = new(deref(lease.Spec.LeaseTransitions) + 1)
	default:
		return leaseLost, time.Time{} // held by a live replica
	}
	// Other replicas measure the lease by this value, not by their own flag.
	lease.Spec.LeaseDurationSeconds = new(c.cfg.leaseSeconds())

	if _, uerr := leases.Update(ctx, lease, metav1.UpdateOptions{}); uerr != nil {
		if apierrors.IsConflict(uerr) {
			// Only a claimant changes another replica's shard lease, so the shard is gone.
			return leaseLost, time.Time{}
		}
		klog.ErrorS(uerr, "updating shard lease", "shard", shard)
		return leaseUnknown, time.Time{}
	}
	return leaseHeld, until
}

// release frees shard i if this replica holds it, so another replica can take
// over without waiting for the lease to expire.
func (c *Coordinator) release(ctx context.Context, shard int) {
	name := c.shardLeaseName(shard)
	leases := c.client.CoordinationV1().Leases(c.cfg.Namespace)

	lease, err := leases.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return
	}
	if deref(lease.Spec.HolderIdentity) != c.cfg.ReplicaID {
		return // not ours (already taken over); leave it
	}
	now := metav1.NewMicroTime(c.now())
	lease.Spec.HolderIdentity = new(freeHolder)
	lease.Spec.RenewTime = &now
	if _, uerr := leases.Update(ctx, lease, metav1.UpdateOptions{}); uerr != nil && !apierrors.IsConflict(uerr) {
		klog.ErrorS(uerr, "releasing shard lease", "shard", shard)
	}
}

// releaseAll frees every currently-owned shard lease on shutdown.
func (c *Coordinator) releaseAll() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, shard := range sortedKeys(c.ownedSnapshot()) {
		c.release(ctx, shard)
	}
}

func (c *Coordinator) newLease(name, role, holder string, now metav1.MicroTime) *coordinationv1.Lease {
	dur := c.cfg.leaseSeconds()
	return &coordinationv1.Lease{
		Name:      name,
		Namespace: c.cfg.Namespace,
		Labels: map[string]string{
			labelComponent: c.cfg.Component,
			labelRole:      role,
		},
		Spec: coordinationv1.LeaseSpec{
			HolderIdentity:       new(holder),
			LeaseDurationSeconds: new(dur),
			AcquireTime:          &now,
			RenewTime:            &now,
		},
	}
}

// expired reports whether a lease is past its validity window (or has never been
// renewed).
func (c *Coordinator) expired(lease *coordinationv1.Lease) bool {
	renew := lease.Spec.RenewTime
	if renew == nil {
		return true
	}
	return c.now().Sub(renew.Time) > c.leaseDurationOf(lease)
}

// memberGCEligible reports whether a member lease is stale enough to reclaim —
// far beyond its validity, so only genuinely-dead replicas' leases are removed.
func (c *Coordinator) memberGCEligible(lease *coordinationv1.Lease) bool {
	renew := lease.Spec.RenewTime
	if renew == nil {
		return true
	}
	return c.now().Sub(renew.Time) > c.leaseDurationOf(lease)*memberGCMultiplier
}

// leaseDurationOf is the duration the holder wrote to the lease, so replicas with
// different flags agree on when it expires. A lease without one takes the local flag.
func (c *Coordinator) leaseDurationOf(lease *coordinationv1.Lease) time.Duration {
	if d := lease.Spec.LeaseDurationSeconds; d != nil && *d > 0 {
		return time.Duration(*d) * time.Second
	}
	return c.cfg.leaseDuration()
}

// deleteLease removes a lease by name, ignoring a not-found (already reclaimed by
// another replica).
func (c *Coordinator) deleteLease(ctx context.Context, name string) {
	err := c.client.CoordinationV1().Leases(c.cfg.Namespace).Delete(ctx, name, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		klog.ErrorS(err, "reclaiming stale member lease", "lease", name)
	}
}

func (c *Coordinator) memberLeaseName() string {
	return memberLeaseName(c.cfg.Component, c.cfg.ReplicaID)
}

func (c *Coordinator) shardLeaseName(shard int) string {
	return shardLeaseName(c.cfg.Component, shard)
}

func memberLeaseName(component, replicaID string) string {
	return fmt.Sprintf("%s-member-%s", component, replicaID)
}

func shardLeaseName(component string, shard int) string {
	return fmt.Sprintf("%s-shard-%d", component, shard)
}

// ComponentSelector selects the leases of a sharded component.
func ComponentSelector(component string) string {
	return labelComponent + "=" + component
}

// OwnerAddress returns the address advertised by the replica that holds shard,
// or "" when the shard has no live holder or the holder advertises no address.
func OwnerAddress(leases coordinationlisters.LeaseNamespaceLister, component string, shard int, now time.Time) string {
	lease, err := leases.Get(shardLeaseName(component, shard))
	if err != nil {
		return ""
	}
	holder := deref(lease.Spec.HolderIdentity)
	if holder == freeHolder || lease.Spec.RenewTime == nil || lease.Spec.LeaseDurationSeconds == nil {
		return ""
	}
	if now.Sub(lease.Spec.RenewTime.Time) > time.Duration(*lease.Spec.LeaseDurationSeconds)*time.Second {
		return ""
	}
	member, err := leases.Get(memberLeaseName(component, holder))
	if err != nil {
		return ""
	}
	return member.Annotations[AddressAnnotation]
}

func indexOf(sorted []string, v string) int {
	for i, s := range sorted {
		if s == v {
			return i
		}
	}
	return -1
}

func validAt(m map[int]time.Time, now time.Time) map[int]time.Time {
	out := make(map[int]time.Time, len(m))
	for s, until := range m {
		if now.Before(until) {
			out[s] = until
		}
	}
	return out
}

func sameKeys[V any](a, b map[int]V) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}

func sortedKeys[V any](m map[int]V) []int {
	out := make([]int, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Ints(out)
	return out
}

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}
