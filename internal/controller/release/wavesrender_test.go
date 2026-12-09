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
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clienttesting "k8s.io/client-go/testing"

	corev1alpha1 "github.com/kumodo-io/convoy/api/core/v1alpha1"
)

// wavesStart is 2m before the fixed now of the test controller: the 1m bound of
// boundedWaveAnn has elapsed when it is the start of wave 0.
var wavesStart = metav1.NewTime(time.Date(2026, 6, 25, 11, 58, 0, 0, time.UTC))

// boundedRelease is a two-wave Release whose wave 1 waits at most 1m for wave 0 to be
// healthy. Wave 0 of the returned render applied at wavesStart.
func boundedRelease(t *testing.T) (*corev1alpha1.Release, *fakeCoordinator, string) {
	t.Helper()
	rel := gatedRelease()
	coord := gatedCoordinator(boundedWaveAnn)
	render := renderRefFor(t, rel, coord)
	rel.Status.Waves = []corev1alpha1.ResourceWaveStatus{{Number: 0, Applied: new(true), StartedAt: &wavesStart, CompletedAt: &wavesStart}}
	rel.Status.WavesRenderRef = render
	rel.Status.LastAttempted = &corev1alpha1.ReleaseAttemptedRenderStatus{RenderRef: render}
	return rel, coord, render
}

// nextPass is rel with the status of the last status write.
func nextPass(t *testing.T, rel *corev1alpha1.Release, actions []clienttesting.Action) *corev1alpha1.Release {
	t.Helper()
	got := statusUpdate(actions)
	if got == nil {
		t.Fatal("no status write recorded")
	}
	out := rel.DeepCopy()
	out.Status = got.Status
	return out
}

func forceRequested(rel *corev1alpha1.Release) {
	rel.Annotations = map[string]string{
		corev1alpha1.SyncRequestedAtAnnotation:      requestStamp,
		corev1alpha1.SyncForceRequestedAtAnnotation: requestStamp,
	}
}

func wave0(t *testing.T, rel *corev1alpha1.Release) corev1alpha1.ResourceWaveStatus {
	t.Helper()
	for _, w := range rel.Status.Waves {
		if w.Number == 0 {
			return w
		}
	}
	t.Fatalf("status.waves = %+v, want wave 0", rel.Status.Waves)
	return corev1alpha1.ResourceWaveStatus{}
}

func TestWaves_KeptWhenReconcileStopsBeforeSync(t *testing.T) {
	sourceDown := &fakeCoordinator{err: errors.New("fetch failed")}
	tests := []struct {
		name    string
		cluster *corev1alpha1.Cluster
		coord   func(ready *fakeCoordinator) *fakeCoordinator
	}{
		{name: "source fetch fails", cluster: reachableCluster(), coord: func(*fakeCoordinator) *fakeCoordinator { return sourceDown }},
		{name: "cluster unreachable", cluster: unreachableCluster(), coord: func(ready *fakeCoordinator) *fakeCoordinator { return ready }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rel, coord, render := boundedRelease(t)
			c, client := newTestController(t, rel, tt.cluster, tt.coord(coord), &fakeDeployer{})
			_ = c.syncHandler(context.Background(), "ns/r1")
			got := statusUpdate(client.Actions())
			if got.Status.WavesRenderRef != render {
				t.Errorf("wavesRenderRef = %q, want %q (kept)", got.Status.WavesRenderRef, render)
			}
			if w := wave0(t, got); w.StartedAt == nil || !w.StartedAt.Equal(&wavesStart) {
				t.Errorf("wave 0 startedAt = %v, want %v (kept)", w.StartedAt, wavesStart)
			}

			c, client = newTestController(t, nextPass(t, rel, client.Actions()), reachableCluster(), coord, &fakeDeployer{})
			if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
				t.Fatalf("second syncHandler: %v", err)
			}
			if s, r := readyReason(statusUpdate(client.Actions())); s != metav1.ConditionFalse || r != conditionReasonWaveFailed {
				t.Errorf("condition = %v/%s, want False/WaveFailed (the bound counts from the first apply)", s, r)
			}
		})
	}
}

func TestWaves_ManualHoldRefreshesHealth(t *testing.T) {
	rel, coord, render := boundedRelease(t)
	rel.Spec.SyncPolicy.Automatic = false
	rel.Status.LastSuccessful = &corev1alpha1.ReleaseAttemptedRenderStatus{RenderRef: render}
	rel.Status.Waves[0].Healthy = new(false)
	c, client := newTestController(t, rel, reachableCluster(), coord, &fakeDeployer{})
	gate := healthyAt(gateCM, render)
	gate.RenderRef = render
	putInv(t, c, gate)

	if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
		t.Fatalf("syncHandler: %v", err)
	}
	got := statusUpdate(client.Actions())
	if got.Status.WavesRenderRef != render {
		t.Errorf("wavesRenderRef = %q, want %q (kept)", got.Status.WavesRenderRef, render)
	}
	if w := wave0(t, got); w.Healthy == nil || !*w.Healthy {
		t.Errorf("wave 0 healthy = %v, want true (refreshed from the inventory)", w.Healthy)
	}
}

func TestWaves_RolledBackHealthUnknown(t *testing.T) {
	rel, coord, render := boundedRelease(t)
	withFailurePolicy(rel, corev1alpha1.RollbackPolicyOnWaveFailure)
	rel.Status.LastHealthy = &corev1alpha1.LastHealthy{RenderRef: lastHealthyRef}
	rel.Status.Rollout = &corev1alpha1.RolloutStatus{State: corev1alpha1.RolloutStateRolledBack, RenderRef: render, StartedAt: wavesStart}
	rel.Status.Waves[0].Healthy = new(true)
	deployer := &fakeDeployer{}
	c, client := newTestController(t, rel, reachableCluster(), coord, deployer)
	seedLastHealthy(t, c, lhCMName)

	if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
		t.Fatalf("syncHandler: %v", err)
	}
	if !appliedLastHealthy(deployer) {
		t.Fatal("RolledBack hold did not apply the last-healthy render")
	}
	got := statusUpdate(client.Actions())
	if got.Status.WavesRenderRef != render {
		t.Errorf("wavesRenderRef = %q, want %q (kept)", got.Status.WavesRenderRef, render)
	}
	if w := wave0(t, got); w.Healthy != nil {
		t.Errorf("wave 0 healthy = %v, want unknown (the cluster runs another render)", *w.Healthy)
	}
}

func TestWaves_NewRenderAfterManualHoldStartsFresh(t *testing.T) {
	rel, coord, render := boundedRelease(t)
	rel.Spec.SyncPolicy.Automatic = false
	rel.Status.WavesRenderRef = supersededRef
	rel.Status.LastAttempted = &corev1alpha1.ReleaseAttemptedRenderStatus{RenderRef: supersededRef}
	rel.Status.LastSuccessful = &corev1alpha1.ReleaseAttemptedRenderStatus{RenderRef: supersededRef}
	c, client := newTestController(t, rel, reachableCluster(), coord, &fakeDeployer{})

	if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
		t.Fatalf("first syncHandler: %v", err)
	}
	if got := statusUpdate(client.Actions()); got.Status.WavesRenderRef != supersededRef {
		t.Errorf("wavesRenderRef = %q while the new render waits for /sync, want %q", got.Status.WavesRenderRef, supersededRef)
	}

	synced := nextPass(t, rel, client.Actions())
	synced.Annotations = map[string]string{corev1alpha1.SyncRequestedAtAnnotation: requestStamp}
	c, client = newTestController(t, synced, reachableCluster(), coord, &fakeDeployer{})
	if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
		t.Fatalf("second syncHandler: %v", err)
	}
	got := statusUpdate(client.Actions())
	if s, r := readyReason(got); s != metav1.ConditionFalse || r != conditionReasonWaitingForWaveHealth {
		t.Errorf("condition = %v/%s, want False/WaitingForWaveHealth (no time from the earlier render)", s, r)
	}
	now := c.now()
	if w := wave0(t, got); w.StartedAt == nil || !w.StartedAt.Equal(&now) || got.Status.WavesRenderRef != render {
		t.Errorf("wave 0 startedAt = %v for %q, want %v for %q", w.StartedAt, got.Status.WavesRenderRef, now, render)
	}
}

func TestWaves_KeptOnFailedApply(t *testing.T) {
	rel, coord, render := boundedRelease(t)
	c, client := newTestController(t, rel, reachableCluster(), coord, &fakeDeployer{err: errors.New("apply failed")})

	_ = c.syncHandler(context.Background(), "ns/r1")
	got := statusUpdate(client.Actions())
	if got.Status.WavesRenderRef != render {
		t.Errorf("wavesRenderRef = %q, want %q (kept)", got.Status.WavesRenderRef, render)
	}
	if w := wave0(t, got); w.StartedAt == nil || !w.StartedAt.Equal(&wavesStart) {
		t.Errorf("wave 0 startedAt = %v, want %v (kept)", w.StartedAt, wavesStart)
	}
}

func TestWaves_ForceStartsFreshClocks(t *testing.T) {
	tests := []struct {
		name     string
		rollback corev1alpha1.RollbackPolicy
		state    corev1alpha1.RolloutState
	}{
		{name: "after a wave rollback", rollback: corev1alpha1.RollbackPolicyOnWaveFailure, state: corev1alpha1.RolloutStateRolledBack},
		{name: "after a wave failure", rollback: corev1alpha1.RollbackPolicyNever, state: corev1alpha1.RolloutStateFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rel, coord, render := boundedRelease(t)
			withFailurePolicy(rel, tt.rollback)
			rel.Status.LastHealthy = &corev1alpha1.LastHealthy{RenderRef: lastHealthyRef}
			rel.Status.Rollout = &corev1alpha1.RolloutStatus{State: tt.state, RenderRef: render, StartedAt: wavesStart}
			forceRequested(rel)
			deployer := &fakeDeployer{}
			c, client := newTestController(t, rel, reachableCluster(), coord, deployer)
			seedLastHealthy(t, c, lhCMName)

			if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
				t.Fatalf("syncHandler: %v", err)
			}
			got := statusUpdate(client.Actions())
			if s, r := readyReason(got); s != metav1.ConditionFalse || r != conditionReasonWaitingForWaveHealth {
				t.Errorf("condition = %v/%s, want False/WaitingForWaveHealth (a forced sync gets the full bound)", s, r)
			}
			if appliedLastHealthy(deployer) {
				t.Error("forced sync rolled back at once")
			}
			now := c.now()
			if w := wave0(t, got); w.StartedAt == nil || !w.StartedAt.Equal(&now) {
				t.Errorf("wave 0 startedAt = %v, want %v (fresh clock)", w.StartedAt, now)
			}
		})
	}
}

func TestWaves_ForcedFailedApplyDropsOldClocks(t *testing.T) {
	rel, coord, render := boundedRelease(t)
	withFailurePolicy(rel, corev1alpha1.RollbackPolicyNever)
	rel.Status.Rollout = &corev1alpha1.RolloutStatus{State: corev1alpha1.RolloutStateFailed, RenderRef: render, StartedAt: wavesStart}
	forceRequested(rel)
	c, client := newTestController(t, rel, reachableCluster(), coord, &fakeDeployer{err: errors.New("apply failed")})

	_ = c.syncHandler(context.Background(), "ns/r1")
	got := statusUpdate(client.Actions())
	if got.Status.WavesRenderRef != render {
		t.Fatalf("wavesRenderRef = %q after a forced apply failed, want %q", got.Status.WavesRenderRef, render)
	}
	for _, w := range got.Status.Waves {
		if w.StartedAt != nil {
			t.Fatalf("wave %d keeps startedAt %v after a forced apply failed, want no clock from before the force", w.Number, w.StartedAt)
		}
	}

	c, client = newTestController(t, nextPass(t, rel, client.Actions()), reachableCluster(), coord, &fakeDeployer{})
	if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
		t.Fatalf("second syncHandler: %v", err)
	}
	if s, r := readyReason(statusUpdate(client.Actions())); s != metav1.ConditionFalse || r != conditionReasonWaitingForWaveHealth {
		t.Errorf("condition = %v/%s, want False/WaitingForWaveHealth (no clock from before the force)", s, r)
	}
}

func TestWaves_ApplyRecordsRenderRef(t *testing.T) {
	rel := manifestsRelease()
	c, client := newTestController(t, rel, reachableCluster(), readyCoordinator(), &fakeDeployer{})

	if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
		t.Fatalf("syncHandler: %v", err)
	}
	got := statusUpdate(client.Actions())
	if got.Status.WavesRenderRef == "" || got.Status.WavesRenderRef != got.Status.LastAttempted.RenderRef {
		t.Errorf("wavesRenderRef = %q, want the applied render %q", got.Status.WavesRenderRef, got.Status.LastAttempted.RenderRef)
	}
}
