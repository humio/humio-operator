package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr"
	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/humio/humio-operator/internal/kubernetes"
)

func TestEnsureEmptyNodePoolHasNoPods_NoOp_WhenCountAboveZero(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = humiov1alpha1.AddToScheme(scheme)

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := &HumioClusterReconciler{Client: fakeClient, Log: logr.Discard()}

	hnp := &HumioNodePool{
		namespace:   "default",
		clusterName: "test-cluster",
		humioNodeConfig: humiov1alpha1.HumioNodeConfig{
			NodeCount: ptr.To(int32(3)),
		},
	}

	result, err := r.ensureEmptyNodePoolHasNoPods(context.Background(), hnp)
	require.NoError(t, err)
	assert.Equal(t, reconcile.Result{}, result)
}

func TestEnsureEmptyNodePoolHasNoPods_NoOp_WhenNoPods(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = humiov1alpha1.AddToScheme(scheme)

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := &HumioClusterReconciler{Client: fakeClient, Log: logr.Discard()}

	hnp := &HumioNodePool{
		namespace:   "default",
		clusterName: "test-cluster",
		humioNodeConfig: humiov1alpha1.HumioNodeConfig{
			NodeCount: ptr.To(int32(0)),
		},
	}

	result, err := r.ensureEmptyNodePoolHasNoPods(context.Background(), hnp)
	require.NoError(t, err)
	assert.Equal(t, reconcile.Result{}, result)
}

func TestEnsureEmptyNodePoolHasNoPods_DeletesNewestPod(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = humiov1alpha1.AddToScheme(scheme)

	now := time.Now()
	labels := map[string]string{
		"app.kubernetes.io/instance":   "test-cluster",
		"app.kubernetes.io/managed-by": "humio-operator",
		"app.kubernetes.io/name":       "humio",
		"humio.com/node-pool":          "test-cluster",
	}

	oldPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "pod-old",
			Namespace:         "default",
			Labels:            labels,
			CreationTimestamp: metav1.NewTime(now.Add(-10 * time.Minute)),
		},
	}
	newPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "pod-new",
			Namespace:         "default",
			Labels:            labels,
			CreationTimestamp: metav1.NewTime(now),
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(oldPod, newPod).Build()
	r := &HumioClusterReconciler{Client: fakeClient, Log: logr.Discard()}

	hnp := &HumioNodePool{
		namespace:   "default",
		clusterName: "test-cluster",
		humioNodeConfig: humiov1alpha1.HumioNodeConfig{
			NodeCount: ptr.To(int32(0)),
		},
	}

	result, err := r.ensureEmptyNodePoolHasNoPods(context.Background(), hnp)
	require.NoError(t, err)
	assert.NotEqual(t, reconcile.Result{}, result, "should requeue after deleting a pod")

	var remaining corev1.PodList
	require.NoError(t, fakeClient.List(context.Background(), &remaining, client.InNamespace("default")))
	require.Len(t, remaining.Items, 1, "one pod should remain")
	assert.Equal(t, "pod-old", remaining.Items[0].Name, "oldest pod should survive")
}

func TestEnsureEmptyNodePoolHasNoPods_SkipsAlreadyDeleting(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = humiov1alpha1.AddToScheme(scheme)

	now := time.Now()
	deletionTime := metav1.NewTime(now)
	labels := map[string]string{
		"app.kubernetes.io/instance":   "test-cluster",
		"app.kubernetes.io/managed-by": "humio-operator",
		"app.kubernetes.io/name":       "humio",
		"humio.com/node-pool":          "test-cluster",
	}

	deletingPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "pod-deleting",
			Namespace:         "default",
			Labels:            labels,
			CreationTimestamp: metav1.NewTime(now),
			DeletionTimestamp: &deletionTime,
			Finalizers:        []string{"test-finalizer"},
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(deletingPod).Build()
	r := &HumioClusterReconciler{Client: fakeClient, Log: logr.Discard()}

	hnp := &HumioNodePool{
		namespace:   "default",
		clusterName: "test-cluster",
		humioNodeConfig: humiov1alpha1.HumioNodeConfig{
			NodeCount: ptr.To(int32(0)),
		},
	}

	result, err := r.ensureEmptyNodePoolHasNoPods(context.Background(), hnp)
	require.NoError(t, err)
	assert.Equal(t, reconcile.Result{}, result, "should be no-op when all pods are already deleting")
}

func TestEnsureEmptyNodePoolHasNoPods_NoOp_WhenAutoscalingTransientZero(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = humiov1alpha1.AddToScheme(scheme)

	labels := map[string]string{
		"app.kubernetes.io/instance":   "test-cluster",
		"app.kubernetes.io/managed-by": "humio-operator",
		"app.kubernetes.io/name":       "humio",
		"humio.com/node-pool":          "test-cluster",
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pod-0",
			Namespace: "default",
			Labels:    labels,
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod).Build()
	r := &HumioClusterReconciler{Client: fakeClient, Log: logr.Discard()}

	hnp := &HumioNodePool{
		namespace:   "default",
		clusterName: "test-cluster",
		humioNodeConfig: humiov1alpha1.HumioNodeConfig{
			Autoscaling: &humiov1alpha1.AutoscalingSpec{
				MinReplicas: ptr.To(int32(0)),
				MaxReplicas: 5,
			},
		},
		statusDesiredReplicas: 0,
	}

	result, err := r.ensureEmptyNodePoolHasNoPods(context.Background(), hnp)
	require.NoError(t, err)
	assert.Equal(t, reconcile.Result{}, result, "should not delete pods from autoscaling pool with transient zero")

	var remaining corev1.PodList
	require.NoError(t, fakeClient.List(context.Background(), &remaining, client.InNamespace("default")))
	assert.Len(t, remaining.Items, 1, "pod must survive — autoscaling pool should never trigger fallback deletion")
}

func TestEnsureEmptyNodePoolHasNoPods_NoOp_WhenDownscalingEnabled(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = humiov1alpha1.AddToScheme(scheme)

	labels := map[string]string{
		"app.kubernetes.io/instance":   "test-cluster",
		"app.kubernetes.io/managed-by": "humio-operator",
		"app.kubernetes.io/name":       "humio",
		"humio.com/node-pool":          "test-cluster",
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pod-0",
			Namespace: "default",
			Labels:    labels,
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod).Build()
	r := &HumioClusterReconciler{Client: fakeClient, Log: logr.Discard()}

	hnp := &HumioNodePool{
		namespace:   "default",
		clusterName: "test-cluster",
		humioNodeConfig: humiov1alpha1.HumioNodeConfig{
			NodeCount: ptr.To(int32(0)),
			Image:     "humio/humio-core:1.175.0",
		},
		enableDownscalingFeature: true,
	}

	result, err := r.ensureEmptyNodePoolHasNoPods(context.Background(), hnp)
	require.NoError(t, err)
	assert.Equal(t, reconcile.Result{}, result, "should defer to processDownscaling when downscaling is enabled")

	var remaining corev1.PodList
	require.NoError(t, fakeClient.List(context.Background(), &remaining, client.InNamespace("default")))
	assert.Len(t, remaining.Items, 1, "pod must survive — processDownscaling handles eviction")
}

// TestHasNoUnusedNodePoolStatusKeepsZeroCountPool checks both outcomes of hasNoUnusedNodePoolStatus.
// If it strips the status entry of a zero-count pool, the next reconcile adds the entry again.
func TestHasNoUnusedNodePoolStatusKeepsZeroCountPool(t *testing.T) {
	reconciler := &HumioClusterReconciler{Log: logr.Discard()}

	hc := &humiov1alpha1.HumioCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "humiocluster", Namespace: testClusterNamespace},
		Spec: humiov1alpha1.HumioClusterSpec{
			HumioNodeConfig: humiov1alpha1.HumioNodeConfig{NodeCount: ptr.To(int32(2))},
			NodePools: []humiov1alpha1.HumioNodePoolSpec{{
				Name:            "ingest-only",
				HumioNodeConfig: humiov1alpha1.HumioNodeConfig{NodeCount: ptr.To(int32(0))},
			}},
		},
	}

	pools := getHumioNodePoolManagers(hc)

	t.Run("a pool configured with zero nodes keeps its status entry", func(t *testing.T) {
		hc.Status.NodePoolStatus = []humiov1alpha1.HumioNodePoolStatus{
			{Name: "humiocluster", State: humiov1alpha1.HumioClusterStateRunning},
			{Name: "humiocluster-ingest-only", State: humiov1alpha1.HumioClusterStateRunning},
		}

		ok, _ := reconciler.hasNoUnusedNodePoolStatus(hc, &pools)
		assert.True(t, ok,
			"a pool present in spec.nodePools is configured, so its status entry must survive "+
				"a node count of zero; stripping it forges the revision reset that storms")
	})

	t.Run("a pool absent from the spec still loses its status entry", func(t *testing.T) {
		// Without this removal the status list grows without limit.
		hc.Status.NodePoolStatus = []humiov1alpha1.HumioNodePoolStatus{
			{Name: "humiocluster", State: humiov1alpha1.HumioClusterStateRunning},
			{Name: "humiocluster-deleted-pool", State: humiov1alpha1.HumioClusterStateRunning},
		}

		ok, idx := reconciler.hasNoUnusedNodePoolStatus(hc, &pools)
		assert.False(t, ok, "a pool no longer in the spec must be reported for cleanup")
		assert.Equal(t, "humiocluster-deleted-pool", hc.Status.NodePoolStatus[idx].Name,
			"the reported index must point at the unconfigured pool, not a valid one")
	})
}

// TestEnsureEmptyNodePoolHasNoPods drives a pool to a stable state and counts the pods left.
// It leaves the pods of a HumioNode to their CR. Otherwise the HumioNode reconciler builds each
// deleted pod again while its CR exists.
func TestEnsureEmptyNodePoolHasNoPods(t *testing.T) {
	const clusterName = "humiocluster"
	const poolName = clusterName

	tests := []struct {
		name          string
		nodeCount     int32
		legacyPods    int
		adoptedPods   int
		wantPodsAfter int
		wantRequeue   bool
	}{
		{
			name:          "a pool at zero has its legacy pods deleted",
			nodeCount:     0,
			legacyPods:    2,
			wantPodsAfter: 0,
		},
		{
			name: "a pool with nodes is left entirely alone",
			// Without the nodeCount == 0 scope this would delete a pod that processDownscaling
			// must evict first.
			nodeCount:     2,
			legacyPods:    3,
			wantPodsAfter: 3,
		},
		{
			name: "HumioNode-owned pods are left to their CR's cascade",
			// A deletion here and the CR cascade would race. The HumioNode reconciler would build
			// the pod again before its CR is removed.
			nodeCount:     0,
			adoptedPods:   2,
			wantPodsAfter: 2,
		},
		{
			name:          "a mixed pool at zero loses only its legacy pods",
			nodeCount:     0,
			legacyPods:    2,
			adoptedPods:   1,
			wantPodsAfter: 1,
		},
		{
			name:          "an already-empty pool at zero is a no-op",
			nodeCount:     0,
			wantPodsAfter: 0,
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
			fakeClient := builder.Build()

			reconciler := &HumioClusterReconciler{Client: fakeClient, Log: logr.Discard()}
			hnp := NewHumioNodeManagerFromHumioCluster(hc)

			// Each reconcile deletes one pod, so repeat until the result is empty. The bound makes
			// the test fail if the loop never ends.
			var calls int
			for calls = 0; calls < 20; calls++ {
				result, err := reconciler.ensureEmptyNodePoolHasNoPods(context.Background(), hnp)
				assert.NoError(t, err)
				if result.IsZero() {
					break
				}
			}
			assert.Less(t, calls, 20, "did not reach a stable state")

			pods, err := kubernetes.ListPods(context.Background(), fakeClient, testClusterNamespace,
				kubernetes.MatchingLabelsForHumioNodePool(clusterName, poolName))
			assert.NoError(t, err)
			assert.Len(t, pods, tt.wantPodsAfter)
		})
	}
}

// The HumioNodes of an empty pool go first, and the legacy pods after them. A HumioNode may be
// draining, and a legacy pod deleted here gets no drain at all. Delete both kinds together, and the
// pool loses nodes faster than LogScale can move their data.
func TestEnsureEmptyNodePoolHasNoPodsWaitsForHumioNodes(t *testing.T) {
	const clusterName = "humiocluster"
	now := metav1.NewTime(time.Unix(1_700_000_000, 0))

	for _, live := range []bool{true, false} {
		name := "a terminating HumioNode holds the legacy pods back"
		if live {
			name = "a live HumioNode holds the legacy pods back"
		}
		t.Run(name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			assert.NoError(t, humiov1alpha1.AddToScheme(scheme))
			assert.NoError(t, corev1.AddToScheme(scheme))

			hc := newCountingTestCluster(clusterName, 0)
			record := existingHumioNode("cr-draining", clusterName, clusterName)
			if !live {
				record.DeletionTimestamp = &now
				record.Finalizers = []string{HumioNodeFinalizer}
			}
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(hc, record, legacyPod("legacy-a", clusterName, clusterName)).Build()

			reconciler := &HumioClusterReconciler{Client: fakeClient, Log: logr.Discard()}
			_, err := reconciler.ensureEmptyNodePoolHasNoPods(context.Background(),
				NewHumioNodeManagerFromHumioCluster(hc))
			assert.NoError(t, err)

			var pod corev1.Pod
			assert.NoError(t, fakeClient.Get(context.Background(),
				client.ObjectKey{Namespace: testClusterNamespace, Name: "legacy-a"}, &pod),
				"the legacy pod must wait until the pool holds no HumioNode")
		})
	}
}
