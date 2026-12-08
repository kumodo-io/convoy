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

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/klog/v2"

	corev1alpha1 "github.com/kumodo-io/convoy/api/core/v1alpha1"
	corev1alpha1ac "github.com/kumodo-io/convoy/api/generated/applyconfiguration/core/v1alpha1"
	clientset "github.com/kumodo-io/convoy/api/generated/clientset/versioned"
	"github.com/kumodo-io/convoy/internal/inventory"
	"github.com/kumodo-io/convoy/internal/renderstore"
)

// Every write of the controller goes through the fenced types below. Each checks,
// right before the write, that this replica still owns the shard of the Release
// that the reconcile handles (KB-17). The controller fields have these types, so a
// dependency without the check does not compile in.
//
// Each fenced type holds its dependency in a field and implements every method of
// the interface itself. A new interface method therefore breaks the build here,
// until it is added as a read (no check) or as a write (ownerCheck first). A new
// dependency that writes needs its own fenced type and a scenario in
// TestFence_EveryWriteStopsAfterTheShardMoves.

// errNoOwnerCheck is a write outside a reconcile: its context has no owner check.
var errNoOwnerCheck = errors.New("release write without a shard owner check")

type ownerCheckKey struct{}

// withOwnerCheck returns ctx with check, which the fenced writers call before
// each write.
func withOwnerCheck(ctx context.Context, check func() error) context.Context {
	return context.WithValue(ctx, ownerCheckKey{}, check)
}

func ownerCheck(ctx context.Context) error {
	check, ok := ctx.Value(ownerCheckKey{}).(func() error)
	if !ok {
		return errNoOwnerCheck
	}
	return check()
}

// logWriteError logs an error that the controller does not return. A write that
// stopped because the shard moved is expected, so it is not an error.
func logWriteError(err error, msg string, keysAndValues ...any) {
	if errors.Is(err, errNotOwned) {
		klog.V(2).InfoS(msg, append(keysAndValues, "err", err.Error())...)
		return
	}
	klog.ErrorS(err, msg, keysAndValues...)
}

type fencedDeployer struct{ inner Deployer }

var _ Deployer = fencedDeployer{}

// Reads: no owner check.

func (d fencedDeployer) DryRun(ctx context.Context, cluster *corev1alpha1.Cluster, objects []*unstructured.Unstructured) error {
	return d.inner.DryRun(ctx, cluster, objects)
}

func (d fencedDeployer) Blockers(ctx context.Context, cluster *corev1alpha1.Cluster, target inventory.Ref, managed []inventory.Ref) ([]string, error) {
	return d.inner.Blockers(ctx, cluster, target, managed)
}

// Writes: owner check first.

func (d fencedDeployer) Deploy(ctx context.Context, cluster *corev1alpha1.Cluster, objects []*unstructured.Unstructured) ([]inventory.Ref, error) {
	if err := ownerCheck(ctx); err != nil {
		return nil, err
	}
	return d.inner.Deploy(ctx, cluster, objects)
}

func (d fencedDeployer) Prune(ctx context.Context, cluster *corev1alpha1.Cluster, refs []inventory.Ref) error {
	if err := ownerCheck(ctx); err != nil {
		return err
	}
	return d.inner.Prune(ctx, cluster, refs)
}

type fencedHooks struct{ inner HookRunner }

var _ HookRunner = fencedHooks{}

// Writes: owner check first. A HookRunner has no reads.

func (h fencedHooks) Create(ctx context.Context, cluster *corev1alpha1.Cluster, workload *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	if err := ownerCheck(ctx); err != nil {
		return nil, err
	}
	return h.inner.Create(ctx, cluster, workload)
}

func (h fencedHooks) Delete(ctx context.Context, cluster *corev1alpha1.Cluster, gvk schema.GroupVersionKind, namespace, name string) error {
	if err := ownerCheck(ctx); err != nil {
		return err
	}
	return h.inner.Delete(ctx, cluster, gvk, namespace, name)
}

func (h fencedHooks) DeleteMatching(ctx context.Context, cluster *corev1alpha1.Cluster, gvk schema.GroupVersionKind, namespace, labelSelector string) error {
	if err := ownerCheck(ctx); err != nil {
		return err
	}
	return h.inner.DeleteMatching(ctx, cluster, gvk, namespace, labelSelector)
}

type fencedInventory struct{ inner inventory.Store }

var _ inventory.Store = fencedInventory{}

// Reads: no owner check.

func (s fencedInventory) Get(ctx context.Context, namespace, name string) ([]inventory.Ref, bool, error) {
	return s.inner.Get(ctx, namespace, name)
}

func (s fencedInventory) GetHooks(ctx context.Context, namespace, name string) ([]corev1alpha1.ReleaseLifecycleHookItem, error) {
	return s.inner.GetHooks(ctx, namespace, name)
}

// Writes: owner check first.

func (s fencedInventory) Put(ctx context.Context, namespace, name string, refs []inventory.Ref) error {
	if err := ownerCheck(ctx); err != nil {
		return err
	}
	return s.inner.Put(ctx, namespace, name, refs)
}

func (s fencedInventory) PutHooks(ctx context.Context, namespace, name string, hooks []inventory.HookRef) error {
	if err := ownerCheck(ctx); err != nil {
		return err
	}
	return s.inner.PutHooks(ctx, namespace, name, hooks)
}

func (s fencedInventory) Delete(ctx context.Context, namespace, name string) error {
	if err := ownerCheck(ctx); err != nil {
		return err
	}
	return s.inner.Delete(ctx, namespace, name)
}

type fencedRenders struct{ inner renderStorage }

var _ renderStorage = fencedRenders{}

// Reads: no owner check.

func (r fencedRenders) GetRender(ctx context.Context, namespace, name, renderRef string) ([]byte, error) {
	return r.inner.GetRender(ctx, namespace, name, renderRef)
}

func (r fencedRenders) HistoryCount(ctx context.Context, namespace, name string) (int, error) {
	return r.inner.HistoryCount(ctx, namespace, name)
}

func (r fencedRenders) HasHistoryRef(ctx context.Context, namespace, name, renderRef string) (bool, error) {
	return r.inner.HasHistoryRef(ctx, namespace, name, renderRef)
}

// Writes: owner check first.

func (r fencedRenders) PutRender(ctx context.Context, namespace, name, renderRef string, content []byte) error {
	if err := ownerCheck(ctx); err != nil {
		return err
	}
	return r.inner.PutRender(ctx, namespace, name, renderRef, content)
}

func (r fencedRenders) AppendHistory(ctx context.Context, namespace, name string, entry renderstore.HistoryEntry) error {
	if err := ownerCheck(ctx); err != nil {
		return err
	}
	return r.inner.AppendHistory(ctx, namespace, name, entry)
}

func (r fencedRenders) GC(ctx context.Context, namespace, name string, keepHistory int, protectedRefs ...string) error {
	if err := ownerCheck(ctx); err != nil {
		return err
	}
	return r.inner.GC(ctx, namespace, name, keepHistory, protectedRefs...)
}

func (r fencedRenders) DeleteRelease(ctx context.Context, namespace, name string) error {
	if err := ownerCheck(ctx); err != nil {
		return err
	}
	return r.inner.DeleteRelease(ctx, namespace, name)
}

// releaseWriter makes the writes of the controller to Releases. The controller has
// no other access to the API client.
type releaseWriter struct{ client clientset.Interface }

func (w releaseWriter) applyStatus(ctx context.Context, namespace string, ac *corev1alpha1ac.ReleaseApplyConfiguration) (*corev1alpha1.Release, error) {
	if err := ownerCheck(ctx); err != nil {
		return nil, err
	}
	return w.client.CoreV1alpha1().Releases(namespace).ApplyStatus(ctx, ac, metav1.ApplyOptions{FieldManager: statusFieldManager, Force: true})
}

func (w releaseWriter) update(ctx context.Context, rel *corev1alpha1.Release) (*corev1alpha1.Release, error) {
	if err := ownerCheck(ctx); err != nil {
		return nil, err
	}
	return w.client.CoreV1alpha1().Releases(rel.Namespace).Update(ctx, rel, metav1.UpdateOptions{})
}
