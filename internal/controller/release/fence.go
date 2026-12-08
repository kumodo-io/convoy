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

// fencedDeployer checks the owner before Deploy and Prune. DryRun and Blockers
// change nothing.
type fencedDeployer struct{ Deployer }

func (d fencedDeployer) Deploy(ctx context.Context, cluster *corev1alpha1.Cluster, objects []*unstructured.Unstructured) ([]inventory.Ref, error) {
	if err := ownerCheck(ctx); err != nil {
		return nil, err
	}
	return d.Deployer.Deploy(ctx, cluster, objects)
}

func (d fencedDeployer) Prune(ctx context.Context, cluster *corev1alpha1.Cluster, refs []inventory.Ref) error {
	if err := ownerCheck(ctx); err != nil {
		return err
	}
	return d.Deployer.Prune(ctx, cluster, refs)
}

type fencedHooks struct{ HookRunner }

func (h fencedHooks) Create(ctx context.Context, cluster *corev1alpha1.Cluster, workload *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	if err := ownerCheck(ctx); err != nil {
		return nil, err
	}
	return h.HookRunner.Create(ctx, cluster, workload)
}

func (h fencedHooks) Delete(ctx context.Context, cluster *corev1alpha1.Cluster, gvk schema.GroupVersionKind, namespace, name string) error {
	if err := ownerCheck(ctx); err != nil {
		return err
	}
	return h.HookRunner.Delete(ctx, cluster, gvk, namespace, name)
}

func (h fencedHooks) DeleteMatching(ctx context.Context, cluster *corev1alpha1.Cluster, gvk schema.GroupVersionKind, namespace, labelSelector string) error {
	if err := ownerCheck(ctx); err != nil {
		return err
	}
	return h.HookRunner.DeleteMatching(ctx, cluster, gvk, namespace, labelSelector)
}

type fencedInventory struct{ inventory.Store }

func (s fencedInventory) Put(ctx context.Context, namespace, name string, refs []inventory.Ref) error {
	if err := ownerCheck(ctx); err != nil {
		return err
	}
	return s.Store.Put(ctx, namespace, name, refs)
}

func (s fencedInventory) PutHooks(ctx context.Context, namespace, name string, hooks []inventory.HookRef) error {
	if err := ownerCheck(ctx); err != nil {
		return err
	}
	return s.Store.PutHooks(ctx, namespace, name, hooks)
}

func (s fencedInventory) Delete(ctx context.Context, namespace, name string) error {
	if err := ownerCheck(ctx); err != nil {
		return err
	}
	return s.Store.Delete(ctx, namespace, name)
}

type fencedRenders struct{ renderStorage }

func (r fencedRenders) PutRender(ctx context.Context, namespace, name, renderRef string, content []byte) error {
	if err := ownerCheck(ctx); err != nil {
		return err
	}
	return r.renderStorage.PutRender(ctx, namespace, name, renderRef, content)
}

func (r fencedRenders) AppendHistory(ctx context.Context, namespace, name string, entry renderstore.HistoryEntry) error {
	if err := ownerCheck(ctx); err != nil {
		return err
	}
	return r.renderStorage.AppendHistory(ctx, namespace, name, entry)
}

func (r fencedRenders) GC(ctx context.Context, namespace, name string, keepHistory int, protectedRefs ...string) error {
	if err := ownerCheck(ctx); err != nil {
		return err
	}
	return r.renderStorage.GC(ctx, namespace, name, keepHistory, protectedRefs...)
}

func (r fencedRenders) DeleteRelease(ctx context.Context, namespace, name string) error {
	if err := ownerCheck(ctx); err != nil {
		return err
	}
	return r.renderStorage.DeleteRelease(ctx, namespace, name)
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
