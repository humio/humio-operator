package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	"github.com/humio/humio-operator/internal/kubernetes"
)

// A pool removed from the spec is emptied through a temporary pool that asks for zero nodes. Its
// HumioNodes go first, one at a time, each with its own eviction strategy. These tests drive the
// removal loop with that temporary pool.

const (
	orphanTestCluster = "humiocluster"
	orphanTestPool    = "humiocluster-gone"
)

func orphanTestScheme(t *testing.T) *runtime.Scheme {
	scheme := runtime.NewScheme()
	require.NoError(t, humiov1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	return scheme
}

func orphanDescriptor(t *testing.T, hc *humiov1alpha1.HumioCluster) *HumioNodePool {
	descriptor, err := buildEphemeralDescriptor(hc, orphanTestPool)
	require.NoError(t, err)
	require.Equal(t, orphanTestPool, descriptor.GetNodePoolName())
	return descriptor
}

func liveHumioNodeNames(t *testing.T, c client.Client) map[string]bool {
	found, err := kubernetes.ListHumioNodes(context.Background(), c, testClusterNamespace,
		kubernetes.LabelsForHumioNode(orphanTestCluster, orphanTestPool))
	require.NoError(t, err)
	names := map[string]bool{}
	for idx := range found {
		if found[idx].DeletionTimestamp == nil {
			names[found[idx].Name] = true
		}
	}
	return names
}

func TestOrphanedPoolHumioNodesAreRemovedNewestFirstOneAtATime(t *testing.T) {
	for _, flagOn := range []bool{true, false} {
		t.Run(fmt.Sprintf("enableHumioNodeCRs=%v", flagOn), func(t *testing.T) {
			hc := newCountingTestCluster(orphanTestCluster, 1)
			hc.Spec.OperatorFeatureFlags.EnableHumioNodeCRs = flagOn
			fakeClient := fake.NewClientBuilder().WithScheme(orphanTestScheme(t)).WithObjects(
				hc,
				humioNodeAged("cr-old", orphanTestPool, 30),
				humioNodeAged("cr-mid", orphanTestPool, 20),
				humioNodeAged("cr-new", orphanTestPool, 10),
				legacyPod("legacy-0", orphanTestCluster, orphanTestPool),
			).Build()
			reconciler := &HumioClusterReconciler{Client: fakeClient, Log: logr.Discard()}

			_, err := reconciler.ensureSurplusHumioNodesDeleted(context.Background(), hc, orphanDescriptor(t, hc))
			require.NoError(t, err)

			assert.Equal(t, map[string]bool{"cr-old": true, "cr-mid": true}, liveHumioNodeNames(t, fakeClient),
				"exactly the newest HumioNode of the removed pool must go, whatever the flag says")
			var pod corev1.Pod
			assert.NoError(t, fakeClient.Get(context.Background(),
				client.ObjectKey{Namespace: testClusterNamespace, Name: "legacy-0"}, &pod),
				"the removal loop must not touch a legacy pod")
		})
	}
}

// Three live HumioNodes, not one. With one, the terminating node already covers the whole surplus
// and the assertion passes with no throttle at all.
func TestOrphanedPoolWaitsWhileAHumioNodeTerminates(t *testing.T) {
	hc := newCountingTestCluster(orphanTestCluster, 1)
	terminating := existingHumioNode("cr-leaving", orphanTestCluster, orphanTestPool)
	now := metav1.NewTime(time.Unix(1_700_000_000, 0))
	terminating.DeletionTimestamp = &now
	terminating.Finalizers = []string{HumioNodeFinalizer}
	fakeClient := fake.NewClientBuilder().WithScheme(orphanTestScheme(t)).WithObjects(
		hc,
		existingHumioNode("cr-a", orphanTestCluster, orphanTestPool),
		existingHumioNode("cr-b", orphanTestCluster, orphanTestPool),
		existingHumioNode("cr-c", orphanTestCluster, orphanTestPool),
		terminating,
	).Build()
	reconciler := &HumioClusterReconciler{Client: fakeClient, Log: logr.Discard()}

	result, err := reconciler.ensureSurplusHumioNodesDeleted(context.Background(), hc, orphanDescriptor(t, hc))
	require.NoError(t, err)
	assert.True(t, result.IsZero(), "a wait must not stop the rest of the cluster's reconcile")
	assert.Len(t, liveHumioNodeNames(t, fakeClient), 3, "no second removal may start while one runs")
}

// A removed pool can never grant a replacement: the HumioNode refuses to delete a pod it could not
// build again. So the removal loop must not pass over a node that holds a request there, or the
// pool never empties.
func TestOrphanedPoolRemovesAHumioNodeThatHoldsAReplacementRequest(t *testing.T) {
	hc := newCountingTestCluster(orphanTestCluster, 1)
	requesting := humioNodeAged("cr-new", orphanTestPool, 10)
	requesting.Annotations = map[string]string{ReplacePodAnnotation: "cr-new-pod"}
	fakeClient := fake.NewClientBuilder().WithScheme(orphanTestScheme(t)).WithObjects(
		hc,
		humioNodeAged("cr-old", orphanTestPool, 30),
		requesting,
	).Build()
	reconciler := &HumioClusterReconciler{Client: fakeClient, Log: logr.Discard()}

	_, err := reconciler.ensureSurplusHumioNodesDeleted(context.Background(), hc, orphanDescriptor(t, hc))
	require.NoError(t, err)

	assert.Equal(t, map[string]bool{"cr-old": true}, liveHumioNodeNames(t, fakeClient),
		"in a removed pool, the newest HumioNode goes even when it holds a replacement request")
}

// The rule above is for removed pools only. In a pool that is still in the spec, a stuck
// replacement must not be removed in the middle of its restart.
func TestPoolInSpecStillPassesOverAHumioNodeThatHoldsAReplacementRequest(t *testing.T) {
	hc := newCountingTestCluster(orphanTestCluster, 1)
	requesting := humioNodeAged("cr-new", orphanTestCluster, 10)
	requesting.Annotations = map[string]string{ReplacePodAnnotation: "cr-new-pod"}
	fakeClient := fake.NewClientBuilder().WithScheme(orphanTestScheme(t)).WithObjects(
		hc,
		humioNodeAged("cr-old", orphanTestCluster, 30),
		requesting,
	).Build()
	reconciler := &HumioClusterReconciler{Client: fakeClient, Log: logr.Discard()}

	_, err := reconciler.ensureSurplusHumioNodesDeleted(context.Background(), hc, NewHumioNodeManagerFromHumioCluster(hc))
	require.NoError(t, err)

	var hn humiov1alpha1.HumioNode
	require.NoError(t, fakeClient.Get(context.Background(),
		client.ObjectKey{Namespace: testClusterNamespace, Name: "cr-new"}, &hn))
	assert.Nil(t, hn.DeletionTimestamp, "a pool in the spec must pass over a node that is replacing its pod")
}

// A removed pool whose pods are all gone can still hold HumioNodes. If detection reads only pods,
// those HumioNodes stay, and the pool's resources are cleaned up while they remain.
func TestDetectOrphanedPoolsFindsAPoolThatHoldsOnlyHumioNodes(t *testing.T) {
	hc := newCountingTestCluster(orphanTestCluster, 1)
	humioNodes := []humiov1alpha1.HumioNode{
		*existingHumioNode("cr-gone", orphanTestCluster, orphanTestPool),
		*existingHumioNode("cr-kept", orphanTestCluster, orphanTestCluster),
	}

	orphans := detectOrphanedPools(hc, nil, humioNodes...)

	assert.Equal(t, []string{orphanTestPool}, orphans,
		"a removed pool must be found from its HumioNodes, and a pool in the spec must not")
	assert.Empty(t, poolsReadyForCleanup([]string{orphanTestPool}, orphans),
		"a removed pool is not ready for resource cleanup while it holds HumioNodes")
}

// A removed pool that holds only HumioNodes loses one HumioNode in each step.
// processDownscaling then returns before it needs LogScale, because the pool has no pod to evict.
func TestEmptyOrphanedPoolRemovesOneHumioNodePerStep(t *testing.T) {
	hc := newCountingTestCluster(orphanTestCluster, 1)
	fakeClient := fake.NewClientBuilder().WithScheme(orphanTestScheme(t)).WithObjects(
		hc,
		humioNodeAged("cr-old", orphanTestPool, 30),
		humioNodeAged("cr-mid", orphanTestPool, 20),
		humioNodeAged("cr-new", orphanTestPool, 10),
	).Build()
	reconciler := &HumioClusterReconciler{Client: fakeClient, Log: logr.Discard()}

	reconciler.emptyOrphanedPool(context.Background(), hc, orphanDescriptor(t, hc), reconcile.Request{})
	assert.Equal(t, map[string]bool{"cr-old": true, "cr-mid": true}, liveHumioNodeNames(t, fakeClient))

	reconciler.emptyOrphanedPool(context.Background(), hc, orphanDescriptor(t, hc), reconcile.Request{})
	reconciler.emptyOrphanedPool(context.Background(), hc, orphanDescriptor(t, hc), reconcile.Request{})
	assert.Empty(t, liveHumioNodeNames(t, fakeClient), "three steps must empty a pool of three HumioNodes")
}
