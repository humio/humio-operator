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
	"errors"
	"fmt"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	"github.com/humio/humio-operator/internal/api/humiographql"
	"github.com/humio/humio-operator/internal/helpers"
	"github.com/humio/humio-operator/internal/humio"
	"github.com/humio/humio-operator/internal/kubernetes"
)

// The Drain strategy asks LogScale to move a node's data away. It waits until LogScale reports the node safe,
// then removes the pod and unregisters the node.
//
// These are plain go test functions. Other files in this package call RunSpecs, so run them by name.

const drainTestPodName = "humiocluster-core-drain"

// newDrainTestReconciler returns a HumioNodeReconciler with one terminating HumioNode and its pod.
//
// The CR has a finalizer and a deletion timestamp. Without the finalizer the fake client drops the object at once.
func newDrainTestReconciler(t *testing.T, hn *humiov1alpha1.HumioNode,
	withPod bool) (*HumioNodeReconciler, client.Client, *humio.MockClientConfig) {
	t.Helper()

	scheme := runtime.NewScheme()
	assert.NoError(t, humiov1alpha1.AddToScheme(scheme))
	assert.NoError(t, corev1.AddToScheme(scheme))

	hc := &humiov1alpha1.HumioCluster{
		ObjectMeta: metav1.ObjectMeta{Name: hn.Spec.ClusterName, Namespace: hn.Namespace},
	}
	adminToken := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s-%s", hn.Spec.ClusterName, kubernetes.ServiceTokenSecretNameSuffix),
			Namespace: hn.Namespace,
		},
		Data: map[string][]byte{"token": []byte("test-token")},
	}

	objects := []client.Object{hn, hc, adminToken}
	if withPod {
		// findOwnedPod needs the humio.com/humionode label and an owner reference with the CR's UID.
		// A pod without both reads as absent, and the drain takes the "pod vanished" branch.
		objects = append(objects, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      drainTestPodName,
				Namespace: hn.Namespace,
				Labels:    map[string]string{kubernetes.HumioNodeLabelName: hn.Name},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: humiov1alpha1.GroupVersion.String(),
					Kind:       "HumioNode",
					Name:       hn.Name,
					UID:        hn.UID,
				}},
			},
		})
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(objects...).
		WithStatusSubresource(&humiov1alpha1.HumioNode{}).
		Build()

	mockClient := humio.NewMockClient()
	return &HumioNodeReconciler{
		Client:      fakeClient,
		BaseLogger:  logr.Discard(),
		Log:         logr.Discard(),
		HumioClient: mockClient,
	}, fakeClient, mockClient
}

// newDrainingHumioNode returns a terminating HumioNode set to Drain, with its node ID already resolved.
func newDrainingHumioNode(name string, nodeID int32) *humiov1alpha1.HumioNode {
	now := metav1.Now()
	hn := &humiov1alpha1.HumioNode{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         testClusterNamespace,
			DeletionTimestamp: &now,
			Finalizers:        []string{HumioNodeFinalizer},
			// Set the UID explicitly: findOwnedPod matches the pod's owner reference against it.
			UID: types.UID("uid-" + name),
		},
		Spec: humiov1alpha1.HumioNodeSpec{
			ClusterName:      "humiocluster",
			NodePoolName:     "humiocluster",
			EvictionStrategy: humiov1alpha1.HumioNodeEvictionStrategyDrain,
		},
	}
	hn.Status.NodeID = nodeID
	hn.Status.PodName = drainTestPodName
	return hn
}

// TestDrainMarksTheNodeForEvictionOnce checks that the drain sends the mark only once.
//
// The drain polls until the node is safe. A mark on every poll means one needless LogScale write for each poll.
// The nil check on drainStartedAt limits it.
func TestDrainMarksTheNodeForEvictionOnce(t *testing.T) {
	const nodeID = 11
	hn := newDrainingHumioNode("humionode-mark", nodeID)
	reconciler, fakeClient, mockClient := newDrainTestReconciler(t, hn, true)

	mockClient.Eviction.Nodes = []humiographql.GetClusterClusterNodesClusterNode{{Id: nodeID}}
	// The node is not safe yet, so the drain must wait.
	mockClient.Eviction.CanBeSafelyUnregistered = false

	_, err := reconciler.reconcileDrain(context.Background(), hn)
	assert.NoError(t, err)

	assert.Equal(t, []humio.EvictionCall{{Vhost: nodeID, IsBeingEvicted: true}},
		mockClient.Eviction.SetIsBeingEvictedCalls,
		"the first pass must mark the node for eviction")

	// Store the start of the wait in status, or an operator restart starts it again from zero.
	var afterFirst humiov1alpha1.HumioNode
	assert.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(hn), &afterFirst))
	assert.Equal(t, humiov1alpha1.HumioNodePhaseRemoving, afterFirst.Status.Phase)
	assert.NotNil(t, afterFirst.Status.DrainStartedAt, "the wait must be anchored in status")

	// Second pass. Nothing changed, so no second mark may go out.
	_, err = reconciler.reconcileDrain(context.Background(), &afterFirst)
	assert.NoError(t, err)
	assert.Len(t, mockClient.Eviction.SetIsBeingEvictedCalls, 1,
		"a node already marked must not be marked again on every poll")
}

// TestDrainWaitsWhileTheNodeIsNotSafe checks that the pod and the finalizer stay.
//
// The drain returns a requeue. It must not block: the HumioNode reconciler has one worker, and a block stops every other removal.
func TestDrainWaitsWhileTheNodeIsNotSafe(t *testing.T) {
	const nodeID = 12
	hn := newDrainingHumioNode("humionode-wait", nodeID)
	reconciler, fakeClient, mockClient := newDrainTestReconciler(t, hn, true)

	mockClient.Eviction.Nodes = []humiographql.GetClusterClusterNodesClusterNode{{Id: nodeID}}
	mockClient.Eviction.CanBeSafelyUnregistered = false

	result, err := reconciler.reconcileDrain(context.Background(), hn)
	assert.NoError(t, err)
	assert.NotZero(t, result.RequeueAfter, "the wait must requeue rather than block the single worker")

	var pod corev1.Pod
	assert.NoError(t, fakeClient.Get(context.Background(),
		client.ObjectKey{Namespace: hn.Namespace, Name: drainTestPodName}, &pod))
	assert.Nil(t, pod.DeletionTimestamp, "the pod must serve traffic until the handoff finishes")

	var updated humiov1alpha1.HumioNode
	assert.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(hn), &updated))
	assert.Contains(t, updated.GetFinalizers(), HumioNodeFinalizer,
		"releasing here would let the pod die mid-handoff")
	assert.Empty(t, mockClient.Eviction.UnregisteredVhosts,
		"a node that is not safe must never be unregistered")
}

// TestDrainDeletesThePodOnceTheNodeIsSafe checks the step that ends the wait.
//
// The phase moves to Unregistering before the pod is deleted. After the pod is gone, a finished handoff and an
// unfinished one look the same. Only the stored phase tells them apart after an operator restart.
func TestDrainDeletesThePodOnceTheNodeIsSafe(t *testing.T) {
	const nodeID = 13
	hn := newDrainingHumioNode("humionode-safe", nodeID)
	reconciler, fakeClient, mockClient := newDrainTestReconciler(t, hn, true)

	mockClient.Eviction.Nodes = []humiographql.GetClusterClusterNodesClusterNode{{Id: nodeID}}
	mockClient.Eviction.CanBeSafelyUnregistered = true

	_, err := reconciler.reconcileDrain(context.Background(), hn)
	assert.NoError(t, err)

	var updated humiov1alpha1.HumioNode
	assert.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(hn), &updated))
	assert.Equal(t, humiov1alpha1.HumioNodePhaseUnregistering, updated.Status.Phase,
		"the phase must record that the handoff finished, or a restart cannot tell")

	var pod corev1.Pod
	err = fakeClient.Get(context.Background(),
		client.ObjectKey{Namespace: hn.Namespace, Name: drainTestPodName}, &pod)
	assert.True(t, err != nil || pod.DeletionTimestamp != nil, "the pod must be deleted")

	// Not yet. The unregister waits until the pod is seen gone.
	assert.Empty(t, mockClient.Eviction.UnregisteredVhosts,
		"unregistering while the pod still runs tells LogScale the node left before it did")
	assert.Contains(t, updated.GetFinalizers(), HumioNodeFinalizer)
}

// TestDrainUnregistersBeforeReleasingTheFinalizer checks the order that makes a retry possible.
//
// Releasing the last finalizer on a terminating CR removes the CR. Unregister after that, and a failure has no record to retry from.
// The node then stays in the LogScale list for ever.
func TestDrainUnregistersBeforeReleasingTheFinalizer(t *testing.T) {
	const nodeID = 14
	hn := newDrainingHumioNode("humionode-unregister", nodeID)
	hn.Status.Phase = humiov1alpha1.HumioNodePhaseUnregistering
	reconciler, fakeClient, mockClient := newDrainTestReconciler(t, hn, false)

	mockClient.Eviction.Nodes = []humiographql.GetClusterClusterNodesClusterNode{{Id: nodeID}}
	mockClient.Eviction.CanBeSafelyUnregistered = true
	// unregisterNode refuses to unregister a node that it thinks is still up.
	mockClient.Eviction.IsAlive = false

	_, err := reconciler.reconcileDrain(context.Background(), hn)
	assert.NoError(t, err)

	assert.Equal(t, []int{nodeID}, mockClient.Eviction.UnregisteredVhosts,
		"the node must be unregistered, or LogScale keeps it in the cluster for ever")

	var updated humiov1alpha1.HumioNode
	err = fakeClient.Get(context.Background(), client.ObjectKeyFromObject(hn), &updated)
	assert.True(t, err != nil || !helpers.ContainsElement(updated.GetFinalizers(), HumioNodeFinalizer),
		"the finalizer must be released after the unregister succeeded")
}

// TestDrainKeepsTheCRWhenTheUnregisterFails checks the order of unregister and release.
//
// When everything works, both orders end with the node unregistered and the finalizer gone.
// Only a failing unregister shows the difference.
//
// If the finalizer goes first, the CR is removed and a failed unregister has nothing to retry from.
func TestDrainKeepsTheCRWhenTheUnregisterFails(t *testing.T) {
	const nodeID = 17
	hn := newDrainingHumioNode("humionode-retry", nodeID)
	hn.Status.Phase = humiov1alpha1.HumioNodePhaseUnregistering
	reconciler, fakeClient, mockClient := newDrainTestReconciler(t, hn, false)

	mockClient.Eviction.Nodes = []humiographql.GetClusterClusterNodesClusterNode{{Id: nodeID}}
	mockClient.Eviction.IsAlive = false
	mockClient.Eviction.UnregisterError = errors.New("LogScale is unreachable")

	_, err := reconciler.reconcileDrain(context.Background(), hn)
	assert.Error(t, err, "a failed unregister must surface, so the reconcile is retried")

	var updated humiov1alpha1.HumioNode
	assert.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(hn), &updated),
		"the CR must still exist: it is the only record that this node needs unregistering")
	assert.Contains(t, updated.GetFinalizers(), HumioNodeFinalizer,
		"the finalizer must still be held, or nothing will ever retry the unregister")
}

// TestDrainSurvivesARestartAfterTheHandoffFinished checks why the Unregistering phase is stored.
//
// The pod is gone and the phase says the node was safe. A new operator process remembers nothing,
// so only the stored phase tells it to unregister.
func TestDrainSurvivesARestartAfterTheHandoffFinished(t *testing.T) {
	const nodeID = 15
	hn := newDrainingHumioNode("humionode-restart", nodeID)
	hn.Status.Phase = humiov1alpha1.HumioNodePhaseUnregistering
	// No pod and no drainStartedAt: this process wrote neither.
	hn.Status.DrainStartedAt = nil
	reconciler, _, mockClient := newDrainTestReconciler(t, hn, false)

	mockClient.Eviction.Nodes = []humiographql.GetClusterClusterNodesClusterNode{{Id: nodeID}}
	mockClient.Eviction.IsAlive = false

	_, err := reconciler.reconcileDrain(context.Background(), hn)
	assert.NoError(t, err)

	assert.Equal(t, []int{nodeID}, mockClient.Eviction.UnregisteredVhosts,
		"a restart after the handoff must still unregister the node")
}

// TestDrainSkipsTheWaitWhenTheClusterIsBeingDeleted checks that a namespace deletion does not hang.
//
// Drain has no time limit. A node with the only copy of a segment never reports safe, so its finalizer stays,
// and Kubernetes will not delete a namespace that holds a finalizer. A teardown usually removes the operator too.
//
// Moving data protects nothing when every node goes, so the drain skips the wait.
// It sends nothing to LogScale: LogScale is going away, and a failed call would requeue.
func TestDrainSkipsTheWaitWhenTheClusterIsBeingDeleted(t *testing.T) {
	const nodeID = 18
	hn := newDrainingHumioNode("humionode-teardown", nodeID)
	reconciler, fakeClient, mockClient := newDrainTestReconciler(t, hn, true)

	// A node that would wait for ever: LogScale says it still holds data.
	mockClient.Eviction.Nodes = []humiographql.GetClusterClusterNodesClusterNode{{Id: nodeID}}
	mockClient.Eviction.CanBeSafelyUnregistered = false

	// The owning HumioCluster is being deleted. A finalizer keeps it listable, as the operator's own finalizer does.
	var hc humiov1alpha1.HumioCluster
	assert.NoError(t, fakeClient.Get(context.Background(),
		client.ObjectKey{Namespace: hn.Namespace, Name: hn.Spec.ClusterName}, &hc))
	hc.Finalizers = []string{"core.humio.com/finalizer"}
	assert.NoError(t, fakeClient.Update(context.Background(), &hc))
	assert.NoError(t, fakeClient.Delete(context.Background(), &hc))

	_, err := reconciler.reconcileDrain(context.Background(), hn)
	assert.NoError(t, err)

	var updated humiov1alpha1.HumioNode
	err = fakeClient.Get(context.Background(), client.ObjectKeyFromObject(hn), &updated)
	assert.True(t, err != nil || !helpers.ContainsElement(updated.GetFinalizers(), HumioNodeFinalizer),
		"the finalizer must go, or the namespace deletion never returns")

	var pod corev1.Pod
	perr := fakeClient.Get(context.Background(),
		client.ObjectKey{Namespace: hn.Namespace, Name: drainTestPodName}, &pod)
	assert.True(t, perr != nil || pod.DeletionTimestamp != nil,
		"the pod must still be deleted; only the WAIT is skipped")

	assert.Empty(t, mockClient.Eviction.SetIsBeingEvictedCalls,
		"a teardown must not ask a dying LogScale to move data")
	assert.Empty(t, mockClient.Eviction.UnregisteredVhosts,
		"a call to a dead address waits, then fails, and a failure here would requeue for ever")
}

// The pod was deleted while the node was still moving its data. The handoff cannot finish, so the wait ends.
// The node may hold the only copy of a segment, so do not unregister it.
// A node left in the list can be removed by hand. Lost data cannot be recovered.
func TestDrainDoesNotUnregisterWhenThePodVanishedMidHandoff(t *testing.T) {
	const nodeID = 16
	hn := newDrainingHumioNode("humionode-vanished", nodeID)
	// Removing, not Unregistering: the node never reported safe.
	hn.Status.Phase = humiov1alpha1.HumioNodePhaseRemoving
	reconciler, fakeClient, mockClient := newDrainTestReconciler(t, hn, false)

	mockClient.Eviction.Nodes = []humiographql.GetClusterClusterNodesClusterNode{{Id: nodeID}}
	mockClient.Eviction.IsAlive = false

	_, err := reconciler.reconcileDrain(context.Background(), hn)
	assert.NoError(t, err)

	assert.Empty(t, mockClient.Eviction.UnregisteredVhosts,
		"the handoff never finished, so unregistering would report data as gone when it may not be")

	var updated humiov1alpha1.HumioNode
	err = fakeClient.Get(context.Background(), client.ObjectKeyFromObject(hn), &updated)
	assert.True(t, err != nil || !helpers.ContainsElement(updated.GetFinalizers(), HumioNodeFinalizer),
		"the wait must end: the pod cannot come back, so the handoff can never finish")
}

// TestDrainSkipsTheWaitWhenTheClusterHasAlreadyGone covers the usual end of a teardown.
//
// The HumioCluster object can leave before its nodes. A missing cluster must not read as healthy.
// Otherwise each node waits for a LogScale that is gone, and the namespace deletion never returns.
// Every other test in this file gives the node an existing cluster, so none of them catches this.
func TestDrainSkipsTheWaitWhenTheClusterHasAlreadyGone(t *testing.T) {
	const nodeID = 19
	hn := newDrainingHumioNode("humionode-noclust", nodeID)
	reconciler, fakeClient, mockClient := newDrainTestReconciler(t, hn, true)

	mockClient.Eviction.Nodes = []humiographql.GetClusterClusterNodesClusterNode{{Id: nodeID}}
	mockClient.Eviction.CanBeSafelyUnregistered = false

	// Delete the cluster. It has no finalizer, so it goes at once.
	var hc humiov1alpha1.HumioCluster
	assert.NoError(t, fakeClient.Get(context.Background(),
		client.ObjectKey{Namespace: hn.Namespace, Name: hn.Spec.ClusterName}, &hc))
	assert.NoError(t, fakeClient.Delete(context.Background(), &hc))

	_, err := reconciler.reconcileDrain(context.Background(), hn)
	assert.NoError(t, err, "a missing cluster must not be an error: it is how a teardown ends")

	var updated humiov1alpha1.HumioNode
	err = fakeClient.Get(context.Background(), client.ObjectKeyFromObject(hn), &updated)
	assert.True(t, err != nil || !helpers.ContainsElement(updated.GetFinalizers(), HumioNodeFinalizer),
		"the finalizer must go, or the namespace deletion never returns")

	assert.Empty(t, mockClient.Eviction.SetIsBeingEvictedCalls,
		"there is no LogScale left to ask")
}

// TestDrainAsksLogScaleNothingWhileItsPodTerminates checks that a terminating pod causes no new calls.
//
// The reconciler watches its own pod. A terminating pod emits several status updates, and each one starts a reconcile.
// Without the check, each reconcile asks LogScale again, rewrites the phase and deletes the pod again.
// The writes collide and log errors on a healthy removal. The outcome is the same, so only the call counter shows the fault.
func TestDrainAsksLogScaleNothingWhileItsPodTerminates(t *testing.T) {
	const nodeID = 20
	hn := newDrainingHumioNode("humionode-settling", nodeID)
	// The drain decided the node was safe and deleted its pod. The phase is stored.
	// The pod is still there because it takes time to go.
	hn.Status.Phase = humiov1alpha1.HumioNodePhaseUnregistering
	reconciler, fakeClient, mockClient := newDrainTestReconciler(t, hn, true)
	markPodTerminating(t, fakeClient, hn.Namespace, drainTestPodName)

	mockClient.Eviction.Nodes = []humiographql.GetClusterClusterNodesClusterNode{{Id: nodeID}}
	mockClient.Eviction.CanBeSafelyUnregistered = true

	// Three passes stand for three pod-status updates during the shutdown.
	for i := 0; i < 3; i++ {
		result, err := reconciler.reconcileDrain(context.Background(), hn)
		assert.NoError(t, err)
		assert.NotZero(t, result.RequeueAfter, "it must come back for the pod, not give up")
	}

	assert.Zero(t, mockClient.Eviction.EvictionStatusReads,
		"the phase already says this node reported itself safe, so asking LogScale again buys nothing "+
			"and costs a call for every pod-status update")
	assert.Empty(t, mockClient.Eviction.SetIsBeingEvictedCalls,
		"the node is already marked; marking it again is one write per pod-status update")
}

// TestUnregisterNodeSucceedsWhenLogScaleHasForgottenTheNode checks that a missing node counts as unregistered.
//
// A retry meets this state when the unregister worked but the finalizer release did not.
// If the code treats the error as a failure, it retries for ever and only humio.com/force-finalize frees the CR.
//
// The code reads the node list. It does not match the error text, which can change.
func TestUnregisterNodeSucceedsWhenLogScaleHasForgottenTheNode(t *testing.T) {
	const nodeID = 21
	hn := newDrainingHumioNode("humionode-forgotten", nodeID)
	hn.Status.Phase = humiov1alpha1.HumioNodePhaseUnregistering
	reconciler, fakeClient, mockClient := newDrainTestReconciler(t, hn, false)

	// LogScale lists other nodes but not ours, so ours has already gone.
	mockClient.Eviction.Nodes = []humiographql.GetClusterClusterNodesClusterNode{{Id: 99}}

	_, err := reconciler.reconcileDrain(context.Background(), hn)
	assert.NoError(t, err, "a node LogScale no longer lists has already left; this must not be an error")

	assert.Empty(t, mockClient.Eviction.UnregisteredVhosts,
		"there is nothing to unregister, so no call should be sent at all")

	var updated humiov1alpha1.HumioNode
	err = fakeClient.Get(context.Background(), client.ObjectKeyFromObject(hn), &updated)
	assert.True(t, err != nil || !helpers.ContainsElement(updated.GetFinalizers(), HumioNodeFinalizer),
		"the finalizer must be released, or nothing ever frees this CR")
}

// markPodTerminating gives a pod a deletion timestamp that stays, as in a grace period.
// The fake client removes an object at once when nothing holds it, so the pod gets a finalizer first.
func markPodTerminating(t *testing.T, c client.Client, namespace, name string) {
	t.Helper()

	var pod corev1.Pod
	assert.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: name}, &pod))
	pod.Finalizers = append(pod.Finalizers, "test.humio.com/hold")
	assert.NoError(t, c.Update(context.Background(), &pod))
	assert.NoError(t, c.Delete(context.Background(), &pod))
}

// TestDrainDeletesThePodAgainWhenTheFirstDeleteFailed checks the state a failed delete leaves.
//
// The drain writes Unregistering and then deletes the pod. If the delete fails, the next pass finds Unregistering
// with a pod that is not terminating. Waiting then lasts for ever and blocks later scale-downs of the pool.
func TestDrainDeletesThePodAgainWhenTheFirstDeleteFailed(t *testing.T) {
	const nodeID = 21
	hn := newDrainingHumioNode("humionode-delete-lost", nodeID)
	hn.Status.Phase = humiov1alpha1.HumioNodePhaseUnregistering
	reconciler, fakeClient, mockClient := newDrainTestReconciler(t, hn, true)

	mockClient.Eviction.Nodes = []humiographql.GetClusterClusterNodesClusterNode{{Id: nodeID}}
	mockClient.Eviction.CanBeSafelyUnregistered = true

	result, err := reconciler.reconcileDrain(context.Background(), hn)
	assert.NoError(t, err)
	assert.NotZero(t, result.RequeueAfter, "it must come back to unregister once the pod has gone")

	var pod corev1.Pod
	err = fakeClient.Get(context.Background(),
		client.ObjectKey{Namespace: hn.Namespace, Name: drainTestPodName}, &pod)
	assert.True(t, err != nil || pod.DeletionTimestamp != nil,
		"a pod that is not terminating must be deleted again, or the drain waits for ever")
	assert.Empty(t, mockClient.Eviction.UnregisteredVhosts,
		"the unregister waits until the pod is observed gone")
}

// TestDrainSendsTheMarkAgainWhenTheFirstMarkFailed checks the state a failed mark leaves.
//
// The drain stores drainStartedAt before it calls LogScale. If the call fails, the value is already stored.
// Code that reads it as "mark sent" never sends the mark. A node whose data exists elsewhere
// then reads as safe and loses its pod with no handoff.
func TestDrainSendsTheMarkAgainWhenTheFirstMarkFailed(t *testing.T) {
	const nodeID = 22
	hn := newDrainingHumioNode("humionode-mark-lost", nodeID)
	reconciler, fakeClient, mockClient := newDrainTestReconciler(t, hn, true)

	mockClient.Eviction.Nodes = []humiographql.GetClusterClusterNodesClusterNode{{Id: nodeID}}
	// Safe from the start: a drain that forgot the mark would delete the pod on the second pass.
	mockClient.Eviction.CanBeSafelyUnregistered = true
	mockClient.Eviction.SetIsBeingEvictedError = errors.New("LogScale unreachable")

	_, err := reconciler.reconcileDrain(context.Background(), hn)
	assert.Error(t, err, "a failed mark must fail the pass, so it is retried")

	var afterFirst humiov1alpha1.HumioNode
	assert.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(hn), &afterFirst))
	assert.NotNil(t, afterFirst.Status.DrainStartedAt,
		"the stamp is stored before the call, which is the state this test is about")

	mockClient.Eviction.SetIsBeingEvictedError = nil
	_, err = reconciler.reconcileDrain(context.Background(), &afterFirst)
	assert.NoError(t, err)

	assert.Equal(t, []humio.EvictionCall{
		{Vhost: nodeID, IsBeingEvicted: true},
		{Vhost: nodeID, IsBeingEvicted: true},
	}, mockClient.Eviction.SetIsBeingEvictedCalls,
		"LogScale still reports the node unmarked, so the mark must be sent again")
}

// TestDrainKeepsThePodUntilTheMarkSucceeds checks that no safety answer deletes the pod
// until LogScale has accepted the mark.
func TestDrainKeepsThePodUntilTheMarkSucceeds(t *testing.T) {
	const nodeID = 23
	hn := newDrainingHumioNode("humionode-mark-first", nodeID)
	reconciler, fakeClient, mockClient := newDrainTestReconciler(t, hn, true)

	mockClient.Eviction.Nodes = []humiographql.GetClusterClusterNodesClusterNode{{Id: nodeID}}
	mockClient.Eviction.CanBeSafelyUnregistered = true
	mockClient.Eviction.SetIsBeingEvictedError = errors.New("LogScale unreachable")

	for i := 0; i < 3; i++ {
		var current humiov1alpha1.HumioNode
		assert.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(hn), &current))
		_, _ = reconciler.reconcileDrain(context.Background(), &current)
	}

	var pod corev1.Pod
	assert.NoError(t, fakeClient.Get(context.Background(),
		client.ObjectKey{Namespace: hn.Namespace, Name: drainTestPodName}, &pod))
	assert.Nil(t, pod.DeletionTimestamp, "the pod must not go while LogScale was never asked to move its data")
	assert.Len(t, mockClient.Eviction.SetIsBeingEvictedCalls, 3, "every pass must try the mark again")
}

// TestDrainTimeoutSkipsTheWaitWhenTheClusterIsBeingDeleted checks that a cluster deletion does not wait
// for the drain timeout of each removed node. Moving data protects nothing when every node goes.
func TestDrainTimeoutSkipsTheWaitWhenTheClusterIsBeingDeleted(t *testing.T) {
	hn := newDrainingHumioNode("humionode-timeout-teardown", 19)
	hn.Spec.EvictionStrategy = humiov1alpha1.HumioNodeEvictionStrategyDrainTimeout
	hn.Spec.DrainTimeoutSeconds = 3600
	reconciler, fakeClient, _ := newDrainTestReconciler(t, hn, true)

	var hc humiov1alpha1.HumioCluster
	assert.NoError(t, fakeClient.Get(context.Background(),
		client.ObjectKey{Namespace: hn.Namespace, Name: hn.Spec.ClusterName}, &hc))
	hc.Finalizers = []string{"core.humio.com/finalizer"}
	assert.NoError(t, fakeClient.Update(context.Background(), &hc))
	assert.NoError(t, fakeClient.Delete(context.Background(), &hc))

	_, err := reconciler.reconcileDrainTimeout(context.Background(), hn)
	assert.NoError(t, err)

	var pod corev1.Pod
	perr := fakeClient.Get(context.Background(),
		client.ObjectKey{Namespace: hn.Namespace, Name: drainTestPodName}, &pod)
	assert.True(t, perr != nil || pod.DeletionTimestamp != nil,
		"the pod must go at once, not after the drain timeout")

	var updated humiov1alpha1.HumioNode
	err = fakeClient.Get(context.Background(), client.ObjectKeyFromObject(hn), &updated)
	assert.True(t, err != nil || !helpers.ContainsElement(updated.GetFinalizers(), HumioNodeFinalizer),
		"the finalizer must go, so the cluster deletion does not wait")
}
