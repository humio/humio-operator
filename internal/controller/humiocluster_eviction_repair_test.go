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
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	"github.com/humio/humio-operator/internal/api/humiographql"
	"github.com/humio/humio-operator/internal/humio"
	"github.com/humio/humio-operator/internal/kubernetes"
)

// The legacy eviction repair must not touch a pod that a HumioNode owns.
//
// The Drain strategy asks LogScale to move a node's data, and LogScale reports the node as being evicted.
// The legacy repair then writes the eviction label on a pod it does not own.
// poolIsCRManaged then fires and unmarkPodsForEviction clears the label.
// That sends SetIsBeingEvicted(vhost, false), which cancels the drain's own request.
// A storage node takes minutes to drain, so the cancel lands inside the wait on every pass
// and the drain never finishes.
//
// These are plain go test functions. Other files in this package call RunSpecs, so run them by name.

// evictionRepairPod returns a pod of the default pool, with no eviction label yet.
//
// The pod needs a nodeName: handleUnmarkedEvictions skips a pod without one, and the tests then pass with or without the filter.
func evictionRepairPod(name string, ownedByHumioNode bool) *corev1.Pod {
	labels := map[string]string{kubernetes.NodePoolLabelName: testClusterName}
	if ownedByHumioNode {
		labels[kubernetes.HumioNodeLabelName] = name + "-record"
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   testClusterNamespace,
			Labels:      labels,
			Annotations: map[string]string{},
		},
		Spec: corev1.PodSpec{NodeName: "worker-1"},
	}
}

// TestHandleUnmarkedEvictionsSkipsPodsOwnedByAHumioNode checks that the repair skips record-owned pods.
//
// Both pods are in the same pool, and LogScale reports both nodes as being evicted.
// The old-style pod must be marked, because that is the legacy path working.
// The record-owned pod must stay unmarked.
//
// The test checks both directions. A check on the record-owned pod alone passes against a repair that marks nothing.
func TestHandleUnmarkedEvictionsSkipsPodsOwnedByAHumioNode(t *testing.T) {
	const legacyVhost = 3
	const recordVhost = 4

	scheme := runtime.NewScheme()
	assert.NoError(t, humiov1alpha1.AddToScheme(scheme))
	assert.NoError(t, corev1.AddToScheme(scheme))

	legacyPod := evictionRepairPod("legacy-pod", false)
	recordPod := evictionRepairPod("record-pod", true)

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(legacyPod, recordPod).Build()

	mockClient := humio.NewMockClient()
	// LogScale reports both nodes as being evicted. For the record-owned pod, the Drain strategy asked for that.
	//
	// IsAvailable must be true. matchPodsToHosts skips an unavailable node, so no pod maps to a node ID,
	// nothing is marked, and both halves of the test pass for the wrong reason.
	mockClient.Eviction.Nodes = []humiographql.GetClusterClusterNodesClusterNode{
		{Id: legacyVhost, Uri: fmt.Sprintf("http://%s:8080", legacyPod.Name), IsAvailable: true},
		{Id: recordVhost, Uri: fmt.Sprintf("http://%s:8080", recordPod.Name), IsAvailable: true},
	}
	mockClient.Eviction.IsBeingEvicted = true

	reconciler := &HumioClusterReconciler{
		Client:      fakeClient,
		Log:         logr.Discard(),
		HumioClient: mockClient,
	}

	err := reconciler.handleUnmarkedEvictions(context.Background(), nil,
		[]corev1.Pod{*legacyPod, *recordPod})
	assert.NoError(t, err)

	var gotLegacy, gotRecord corev1.Pod
	assert.NoError(t, fakeClient.Get(context.Background(),
		client.ObjectKey{Namespace: testClusterNamespace, Name: legacyPod.Name}, &gotLegacy))
	assert.NoError(t, fakeClient.Get(context.Background(),
		client.ObjectKey{Namespace: testClusterNamespace, Name: recordPod.Name}, &gotRecord))

	assert.Equal(t, kubernetes.PodMarkedForDataEvictionOn, gotLegacy.Labels[kubernetes.PodMarkedForDataEviction],
		"an old-style pod must still be marked, or legacy removal stops working")

	assert.NotContains(t, gotRecord.Labels, kubernetes.PodMarkedForDataEviction,
		"a pod owned by a HumioNode must NOT be marked: the guard would then clear the mark and "+
			"cancel the drain that asked for the eviction")
}

// TestUnmarkPodsForEvictionSkipsPodsOwnedByAHumioNode is the second guard.
//
// The repair no longer writes a label on a record-owned pod, so this case should not happen.
// A hand-written label or a future caller can still reach it. A cancelled drain leaves a node
// with segments that LogScale believes it moved, so the guard stays.
func TestUnmarkPodsForEvictionSkipsPodsOwnedByAHumioNode(t *testing.T) {
	const legacyVhost = 5
	const recordVhost = 6

	scheme := runtime.NewScheme()
	assert.NoError(t, humiov1alpha1.AddToScheme(scheme))
	assert.NoError(t, corev1.AddToScheme(scheme))

	legacyPod := evictionRepairPod("legacy-marked", false)
	legacyPod.Labels[kubernetes.PodMarkedForDataEviction] = kubernetes.PodMarkedForDataEvictionOn
	legacyPod.Annotations[kubernetes.LogScaleClusterVhost] = fmt.Sprint(legacyVhost)

	recordPod := evictionRepairPod("record-marked", true)
	recordPod.Labels[kubernetes.PodMarkedForDataEviction] = kubernetes.PodMarkedForDataEvictionOn
	recordPod.Annotations[kubernetes.LogScaleClusterVhost] = fmt.Sprint(recordVhost)

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(legacyPod, recordPod).Build()

	mockClient := humio.NewMockClient()
	reconciler := &HumioClusterReconciler{
		Client:      fakeClient,
		Log:         logr.Discard(),
		HumioClient: mockClient,
	}

	err := reconciler.unmarkPodsForEviction(context.Background(), nil,
		[]corev1.Pod{*legacyPod, *recordPod})
	assert.NoError(t, err)

	// The counter shows which node LogScale cancelled. Both pods end with a label, so a check on labels cannot.
	assert.Equal(t, []humio.EvictionCall{{Vhost: legacyVhost, IsBeingEvicted: false}},
		mockClient.Eviction.SetIsBeingEvictedCalls,
		"only the old-style pod's node may be cancelled; cancelling the record-owned one stops the "+
			"drain that asked for the eviction")

	var gotRecord corev1.Pod
	assert.NoError(t, fakeClient.Get(context.Background(),
		client.ObjectKey{Namespace: testClusterNamespace, Name: recordPod.Name}, &gotRecord))
	assert.Equal(t, kubernetes.PodMarkedForDataEvictionOn, gotRecord.Labels[kubernetes.PodMarkedForDataEviction],
		"the mark belongs to the drain, so it must survive")
}
