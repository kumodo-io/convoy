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
	"fmt"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	corev1alpha1 "github.com/kumodo-io/convoy/api/core/v1alpha1"
	"github.com/kumodo-io/convoy/internal/artifact"
	"github.com/kumodo-io/convoy/internal/fetch"
	"github.com/kumodo-io/convoy/internal/inventory"
)

// rejectingDeployer fails the apply of the wave that holds the named object.
type rejectingDeployer struct {
	*fakeDeployer
	reject string
}

func (d rejectingDeployer) Deploy(ctx context.Context, cluster *corev1alpha1.Cluster, objects []*unstructured.Unstructured) ([]inventory.Ref, error) {
	for _, o := range objects {
		if o.GetName() == d.reject {
			return nil, errors.New("admission webhook denied the request")
		}
	}
	return d.fakeDeployer.Deploy(ctx, cluster, objects)
}

// waveCoordinator renders one ConfigMap per entry, named by the key, in the wave of
// the value.
func waveCoordinator(waves map[string]int) (*fakeCoordinator, []string) {
	files := map[string][]byte{}
	paths := make([]string, 0, len(waves))
	for name, wave := range waves {
		files[name+".yaml"] = fmt.Appendf(nil, "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: %s\n  annotations:\n    convoy.kumodo.io/sync-wave: \"%d\"\n", name, wave)
		paths = append(paths, name+".yaml")
	}
	return &fakeCoordinator{result: fetch.Result{Ready: true, Revision: waveRevision, Artifact: artifact.Artifact{Files: files}}}, paths
}

func waveOf(t *testing.T, rel *corev1alpha1.Release, number int64) corev1alpha1.ResourceWaveStatus {
	t.Helper()
	for _, w := range rel.Status.Waves {
		if w.Number == number {
			return w
		}
	}
	t.Fatalf("status.waves = %+v, want wave %d", rel.Status.Waves, number)
	return corev1alpha1.ResourceWaveStatus{}
}

func failedWave(t *testing.T, rel *corev1alpha1.Release) int64 {
	t.Helper()
	f := rel.Status.LastAttempted.Failure
	if f == nil || f.WaveNumber == nil {
		t.Fatalf("lastAttempted.failure = %+v, want a wave number", f)
	}
	return *f.WaveNumber
}

func TestWaveState_PendingWhileWaiting(t *testing.T) {
	c, client := newTestController(t, gatedRelease(), reachableCluster(),
		gatedCoordinator("    convoy.kumodo.io/sync-strategy: \"waitForHealthy\"\n"), &fakeDeployer{})

	if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
		t.Fatalf("syncHandler: %v", err)
	}
	got := statusUpdate(client.Actions())
	if w := waveOf(t, got, 0); w.State != corev1alpha1.ResourceWaveStateCompleted {
		t.Errorf("wave 0 state = %q, want Completed", w.State)
	}
	if w := waveOf(t, got, 1); w.State != corev1alpha1.ResourceWaveStatePending || w.Resources != 1 {
		t.Errorf("wave 1 = %+v, want Pending with 1 resource", w)
	}
	if len(got.Status.Waves) != 2 {
		t.Errorf("status.waves = %+v, want waves 0 and 1 only", got.Status.Waves)
	}
}

func TestWaveState_TimedOut(t *testing.T) {
	rel, coord := waveTimeoutRelease(t, corev1alpha1.RollbackPolicyNever)
	c, client := newTestController(t, rel, reachableCluster(), coord, &fakeDeployer{})

	if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
		t.Fatalf("syncHandler: %v", err)
	}
	got := statusUpdate(client.Actions())
	if n := failedWave(t, got); n != 1 {
		t.Errorf("failure.waveNumber = %d, want 1 (the wave whose wait timed out)", n)
	}
	if w := waveOf(t, got, 0); w.State != corev1alpha1.ResourceWaveStateCompleted {
		t.Errorf("wave 0 state = %q, want Completed", w.State)
	}
	now := c.now()
	w := waveOf(t, got, 1)
	if w.State != corev1alpha1.ResourceWaveStateTimedOut || w.FailedAt == nil || !w.FailedAt.Equal(&now) || !strings.Contains(w.Message, "preceding wave 0 not healthy") {
		t.Errorf("wave 1 = %+v, want TimedOut at %v with the reason", w, now)
	}
}

func TestWaveState_TimedOutAfterRollback(t *testing.T) {
	rel, coord := waveTimeoutRelease(t, corev1alpha1.RollbackPolicyOnWaveFailure)
	c, client := newTestController(t, rel, reachableCluster(), coord, &fakeDeployer{})
	seedLastHealthy(t, c, lhCMName)

	if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
		t.Fatalf("syncHandler: %v", err)
	}
	got := statusUpdate(client.Actions())
	if got.Status.LastAttempted.Failure != nil {
		t.Errorf("lastAttempted.failure = %+v, want none (the rollback applied)", got.Status.LastAttempted.Failure)
	}
	if w := waveOf(t, got, 1); w.State != corev1alpha1.ResourceWaveStateTimedOut {
		t.Errorf("wave 1 state = %q, want TimedOut", w.State)
	}
}

func TestWaveState_FailedApplyKeepsTheOtherWaves(t *testing.T) {
	coord, paths := waveCoordinator(map[string]int{"w0": 0, "w1": 1, "w2": 2})
	rel := manifestsRelease()
	rel.Spec.Content = manifestsContent(paths...)
	render := renderRefFor(t, rel, coord)
	rel.Status.Waves = []corev1alpha1.ResourceWaveStatus{
		{Number: 0, Applied: new(true), State: corev1alpha1.ResourceWaveStateCompleted, StartedAt: &pastStart, CompletedAt: &pastStart},
		{Number: 1, Applied: new(true), State: corev1alpha1.ResourceWaveStateCompleted, StartedAt: &pastStart, CompletedAt: &pastStart},
		{Number: 2, Applied: new(true), State: corev1alpha1.ResourceWaveStateCompleted, StartedAt: &pastStart, CompletedAt: &pastStart},
	}
	rel.Status.WavesRenderRef = render
	c, client := newTestController(t, rel, reachableCluster(), coord, rejectingDeployer{fakeDeployer: &fakeDeployer{}, reject: "w1"})

	_ = c.syncHandler(context.Background(), "ns/r1")
	got := statusUpdate(client.Actions())
	if n := failedWave(t, got); n != 1 {
		t.Errorf("failure.waveNumber = %d, want 1", n)
	}
	if w := waveOf(t, got, 0); w.State != corev1alpha1.ResourceWaveStateCompleted || !w.StartedAt.Equal(&pastStart) {
		t.Errorf("wave 0 = %+v, want Completed since %v", w, pastStart)
	}
	now := c.now()
	w1 := waveOf(t, got, 1)
	if w1.State != corev1alpha1.ResourceWaveStateFailed || w1.FailedAt == nil || !w1.FailedAt.Equal(&now) ||
		!strings.Contains(w1.Message, "admission webhook denied") || w1.StartedAt == nil || !w1.StartedAt.Equal(&pastStart) {
		t.Errorf("wave 1 = %+v, want Failed at %v with the apply error, started at %v", w1, now, pastStart)
	}
	if w := waveOf(t, got, 2); w.State != corev1alpha1.ResourceWaveStateCompleted || !w.StartedAt.Equal(&pastStart) {
		t.Errorf("wave 2 = %+v, want its record of this render kept", w)
	}
}

func TestWaveState_FailedWaveNumberIsNeverLost(t *testing.T) {
	for _, wave := range []int{0, -1} {
		t.Run(fmt.Sprintf("wave %d", wave), func(t *testing.T) {
			coord, paths := waveCoordinator(map[string]int{"cm": wave})
			rel := manifestsRelease()
			rel.Spec.Content = manifestsContent(paths...)
			c, client := newTestController(t, rel, reachableCluster(), coord, rejectingDeployer{fakeDeployer: &fakeDeployer{}, reject: "cm"})

			_ = c.syncHandler(context.Background(), "ns/r1")
			got := statusUpdate(client.Actions())
			if n := failedWave(t, got); n != int64(wave) {
				t.Errorf("failure.waveNumber = %d, want %d", n, wave)
			}
			if w := waveOf(t, got, int64(wave)); w.State != corev1alpha1.ResourceWaveStateFailed {
				t.Errorf("wave %d state = %q, want Failed", wave, w.State)
			}
		})
	}
}

// TestWaveState_KeptWavesGetCurrentHealth: a pass that stops at a wave keeps the
// records of the later waves of the render. Their healthy comes from the inventory,
// not from the last pass.
func TestWaveState_KeptWavesGetCurrentHealth(t *testing.T) {
	files := map[string][]byte{}
	paths := make([]string, 0, 4)
	for i := range 4 {
		ann := ""
		if i == 1 {
			ann = "    convoy.kumodo.io/sync-strategy: \"waitForHealthy\"\n"
		}
		name := fmt.Sprintf("w%d", i)
		files[name+".yaml"] = fmt.Appendf(nil, "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: %s\n  annotations:\n    convoy.kumodo.io/sync-wave: \"%d\"\n%s", name, i, ann)
		paths = append(paths, name+".yaml")
	}
	coord := &fakeCoordinator{result: fetch.Result{Ready: true, Revision: waveRevision, Artifact: artifact.Artifact{Files: files}}}
	rel := manifestsRelease()
	rel.Spec.Content = manifestsContent(paths...)
	rel.Spec.HealthAssessment = &corev1alpha1.ReleaseHealthAssessment{}
	render := renderRefFor(t, rel, coord)
	for i := range 4 {
		rel.Status.Waves = append(rel.Status.Waves, corev1alpha1.ResourceWaveStatus{
			Number: int64(i), Applied: new(true), Healthy: new(true), State: corev1alpha1.ResourceWaveStateCompleted,
			StartedAt: &pastStart, CompletedAt: &pastStart,
		})
	}
	rel.Status.WavesRenderRef = render
	rel.Status.LastAttempted = &corev1alpha1.ReleaseAttemptedRenderStatus{RenderRef: render}
	rel.Status.LastSuccessful = &corev1alpha1.ReleaseAttemptedRenderStatus{RenderRef: render}
	c, client := newTestController(t, rel, reachableCluster(), coord, &fakeDeployer{})
	refs := make([]inventory.Ref, 0, 4)
	for i, healthy := range []bool{false, true, false, false} {
		r := degradedAt(fmt.Sprintf("w%d", i), render)
		if healthy {
			r = healthyAt(fmt.Sprintf("w%d", i), render)
		}
		r.Wave, r.RenderRef = i, render
		refs = append(refs, r)
	}
	putInv(t, c, refs...)

	if err := c.syncHandler(context.Background(), "ns/r1"); err != nil {
		t.Fatalf("syncHandler: %v", err)
	}
	got := statusUpdate(client.Actions())
	for i, want := range []bool{false, true, false, false} {
		if w := waveOf(t, got, int64(i)); w.Healthy == nil || *w.Healthy != want {
			t.Errorf("wave %d healthy = %v, want %v (from the inventory)", i, w.Healthy, want)
		}
	}
}
