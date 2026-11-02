/*
Copyright 2020 Humio https://humio.com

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

package controller

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	"github.com/humio/humio-operator/internal/helpers"
	"github.com/humio/humio-operator/internal/kubernetes"
)

// The operator has a global --enable-finalizers switch. These tests tie the HumioNode lifecycle finalizer to it,
// in both directions and at both sites that can hold a pod: the branch that adds the finalizer and the branch that releases it.
//
// The tests check both directions. A test of "disabled means no finalizer" alone passes against a reconciler
// that never adds a finalizer, which would turn off the eviction strategies.

func humioNodeFinalizerScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	assert.NoError(t, humiov1alpha1.AddToScheme(scheme))
	assert.NoError(t, corev1.AddToScheme(scheme))
	return scheme
}

// newFinalizerTestHumioNode returns a HumioNode naming a pool that no cluster provides. That keeps
// the pod path a no-op — createOwnedPod returns (nil, nil) for an unmatched pool — so these tests
// exercise the finalizer branches without building a whole node pool.
func newFinalizerTestHumioNode(name string) *humiov1alpha1.HumioNode {
	return &humiov1alpha1.HumioNode{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testClusterNamespace},
		Spec: humiov1alpha1.HumioNodeSpec{
			ClusterName:  "humiocluster",
			NodePoolName: "no-such-pool",
		},
	}
}

// TestHumioNodeAddFinalizerHonoursEnableFinalizers covers the add branch in Reconcile. Without the global check,
// --enable-finalizers=false still adds the finalizer to every new CR, so no pod can be deleted.
func TestHumioNodeAddFinalizerHonoursEnableFinalizers(t *testing.T) {
	for _, tc := range []struct {
		name             string
		enableFinalizers bool
		wantFinalizer    bool
	}{
		{
			name:             "finalizers enabled: the lifecycle finalizer is added",
			enableFinalizers: true,
			wantFinalizer:    true,
		},
		{
			name:             "finalizers disabled: no finalizer is added",
			enableFinalizers: false,
			wantFinalizer:    false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := humioNodeFinalizerScheme(t)
			hn := newFinalizerTestHumioNode("humionode-add")
			hc := &humiov1alpha1.HumioCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "humiocluster", Namespace: testClusterNamespace},
			}
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(hn, hc).
				WithStatusSubresource(&humiov1alpha1.HumioNode{}).
				Build()

			reconciler := &HumioNodeReconciler{
				Client:       fakeClient,
				CommonConfig: CommonConfig{EnableFinalizers: helpers.BoolPtr(tc.enableFinalizers)},
				BaseLogger:   logr.Discard(),
				Log:          logr.Discard(),
			}

			key := types.NamespacedName{Namespace: hn.Namespace, Name: hn.Name}
			_, err := reconciler.Reconcile(context.Background(), reconcile.Request{NamespacedName: key})
			assert.NoError(t, err)

			var got humiov1alpha1.HumioNode
			assert.NoError(t, fakeClient.Get(context.Background(), key, &got))
			assert.Equal(t, tc.wantFinalizer,
				helpers.ContainsElement(got.GetFinalizers(), HumioNodeFinalizer),
				"finalizer presence must follow the global switch")
		})
	}
}

// TestHumioNodeReleaseFinalizerHonoursEnableFinalizers covers the release branch. It matters for CRs
// that got the finalizer before the flag was turned off. An operator that restarts with --enable-finalizers=false must free them.
//
// The strategy is DrainTimeout, the one that waits, and the CR has a live owned pod.
// With no pod the reconciler releases the finalizer at once, and the test passes with or without the global check.
func TestHumioNodeReleaseFinalizerHonoursEnableFinalizers(t *testing.T) {
	for _, tc := range []struct {
		name             string
		enableFinalizers bool
		wantFinalizer    bool
	}{
		{
			name:             "finalizers enabled: DrainTimeout holds the finalizer and waits",
			enableFinalizers: true,
			wantFinalizer:    true,
		},
		{
			name:             "finalizers disabled: the finalizer is released without waiting",
			enableFinalizers: false,
			wantFinalizer:    false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := humioNodeFinalizerScheme(t)

			now := metav1.Now()
			hn := newFinalizerTestHumioNode("humionode-release")
			hn.UID = "humionode-release-uid"
			hn.Spec.EvictionStrategy = humiov1alpha1.HumioNodeEvictionStrategyDrainTimeout
			hn.Spec.DrainTimeoutSeconds = 300
			hn.DeletionTimestamp = &now
			hn.Finalizers = []string{HumioNodeFinalizer}
			// The wait is anchored in status, so stamping it here puts the CR mid-wait rather than
			// at its start — the state an operator restart actually finds.
			hn.Status.Phase = humiov1alpha1.HumioNodePhaseRemoving
			hn.Status.DrainStartedAt = &now

			ownedPod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "humionode-release-pod",
					Namespace: testClusterNamespace,
					Labels:    map[string]string{kubernetes.HumioNodeLabelName: hn.Name},
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: humiov1alpha1.GroupVersion.String(),
						Kind:       "HumioNode",
						Name:       hn.Name,
						UID:        hn.UID,
					}},
				},
			}

			// A live cluster. A missing one counts as being deleted, and the wait would end at once.
			hc := &humiov1alpha1.HumioCluster{ObjectMeta: metav1.ObjectMeta{Name: hn.Spec.ClusterName, Namespace: testClusterNamespace}}
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(hn, ownedPod, hc).
				WithStatusSubresource(&humiov1alpha1.HumioNode{}).
				Build()

			reconciler := &HumioNodeReconciler{
				Client:       fakeClient,
				CommonConfig: CommonConfig{EnableFinalizers: helpers.BoolPtr(tc.enableFinalizers)},
				BaseLogger:   logr.Discard(),
				Log:          logr.Discard(),
			}

			var live humiov1alpha1.HumioNode
			key := types.NamespacedName{Namespace: hn.Namespace, Name: hn.Name}
			assert.NoError(t, fakeClient.Get(context.Background(), key, &live))

			_, err := reconciler.reconcileDeletion(context.Background(), &live)
			assert.NoError(t, err)

			// A released finalizer lets the fake client complete the deletion, so the object is
			// gone rather than present-and-finalizer-free. Treat NotFound as "released".
			var got humiov1alpha1.HumioNode
			getErr := fakeClient.Get(context.Background(), key, &got)
			held := getErr == nil && helpers.ContainsElement(got.GetFinalizers(), HumioNodeFinalizer)
			if getErr != nil {
				assert.True(t, client.IgnoreNotFound(getErr) == nil, "unexpected error: %v", getErr)
			}
			assert.Equal(t, tc.wantFinalizer, held,
				"finalizer release must follow the global switch")
		})
	}
}
