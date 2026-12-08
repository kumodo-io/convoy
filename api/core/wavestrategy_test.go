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

package core

import (
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

func errorOn(errs field.ErrorList, pathSuffix string, typ field.ErrorType) bool {
	for _, e := range errs {
		if strings.HasSuffix(e.Field, pathSuffix) && e.Type == typ {
			return true
		}
	}
	return false
}

func withSyncWave(rel *Release, ws ReleaseWaveStrategySpec) *Release {
	rel.Mutations = []ReleaseMutation{{
		Type:         MutationTypeSyncWave,
		Target:       ReleaseMutationTarget{Kind: deploymentKind},
		WaveStrategy: &ws,
	}}
	return rel
}

const notUsedWithApplied = "not used with strategy waitForApplied"

func duration(d time.Duration) *metav1.Duration { return &metav1.Duration{Duration: d} }

func TestValidateRelease_WaveTimeout(t *testing.T) {
	tests := []struct {
		name    string
		timeout *metav1.Duration
		errType field.ErrorType
	}{
		{name: "missing", errType: field.ErrorTypeRequired},
		{name: "zero", timeout: duration(0), errType: field.ErrorTypeInvalid},
		{name: "negative", timeout: duration(-time.Second), errType: field.ErrorTypeInvalid},
		{name: "positive", timeout: duration(time.Minute)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ws := ReleaseWaveStrategySpec{Strategy: ReleaseWaveStrategyWaitForHealthyWithTimeout, Timeout: tt.timeout}

			rel := validRelease()
			rel.Spec.SyncPolicy.WaveStrategy = ws
			assertWaveTimeout(t, ValidateRelease(rel), "spec.syncPolicy.waveStrategy.timeout", tt.errType)

			mutations := ValidateReleaseMutations(withSyncWave(validRelease(), ws))
			assertWaveTimeout(t, mutations, "mutations[0].waveStrategy.timeout", tt.errType)
		})
	}
}

func assertWaveTimeout(t *testing.T, errs field.ErrorList, path string, want field.ErrorType) {
	t.Helper()
	if want == "" {
		if len(errs) != 0 {
			t.Errorf("errors = %v, want none", errs)
		}
		return
	}
	if !errorOn(errs, path, want) {
		t.Errorf("errors = %v, want %s on %s", errs, want, path)
	}
}

func TestReleaseWarnings_UnusedWaveTimeout(t *testing.T) {
	tests := []struct {
		name     string
		strategy ReleaseWaveStrategy
		timeout  *metav1.Duration
		// want and wantMutation are the warnings for spec.syncPolicy.waveStrategy and
		// for a syncWave mutation.
		want, wantMutation string
	}{
		{
			name: "waitForHealthy", strategy: ReleaseWaveStrategyWaitForHealthy, timeout: duration(time.Minute),
			want: "not used with strategy waitForHealthy", wantMutation: "not used with strategy waitForHealthy",
		},
		{
			name: "waitForApplied", strategy: ReleaseWaveStrategyWaitForApplied, timeout: duration(time.Minute),
			want: notUsedWithApplied, wantMutation: notUsedWithApplied,
		},
		// A mutation without a strategy keeps the sync-strategy of the object, which
		// can use the timeout.
		{name: "no strategy", timeout: duration(time.Minute), want: notUsedWithApplied},
		{name: "waitForHealthyWithTimeout", strategy: ReleaseWaveStrategyWaitForHealthyWithTimeout, timeout: duration(time.Minute)},
		{name: "no timeout", strategy: ReleaseWaveStrategyWaitForHealthy},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ws := ReleaseWaveStrategySpec{Strategy: tt.strategy, Timeout: tt.timeout}

			rel := validRelease()
			rel.Spec.SyncPolicy.WaveStrategy = ws
			assertWarning(t, ReleaseWarnings(rel), "spec.syncPolicy.waveStrategy.timeout", tt.want)

			mutated := withSyncWave(validRelease(), ws)
			assertWarning(t, ReleaseWarnings(mutated), "mutations[0].waveStrategy.timeout", tt.wantMutation)
			assertWarning(t, ReleaseMutationWarnings(mutated), "mutations[0].waveStrategy.timeout", tt.wantMutation)
		})
	}
}

func TestReleaseMutationWarnings_IgnoresTheSpec(t *testing.T) {
	rel := validRelease()
	rel.Spec.SyncPolicy.WaveStrategy = ReleaseWaveStrategySpec{Strategy: ReleaseWaveStrategyWaitForHealthy, Timeout: duration(time.Minute)}
	if got := ReleaseMutationWarnings(rel); len(got) != 0 {
		t.Errorf("mutation warnings = %v, want none for the spec", got)
	}
}

func assertWarning(t *testing.T, got []string, path, want string) {
	t.Helper()
	if want == "" {
		if len(got) != 0 {
			t.Errorf("warnings = %v, want none", got)
		}
		return
	}
	if len(got) != 1 || !strings.HasPrefix(got[0], path+":") || !strings.Contains(got[0], want) {
		t.Errorf("warnings = %v, want one %q on %s", got, want, path)
	}
}
