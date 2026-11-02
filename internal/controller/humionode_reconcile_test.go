package controller

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	"github.com/humio/humio-operator/internal/kubernetes"
)

func humioNodeReconcileScheme(t *testing.T) *runtime.Scheme {
	scheme := runtime.NewScheme()
	require.NoError(t, humiov1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	return scheme
}

func reconcileHumioNode(c client.Client, name string) (ctrl.Result, error) {
	reconciler := &HumioNodeReconciler{Client: c, BaseLogger: logr.Discard(), Log: logr.Discard()}
	return reconciler.Reconcile(context.Background(),
		ctrl.Request{NamespacedName: types.NamespacedName{Namespace: testClusterNamespace, Name: name}})
}

// A HumioNode that is being deleted waits for the garbage collector. If its pod has gone, a
// reconcile must not build a new one. That pod would take the freed disk and start the removed
// LogScale node again.
//
// The pod build also fails in a fake client, because there is no bootstrap token. So "no pod"
// alone passes without the guard. The check is that the reconcile returns no error.
func TestHumioNodeBeingDeletedGetsNoNewPod(t *testing.T) {
	hc := newCountingTestCluster("humiocluster", 1)
	hn := existingHumioNode("cr-leaving", "humiocluster", "humiocluster")
	hn.UID = types.UID("cr-leaving-uid")
	now := metav1.NewTime(time.Unix(1_700_000_000, 0))
	hn.DeletionTimestamp = &now
	hn.Finalizers = []string{metav1.FinalizerDeleteDependents}
	c := fake.NewClientBuilder().WithScheme(humioNodeReconcileScheme(t)).
		WithObjects(hc, hn).WithStatusSubresource(&humiov1alpha1.HumioNode{}).Build()

	result, err := reconcileHumioNode(c, "cr-leaving")

	require.NoError(t, err, "a HumioNode being deleted must not try to build a pod")
	assert.True(t, result.IsZero(), "the garbage collector ends it; no requeue is needed")
	pods, err := kubernetes.ListPods(context.Background(), c, testClusterNamespace,
		client.MatchingLabels{kubernetes.HumioNodeLabelName: "cr-leaving"})
	require.NoError(t, err)
	assert.Empty(t, pods)
}

// A HumioNode that names a missing HumioCluster waits, as one that names a missing pool does.
// It must not return an error on every retry.
func TestHumioNodeWithMissingClusterWaitsQuietly(t *testing.T) {
	hn := existingHumioNode("cr-orphan", "no-such-cluster", "no-such-cluster")
	// The lifecycle finalizer is already present, so this reconcile goes past the step that adds it.
	hn.Finalizers = []string{HumioNodeFinalizer}
	c := fake.NewClientBuilder().WithScheme(humioNodeReconcileScheme(t)).
		WithObjects(hn).WithStatusSubresource(&humiov1alpha1.HumioNode{}).Build()

	_, err := reconcileHumioNode(c, "cr-orphan")

	require.NoError(t, err, "a missing HumioCluster is a condition to wait on, not an error")
	var updated humiov1alpha1.HumioNode
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(hn), &updated))
	assert.Equal(t, humiov1alpha1.HumioNodePhaseProvisioning, updated.Status.Phase)
}
