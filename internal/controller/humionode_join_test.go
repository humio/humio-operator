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
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	"github.com/humio/humio-operator/internal/helpers"
)

// These are plain go test functions. Other files in this package call RunSpecs, so run them by name.

var joinTestNow = time.Unix(1_700_000_000, 0)

// joinTestPod returns a pod whose containers became ready or unready ago seconds before joinTestNow.
// Ready stays false on purpose: with a readiness gate, Ready waits for the join, so the join must
// never read it.
func joinTestPod(containersReady bool, ago int) *corev1.Pod {
	status := corev1.ConditionFalse
	if containersReady {
		status = corev1.ConditionTrue
	}
	return &corev1.Pod{Status: corev1.PodStatus{Conditions: []corev1.PodCondition{
		{Type: corev1.PodReady, Status: corev1.ConditionFalse},
		{
			Type:               corev1.ContainersReady,
			Status:             status,
			LastTransitionTime: metav1.NewTime(joinTestNow.Add(-time.Duration(ago) * time.Second)),
		},
	}}}
}

func joinedNode(joined bool) *humiov1alpha1.HumioNode {
	hn := &humiov1alpha1.HumioNode{}
	if joined {
		setJoinedCondition(hn, metav1.ConditionTrue, humiov1alpha1.HumioNodeJoinedReasonJoined, "")
	} else {
		setJoinedCondition(hn, metav1.ConditionFalse, humiov1alpha1.HumioNodeJoinedReasonJoining, "")
	}
	return hn
}

func TestJoinPhase(t *testing.T) {
	podReady := humiov1alpha1.HumioNodeJoinStrategyPodReady
	timeout := humiov1alpha1.HumioNodeJoinStrategyTimeout
	tests := []struct {
		name       string
		joined     bool
		strategy   string
		seconds    int32
		pod        *corev1.Pod
		wantPhase  humiov1alpha1.HumioNodePhase
		wantWait   time.Duration
		wantJoined bool
	}{
		{"PodReady, containers ready", false, podReady, 0, joinTestPod(true, 1),
			humiov1alpha1.HumioNodePhaseActive, 0, true},
		{"PodReady, containers not ready", false, podReady, 0, joinTestPod(false, 1),
			humiov1alpha1.HumioNodePhaseProvisioning, 0, false},
		{"Timeout 90, ready since 30 s, waits the 60 s that remain", false, timeout, 90, joinTestPod(true, 30),
			humiov1alpha1.HumioNodePhaseProvisioning, 60 * time.Second, false},
		{"Timeout 90, ready since 91 s", false, timeout, 90, joinTestPod(true, 91),
			humiov1alpha1.HumioNodePhaseActive, 0, true},
		{"Timeout 90, the clock starts at the latest ready transition", false, timeout, 90, joinTestPod(true, 10),
			humiov1alpha1.HumioNodePhaseProvisioning, 80 * time.Second, false},
		{"Timeout 90, containers not ready, no countdown", false, timeout, 90, joinTestPod(false, 500),
			humiov1alpha1.HumioNodePhaseProvisioning, 0, false},
		{"pool changed to Timeout, node ready for an hour", true, timeout, 90, joinTestPod(true, 3600),
			humiov1alpha1.HumioNodePhaseActive, 0, true},
		{"joined node whose containers go unready stays joined", true, timeout, 600, joinTestPod(false, 1),
			humiov1alpha1.HumioNodePhaseProvisioning, 0, true},
		{"joined node ready again 5 s ago is Active at once, no new countdown", true, timeout, 600, joinTestPod(true, 5),
			humiov1alpha1.HumioNodePhaseActive, 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hn := joinedNode(tt.joined)
			phase, wait := joinPhase(hn, tt.pod, tt.strategy, tt.seconds, joinTestNow)
			assert.Equal(t, tt.wantPhase, phase)
			assert.Equal(t, tt.wantWait, wait)
			assert.Equal(t, tt.wantJoined,
				meta.IsStatusConditionTrue(hn.Status.Conditions, humiov1alpha1.HumioNodeConditionJoined))
		})
	}
}

// A HumioNode whose pool cannot be resolved uses PodReady. Such a node builds no pod anyway.
func TestJoinSettingsFallBackToPodReady(t *testing.T) {
	hc := newCountingTestCluster("humiocluster", 1)
	hc.Spec.JoinStrategy = humiov1alpha1.HumioNodeJoinStrategyTimeout
	hc.Spec.JoinTimeoutSeconds = 90
	c := fake.NewClientBuilder().WithScheme(humioNodeReconcileScheme(t)).WithObjects(hc).Build()
	r := &HumioNodeReconciler{Client: c, BaseLogger: logr.Discard(), Log: logr.Discard()}

	strategy, seconds, err := r.joinSettings(context.Background(), existingHumioNode("n", "humiocluster", "humiocluster"))
	assert.NoError(t, err)
	assert.Equal(t, humiov1alpha1.HumioNodeJoinStrategyTimeout, strategy, "the pool's own value is read")
	assert.Equal(t, int32(90), seconds)

	strategy, seconds, err = r.joinSettings(context.Background(), existingHumioNode("n", "humiocluster", "no-such-pool"))
	assert.NoError(t, err)
	assert.Equal(t, humiov1alpha1.HumioNodeJoinStrategyPodReady, strategy)
	assert.Equal(t, int32(0), seconds)

	strategy, _, err = r.joinSettings(context.Background(), existingHumioNode("n", "no-such-cluster", "no-such-cluster"))
	assert.NoError(t, err)
	assert.Equal(t, humiov1alpha1.HumioNodeJoinStrategyPodReady, strategy)
}

// joinReconcileTest reconciles a HumioNode of a Timeout 90 pool whose pod's containers became ready
// readyAgo seconds ago, and returns the stored HumioNode.
func joinReconcileTest(t *testing.T, hn *humiov1alpha1.HumioNode, podName string, readyAgo time.Duration) *humiov1alpha1.HumioNode {
	t.Helper()
	hc := newCountingTestCluster("humiocluster", 1)
	hc.Spec.JoinStrategy = humiov1alpha1.HumioNodeJoinStrategyTimeout
	hc.Spec.JoinTimeoutSeconds = 90
	pod := newRepairTestPod(hn, corev1.PodRunning)
	pod.Name = podName
	pod.Status.Conditions = []corev1.PodCondition{{
		Type:               corev1.ContainersReady,
		Status:             corev1.ConditionTrue,
		LastTransitionTime: metav1.NewTime(time.Now().Add(-readyAgo)),
	}, {
		// The join decision does not read Ready. A replacement ends only on Ready, and no kubelet runs here.
		Type:   corev1.PodReady,
		Status: corev1.ConditionTrue,
	}}
	c := fake.NewClientBuilder().WithScheme(humioNodeReconcileScheme(t)).
		WithObjects(hc, hn, pod).WithStatusSubresource(&humiov1alpha1.HumioNode{}).Build()
	r := &HumioNodeReconciler{
		Client:       c,
		APIReader:    c,
		CommonConfig: CommonConfig{EnableFinalizers: helpers.BoolPtr(true)},
		BaseLogger:   logr.Discard(),
		Log:          logr.Discard(),
	}
	_, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(hn)})
	require.NoError(t, err)
	var stored humiov1alpha1.HumioNode
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(hn), &stored))
	return &stored
}

func replacingJoinTestNode() *humiov1alpha1.HumioNode {
	hn := newRepairTestHumioNode("cr-replacing")
	hn.Spec.NodePoolName = "humiocluster"
	hn.Annotations = map[string]string{ReplacePodAnnotation: "old-pod"}
	hn.Status.PodName = "new-pod"
	return hn
}

// A replacement ends only when the new pod has met the join strategy and is Ready. Ending it at
// ContainersReady releases the next node of the pool while this one still waits out its time.
func TestReplacementWaitsForTheJoinStrategy(t *testing.T) {
	stored := joinReconcileTest(t, replacingJoinTestNode(), "new-pod", 30*time.Second)
	assert.Equal(t, "old-pod", stored.Annotations[ReplacePodAnnotation], "30 s of 90: the request stays")
	assert.Equal(t, humiov1alpha1.HumioNodePhaseProvisioning, stored.Status.Phase)

	stored = joinReconcileTest(t, replacingJoinTestNode(), "new-pod", 91*time.Second)
	assert.NotContains(t, stored.Annotations, ReplacePodAnnotation, "91 s of 90: the request is cleared")
}

// The Joined condition belongs to one pod. A new pod name resets it in the same status write, so a
// condition set for the old pod never reads as true for the new one.
func TestANewPodResetsJoined(t *testing.T) {
	hn := newRepairTestHumioNode("cr-new-pod")
	hn.Spec.NodePoolName = "humiocluster"
	hn.UID = types.UID("uid-cr-new-pod")
	hn.Status.PodName = "old-pod"
	setJoinedCondition(hn, metav1.ConditionTrue, humiov1alpha1.HumioNodeJoinedReasonJoined, "")

	stored := joinReconcileTest(t, hn, "new-pod", 30*time.Second)

	assert.Equal(t, "new-pod", stored.Status.PodName)
	joined := meta.FindStatusCondition(stored.Status.Conditions, humiov1alpha1.HumioNodeConditionJoined)
	require.NotNil(t, joined)
	assert.Equal(t, metav1.ConditionFalse, joined.Status, "the old pod's join does not carry over")
	assert.Equal(t, humiov1alpha1.HumioNodeJoinedReasonJoining, joined.Reason)
	assert.Equal(t, humiov1alpha1.HumioNodePhaseProvisioning, stored.Status.Phase)
}

// With TLS, a new pod can get the name of the old pod, so a new name does not show a new pod. When the
// pod is gone, the record resets its join and node number and stores that before it builds the next
// pod. Here the build fails, which shows that the reset was written first.
func TestAGonePodIsForgottenBeforeTheNextPodIsBuilt(t *testing.T) {
	hn := newRepairTestHumioNode("cr-pod-gone")
	hn.Spec.NodePoolName = testClusterName
	hn.Status.Phase = humiov1alpha1.HumioNodePhaseActive
	hn.Status.PodName = "humiocluster-core-reused"
	hn.Status.NodeID = 7
	setJoinedCondition(hn, metav1.ConditionTrue, humiov1alpha1.HumioNodeJoinedReasonJoined, "")
	setNodeIdentifiedCondition(hn, metav1.ConditionTrue, humiov1alpha1.HumioNodeIdentifiedReasonLearned, "")

	// No bootstrap token and no claim exist, so the build fails.
	c := fake.NewClientBuilder().WithScheme(humioNodeReconcileScheme(t)).
		WithObjects(newCountingTestCluster(testClusterName, 1), hn).
		WithStatusSubresource(&humiov1alpha1.HumioNode{}).Build()
	r := &HumioNodeReconciler{
		Client:       c,
		APIReader:    c,
		CommonConfig: CommonConfig{EnableFinalizers: helpers.BoolPtr(true)},
		BaseLogger:   logr.Discard(),
		Log:          logr.Discard(),
	}
	_, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(hn)})
	require.Error(t, err, "the build must fail, so that only the write before it can be seen")

	var stored humiov1alpha1.HumioNode
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(hn), &stored))
	assert.Empty(t, stored.Status.PodName, "the gone pod's name is forgotten, so any next name is new")
	assert.Zero(t, stored.Status.NodeID, "the gone pod's node number does not carry over")
	assert.Equal(t, humiov1alpha1.HumioNodePhaseProvisioning, stored.Status.Phase, "a node with no pod has not joined")
	joined := meta.FindStatusCondition(stored.Status.Conditions, humiov1alpha1.HumioNodeConditionJoined)
	require.NotNil(t, joined)
	assert.Equal(t, metav1.ConditionFalse, joined.Status, "the gone pod's join does not carry over")
	identified := meta.FindStatusCondition(stored.Status.Conditions, humiov1alpha1.HumioNodeConditionNodeIdentified)
	require.NotNil(t, identified)
	assert.Equal(t, humiov1alpha1.HumioNodeIdentifiedReasonNotAnswered, identified.Reason)
}

// A failed read of the HumioCluster must not end a Timeout join. joinSettings falls back to PodReady
// only when the cluster is really gone; any other error is returned, so the pass is retried.
func TestJoinSettingsReturnsAReadError(t *testing.T) {
	for name, readErr := range map[string]error{
		"a transient error":   errors.New("the cache is not synced yet"),
		"the cluster is gone": k8serrors.NewNotFound(humiov1alpha1.GroupVersion.WithResource("humioclusters").GroupResource(), "humiocluster"),
	} {
		t.Run(name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(humioNodeFinalizerScheme(t)).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						return readErr
					},
				}).Build()
			r := &HumioNodeReconciler{Client: c}
			strategy, _, err := r.joinSettings(context.Background(), newRepairTestHumioNode("cr-settings"))
			if k8serrors.IsNotFound(readErr) {
				assert.NoError(t, err)
				assert.Equal(t, humiov1alpha1.HumioNodeJoinStrategyPodReady, strategy)
			} else {
				assert.ErrorIs(t, err, readErr)
			}
		})
	}
}
