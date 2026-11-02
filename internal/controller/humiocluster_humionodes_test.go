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
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	"github.com/humio/humio-operator/internal/api/humiographql"
	"github.com/humio/humio-operator/internal/humio"
	"github.com/humio/humio-operator/internal/kubernetes"
)

// These tests cover the node counting of ensureHumioNodesExist. It counts legacy pods (pods
// without HumioNodeLabelName) plus HumioNode CRs against the pool's node count.
// Counting CRs alone doubles a live pool when the flag is enabled.
// Counting every pod plus every CR counts each migrated node twice.
// A fake client can express "3 legacy pods, 0 CRs" directly, so these are unit tests.

const testClusterNamespace = "default"

const testClusterName = "humiocluster"

// newCountingTestCluster returns a HumioCluster with HumioNode CRs enabled and one default
// node pool of the given size.
func newCountingTestCluster(name string, nodeCount int32) *humiov1alpha1.HumioCluster {
	return &humiov1alpha1.HumioCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: testClusterNamespace,
			UID:       types.UID(name + "-uid"),
		},
		Spec: humiov1alpha1.HumioClusterSpec{
			HumioNodeConfig: humiov1alpha1.HumioNodeConfig{
				NodeCount: ptr.To(nodeCount),
				Image:     "humio/humio-core:1.238.0",
			},
			OperatorFeatureFlags: humiov1alpha1.HumioOperatorFeatureFlags{
				EnableHumioNodeCRs: true,
			},
		},
	}
}

// legacyPod returns a pod as HumioCluster creates it: pool labels and no HumioNodeLabelName.
func legacyPod(name, clusterName, poolName string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: testClusterNamespace,
			Labels:    kubernetes.MatchingLabelsForHumioNodePool(clusterName, poolName),
		},
	}
}

// humioNodeOwnedPod returns a pod as a HumioNode creates it: the pool labels plus
// HumioNodeLabelName. The count must skip it, because its CR is already counted.
//
//nolint:unparam // every caller in this package uses one cluster today
func humioNodeOwnedPod(name, clusterName, poolName, humioNodeName string) *corev1.Pod {
	pod := legacyPod(name, clusterName, poolName)
	pod.Labels[kubernetes.HumioNodeLabelName] = humioNodeName
	return pod
}

func existingHumioNode(name, clusterName, poolName string) *humiov1alpha1.HumioNode {
	return &humiov1alpha1.HumioNode{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: testClusterNamespace,
			Labels:    kubernetes.LabelsForHumioNode(clusterName, poolName),
		},
		Spec: humiov1alpha1.HumioNodeSpec{
			ClusterName:  clusterName,
			NodePoolName: poolName,
		},
	}
}

// humioNodeAged returns a CR with a creation timestamp. The fake client sets none, and the
// newest-first sort needs one.
func humioNodeAged(name, poolName string, ageMinutes int) *humiov1alpha1.HumioNode {
	hn := existingHumioNode(name, testClusterName, poolName)
	hn.CreationTimestamp = metav1.NewTime(time.Unix(int64(1_700_000_000-ageMinutes*60), 0))
	return hn
}

func TestEnsureHumioNodesExistCounting(t *testing.T) {
	const clusterName = "humiocluster"
	// For the default (cluster-level) pool, GetNodePoolName() is the cluster name itself.
	const poolName = clusterName

	tests := []struct {
		name         string
		nodeCount    int32
		legacyPods   int
		adoptedPods  int
		existingCRs  int
		wantCRsAfter int
	}{
		{
			// The batch of 2 limits the first pass. TestBatchGate covers the batches.
			name:         "empty pool creates the first batch",
			nodeCount:    3,
			wantCRsAfter: 2,
		},
		{
			name:         "a full complement of CRs is left alone",
			nodeCount:    3,
			existingCRs:  3,
			wantCRsAfter: 3,
		},
		{
			name:         "migration: legacy pods satisfy nodeCount, so no CR is created",
			nodeCount:    3,
			legacyPods:   3,
			wantCRsAfter: 0,
		},
		{
			name:         "a mixed pool at full count is left alone",
			nodeCount:    3,
			legacyPods:   2,
			existingCRs:  1,
			wantCRsAfter: 1,
		},
		{
			name:         "only the shortfall is created",
			nodeCount:    4,
			legacyPods:   3,
			wantCRsAfter: 1,
		},
		{
			name:         "migration complete: an adopted pod is not counted beside its CR",
			nodeCount:    3,
			adoptedPods:  3,
			existingCRs:  3,
			wantCRsAfter: 3,
		},
		{
			// Double counting shows only when a CR is owed. Here the correct count is 3 and
			// one CR is owed, but double counting sees 6 and creates nothing.
			name:         "post-migration scale-up still sees the shortfall",
			nodeCount:    4,
			adoptedPods:  3,
			existingCRs:  3,
			wantCRsAfter: 4,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			assert.NoError(t, humiov1alpha1.AddToScheme(scheme))
			assert.NoError(t, corev1.AddToScheme(scheme))

			hc := newCountingTestCluster(clusterName, tt.nodeCount)

			builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hc)
			for i := 0; i < tt.legacyPods; i++ {
				builder = builder.WithObjects(legacyPod(fmt.Sprintf("legacy-%d", i), clusterName, poolName))
			}
			for i := 0; i < tt.adoptedPods; i++ {
				builder = builder.WithObjects(humioNodeOwnedPod(
					fmt.Sprintf("adopted-%d", i), clusterName, poolName, fmt.Sprintf("cr-%d", i)))
			}
			for i := 0; i < tt.existingCRs; i++ {
				// Active, so that the batch gate does not read the record as still joining.
				hn := existingHumioNode(fmt.Sprintf("cr-%d", i), clusterName, poolName)
				hn.Status.Phase = humiov1alpha1.HumioNodePhaseActive
				builder = builder.WithObjects(hn)
			}
			fakeClient := builder.Build()

			reconciler := &HumioClusterReconciler{
				Client: fakeClient,
				Log:    logr.Discard(),
			}
			hnp := NewHumioNodeManagerFromHumioCluster(hc)

			_, err := reconciler.ensureHumioNodesExist(context.Background(), hc, hnp)
			assert.NoError(t, err)

			found, err := kubernetes.ListHumioNodes(context.Background(), fakeClient, testClusterNamespace,
				kubernetes.LabelsForHumioNode(clusterName, poolName))
			assert.NoError(t, err)
			assert.Len(t, found, tt.wantCRsAfter,
				"expected %d HumioNode CRs, got %d", tt.wantCRsAfter, len(found))
		})
	}
}

// TestEnsureHumioNodesExistStampsContract checks the fields of a created CR.
// NodePoolName must be the full cluster-prefixed pool name. The HumioNode reconciler matches it
// against GetNodePoolName(). Any other value leaves the node in Provisioning.
func TestEnsureHumioNodesExistStampsContract(t *testing.T) {
	const clusterName = "humiocluster"

	scheme := runtime.NewScheme()
	assert.NoError(t, humiov1alpha1.AddToScheme(scheme))
	assert.NoError(t, corev1.AddToScheme(scheme))

	hc := newCountingTestCluster(clusterName, 1)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hc).Build()

	reconciler := &HumioClusterReconciler{Client: fakeClient, Log: logr.Discard()}
	hnp := NewHumioNodeManagerFromHumioCluster(hc)

	_, err := reconciler.ensureHumioNodesExist(context.Background(), hc, hnp)
	assert.NoError(t, err)

	found, err := kubernetes.ListHumioNodes(context.Background(), fakeClient, testClusterNamespace,
		kubernetes.LabelsForHumioNode(clusterName, hnp.GetNodePoolName()))
	assert.NoError(t, err)
	assert.Len(t, found, 1)

	hn := found[0]
	assert.Equal(t, clusterName, hn.Spec.ClusterName)
	assert.Equal(t, hnp.GetNodePoolName(), hn.Spec.NodePoolName,
		"NodePoolName must be the full cluster-prefixed pool name")

	assert.LessOrEqual(t, len(hn.Name), kubernetes.MaxHumioNodeNameLength,
		"the CR name becomes a pod label value, so it must fit the label-value limit")
	assert.True(t, len(hn.Name) > len(hnp.GetNodePoolName()),
		"the CR name should carry a suffix so siblings do not collide")

	assert.Equal(t, kubernetes.LabelsForHumioNode(clusterName, hnp.GetNodePoolName()), hn.Labels,
		"CR labels must match the pool labels a pod carries, or the count splits")

	if assert.Len(t, hn.OwnerReferences, 1) {
		assert.Equal(t, hc.UID, hn.OwnerReferences[0].UID)
		assert.Equal(t, "HumioCluster", hn.OwnerReferences[0].Kind)
		assert.NotNil(t, hn.OwnerReferences[0].Controller)
	}
}

// TestEnsureHumioNodesExistRejectsOverBudgetName covers the 63-character label-value guard.
// The API accepts a longer CR name, but the pod that carries it as a label fails later.
// Failing at creation reports the real cause.
func TestEnsureHumioNodesExistRejectsOverBudgetName(t *testing.T) {
	scheme := runtime.NewScheme()
	assert.NoError(t, humiov1alpha1.AddToScheme(scheme))
	assert.NoError(t, corev1.AddToScheme(scheme))

	// This pool name leaves fewer characters than the random suffix needs.
	longClusterName := "humiocluster-with-a-deliberately-overlong-name-for-the-budget"
	assert.Greater(t, len(longClusterName)+7, kubernetes.MaxHumioNodeNameLength,
		"fixture must actually exceed the budget or the test proves nothing")

	hc := newCountingTestCluster(longClusterName, 1)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hc).Build()

	reconciler := &HumioClusterReconciler{Client: fakeClient, Log: logr.Discard()}
	hnp := NewHumioNodeManagerFromHumioCluster(hc)

	_, err := reconciler.ensureHumioNodesExist(context.Background(), hc, hnp)
	assert.Error(t, err, "an over-budget CR name must be rejected at creation")

	found, err := kubernetes.ListHumioNodes(context.Background(), fakeClient, testClusterNamespace,
		kubernetes.LabelsForHumioNode(longClusterName, hnp.GetNodePoolName()))
	assert.NoError(t, err)
	assert.Empty(t, found, "no CR should be created when the name cannot fit")
}

// reconcileSurplusToStable calls ensureSurplusHumioNodesDeleted until it stops asking to requeue and no
// pod is left to collect. The function deletes one CR per call. The bound makes the test fail if the
// loop never ends.
func reconcileSurplusToStable(t *testing.T, r *HumioClusterReconciler, hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool) int {
	t.Helper()
	var calls int
	for calls = 0; calls < 20; calls++ {
		result, err := r.ensureSurplusHumioNodesDeleted(context.Background(), hc, hnp)
		assert.NoError(t, err)
		if collectPodsOfGoneHumioNodes(t, r.Client) == 0 && result.IsZero() {
			return calls
		}
	}
	t.Fatalf("ensureSurplusHumioNodesDeleted did not reach a stable state in %d calls", calls)
	return calls
}

// collectPodsOfGoneHumioNodes does the work of the garbage collector, which the fake client does not
// run: it deletes each pod whose HumioNode no longer exists. It returns how many it deleted.
func collectPodsOfGoneHumioNodes(t *testing.T, c client.Client) int {
	t.Helper()
	var pods corev1.PodList
	assert.NoError(t, c.List(context.Background(), &pods))
	deleted := 0
	for idx := range pods.Items {
		owner := pods.Items[idx].Labels[kubernetes.HumioNodeLabelName]
		if owner == "" {
			continue
		}
		err := c.Get(context.Background(), client.ObjectKey{Namespace: pods.Items[idx].Namespace, Name: owner}, &humiov1alpha1.HumioNode{})
		if k8serrors.IsNotFound(err) {
			assert.NoError(t, c.Delete(context.Background(), &pods.Items[idx]))
			deleted++
		}
	}
	return deleted
}

func TestEnsureSurplusHumioNodesDeleted(t *testing.T) {
	const clusterName = "humiocluster"
	const poolName = clusterName

	tests := []struct {
		name         string
		nodeCount    int32
		legacyPods   int
		adoptedPods  int
		existingCRs  int
		wantCRsAfter int
	}{
		{
			name:         "one CR deleted when the pool shrinks by one",
			nodeCount:    2,
			existingCRs:  3,
			wantCRsAfter: 2,
		},
		{
			name:         "a pool at zero with nothing in it is left alone",
			nodeCount:    0,
			wantCRsAfter: 0,
		},
		{
			name: "scale to zero deletes every CR",
			// Assert on the CRs, not the pods. The pods of an empty pool also disappear through
			// ensureEmptyNodePoolHasNoPods.
			nodeCount:    0,
			adoptedPods:  3,
			existingCRs:  3,
			wantCRsAfter: 0,
		},
		{
			name: "a mixed pool counts legacy pods toward the surplus",
			// 1 legacy pod plus 2 CRs is 3 nodes where 2 are wanted, so one CR must go.
			// Comparing only the CRs against nodeCount would remove none.
			nodeCount:    2,
			legacyPods:   1,
			existingCRs:  2,
			wantCRsAfter: 1,
		},
		{
			name: "a surplus of legacy pods deletes no CRs",
			// 3 legacy pods at nodeCount 0 is a surplus of 3 with 0 CRs. This function must not
			// delete a pod that HumioCluster created. ensureEmptyNodePoolHasNoPods does that.
			nodeCount:    0,
			legacyPods:   3,
			wantCRsAfter: 0,
		},
		{
			name:         "a pool at its target is left alone",
			nodeCount:    3,
			existingCRs:  3,
			wantCRsAfter: 3,
		},
		{
			name: "a fully migrated pool at target is left alone",
			// Counting adopted pods and their CRs gives 6 against a nodeCount of 3. That is a
			// false surplus of 3.
			nodeCount:    3,
			adoptedPods:  3,
			existingCRs:  3,
			wantCRsAfter: 3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			assert.NoError(t, humiov1alpha1.AddToScheme(scheme))
			assert.NoError(t, corev1.AddToScheme(scheme))

			hc := newCountingTestCluster(clusterName, tt.nodeCount)

			builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hc)
			for i := 0; i < tt.legacyPods; i++ {
				builder = builder.WithObjects(legacyPod(fmt.Sprintf("legacy-%d", i), clusterName, poolName))
			}
			for i := 0; i < tt.adoptedPods; i++ {
				builder = builder.WithObjects(humioNodeOwnedPod(
					fmt.Sprintf("adopted-%d", i), clusterName, poolName, fmt.Sprintf("cr-%d", i)))
			}
			for i := 0; i < tt.existingCRs; i++ {
				builder = builder.WithObjects(existingHumioNode(fmt.Sprintf("cr-%d", i), clusterName, poolName))
			}
			fakeClient := builder.Build()

			reconciler := &HumioClusterReconciler{Client: fakeClient, Log: logr.Discard()}
			hnp := NewHumioNodeManagerFromHumioCluster(hc)

			reconcileSurplusToStable(t, reconciler, hc, hnp)

			found, err := kubernetes.ListHumioNodes(context.Background(), fakeClient, testClusterNamespace,
				kubernetes.LabelsForHumioNode(clusterName, poolName))
			assert.NoError(t, err)
			assert.Len(t, found, tt.wantCRsAfter,
				"expected %d HumioNode CRs to remain, got %d", tt.wantCRsAfter, len(found))
		})
	}
}

// TestEnsureSurplusHumioNodesDeletedOneAtATime checks that one reconcile deletes one CR.
// Each deletion drains a LogScale node, so the surplus must not go all at once.
func TestEnsureSurplusHumioNodesDeletedOneAtATime(t *testing.T) {
	const clusterName = "humiocluster"

	scheme := runtime.NewScheme()
	assert.NoError(t, humiov1alpha1.AddToScheme(scheme))
	assert.NoError(t, corev1.AddToScheme(scheme))

	hc := newCountingTestCluster(clusterName, 0)
	builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hc)
	for i := 0; i < 3; i++ {
		builder = builder.WithObjects(existingHumioNode(fmt.Sprintf("cr-%d", i), clusterName, clusterName))
	}
	fakeClient := builder.Build()

	reconciler := &HumioClusterReconciler{Client: fakeClient, Log: logr.Discard()}
	hnp := NewHumioNodeManagerFromHumioCluster(hc)

	result, err := reconciler.ensureSurplusHumioNodesDeleted(context.Background(), hc, hnp)
	assert.NoError(t, err)
	assert.False(t, result.IsZero(), "a remaining surplus must ask to be requeued")

	found, err := kubernetes.ListHumioNodes(context.Background(), fakeClient, testClusterNamespace,
		kubernetes.LabelsForHumioNode(clusterName, clusterName))
	assert.NoError(t, err)
	assert.Len(t, found, 2, "exactly one CR should go per reconcile, not the whole surplus")
}

// TestEnsureSurplusHumioNodesDeletedNewestFirst checks the choice of victim. The newest node
// has had the least time to receive data, so it is the cheapest to give up.
func TestEnsureSurplusHumioNodesDeletedNewestFirst(t *testing.T) {
	const clusterName = "humiocluster"

	scheme := runtime.NewScheme()
	assert.NoError(t, humiov1alpha1.AddToScheme(scheme))
	assert.NoError(t, corev1.AddToScheme(scheme))

	hc := newCountingTestCluster(clusterName, 2)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		hc,
		humioNodeAged("cr-oldest", clusterName, 300),
		humioNodeAged("cr-middle", clusterName, 200),
		humioNodeAged("cr-newest", clusterName, 5),
	).Build()

	reconciler := &HumioClusterReconciler{Client: fakeClient, Log: logr.Discard()}
	hnp := NewHumioNodeManagerFromHumioCluster(hc)

	_, err := reconciler.ensureSurplusHumioNodesDeleted(context.Background(), hc, hnp)
	assert.NoError(t, err)

	found, err := kubernetes.ListHumioNodes(context.Background(), fakeClient, testClusterNamespace,
		kubernetes.LabelsForHumioNode(clusterName, clusterName))
	assert.NoError(t, err)

	remaining := make([]string, 0, len(found))
	for _, hn := range found {
		remaining = append(remaining, hn.Name)
	}
	assert.ElementsMatch(t, []string{"cr-oldest", "cr-middle"}, remaining,
		"the newest CR should be the one deleted")
}

// TestEnsureSurplusHumioNodesDeletedIgnoresTerminating checks that a terminating CR is not
// counted as a live node. A foreground cascade leaves the CR listable until its pod is gone.
// If the count includes it, each reconcile deletes the next CR and the pool empties.
func TestEnsureSurplusHumioNodesDeletedIgnoresTerminating(t *testing.T) {
	const clusterName = "humiocluster"

	scheme := runtime.NewScheme()
	assert.NoError(t, humiov1alpha1.AddToScheme(scheme))
	assert.NoError(t, corev1.AddToScheme(scheme))

	// nodeCount 1 with two CRs, one already terminating: the surplus is already being removed.
	hc := newCountingTestCluster(clusterName, 1)
	terminating := existingHumioNode("cr-terminating", clusterName, clusterName)
	now := metav1.NewTime(time.Unix(1_700_000_000, 0))
	terminating.DeletionTimestamp = &now
	// The fake client rejects a deletionTimestamp without a finalizer. A real foreground cascade
	// sets this finalizer.
	terminating.Finalizers = []string{metav1.FinalizerDeleteDependents}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		hc,
		existingHumioNode("cr-survivor", clusterName, clusterName),
		terminating,
	).Build()

	reconciler := &HumioClusterReconciler{Client: fakeClient, Log: logr.Discard()}
	hnp := NewHumioNodeManagerFromHumioCluster(hc)

	result, err := reconciler.ensureSurplusHumioNodesDeleted(context.Background(), hc, hnp)
	assert.NoError(t, err)
	assert.True(t, result.IsZero(), "no work is owed when the surplus is already terminating")

	var survivor humiov1alpha1.HumioNode
	err = fakeClient.Get(context.Background(),
		client.ObjectKey{Namespace: testClusterNamespace, Name: "cr-survivor"}, &survivor)
	assert.NoError(t, err, "the surviving CR must not be deleted")
	assert.Nil(t, survivor.DeletionTimestamp,
		"a terminating CR counted as live cascades into deleting the rest of the pool")
}

// TestEnsureSurplusHumioNodesDeletedThrottlesPerPool checks that only one removal runs in a pool.
//
// The surplus must be 3, not 1. With a surplus of 1 the test passes without a guard,
// because the terminating CR already covers the surplus. Only a larger surplus separates
// "nothing is owed" from "work is owed but must wait".
//
// countPoolNodes stops counting a CR when it terminates. Without the guard, each reconcile sees a new surplus
// and starts another removal, so all the removals end together. Scale-downs in a pool are sequential.
// Removals in different pools are not limited.
func TestEnsureSurplusHumioNodesDeletedThrottlesPerPool(t *testing.T) {
	const clusterName = "humiocluster"

	scheme := runtime.NewScheme()
	assert.NoError(t, humiov1alpha1.AddToScheme(scheme))
	assert.NoError(t, corev1.AddToScheme(scheme))

	// nodeCount 1, four CRs, one already terminating. The live count is 3, so the surplus is 2.
	// Work is owed, but no second removal may start while one is in flight.
	hc := newCountingTestCluster(clusterName, 1)
	terminating := existingHumioNode("cr-terminating", clusterName, clusterName)
	now := metav1.NewTime(time.Unix(1_700_000_000, 0))
	terminating.DeletionTimestamp = &now
	// The fake client rejects a deletionTimestamp with no finalizer. This finalizer holds a CR open during an eviction wait.
	terminating.Finalizers = []string{HumioNodeFinalizer}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		hc,
		existingHumioNode("cr-a", clusterName, clusterName),
		existingHumioNode("cr-b", clusterName, clusterName),
		existingHumioNode("cr-c", clusterName, clusterName),
		terminating,
	).Build()

	reconciler := &HumioClusterReconciler{Client: fakeClient, Log: logr.Discard()}
	hnp := NewHumioNodeManagerFromHumioCluster(hc)

	result, err := reconciler.ensureSurplusHumioNodesDeleted(context.Background(), hc, hnp)
	assert.NoError(t, err)
	// The wait must not return Requeue. The caller returns any non-empty result from Reconcile, so a
	// Requeue here stops every later step for every pool until the removal ends. The removal itself
	// wakes HumioCluster: it watches its HumioNodes, and the terminating one going away is an event.
	assert.True(t, result.IsZero(),
		"a pool that waits for its removal must not stop the rest of the cluster's reconcile")

	// None of the three may go. A guard that only reduced the batch size would still allow two waits.
	//
	// A CR that is absent counts as deleted: the fake client removes an object that holds no finalizer.
	var stillLive int
	for _, name := range []string{"cr-a", "cr-b", "cr-c"} {
		var hn humiov1alpha1.HumioNode
		err := fakeClient.Get(context.Background(),
			client.ObjectKey{Namespace: testClusterNamespace, Name: name}, &hn)
		if err == nil && hn.DeletionTimestamp == nil {
			stillLive++
		}
	}
	assert.Equal(t, 3, stillLive,
		"a second removal started while one was already in flight: %d of 3 CRs were deleted", 3-stillLive)
}

// TestEnsureHumioNodesExistIgnoresTerminating is the creation-side counterpart: a CR on its way out
// must not hold the pool below its node count. Otherwise a scale-up during a deletion does nothing.
//
// The test uses two terminating CRs. With a shortfall of one, the assertion passes without any filter.
func TestEnsureHumioNodesExistIgnoresTerminating(t *testing.T) {
	const clusterName = "humiocluster"

	scheme := runtime.NewScheme()
	assert.NoError(t, humiov1alpha1.AddToScheme(scheme))
	assert.NoError(t, corev1.AddToScheme(scheme))

	hc := newCountingTestCluster(clusterName, 3)
	now := metav1.NewTime(time.Unix(1_700_000_000, 0))

	live := existingHumioNode("cr-live", clusterName, clusterName)
	live.Status.Phase = humiov1alpha1.HumioNodePhaseActive
	terminatingA := existingHumioNode("cr-terminating-a", clusterName, clusterName)
	terminatingA.DeletionTimestamp = &now
	terminatingA.Finalizers = []string{metav1.FinalizerDeleteDependents}
	terminatingB := existingHumioNode("cr-terminating-b", clusterName, clusterName)
	terminatingB.DeletionTimestamp = &now
	terminatingB.Finalizers = []string{metav1.FinalizerDeleteDependents}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(hc, live, terminatingA, terminatingB).Build()

	reconciler := &HumioClusterReconciler{Client: fakeClient, Log: logr.Discard()}
	hnp := NewHumioNodeManagerFromHumioCluster(hc)

	_, err := reconciler.ensureHumioNodesExist(context.Background(), hc, hnp)
	assert.NoError(t, err)

	found, err := kubernetes.ListHumioNodes(context.Background(), fakeClient, testClusterNamespace,
		kubernetes.LabelsForHumioNode(clusterName, clusterName))
	assert.NoError(t, err)
	assert.Len(t, liveHumioNodes(found), 3,
		"the pool should be brought up to nodeCount by counting only live CRs")
	assert.Len(t, found, 5,
		"the two terminating CRs should still be present, and two replacements created")
}

// TestLiveHumioNodes covers liveHumioNodes, the filter that every node count in this package
// shares. Call sites that filter differently can create a second replacement.
func TestLiveHumioNodes(t *testing.T) {
	const clusterName = "humiocluster"
	now := metav1.NewTime(time.Unix(1_700_000_000, 0))

	terminating := func(name string) humiov1alpha1.HumioNode {
		hn := existingHumioNode(name, clusterName, clusterName)
		hn.DeletionTimestamp = &now
		return *hn
	}
	alive := func(name string) humiov1alpha1.HumioNode {
		return *existingHumioNode(name, clusterName, clusterName)
	}

	tests := []struct {
		name  string
		input []humiov1alpha1.HumioNode
		want  []string
	}{
		{"nil input", nil, nil},
		{"empty input", []humiov1alpha1.HumioNode{}, nil},
		{"all live", []humiov1alpha1.HumioNode{alive("a"), alive("b")}, []string{"a", "b"}},
		{"all terminating", []humiov1alpha1.HumioNode{terminating("a"), terminating("b")}, nil},
		{
			"mixed, order preserved",
			[]humiov1alpha1.HumioNode{alive("a"), terminating("b"), alive("c"), terminating("d")},
			[]string{"a", "c"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			for _, hn := range liveHumioNodes(tt.input) {
				got = append(got, hn.Name)
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestPoolIsCRManaged checks when the legacy downscaling path may remove a node from a pool.
// Only one remover may act on a pool. Two removers that count differently delete nodes
// nobody chose.
// A terminating CR must count here. A guard built on liveHumioNodes lets the legacy path run
// during a removal. The terminating-CR cases fail if poolIsCRManaged uses the live list.
func TestPoolIsCRManaged(t *testing.T) {
	const clusterName = "humiocluster"
	// For the default pool, GetNodePoolName() is the cluster name.
	const poolName = clusterName
	const otherPoolName = clusterName + "-ingest-only"

	now := metav1.NewTime(time.Unix(1_700_000_000, 0))

	// terminatingHumioNode returns a CR that the fake client keeps as terminating. Without a
	// finalizer the object disappears.
	terminatingHumioNode := func(name, pool string) *humiov1alpha1.HumioNode {
		hn := existingHumioNode(name, clusterName, pool)
		hn.DeletionTimestamp = &now
		hn.Finalizers = []string{HumioNodeFinalizer}
		return hn
	}

	tests := []struct {
		name        string
		flagEnabled bool
		humioNodes  []*humiov1alpha1.HumioNode
		want        bool
	}{
		{
			name:        "flag off, so the legacy path keeps the pool",
			flagEnabled: false,
			want:        false,
		},
		{
			name:        "flag off with CRs present, the CRs still own removal",
			flagEnabled: false,
			humioNodes:  []*humiov1alpha1.HumioNode{existingHumioNode("cr-a", clusterName, poolName)},
			want:        true,
		},
		{
			name:        "flag off, the only CR is terminating, and it still counts",
			flagEnabled: false,
			humioNodes:  []*humiov1alpha1.HumioNode{terminatingHumioNode("cr-a", poolName)},
			want:        true,
		},
		{
			name:        "flag on, no CR, a pool of legacy pods keeps its real eviction",
			flagEnabled: true,
			want:        false,
		},
		{
			name:        "flag on, one live CR, the CR path owns removal",
			flagEnabled: true,
			humioNodes:  []*humiov1alpha1.HumioNode{existingHumioNode("cr-a", clusterName, poolName)},
			want:        true,
		},
		{
			name:        "flag on, the only CR is terminating, and it still counts",
			flagEnabled: true,
			humioNodes:  []*humiov1alpha1.HumioNode{terminatingHumioNode("cr-a", poolName)},
			want:        true,
		},
		{
			name:        "flag on, only another pool holds CRs, so this pool is untouched",
			flagEnabled: true,
			humioNodes:  []*humiov1alpha1.HumioNode{existingHumioNode("cr-other", clusterName, otherPoolName)},
			want:        false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			assert.NoError(t, humiov1alpha1.AddToScheme(scheme))
			assert.NoError(t, corev1.AddToScheme(scheme))

			hc := newCountingTestCluster(clusterName, 3)
			hc.Spec.OperatorFeatureFlags.EnableHumioNodeCRs = tt.flagEnabled

			objects := []client.Object{hc}
			for _, hn := range tt.humioNodes {
				objects = append(objects, hn)
			}

			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			reconciler := &HumioClusterReconciler{Client: fakeClient, Log: logr.Discard()}

			got, err := reconciler.poolIsCRManaged(context.Background(), hc,
				NewHumioNodeManagerFromHumioCluster(hc))
			assert.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// newEvictionTestReconciler returns a HumioClusterReconciler that can reach processDownscaling.
// processDownscaling reads the admin-token Secret through helpers.NewCluster, so the Secret must
// exist.
func newEvictionTestReconciler(t *testing.T, hc *humiov1alpha1.HumioCluster,
	objects ...client.Object) (*HumioClusterReconciler, client.Client, *humio.MockClientConfig) {
	t.Helper()

	scheme := runtime.NewScheme()
	assert.NoError(t, humiov1alpha1.AddToScheme(scheme))
	assert.NoError(t, corev1.AddToScheme(scheme))

	adminToken := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s-%s", hc.Name, kubernetes.ServiceTokenSecretNameSuffix),
			Namespace: testClusterNamespace,
		},
		Data: map[string][]byte{"token": []byte("test-token")},
	}

	all := append([]client.Object{hc, adminToken}, objects...)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(all...).
		WithStatusSubresource(hc).
		Build()

	mockClient := humio.NewMockClient()
	return &HumioClusterReconciler{
		Client:      fakeClient,
		Log:         logr.Discard(),
		HumioClient: mockClient,
	}, fakeClient, mockClient
}

// markedPod returns a pod that the legacy downscaling path has marked for data eviction.
// It has no spec.nodeName on purpose. With a node name, updateEvictionStatus sleeps a second
// for each attempt and the test becomes slow.
func markedPod(name, clusterName, poolName string, vhost int) *corev1.Pod {
	pod := legacyPod(name, clusterName, poolName)
	pod.Labels[kubernetes.PodMarkedForDataEviction] = kubernetes.PodMarkedForDataEvictionOn
	pod.Annotations = map[string]string{kubernetes.LogScaleClusterVhost: strconv.Itoa(vhost)}
	return pod
}

// TestProcessDownscalingFinishesWorkInFlightBeforeTheGuard checks where the guard sits.
// The guard stops the decision to evict, not the whole function. A guard at the top of
// processDownscaling leaves an evicted node registered and a pod half evicted.
// The HumioClient double must answer eviction reads with real values.
func TestProcessDownscalingFinishesWorkInFlightBeforeTheGuard(t *testing.T) {
	const clusterName = "humiocluster"
	const vhost = 18

	// The evicted-node list belongs to the whole cluster, and only this loop empties it.
	t.Run("a lingering evicted node is unregistered before the guard returns", func(t *testing.T) {
		hc := newCountingTestCluster(clusterName, 3)
		hc.Status.EvictedNodeIds = []int{vhost}

		reconciler, fakeClient, mockClient := newEvictionTestReconciler(t, hc,
			existingHumioNode("cr-a", clusterName, clusterName))
		// IsAlive must be false, or unregisterNode refuses to unregister the node.
		mockClient.Eviction.Nodes = []humiographql.GetClusterClusterNodesClusterNode{{Id: vhost}}
		mockClient.Eviction.IsAlive = false

		_, err := reconciler.processDownscaling(context.Background(), hc,
			NewHumioNodeManagerFromHumioCluster(hc), reconcile.Request{})
		assert.NoError(t, err)

		assert.Equal(t, []int{vhost}, mockClient.Eviction.UnregisteredVhosts,
			"the guard must not skip the unregister loop; nothing else clears EvictedNodeIds")

		var updated humiov1alpha1.HumioCluster
		assert.NoError(t, fakeClient.Get(context.Background(),
			client.ObjectKey{Namespace: testClusterNamespace, Name: clusterName}, &updated))
		assert.Empty(t, updated.Status.EvictedNodeIds,
			"the list must empty, or every later reconcile retries the same node for ever")
	})

	// A pod marked before the guard first ran must not stay half evicted. With the mark left,
	// LogScale moves its data away while the pod serves. If the legacy path finishes, it deletes
	// a pod that the CR path did not choose.
	t.Run("an already-marked pod is unmarked, and survives", func(t *testing.T) {
		hc := newCountingTestCluster(clusterName, 3)

		pod := markedPod("legacy-marked", clusterName, clusterName, vhost)
		reconciler, fakeClient, mockClient := newEvictionTestReconciler(t, hc, pod,
			existingHumioNode("cr-a", clusterName, clusterName))
		// In this state the legacy path would act: the node is safe to remove and not alive.
		// A surviving pod survives because of the guard.
		mockClient.Eviction.Nodes = []humiographql.GetClusterClusterNodesClusterNode{{Id: vhost}}
		mockClient.Eviction.IsBeingEvicted = true
		mockClient.Eviction.CanBeSafelyUnregistered = true
		mockClient.Eviction.IsAlive = false

		_, err := reconciler.processDownscaling(context.Background(), hc,
			NewHumioNodeManagerFromHumioCluster(hc), reconcile.Request{})
		assert.NoError(t, err)

		assert.Equal(t, []humio.EvictionCall{{Vhost: vhost, IsBeingEvicted: false}},
			mockClient.Eviction.SetIsBeingEvictedCalls,
			"the mark must be reversed in LogScale, with false, and nothing else may be marked")

		var survivor corev1.Pod
		assert.NoError(t, fakeClient.Get(context.Background(),
			client.ObjectKey{Namespace: testClusterNamespace, Name: "legacy-marked"}, &survivor),
			"the legacy path must not delete a pod of a pool the CR path owns")
		assert.Equal(t, kubernetes.PodMarkedForDataEvictionOff, survivor.Labels[kubernetes.PodMarkedForDataEviction],
			"clearing the label is what lets the pool count this pod again; leave it true and the pool "+
				"reads short and grows a replacement it never removes")
		assert.Empty(t, mockClient.Eviction.UnregisteredVhosts,
			"the node is still in the cluster, so nothing may unregister it")
	})
}

// A pool that holds HumioNode CRs and more pods than its node count gets no eviction mark from
// the legacy path. The CR removal loop removes the nodes there.
func TestProcessDownscalingMarksNoPodInAPoolWithHumioNodes(t *testing.T) {
	const clusterName = "humiocluster"
	hc := newCountingTestCluster(clusterName, 1)
	reconciler, fakeClient, mockClient := newEvictionTestReconciler(t, hc,
		legacyPod("legacy-a", clusterName, clusterName),
		legacyPod("legacy-b", clusterName, clusterName),
		humioNodeOwnedPod("owned-a", clusterName, clusterName, "cr-a"),
		existingHumioNode("cr-a", clusterName, clusterName))

	_, err := reconciler.processDownscaling(context.Background(), hc,
		NewHumioNodeManagerFromHumioCluster(hc), reconcile.Request{})
	assert.NoError(t, err)

	assert.Empty(t, mockClient.Eviction.SetIsBeingEvictedCalls,
		"the legacy path must not start an eviction in a pool the CR path owns")
	pods, err := kubernetes.ListPods(context.Background(), fakeClient, testClusterNamespace,
		kubernetes.MatchingLabelsForHumioNodePool(clusterName, clusterName))
	assert.NoError(t, err)
	for _, pod := range pods {
		assert.NotEqual(t, kubernetes.PodMarkedForDataEvictionOn, pod.Labels[kubernetes.PodMarkedForDataEviction], "pod %s was marked", pod.Name)
	}
}

// The removal loop removes HumioNodes only down to a count that the spec asks for.
// GetNodeCount falls back to zero when the spec states no count, or when an autoscaled pool
// has lost its status count. The loop must not trust that zero.
func TestEnsureSurplusHumioNodesDeletedRemovesOnlyDownToACountTheSpecAsksFor(t *testing.T) {
	const clusterName = "humiocluster"
	const poolName = clusterName + "-second"

	tests := []struct {
		name        string
		nodeCount   *int32
		autoscaling *humiov1alpha1.AutoscalingSpec
		statusCount int32
		wantRemoved int
	}{
		{name: "no count and no autoscaling: nothing is removed", wantRemoved: 0},
		{name: "autoscaled, and the status count is lost: nothing is removed",
			autoscaling: &humiov1alpha1.AutoscalingSpec{MinReplicas: ptr.To(int32(1)), MaxReplicas: 5}, wantRemoved: 0},
		{name: "autoscaled, and the autoscaler asks for two: one is removed",
			autoscaling: &humiov1alpha1.AutoscalingSpec{MinReplicas: ptr.To(int32(1)), MaxReplicas: 5}, statusCount: 2, wantRemoved: 1},
		{name: "the spec asks for zero: one is removed", nodeCount: ptr.To(int32(0)), wantRemoved: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			assert.NoError(t, humiov1alpha1.AddToScheme(scheme))
			assert.NoError(t, corev1.AddToScheme(scheme))

			hc := newCountingTestCluster(clusterName, 1)
			hc.Spec.NodePools = []humiov1alpha1.HumioNodePoolSpec{{
				Name:            "second",
				HumioNodeConfig: humiov1alpha1.HumioNodeConfig{NodeCount: tt.nodeCount, Autoscaling: tt.autoscaling},
			}}
			hc.Status.NodePoolStatus = []humiov1alpha1.HumioNodePoolStatus{{Name: poolName, DesiredReplicas: tt.statusCount}}
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hc,
				humioNodeAged("cr-a", poolName, 30),
				humioNodeAged("cr-b", poolName, 20),
				humioNodeAged("cr-c", poolName, 10),
			).Build()
			reconciler := &HumioClusterReconciler{Client: fakeClient, Log: logr.Discard()}
			hnp := NewHumioNodeManagerFromHumioNodePool(hc, &hc.Spec.NodePools[0])

			_, err := reconciler.ensureSurplusHumioNodesDeleted(context.Background(), hc, hnp)
			assert.NoError(t, err)

			found, err := kubernetes.ListHumioNodes(context.Background(), fakeClient, testClusterNamespace,
				kubernetes.LabelsForHumioNode(clusterName, poolName))
			assert.NoError(t, err)
			assert.Equal(t, 3-tt.wantRemoved, len(found))
		})
	}
}

// A node role read from a Secret or a ConfigMap cannot be compared. Do not read it as unset.
//
// EnvVarValue returns "" for such a variable, the same as for an unset one.
// A comparison would then refuse a correct replacement on every pass, and the pool would stop for good.
func TestEnvVarLiteralReportsWhenAValueCannotBeCompared(t *testing.T) {
	tests := []struct {
		name           string
		envVars        []corev1.EnvVar
		wantValue      string
		wantComparable bool
	}{
		{
			name:           "a plain value is comparable",
			envVars:        []corev1.EnvVar{{Name: "NODE_ROLES", Value: "ingestonly"}},
			wantValue:      "ingestonly",
			wantComparable: true,
		},
		{
			name:           "an absent variable is comparable, because no roles set is the storage node",
			envVars:        []corev1.EnvVar{{Name: "SOMETHING_ELSE", Value: "x"}},
			wantValue:      "",
			wantComparable: true,
		},
		{
			name:           "an empty value is comparable",
			envVars:        []corev1.EnvVar{{Name: "NODE_ROLES", Value: ""}},
			wantValue:      "",
			wantComparable: true,
		},
		{
			name: "a value from a Secret is NOT comparable",
			envVars: []corev1.EnvVar{{
				Name: "NODE_ROLES",
				ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{Key: "roles"},
				},
			}},
			wantValue:      "",
			wantComparable: false,
		},
		{
			name: "a value from a ConfigMap is NOT comparable",
			envVars: []corev1.EnvVar{{
				Name: "NODE_ROLES",
				ValueFrom: &corev1.EnvVarSource{
					ConfigMapKeyRef: &corev1.ConfigMapKeySelector{Key: "roles"},
				},
			}},
			wantValue:      "",
			wantComparable: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			value, comparable := envVarLiteral(tt.envVars, EnvVarNodeRoles)
			assert.Equal(t, tt.wantValue, value)
			assert.Equal(t, tt.wantComparable, comparable)
		})
	}
}

// TestGrantPodReplacement covers each way a replacement request is written or refused.
//
// The one-node-per-pool limit reads the annotation on every record of the pool.
// So each case checks the annotations of all records, not only the returned bool.
func TestGrantPodReplacement(t *testing.T) {
	const clusterName = "humiocluster"
	const poolName = clusterName
	const pod = "humiocluster-core-target"

	now := metav1.NewTime(time.Unix(1_700_000_000, 0))
	record := func(name, podName, request string) *humiov1alpha1.HumioNode {
		hn := existingHumioNode(name, clusterName, poolName)
		hn.Status.PodName = podName
		if request != "" {
			hn.Annotations = map[string]string{ReplacePodAnnotation: request}
		}
		return hn
	}
	withRoles := func(p *corev1.Pod, roles string) *corev1.Pod {
		p.Spec.Containers = []corev1.Container{{Name: HumioContainerName,
			Env: []corev1.EnvVar{{Name: EnvVarNodeRoles, Value: roles}}}}
		p.Spec.Volumes = []corev1.Volume{{Name: HumioDataVolumeName, VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "claim-target"}}}}
		return p
	}

	tests := []struct {
		name         string
		records      []*humiov1alpha1.HumioNode
		pod          *corev1.Pod
		poolRoles    string
		wantGranted  bool
		wantRequests map[string]string
	}{
		{
			name:         "no request in the pool, so the owner is asked",
			records:      []*humiov1alpha1.HumioNode{record("owner", pod, ""), record("other", "p2", "")},
			wantGranted:  true,
			wantRequests: map[string]string{"owner": pod},
		},
		{
			name:         "another node is being replaced, so the pool waits",
			records:      []*humiov1alpha1.HumioNode{record("owner", pod, ""), record("other", "p2", "p2")},
			wantGranted:  false,
			wantRequests: map[string]string{"other": "p2"},
		},
		{
			name:         "the owner already holds this request, so nothing is written again",
			records:      []*humiov1alpha1.HumioNode{record("owner", pod, pod)},
			wantGranted:  true,
			wantRequests: map[string]string{"owner": pod},
		},
		{
			name:         "the owner holds a request for a pod that has changed, so it is overwritten",
			records:      []*humiov1alpha1.HumioNode{record("owner", pod, "humiocluster-core-older")},
			wantGranted:  true,
			wantRequests: map[string]string{"owner": pod},
		},
		{
			// The pod's own label names its record, so a record whose status is behind is still asked.
			name:         "the owner's status does not name the pod yet, and the pod's label does",
			records:      []*humiov1alpha1.HumioNode{record("owner", "", "")},
			wantGranted:  true,
			wantRequests: map[string]string{"owner": pod},
		},
		{
			// Under TLS a pod name can come back. Another record's stale status must not make it the owner.
			name:         "another record's status names the pod, and the label names the owner",
			records:      []*humiov1alpha1.HumioNode{record("owner", "", ""), record("other", pod, "")},
			wantGranted:  true,
			wantRequests: map[string]string{"owner": pod},
		},
		{
			name:         "the record the label names is not in the pool, so nothing is asked and nothing is deleted",
			records:      []*humiov1alpha1.HumioNode{record("other", pod, "")},
			wantGranted:  false,
			wantRequests: map[string]string{},
		},
		{
			name: "the owner is being removed, and removal wins",
			records: func() []*humiov1alpha1.HumioNode {
				hn := record("owner", pod, "")
				hn.DeletionTimestamp = &now
				hn.Finalizers = []string{HumioNodeFinalizer}
				return []*humiov1alpha1.HumioNode{hn}
			}(),
			wantGranted:  false,
			wantRequests: map[string]string{},
		},
		{
			name: "the owner is in phase Removing, and removal wins",
			records: func() []*humiov1alpha1.HumioNode {
				hn := record("owner", pod, "")
				hn.Status.Phase = humiov1alpha1.HumioNodePhaseRemoving
				return []*humiov1alpha1.HumioNode{hn}
			}(),
			wantGranted:  false,
			wantRequests: map[string]string{},
		},
		{
			name:         "the node role changed on a pod that keeps its disk, so LogScale would not start",
			records:      []*humiov1alpha1.HumioNode{record("owner", pod, "")},
			pod:          withRoles(humioNodeOwnedPod(pod, clusterName, poolName, "owner"), "all"),
			poolRoles:    "ingestonly",
			wantGranted:  false,
			wantRequests: map[string]string{},
		},
		{
			name:         "the node role is unchanged, so the pod is replaced",
			records:      []*humiov1alpha1.HumioNode{record("owner", pod, "")},
			pod:          withRoles(humioNodeOwnedPod(pod, clusterName, poolName, "owner"), "all"),
			poolRoles:    "all",
			wantGranted:  true,
			wantRequests: map[string]string{"owner": pod},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			assert.NoError(t, humiov1alpha1.AddToScheme(scheme))
			assert.NoError(t, corev1.AddToScheme(scheme))

			hc := newCountingTestCluster(clusterName, 3)
			if tt.poolRoles != "" {
				hc.Spec.EnvironmentVariables = []corev1.EnvVar{{Name: EnvVarNodeRoles, Value: tt.poolRoles}}
			}
			objects := []client.Object{hc}
			for _, hn := range tt.records {
				objects = append(objects, hn)
			}
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
				WithStatusSubresource(&humiov1alpha1.HumioNode{}).Build()
			reconciler := &HumioClusterReconciler{Client: fakeClient, Log: logr.Discard()}

			target := tt.pod
			if target == nil {
				target = humioNodeOwnedPod(pod, clusterName, poolName, "owner")
			}
			granted, err := reconciler.grantPodReplacement(context.Background(), hc,
				NewHumioNodeManagerFromHumioCluster(hc), target, 1, map[string]bool{})
			assert.NoError(t, err)
			assert.Equal(t, tt.wantGranted, granted)

			var records humiov1alpha1.HumioNodeList
			assert.NoError(t, fakeClient.List(context.Background(), &records))
			got := map[string]string{}
			for _, hn := range records.Items {
				if request := hn.Annotations[ReplacePodAnnotation]; request != "" {
					got[hn.Name] = request
				}
			}
			assert.Equal(t, tt.wantRequests, got, "the requests held by every record of the pool")
		})
	}
}

// TestGrantPodReplacementCarriesThePodUID covers the UID that goes with the pod name in a request.
// With TLS a new pod takes the name of the pod before it, so the name alone does not say which pod must go.
func TestGrantPodReplacementCarriesThePodUID(t *testing.T) {
	const clusterName = "humiocluster"
	const podName = "humiocluster-core-target"
	tests := []struct {
		name        string
		request     map[string]string
		podUID      types.UID
		wantUID     string
		wantUpdates int
	}{
		{name: "a new request names the pod and its UID",
			podUID: "uid-a", wantUID: "uid-a", wantUpdates: 1},
		{name: "a request for this exact pod is not written again",
			request: map[string]string{ReplacePodAnnotation: podName, ReplacePodUIDAnnotation: "uid-a"},
			podUID:  "uid-a", wantUID: "uid-a", wantUpdates: 0},
		// The pod that replaced uid-a has the same name and is out of date too, for example after a
		// corrected setting. It must get a request of its own, or it is never replaced.
		{name: "a pod with the requested name and another UID gets a new request",
			request: map[string]string{ReplacePodAnnotation: podName, ReplacePodUIDAnnotation: "uid-a"},
			podUID:  "uid-b", wantUID: "uid-b", wantUpdates: 1},
		{name: "a request from an older operator, with no UID, gets the UID",
			request: map[string]string{ReplacePodAnnotation: podName},
			podUID:  "uid-a", wantUID: "uid-a", wantUpdates: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			assert.NoError(t, humiov1alpha1.AddToScheme(scheme))
			assert.NoError(t, corev1.AddToScheme(scheme))
			hc := newCountingTestCluster(clusterName, 3)
			hn := existingHumioNode("owner", clusterName, clusterName)
			hn.Status.PodName = podName
			hn.Annotations = tt.request
			updates := 0
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hc, hn).
				WithStatusSubresource(&humiov1alpha1.HumioNode{}).
				WithInterceptorFuncs(interceptor.Funcs{
					Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						updates++
						return c.Update(ctx, obj, opts...)
					},
				}).Build()
			reconciler := &HumioClusterReconciler{Client: fakeClient, Log: logr.Discard()}
			target := humioNodeOwnedPod(podName, clusterName, clusterName, "owner")
			target.UID = tt.podUID

			granted, err := reconciler.grantPodReplacement(context.Background(), hc,
				NewHumioNodeManagerFromHumioCluster(hc), target, 1, map[string]bool{})
			assert.NoError(t, err)
			assert.True(t, granted)

			var stored humiov1alpha1.HumioNode
			assert.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(hn), &stored))
			assert.Equal(t, podName, stored.Annotations[ReplacePodAnnotation])
			assert.Equal(t, tt.wantUID, stored.Annotations[ReplacePodUIDAnnotation])
			assert.Equal(t, tt.wantUpdates, updates)
		})
	}
}

// TestGrantPodReplacementFollowsTheLimit covers the limit of nodes out at once. A node is out when its
// record holds a request. The record being asked is never counted, and it may always correct a request
// it already holds, because that is how a bad setting is repaired.
func TestGrantPodReplacementFollowsTheLimit(t *testing.T) {
	const clusterName = "humiocluster"
	const poolName = clusterName
	const pod = "humiocluster-core-target"
	now := metav1.NewTime(time.Unix(1_700_000_000, 0))

	record := func(name, request string) *humiov1alpha1.HumioNode {
		hn := existingHumioNode(name, clusterName, poolName)
		if request != "" {
			hn.Annotations = map[string]string{ReplacePodAnnotation: request, ReplacePodUIDAnnotation: "uid-" + request}
		}
		return hn
	}

	tests := []struct {
		name         string
		records      []*humiov1alpha1.HumioNode
		limit        int
		askedBefore  []string
		wantGranted  bool
		wantAsked    []string
		wantRequests map[string]string
	}{
		{
			name:         "limit 2, one other node out, so the owner is asked",
			records:      []*humiov1alpha1.HumioNode{record("owner", ""), record("b", "pod-b")},
			limit:        2,
			wantGranted:  true,
			wantAsked:    []string{"owner"},
			wantRequests: map[string]string{"owner": pod, "b": "pod-b"},
		},
		{
			name:         "limit 2, two other nodes out, so the pool waits",
			records:      []*humiov1alpha1.HumioNode{record("owner", ""), record("b", "pod-b"), record("c", "pod-c")},
			limit:        2,
			wantGranted:  false,
			wantRequests: map[string]string{"b": "pod-b", "c": "pod-c"},
		},
		{
			// The cache does not yet show the request this pass wrote for c. The set still counts it.
			name:         "limit 2, one node out and one asked earlier in this pass, so the pool waits",
			records:      []*humiov1alpha1.HumioNode{record("owner", ""), record("b", "pod-b"), record("c", "")},
			limit:        2,
			askedBefore:  []string{"c"},
			wantGranted:  false,
			wantAsked:    []string{"c"},
			wantRequests: map[string]string{"b": "pod-b"},
		},
		{
			// The cache already shows the request this pass wrote for b. It is counted once, not twice.
			name:         "limit 2, the node asked in this pass is also in the cache, so it counts once",
			records:      []*humiov1alpha1.HumioNode{record("owner", ""), record("b", "pod-b")},
			limit:        2,
			askedBefore:  []string{"b"},
			wantGranted:  true,
			wantAsked:    []string{"b", "owner"},
			wantRequests: map[string]string{"owner": pod, "b": "pod-b"},
		},
		{
			// The limit fell below the number out, for example a lower maxUnavailable. The correction of a
			// bad setting on a node that is already out must still go through, or that node stays stuck.
			name: "limit 1, two other nodes out, and the owner corrects its own request",
			records: []*humiov1alpha1.HumioNode{record("owner", "humiocluster-core-older"),
				record("b", "pod-b"), record("c", "pod-c")},
			limit:        1,
			wantGranted:  true,
			wantAsked:    []string{"owner"},
			wantRequests: map[string]string{"owner": pod, "b": "pod-b", "c": "pod-c"},
		},
		{
			name: "limit 2, another node is being removed, so no request starts",
			records: func() []*humiov1alpha1.HumioNode {
				leaving := record("leaving", "")
				leaving.DeletionTimestamp = &now
				leaving.Finalizers = []string{HumioNodeFinalizer}
				return []*humiov1alpha1.HumioNode{record("owner", ""), leaving}
			}(),
			limit:        2,
			wantGranted:  false,
			wantRequests: map[string]string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			assert.NoError(t, humiov1alpha1.AddToScheme(scheme))
			assert.NoError(t, corev1.AddToScheme(scheme))

			hc := newCountingTestCluster(clusterName, 5)
			objects := []client.Object{hc}
			for _, hn := range tt.records {
				objects = append(objects, hn)
			}
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
				WithStatusSubresource(&humiov1alpha1.HumioNode{}).Build()
			reconciler := &HumioClusterReconciler{Client: fakeClient, Log: logr.Discard()}

			asked := map[string]bool{}
			for _, name := range tt.askedBefore {
				asked[name] = true
			}
			granted, err := reconciler.grantPodReplacement(context.Background(), hc,
				NewHumioNodeManagerFromHumioCluster(hc), humioNodeOwnedPod(pod, clusterName, poolName, "owner"),
				tt.limit, asked)
			assert.NoError(t, err)
			assert.Equal(t, tt.wantGranted, granted)

			gotAsked := make([]string, 0, len(asked))
			for name := range asked {
				gotAsked = append(gotAsked, name)
			}
			assert.ElementsMatch(t, tt.wantAsked, gotAsked, "the records asked in this pass")

			var records humiov1alpha1.HumioNodeList
			assert.NoError(t, fakeClient.List(context.Background(), &records))
			got := map[string]string{}
			for _, hn := range records.Items {
				if request := hn.Annotations[ReplacePodAnnotation]; request != "" {
					got[hn.Name] = request
				}
			}
			assert.Equal(t, tt.wantRequests, got, "the requests held by every record of the pool")
		})
	}
}

// A replacement waits while another node of the same pool is being removed. Both take a node out of
// service.
func TestRemovalAndReplacementWaitForEachOther(t *testing.T) {
	const clusterName = "humiocluster"
	const poolName = clusterName
	const pod = "humiocluster-core-target"
	now := metav1.NewTime(time.Unix(1_700_000_000, 0))

	newScheme := func(t *testing.T) *runtime.Scheme {
		scheme := runtime.NewScheme()
		assert.NoError(t, humiov1alpha1.AddToScheme(scheme))
		assert.NoError(t, corev1.AddToScheme(scheme))
		return scheme
	}

	t.Run("no replacement is granted while another node of the pool is being removed", func(t *testing.T) {
		hc := newCountingTestCluster(clusterName, 3)
		owner := existingHumioNode("owner", clusterName, poolName)
		owner.Status.PodName = pod
		leaving := existingHumioNode("leaving", clusterName, poolName)
		leaving.Status.PodName = "humiocluster-core-leaving"
		leaving.Status.Phase = humiov1alpha1.HumioNodePhaseRemoving
		leaving.DeletionTimestamp = &now
		leaving.Finalizers = []string{HumioNodeFinalizer}

		fakeClient := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(hc, owner, leaving).
			WithStatusSubresource(&humiov1alpha1.HumioNode{}).Build()
		reconciler := &HumioClusterReconciler{Client: fakeClient, Log: logr.Discard()}

		granted, err := reconciler.grantPodReplacement(context.Background(), hc,
			NewHumioNodeManagerFromHumioCluster(hc), humioNodeOwnedPod(pod, clusterName, poolName, "owner"), 1, map[string]bool{})
		assert.NoError(t, err)
		assert.False(t, granted, "the pool already has a node away, so the replacement must wait")

		var updated humiov1alpha1.HumioNode
		assert.NoError(t, fakeClient.Get(context.Background(),
			client.ObjectKey{Namespace: testClusterNamespace, Name: "owner"}, &updated))
		assert.Empty(t, updated.Annotations[ReplacePodAnnotation], "no request may be written")
	})
}

// TestEnsureSurplusHumioNodesDeletedWaitsForATerminatingPod covers a removal that releases its
// HumioNode before the pod has gone: the Immediate strategy, or finalizers switched off. The pool
// then holds no terminating HumioNode, but one of its nodes is still shutting down. The next removal
// must wait, or a scale-down of five stops five pods within seconds.
func TestEnsureSurplusHumioNodesDeletedWaitsForATerminatingPod(t *testing.T) {
	const clusterName = "humiocluster"

	scheme := runtime.NewScheme()
	assert.NoError(t, humiov1alpha1.AddToScheme(scheme))
	assert.NoError(t, corev1.AddToScheme(scheme))

	hc := newCountingTestCluster(clusterName, 1)
	builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hc)
	for i := 0; i < 3; i++ {
		crName := fmt.Sprintf("cr-%d", i)
		pod := humioNodeOwnedPod(fmt.Sprintf("pod-%d", i), clusterName, clusterName, crName)
		// Stands in for the kubelet: the pod stays Terminating after its delete.
		pod.Finalizers = []string{"test.humio.com/still-shutting-down"}
		builder = builder.WithObjects(existingHumioNode(crName, clusterName, clusterName), pod)
	}
	fakeClient := builder.Build()
	reconciler := &HumioClusterReconciler{Client: fakeClient, Log: logr.Discard()}
	hnp := NewHumioNodeManagerFromHumioCluster(hc)

	for pass := 0; pass < 3; pass++ {
		_, err := reconciler.ensureSurplusHumioNodesDeleted(context.Background(), hc, hnp)
		assert.NoError(t, err)

		// Do what the HumioNode reconciler does under Immediate: delete the pod of each removed node.
		for i := 0; i < 3; i++ {
			err := fakeClient.Get(context.Background(),
				client.ObjectKey{Namespace: testClusterNamespace, Name: fmt.Sprintf("cr-%d", i)}, &humiov1alpha1.HumioNode{})
			if k8serrors.IsNotFound(err) {
				pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: testClusterNamespace, Name: fmt.Sprintf("pod-%d", i)}}
				assert.NoError(t, client.IgnoreNotFound(fakeClient.Delete(context.Background(), pod)))
			}
		}
	}

	found, err := kubernetes.ListHumioNodes(context.Background(), fakeClient, testClusterNamespace,
		kubernetes.LabelsForHumioNode(clusterName, clusterName))
	assert.NoError(t, err)
	assert.Len(t, found, 2, "a second node must not leave while the first one's pod still shuts down")
}

// TestRollingUpdateFollowsMaxUnavailable covers the loop that takes out-of-date pods out of service. It
// deletes a pod no HumioNode owns and asks the owner of any other pod to replace it.
//
// The loop looks at only budget pods, so a case with no node out gives the same count without any
// limit. The limit cases start with records already out, whose pods are not in the list.
func TestRollingUpdateFollowsMaxUnavailable(t *testing.T) {
	const clusterName = "humiocluster"
	const poolName = clusterName

	tests := []struct {
		name          string
		pods          []string // names; "hn-x" owns pod "pod-hn-x", a name with "legacy" is a legacy pod
		budget        int
		out           []string // records already out, whose pods the loop does not get
		staleCache    bool     // the HumioNode list returns the records as they were before the loop
		wantRequested []string
		wantDeleted   []string
	}{
		{name: "budget 2, none out, so two nodes are asked",
			pods: []string{"hn-a", "hn-b", "hn-c", "hn-d"}, budget: 2,
			wantRequested: []string{"hn-a", "hn-b"}},
		{name: "budget 2, one node out, so one more is asked",
			pods: []string{"hn-a", "hn-b", "hn-c", "hn-d"}, budget: 2, out: []string{"hn-e"},
			wantRequested: []string{"hn-a"}},
		// The cache does not show a request written earlier in the same pass. Only the set of records
		// asked in this pass keeps the count at the limit.
		{name: "budget 3, one node out, the cache does not show this pass's requests",
			pods: []string{"hn-a", "hn-b", "hn-c", "hn-d"}, budget: 3, out: []string{"hn-e"}, staleCache: true,
			wantRequested: []string{"hn-a", "hn-b"}},
		{name: "budget 2, the pool is full, so the HumioNode pod is refused and the legacy pod after it is deleted",
			pods: []string{"hn-a", "legacy-b"}, budget: 2, out: []string{"hn-e", "hn-f"},
			wantDeleted: []string{"legacy-b"}},
		// The loop cap counts the pods it looks at, so legacy pods first by name use both places. A
		// legacy deletion is not a request, so it does not count against the limit.
		{name: "budget 2, two legacy pods first, so they are deleted and nobody is asked",
			pods: []string{"legacy-a", "legacy-b", "hn-c", "hn-d"}, budget: 2,
			wantDeleted: []string{"legacy-a", "legacy-b"}},
		{name: "budget 2, two HumioNode pods first, so they are asked and no pod is deleted",
			pods: []string{"hn-a", "hn-b", "legacy-c", "legacy-d"}, budget: 2,
			wantRequested: []string{"hn-a", "hn-b"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			assert.NoError(t, humiov1alpha1.AddToScheme(scheme))
			assert.NoError(t, corev1.AddToScheme(scheme))
			hc := newCountingTestCluster(clusterName, 5)

			objects := []client.Object{hc}
			var podsForDeletion []corev1.Pod
			for _, name := range tt.pods {
				var pod *corev1.Pod
				if strings.HasPrefix(name, "legacy") {
					pod = legacyPod(name, clusterName, poolName)
				} else {
					pod = humioNodeOwnedPod("pod-"+name, clusterName, poolName, name)
					hn := existingHumioNode(name, clusterName, poolName)
					hn.Status.PodName = pod.Name
					objects = append(objects, hn)
				}
				objects = append(objects, pod)
				podsForDeletion = append(podsForDeletion, *pod)
			}
			outNames := map[string]bool{}
			for _, name := range tt.out {
				hn := existingHumioNode(name, clusterName, poolName)
				hn.Annotations = map[string]string{ReplacePodAnnotation: "pod-" + name, ReplacePodUIDAnnotation: "uid-" + name}
				objects = append(objects, hn)
				outNames[name] = true
			}
			builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
				WithStatusSubresource(&humiov1alpha1.HumioNode{})
			stale := tt.staleCache // switched off after the call, so the checks below read the real state
			if tt.staleCache {
				before := map[string]map[string]string{}
				for _, obj := range objects {
					if hn, ok := obj.(*humiov1alpha1.HumioNode); ok {
						before[hn.Name] = hn.Annotations
					}
				}
				builder = builder.WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if err := c.List(ctx, list, opts...); err != nil {
							return err
						}
						if hns, ok := list.(*humiov1alpha1.HumioNodeList); ok && stale {
							for idx := range hns.Items {
								hns.Items[idx].Annotations = before[hns.Items[idx].Name]
							}
						}
						return nil
					},
				})
			}
			fakeClient := builder.Build()
			reconciler := &HumioClusterReconciler{Client: fakeClient, Log: logr.Discard()}

			hnp := NewHumioNodeManagerFromHumioCluster(hc)
			assert.NoError(t, reconciler.replaceMismatchedPods(context.Background(), hc, hnp, podsForDeletion, tt.budget))
			stale = false

			var records humiov1alpha1.HumioNodeList
			assert.NoError(t, fakeClient.List(context.Background(), &records))
			var requested []string
			for _, hn := range records.Items {
				if !outNames[hn.Name] && hn.Annotations[ReplacePodAnnotation] != "" {
					requested = append(requested, hn.Name)
				}
			}
			assert.ElementsMatch(t, tt.wantRequested, requested, "the records asked in this pass")

			var deleted []string
			for _, pod := range podsForDeletion {
				var got corev1.Pod
				if err := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(&pod), &got); k8serrors.IsNotFound(err) {
					deleted = append(deleted, pod.Name)
				}
			}
			assert.ElementsMatch(t, tt.wantDeleted, deleted, "the pods deleted in this pass")
		})
	}
}

// TestAnEvictedPodEndsThePass covers a pool with an evicted pod. Such a pod switches off the zone filter
// and the wait for ready pods. The pass must end after it, or one pass can ask nodes in several
// zones to replace their pods.
func TestAnEvictedPodEndsThePass(t *testing.T) {
	const clusterName = "humiocluster"
	const poolName = clusterName

	tests := []struct {
		name        string
		pods        []string
		wantStop    bool
		wantResult  reconcile.Result
		wantDeleted []string
	}{
		{name: "an evicted HumioNode pod ends the pass and is not deleted",
			pods: []string{"hn-a"}, wantStop: true, wantResult: reconcile.Result{}},
		{name: "an evicted legacy pod is deleted and ends the pass",
			pods: []string{"legacy-a"}, wantStop: true,
			wantResult: reconcile.Result{RequeueAfter: time.Second + 1}, wantDeleted: []string{"legacy-a"}},
		{name: "a legacy pod after a HumioNode pod is still deleted",
			pods: []string{"hn-a", "legacy-b"}, wantStop: true,
			wantResult: reconcile.Result{RequeueAfter: time.Second + 1}, wantDeleted: []string{"legacy-b"}},
		{name: "no evicted pod, so the pass goes on", wantStop: false, wantResult: reconcile.Result{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			assert.NoError(t, humiov1alpha1.AddToScheme(scheme))
			assert.NoError(t, corev1.AddToScheme(scheme))
			hc := newCountingTestCluster(clusterName, 3)

			objects := []client.Object{hc}
			var evicted []corev1.Pod
			for _, name := range tt.pods {
				pod := legacyPod(name, clusterName, poolName)
				if strings.HasPrefix(name, "hn-") {
					pod = humioNodeOwnedPod(name, clusterName, poolName, name)
				}
				pod.Status = corev1.PodStatus{Phase: corev1.PodFailed, Reason: podConditionReasonEvicted}
				objects = append(objects, pod)
				evicted = append(evicted, *pod)
			}
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			reconciler := &HumioClusterReconciler{Client: fakeClient, Log: logr.Discard()}

			result, stop, err := reconciler.deleteEvictedPods(context.Background(),
				NewHumioNodeManagerFromHumioCluster(hc), evicted)
			assert.NoError(t, err)
			assert.Equal(t, tt.wantStop, stop)
			assert.Equal(t, tt.wantResult, result)

			var deleted []string
			for _, pod := range evicted {
				var got corev1.Pod
				if err := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(&pod), &got); k8serrors.IsNotFound(err) {
					deleted = append(deleted, pod.Name)
				}
			}
			assert.ElementsMatch(t, tt.wantDeleted, deleted)
		})
	}
}

// TestEnsureSurplusHumioNodesDeletedWaitsForThePodOfAGoneHumioNode covers finalizers switched off. The
// HumioNode goes at once, and the garbage collector deletes its pod a moment later. Until then the pod
// has no deletion mark, and the next removal must still wait for it.
func TestEnsureSurplusHumioNodesDeletedWaitsForThePodOfAGoneHumioNode(t *testing.T) {
	const clusterName = "humiocluster"

	scheme := runtime.NewScheme()
	assert.NoError(t, humiov1alpha1.AddToScheme(scheme))
	assert.NoError(t, corev1.AddToScheme(scheme))

	hc := newCountingTestCluster(clusterName, 1)
	builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hc)
	for i := 0; i < 3; i++ {
		crName := fmt.Sprintf("cr-%d", i)
		builder = builder.WithObjects(existingHumioNode(crName, clusterName, clusterName),
			humioNodeOwnedPod(fmt.Sprintf("pod-%d", i), clusterName, clusterName, crName))
	}
	fakeClient := builder.Build()
	reconciler := &HumioClusterReconciler{Client: fakeClient, Log: logr.Discard()}
	hnp := NewHumioNodeManagerFromHumioCluster(hc)

	for pass := 0; pass < 3; pass++ {
		_, err := reconciler.ensureSurplusHumioNodesDeleted(context.Background(), hc, hnp)
		assert.NoError(t, err)
	}

	found, err := kubernetes.ListHumioNodes(context.Background(), fakeClient, testClusterNamespace,
		kubernetes.LabelsForHumioNode(clusterName, clusterName))
	assert.NoError(t, err)
	assert.Len(t, found, 2, "a second node must not leave while the pod of the first is still there")
}

// TestSurplusLoopDoesNotRemoveANodeGrantedInTheSamePass covers a settings change and a scale-down in
// one edit. In one pass HumioCluster asks the newest node to replace its pod, and then the surplus loop
// picks a node to remove. The cache does not show the request yet. If the loop removes that node, a
// Drain removal can find its pod already gone for the replacement, and the node leaves with no handoff.
func TestSurplusLoopDoesNotRemoveANodeGrantedInTheSamePass(t *testing.T) {
	const clusterName = "humiocluster"
	const poolName = clusterName

	scheme := runtime.NewScheme()
	assert.NoError(t, humiov1alpha1.AddToScheme(scheme))
	assert.NoError(t, corev1.AddToScheme(scheme))
	hc := newCountingTestCluster(clusterName, 1)

	objects := make([]client.Object, 0, 5)
	objects = append(objects, hc)
	pods := make([]corev1.Pod, 0, 2)
	for i, name := range []string{"hn-old", "hn-new"} {
		hn := existingHumioNode(name, clusterName, poolName)
		hn.CreationTimestamp = metav1.NewTime(time.Unix(int64(1_700_000_000+i*60), 0))
		pod := humioNodeOwnedPod("pod-"+name, clusterName, poolName, name)
		pod.UID = types.UID("uid-" + name)
		hn.Status.PodName = pod.Name
		objects = append(objects, hn, pod)
		pods = append(pods, *pod)
	}

	// The stale list returns each record as it was before the pass: old annotations, old resourceVersion.
	stale := true
	before := map[string]humiov1alpha1.HumioNode{}
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithStatusSubresource(&humiov1alpha1.HumioNode{}).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if err := c.List(ctx, list, opts...); err != nil {
					return err
				}
				if hns, ok := list.(*humiov1alpha1.HumioNodeList); ok && stale {
					for idx := range hns.Items {
						if old, seen := before[hns.Items[idx].Name]; seen {
							hns.Items[idx].Annotations = old.Annotations
							hns.Items[idx].ResourceVersion = old.ResourceVersion
						}
					}
				}
				return nil
			},
		}).Build()
	var stored humiov1alpha1.HumioNodeList
	assert.NoError(t, fakeClient.List(context.Background(), &stored))
	for _, hn := range stored.Items {
		before[hn.Name] = hn
	}
	reconciler := &HumioClusterReconciler{Client: fakeClient, Log: logr.Discard()}
	hnp := NewHumioNodeManagerFromHumioCluster(hc)

	// Only the newest node's pod is out of date.
	assert.NoError(t, reconciler.replaceMismatchedPods(context.Background(), hc, hnp, pods[1:], 1))
	var granted humiov1alpha1.HumioNode
	assert.NoError(t, fakeClient.Get(context.Background(), client.ObjectKey{Namespace: testClusterNamespace, Name: "hn-new"}, &granted))
	assert.Equal(t, "pod-hn-new", granted.Annotations[ReplacePodAnnotation], "the newest node must be asked first")

	_, err := reconciler.ensureSurplusHumioNodesDeleted(context.Background(), hc, hnp)
	assert.NoError(t, err)
	stale = false

	getErr := fakeClient.Get(context.Background(), client.ObjectKey{Namespace: testClusterNamespace, Name: "hn-new"}, &granted)
	assert.NoError(t, getErr, "the node asked to replace its pod must not be removed in the same pass")
}
