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
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
)

// A node that does not join writes one Warning Event. These are plain go test functions; run them
// by name.

func probePod(probe *corev1.Probe) *corev1.Pod {
	return &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{
		{Name: "sidecar", StartupProbe: &corev1.Probe{FailureThreshold: 1, PeriodSeconds: 1}},
		{Name: HumioContainerName, StartupProbe: probe},
	}}}
}

func TestNotJoiningThreshold(t *testing.T) {
	podReady := humiov1alpha1.HumioNodeJoinStrategyPodReady
	timeout := humiov1alpha1.HumioNodeJoinStrategyTimeout
	defaultProbe := &corev1.Probe{PeriodSeconds: 5, FailureThreshold: 120}
	tests := []struct {
		name     string
		pod      *corev1.Pod
		strategy string
		seconds  int32
		want     time.Duration
	}{
		{"default probe is 10 minutes", probePod(defaultProbe), podReady, 0, 10 * time.Minute},
		{"Timeout adds its time", probePod(defaultProbe), timeout, 600, 10*time.Minute + 600*time.Second},
		{"PodReady ignores a stored timeout", probePod(defaultProbe), podReady, 600, 10 * time.Minute},
		{"a custom probe sets the threshold",
			probePod(&corev1.Probe{InitialDelaySeconds: 60, PeriodSeconds: 10, FailureThreshold: 180}),
			podReady, 0, 60*time.Second + 1800*time.Second},
		{"no startup probe falls back to 10 minutes", probePod(nil), podReady, 0, 10 * time.Minute},
		{"no humio container falls back to 10 minutes", &corev1.Pod{}, podReady, 0, 10 * time.Minute},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, notJoiningThreshold(tt.pod, tt.strategy, tt.seconds))
		})
	}
}

// notJoiningTest returns a gate test whose pod's containers are not ready and whose pod is age old.
// The pool uses PodReady and the default probe, so the threshold is 10 minutes.
func notJoiningTest(t *testing.T, age time.Duration, joined bool) *gateTest {
	pod := gatedJoinTestPod(true, false, joined)
	pod.CreationTimestamp = metav1.NewTime(time.Now().Add(-age))
	pod.Spec.Containers = []corev1.Container{{Name: HumioContainerName,
		StartupProbe: &corev1.Probe{PeriodSeconds: 5, FailureThreshold: 120}}}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: HumioContainerName,
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}}}
	gt := newGateTest(t, pod, joined)
	gt.objects = &objectRecorder{EventRecorder: gt.recorder}
	gt.r.Recorder = gt.objects
	return gt
}

// objectRecorder keeps the type of each object an Event is written on. A fake client leaves TypeMeta
// empty, so the fake recorder cannot name the kind.
type objectRecorder struct {
	record.EventRecorder
	kinds []string
}

func (o *objectRecorder) Event(object runtime.Object, eventtype, reason, message string) {
	o.kinds = append(o.kinds, fmt.Sprintf("%T", object))
	o.EventRecorder.Event(object, eventtype, reason, message)
}

func joinedReason(hn *humiov1alpha1.HumioNode) string {
	if joined := meta.FindStatusCondition(hn.Status.Conditions, humiov1alpha1.HumioNodeConditionJoined); joined != nil {
		return joined.Reason
	}
	return ""
}

func TestNoEventBeforeTheThreshold(t *testing.T) {
	gt := notJoiningTest(t, 9*time.Minute, false)
	gt.join(t)
	assert.Empty(t, gt.recorder.Events)
	assert.NotEqual(t, humiov1alpha1.HumioNodeJoinedReasonNotJoining, joinedReason(gt.hn))
}

// Past the threshold, one Event on the HumioNode and one on its HumioCluster, naming the pod and its
// error. The condition remembers it, so the next pass, and a pass after an operator restart, write
// no second Event.
func TestOneEventAfterTheThreshold(t *testing.T) {
	gt := notJoiningTest(t, 11*time.Minute, false)
	gt.join(t)
	require.Len(t, gt.recorder.Events, 2)
	for _, event := range []string{<-gt.recorder.Events, <-gt.recorder.Events} {
		assert.Contains(t, event, "NodeNotJoining")
		assert.Contains(t, event, repairTestPodName)
		assert.Contains(t, event, "CrashLoopBackOff")
	}
	assert.ElementsMatch(t, []string{"*v1alpha1.HumioNode", "*v1alpha1.HumioCluster"}, gt.objects.kinds)
	assert.Equal(t, humiov1alpha1.HumioNodeJoinedReasonNotJoining, joinedReason(gt.hn))

	gt.join(t)
	assert.Empty(t, gt.recorder.Events, "the next pass writes no second Event")

	// An operator restart: a new reconciler that has only the stored condition.
	gt.r = &HumioNodeReconciler{Client: gt.c, BaseLogger: gt.r.BaseLogger, Log: gt.r.Log, Recorder: gt.objects}
	gt.join(t)
	assert.Empty(t, gt.recorder.Events, "a restart writes no second Event")
}

// A new pod starts with reason Joining, so it gets its own Event when it passes the threshold.
func TestANewPodGetsItsOwnEvent(t *testing.T) {
	gt := notJoiningTest(t, 11*time.Minute, false)
	gt.join(t)
	require.Len(t, gt.recorder.Events, 2)
	<-gt.recorder.Events
	<-gt.recorder.Events

	setStatusPodName(gt.hn, "another-pod")
	assert.Equal(t, humiov1alpha1.HumioNodeJoinedReasonJoining, joinedReason(gt.hn))
	setStatusPodName(gt.hn, repairTestPodName)
	gt.join(t)
	assert.Len(t, gt.recorder.Events, 2)
}

// A node that has joined and whose containers flap is not a node that does not join.
func TestAJoinedNodeWritesNoEvent(t *testing.T) {
	gt := notJoiningTest(t, time.Hour, true)
	gt.join(t)
	assert.Empty(t, gt.recorder.Events)
	assert.True(t, meta.IsStatusConditionTrue(gt.hn.Status.Conditions, humiov1alpha1.HumioNodeConditionJoined))
}

// A node that joins late turns Joined true.
func TestALateJoinClearsNotJoining(t *testing.T) {
	gt := notJoiningTest(t, 11*time.Minute, false)
	gt.join(t)
	require.Equal(t, humiov1alpha1.HumioNodeJoinedReasonNotJoining, joinedReason(gt.hn))

	var pod corev1.Pod
	require.NoError(t, gt.c.Get(context.Background(), client.ObjectKey{Namespace: testClusterNamespace, Name: repairTestPodName}, &pod))
	pod.Status.Conditions[0].Status = corev1.ConditionTrue
	require.NoError(t, gt.c.Status().Update(context.Background(), &pod))

	assert.Equal(t, humiov1alpha1.HumioNodePhaseActive, gt.join(t))
	assert.Equal(t, humiov1alpha1.HumioNodeJoinedReasonJoined, joinedReason(gt.hn))
}
