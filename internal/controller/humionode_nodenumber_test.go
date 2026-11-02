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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	"github.com/humio/humio-operator/internal/api/humiographql"
	"github.com/humio/humio-operator/internal/helpers"
)

// A HumioNode learns its LogScale node number from its own pod, and the drain uses only that number.
// These are plain go test functions; run them by name.

func TestNodeNumberFromServerHeader(t *testing.T) {
	tests := []struct {
		header string
		want   int32
	}{
		{"Humio-1.238.0 (7, all)", 7},
		{"Humio-1.238.0--build-5594 (12, httponly)", 12},
		{"Humio-1.100.0", 0},
		{"", 0},
		{"Humio-1.238.0 (0, all)", 0},
		{"Humio-1.238.0 (x, all)", 0},
		{"nginx", 0},
	}
	for _, tt := range tests {
		t.Run(tt.header, func(t *testing.T) {
			assert.Equal(t, tt.want, nodeNumberFromServerHeader(tt.header))
		})
	}
}

// numberTestPod returns a pod with the default HTTP readiness probe on the LogScale port.
func numberTestPod(containersReady bool) *corev1.Pod {
	pod := gatedJoinTestPod(false, containersReady, false)
	pod.Spec.Containers = []corev1.Container{{
		Name: HumioContainerName,
		ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
			Path: "/api/v1/is-node-up", Port: intstr.FromInt32(HumioPort),
		}}},
	}}
	return pod
}

type numberAsker struct {
	calls  int
	number int32
	err    error
}

func (a *numberAsker) ask(context.Context, *humiov1alpha1.HumioNode, *corev1.Pod) (int32, error) {
	a.calls++
	return a.number, a.err
}

func identifiedReason(hn *humiov1alpha1.HumioNode) string {
	if cond := meta.FindStatusCondition(hn.Status.Conditions, humiov1alpha1.HumioNodeConditionNodeIdentified); cond != nil {
		return cond.Reason
	}
	return ""
}

func learnTest(pod *corev1.Pod, asker *numberAsker) (*HumioNodeReconciler, *humiov1alpha1.HumioNode, *record.FakeRecorder) {
	recorder := record.NewFakeRecorder(10)
	r := &HumioNodeReconciler{Recorder: recorder, askNodeNumber: asker.ask}
	r.Log = r.BaseLogger
	hn := newRepairTestHumioNode("cr-number")
	setStatusPodName(hn, pod.Name)
	return r, hn, recorder
}

func TestLearnNodeIDFromAReadyPod(t *testing.T) {
	asker := &numberAsker{number: 7}
	r, hn, _ := learnTest(numberTestPod(true), asker)

	r.learnNodeID(context.Background(), hn, numberTestPod(true))

	assert.Equal(t, int32(7), hn.Status.NodeID)
	assert.Equal(t, humiov1alpha1.HumioNodeIdentifiedReasonLearned, identifiedReason(hn))

	r.learnNodeID(context.Background(), hn, numberTestPod(true))
	assert.Equal(t, 1, asker.calls, "a known number is not asked for again")
}

// A pod that has never been ready has not answered anyone. The operator does not call it, so a
// starting pod costs no blocked call, and the reason stays NotAnswered.
func TestAPodThatNeverAnsweredIsNotCalled(t *testing.T) {
	asker := &numberAsker{number: 7}
	r, hn, _ := learnTest(numberTestPod(false), asker)

	r.learnNodeID(context.Background(), hn, numberTestPod(false))

	assert.Equal(t, 0, asker.calls)
	assert.Zero(t, hn.Status.NodeID)
	assert.Equal(t, humiov1alpha1.HumioNodeIdentifiedReasonNotAnswered, identifiedReason(hn))
}

// A container whose startup probe on the LogScale port passed has answered, even when it is not ready
// now. It may hold data, so it is asked for its number, and its removal never skips the drain.
func TestAStartedContainerCountsAsAnswered(t *testing.T) {
	for name, started := range map[string]bool{"started": true, "not started": false} {
		t.Run(name, func(t *testing.T) {
			pod := numberTestPod(false)
			pod.Spec.Containers[0].StartupProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
				Path: "/api/v1/is-node-up", Port: intstr.FromInt32(HumioPort),
			}}}
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: HumioContainerName, Started: &started}}
			assert.Equal(t, started, podHasAnswered(&humiov1alpha1.HumioNode{}, pod))
		})
	}
}

// The kubelet saw the pod answer, but the operator cannot reach it. The pod may hold data, so it is
// Unreachable, never NotAnswered. One Event names the likely cause. Once the call succeeds the number
// is learned.
func TestAnUnreachablePodIsNotTreatedAsSilent(t *testing.T) {
	asker := &numberAsker{err: errors.New("dial tcp: i/o timeout")}
	r, hn, recorder := learnTest(numberTestPod(true), asker)

	r.learnNodeID(context.Background(), hn, numberTestPod(true))
	assert.Equal(t, humiov1alpha1.HumioNodeIdentifiedReasonUnreachable, identifiedReason(hn))
	assert.Zero(t, hn.Status.NodeID, "a failed call never writes a number")
	require.Len(t, recorder.Events, 1)
	assert.Contains(t, <-recorder.Events, "NodeNotReachable")

	r.learnNodeID(context.Background(), hn, numberTestPod(false))
	assert.Equal(t, humiov1alpha1.HumioNodeIdentifiedReasonUnreachable, identifiedReason(hn),
		"a pod that answered once stays answered when its containers go unready")
	assert.Empty(t, recorder.Events, "the Event is written once")

	asker.err, asker.number = nil, 9
	rewindNodeNumberAsk(r, numberTestPod(true))
	r.learnNodeID(context.Background(), hn, numberTestPod(true))
	assert.Equal(t, int32(9), hn.Status.NodeID)
	assert.Equal(t, humiov1alpha1.HumioNodeIdentifiedReasonLearned, identifiedReason(hn))
}

// rewindNodeNumberAsk makes the last call to pod look older than the back-off.
func rewindNodeNumberAsk(r *HumioNodeReconciler, pod *corev1.Pod) {
	r.nodeNumberAskedAt.Store(pod.UID, time.Now().Add(-2*unreachablePodRetryInterval))
}

// A pod the operator cannot reach costs a call of up to the request timeout. The reconciler has one
// worker, so a call on every pass slows every other HumioNode. After a failure the pod is asked again
// only once the retry interval has passed.
func TestAnUnreachablePodIsAskedLessOften(t *testing.T) {
	asker := &numberAsker{err: errors.New("dial tcp: i/o timeout")}
	r, hn, _ := learnTest(numberTestPod(true), asker)

	r.learnNodeID(context.Background(), hn, numberTestPod(true))
	r.learnNodeID(context.Background(), hn, numberTestPod(true))
	assert.Equal(t, 1, asker.calls, "the second pass does not call the pod again")
	assert.Equal(t, humiov1alpha1.HumioNodeIdentifiedReasonUnreachable, identifiedReason(hn))

	rewindNodeNumberAsk(r, numberTestPod(true))
	r.learnNodeID(context.Background(), hn, numberTestPod(true))
	assert.Equal(t, 2, asker.calls, "after the retry interval the pod is asked again")
}

// With an exec readiness probe, readiness says nothing about the LogScale port. A running humio
// container then counts as answered, which is the safe side: no skip.
func TestAnExecProbeCountsARunningContainerAsAnswered(t *testing.T) {
	pod := numberTestPod(false)
	pod.Spec.Containers[0].ReadinessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{
		Exec: &corev1.ExecAction{Command: []string{"true"}},
	}}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: HumioContainerName,
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
	asker := &numberAsker{err: errors.New("connection refused")}
	r, hn, _ := learnTest(pod, asker)

	r.learnNodeID(context.Background(), hn, pod)

	assert.Equal(t, 1, asker.calls)
	assert.Equal(t, humiov1alpha1.HumioNodeIdentifiedReasonUnreachable, identifiedReason(hn))
}

// A new pod is a new LogScale node until it says otherwise, even on the same disk. Its number is
// learned again, from that pod.
func TestANewPodResetsTheNodeNumber(t *testing.T) {
	hn := newRepairTestHumioNode("cr-reset")
	setStatusPodName(hn, "old-pod")
	hn.Status.NodeID = 7
	setNodeIdentifiedCondition(hn, metav1.ConditionTrue, humiov1alpha1.HumioNodeIdentifiedReasonLearned, "")

	setStatusPodName(hn, "new-pod")

	assert.Zero(t, hn.Status.NodeID)
	assert.Equal(t, humiov1alpha1.HumioNodeIdentifiedReasonNotAnswered, identifiedReason(hn))
}

// joinedAt is written the first time the node becomes Active, and never again.
func TestJoinedAtIsWrittenOnce(t *testing.T) {
	gt := newGateTest(t, gatedJoinTestPod(false, true, false), false)
	gt.join(t)
	require.NotNil(t, gt.hn.Status.JoinedAt)
	first := *gt.hn.Status.JoinedAt

	var pod corev1.Pod
	require.NoError(t, gt.c.Get(context.Background(), client.ObjectKey{Namespace: testClusterNamespace, Name: repairTestPodName}, &pod))
	pod.Status.Conditions[0].Status = corev1.ConditionFalse
	require.NoError(t, gt.c.Status().Update(context.Background(), &pod))
	assert.Equal(t, humiov1alpha1.HumioNodePhaseProvisioning, gt.join(t))

	time.Sleep(1100 * time.Millisecond)
	pod.Status.Conditions[0].Status = corev1.ConditionTrue
	require.NoError(t, gt.c.Status().Update(context.Background(), &pod))
	assert.Equal(t, humiov1alpha1.HumioNodePhaseActive, gt.join(t))
	assert.Equal(t, first, *gt.hn.Status.JoinedAt)
}

// skipTestNode returns a draining node with no number, whose pod never answered.
func skipTestNode(name string) *humiov1alpha1.HumioNode {
	return newDrainingHumioNode(name, 0)
}

func drainWithAsker(t *testing.T, hn *humiov1alpha1.HumioNode, asker *numberAsker) (*HumioNodeReconciler, client.Client) {
	t.Helper()
	r, c, mockClient := newDrainTestReconciler(t, hn, true)
	r.askNodeNumber = asker.ask
	// A node whose pod is named in the list. The HumioNode path must not use it.
	mockClient.Eviction.Nodes = []humiographql.GetClusterClusterNodesClusterNode{
		{Id: 5, Uri: "http://" + drainTestPodName + ".humiocluster-headless.default:8080"},
	}
	_, err := r.reconcileDrain(context.Background(), hn)
	require.NoError(t, err)
	assert.Empty(t, mockClient.Eviction.SetIsBeingEvictedCalls, "no eviction mark is sent")
	assert.Empty(t, mockClient.Eviction.UnregisteredVhosts, "no node is unregistered")
	return r, c
}

func finalizerReleased(c client.Client, hn *humiov1alpha1.HumioNode) bool {
	var stored humiov1alpha1.HumioNode
	err := c.Get(context.Background(), client.ObjectKeyFromObject(hn), &stored)
	return err != nil || !helpers.ContainsElement(stored.GetFinalizers(), HumioNodeFinalizer)
}

// A new node whose pod never answered holds no data, so its removal needs no drain. Without the skip
// such a removal waits for ever, and the pool can never scale down again.
func TestDrainSkipsANodeWhosePodNeverAnswered(t *testing.T) {
	hn := skipTestNode("cr-never-answered")
	_, c := drainWithAsker(t, hn, &numberAsker{})

	assert.True(t, finalizerReleased(c, hn))
	var pod corev1.Pod
	err := c.Get(context.Background(), client.ObjectKey{Namespace: testClusterNamespace, Name: drainTestPodName}, &pod)
	assert.True(t, err != nil || pod.DeletionTimestamp != nil, "the pod is deleted")
}

// A pod on an old disk carries the old node's data even if it never answered. A replacement, and a
// record that had a joined node, are therefore not skipped. They wait, and say how to end the wait.
func TestDrainWaitsForAGuardedPodThatNeverAnswered(t *testing.T) {
	for name, guard := range map[string]func(*humiov1alpha1.HumioNode){
		"a replacement": func(hn *humiov1alpha1.HumioNode) {
			hn.Annotations = map[string]string{ReplacePodAnnotation: "old-pod"}
		},
		"a record that had a joined node": func(hn *humiov1alpha1.HumioNode) {
			joined := metav1.NewTime(time.Unix(1_700_000_000, 0))
			hn.Status.JoinedAt = &joined
		},
		// An operator that wrote no joinedAt left the phase Active, and Active always meant the pod
		// was ready once.
		"a record from an older operator that was Active": func(hn *humiov1alpha1.HumioNode) {
			hn.Status.JoinedAt = nil
			hn.Status.Phase = humiov1alpha1.HumioNodePhaseActive
		},
	} {
		t.Run(name, func(t *testing.T) {
			hn := skipTestNode("cr-guarded")
			guard(hn)
			_, c := drainWithAsker(t, hn, &numberAsker{})
			assert.False(t, finalizerReleased(c, hn), "the removal waits")
		})
	}
}

// A pod the operator could not reach may hold data, so its removal waits.
func TestDrainWaitsForAnUnreachablePod(t *testing.T) {
	hn := skipTestNode("cr-unreachable")
	setNodeIdentifiedCondition(hn, metav1.ConditionFalse, humiov1alpha1.HumioNodeIdentifiedReasonUnreachable, "")
	_, c := drainWithAsker(t, hn, &numberAsker{err: errors.New("i/o timeout")})
	assert.False(t, finalizerReleased(c, hn))
}

// A known number drains normally and asks the pod nothing.
func TestDrainUsesTheStoredNumber(t *testing.T) {
	hn := newDrainingHumioNode("cr-known", 11)
	asker := &numberAsker{}
	r, _, mockClient := newDrainTestReconciler(t, hn, true)
	r.askNodeNumber = asker.ask
	mockClient.Eviction.Nodes = []humiographql.GetClusterClusterNodesClusterNode{{Id: 11}}

	_, err := r.reconcileDrain(context.Background(), hn)
	require.NoError(t, err)
	assert.Equal(t, 0, asker.calls)
	require.Len(t, mockClient.Eviction.SetIsBeingEvictedCalls, 1)
	assert.Equal(t, 11, mockClient.Eviction.SetIsBeingEvictedCalls[0].Vhost)
}
