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
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	"github.com/humio/humio-operator/internal/kubernetes"
)

// The humio.com/joined readiness gate keeps a joining pod out of the client Services. These are plain
// go test functions; run them by name.
//
// GAP: a fake client may merge a pod status patch differently from the API server. The tests below
// prove what the operator sends and when. Only a real cluster proves that Kubernetes then keeps the
// other pod conditions and puts the pod in the Service endpoints.

func hasJoinGate(pod *corev1.Pod) bool {
	for _, gate := range pod.Spec.ReadinessGates {
		if gate.ConditionType == HumioNodeJoinedPodCondition {
			return true
		}
	}
	return false
}

// Only a pod a HumioNode builds, with the permission granted, gets the gate. A legacy pod never does.
func TestPodCreateAdditionsAddTheGateOnlyWhenAsked(t *testing.T) {
	legacy := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{}}}
	applyPodCreateAdditions(legacy, podCreateRequest{})
	assert.False(t, hasJoinGate(legacy), "a pod HumioCluster builds gets no gate")

	gated := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{}}}
	applyPodCreateAdditions(gated, podCreateRequest{
		extraLabels:       map[string]string{kubernetes.HumioNodeLabelName: "n"},
		joinReadinessGate: true,
	})
	assert.True(t, hasJoinGate(gated))
	assert.Equal(t, "n", gated.Labels[kubernetes.HumioNodeLabelName])
}

// The gate is added after the pod hash is computed. A gated pod must still match the pod the pool
// wants, or every gated pod would be replaced as out of date.
func TestGatedPodMatchesItsWantedPod(t *testing.T) {
	hnp := NewHumioNodeManagerFromHumioCluster(newCountingTestCluster(testClusterName, 1))
	wanted, err := ConstructPod(hnp, "", &podAttachments{})
	require.NoError(t, err)
	live := wanted.DeepCopy()
	applyPodCreateAdditions(live, podCreateRequest{joinReadinessGate: true})
	require.True(t, hasJoinGate(live))

	comparison, err := NewPodComparison(hnp, live, wanted)
	require.NoError(t, err)
	assert.True(t, comparison.Matches(), "the gate must not make the pod read as out of date")
}

func gateTestScheme(t *testing.T) *runtime.Scheme {
	scheme := humioNodeReconcileScheme(t)
	require.NoError(t, authorizationv1.AddToScheme(scheme))
	return scheme
}

// accessReviewAnswers answers each SelfSubjectAccessReview with the next value of *allowed.
func accessReviewAnswers(allowed *bool, asked *[]authorizationv1.ResourceAttributes) interceptor.Funcs {
	return interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		if review, isReview := obj.(*authorizationv1.SelfSubjectAccessReview); isReview {
			*asked = append(*asked, *review.Spec.ResourceAttributes)
			review.Status.Allowed = *allowed
			return nil
		}
		return c.Create(ctx, obj, opts...)
	}}
}

// The permission is asked before each pod is built. A log line is written only when the answer
// changes.
func TestMayPatchPodStatusLogsOnlyWhenTheAnswerChanges(t *testing.T) {
	allowed := true
	var asked []authorizationv1.ResourceAttributes
	var lines []string
	log := funcr.New(func(prefix, args string) { lines = append(lines, args) }, funcr.Options{})
	c := fake.NewClientBuilder().WithScheme(gateTestScheme(t)).
		WithInterceptorFuncs(accessReviewAnswers(&allowed, &asked)).Build()
	r := &HumioNodeReconciler{Client: c, BaseLogger: log, Log: log}
	ctx := context.Background()

	assert.True(t, r.mayPatchPodStatus(ctx, testClusterNamespace))
	assert.Empty(t, lines, "an allowed first answer writes nothing")
	require.Len(t, asked, 1)
	assert.Equal(t, authorizationv1.ResourceAttributes{
		Namespace: testClusterNamespace, Verb: "patch", Resource: "pods", Subresource: "status",
	}, asked[0])

	allowed = false
	assert.False(t, r.mayPatchPodStatus(ctx, testClusterNamespace))
	assert.False(t, r.mayPatchPodStatus(ctx, testClusterNamespace))
	require.Len(t, lines, 1, "one WARNING when the answer changes, none when it repeats")
	assert.Contains(t, lines[0], "WARNING: the operator may not patch pods/status")

	allowed = true
	assert.True(t, r.mayPatchPodStatus(ctx, testClusterNamespace))
	require.Len(t, lines, 2)
	assert.Contains(t, lines[1], "may patch pods/status again")
	assert.Len(t, asked, 4, "every pod build asks again; no answer is stored for later builds")
}

// A first answer of "refused" after an operator restart writes the warning once.
func TestMayPatchPodStatusWarnsOnARefusedFirstAnswer(t *testing.T) {
	allowed := false
	var asked []authorizationv1.ResourceAttributes
	var lines []string
	log := funcr.New(func(prefix, args string) { lines = append(lines, args) }, funcr.Options{})
	c := fake.NewClientBuilder().WithScheme(gateTestScheme(t)).
		WithInterceptorFuncs(accessReviewAnswers(&allowed, &asked)).Build()
	r := &HumioNodeReconciler{Client: c, BaseLogger: log, Log: log}

	assert.False(t, r.mayPatchPodStatus(context.Background(), testClusterNamespace))
	require.Len(t, lines, 1)
	assert.True(t, strings.Contains(lines[0], "WARNING:"))
}

func gatedJoinTestPod(gated, containersReady, marked bool) *corev1.Pod {
	hn := newRepairTestHumioNode("cr-gate")
	pod := newRepairTestPod(hn, corev1.PodRunning)
	if gated {
		pod.Spec.ReadinessGates = []corev1.PodReadinessGate{{ConditionType: HumioNodeJoinedPodCondition}}
	}
	status := corev1.ConditionFalse
	if containersReady {
		status = corev1.ConditionTrue
	}
	pod.Status.Conditions = []corev1.PodCondition{{
		Type: corev1.ContainersReady, Status: status, LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Hour)),
	}}
	if marked {
		pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{
			Type: HumioNodeJoinedPodCondition, Status: corev1.ConditionTrue,
		})
	}
	return pod
}

type gateTest struct {
	r        *HumioNodeReconciler
	c        client.Client
	hn       *humiov1alpha1.HumioNode
	patches  int
	forbid   bool
	recorder *record.FakeRecorder
	objects  *objectRecorder
}

func newGateTest(t *testing.T, pod *corev1.Pod, joined bool) *gateTest {
	gt := &gateTest{recorder: record.NewFakeRecorder(10)}
	hn := newRepairTestHumioNode("cr-gate")
	hn.Spec.NodePoolName = testClusterName
	hn.Status.PodName = pod.Name
	if joined {
		setJoinedCondition(hn, metav1.ConditionTrue, humiov1alpha1.HumioNodeJoinedReasonJoined, "")
	}
	gt.hn = hn
	gt.c = fake.NewClientBuilder().WithScheme(gateTestScheme(t)).
		WithObjects(newCountingTestCluster(testClusterName, 1), hn, pod).
		WithStatusSubresource(&humiov1alpha1.HumioNode{}, &corev1.Pod{}).
		WithInterceptorFuncs(interceptor.Funcs{SubResourcePatch: func(ctx context.Context, c client.Client,
			subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if _, isPod := obj.(*corev1.Pod); isPod && subResourceName == "status" {
				gt.patches++
				if gt.forbid {
					return k8serrors.NewForbidden(schema.GroupResource{Resource: "pods/status"}, obj.GetName(),
						nil)
				}
			}
			return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
		}}).Build()
	gt.r = &HumioNodeReconciler{Client: gt.c, BaseLogger: logr.Discard(), Log: logr.Discard(), Recorder: gt.recorder}
	return gt
}

func (gt *gateTest) join(t *testing.T) humiov1alpha1.HumioNodePhase {
	t.Helper()
	var pod corev1.Pod
	require.NoError(t, gt.c.Get(context.Background(), client.ObjectKey{Namespace: testClusterNamespace, Name: repairTestPodName}, &pod))
	phase, _, err := gt.r.reconcileJoin(context.Background(), gt.hn, &pod)
	require.NoError(t, err)
	return phase
}

func (gt *gateTest) podMark(t *testing.T) *corev1.PodCondition {
	t.Helper()
	var pod corev1.Pod
	require.NoError(t, gt.c.Get(context.Background(), client.ObjectKey{Namespace: testClusterNamespace, Name: repairTestPodName}, &pod))
	for idx := range pod.Status.Conditions {
		if pod.Status.Conditions[idx].Type == HumioNodeJoinedPodCondition {
			return &pod.Status.Conditions[idx]
		}
	}
	return nil
}

// When the node joins, its gated pod gets humio.com/joined true, once.
func TestJoinWritesThePodMarkOnce(t *testing.T) {
	gt := newGateTest(t, gatedJoinTestPod(true, true, false), false)

	assert.Equal(t, humiov1alpha1.HumioNodePhaseActive, gt.join(t))
	mark := gt.podMark(t)
	require.NotNil(t, mark)
	assert.Equal(t, corev1.ConditionTrue, mark.Status)
	assert.True(t, meta.IsStatusConditionTrue(gt.hn.Status.Conditions, humiov1alpha1.HumioNodeConditionJoined))

	gt.join(t)
	assert.Equal(t, 1, gt.patches, "a mark already written is not written again")
}

// A joined pod whose containers go unready keeps its mark. The operator never writes it false;
// Kubernetes takes the pod out of traffic through its containers' readiness alone.
func TestAJoinedPodKeepsItsMark(t *testing.T) {
	gt := newGateTest(t, gatedJoinTestPod(true, false, true), true)

	assert.Equal(t, humiov1alpha1.HumioNodePhaseProvisioning, gt.join(t))
	assert.Equal(t, 0, gt.patches)
	assert.Equal(t, corev1.ConditionTrue, gt.podMark(t).Status)
}

// A joined node whose pod lost its mark gets it written again.
func TestAMissingMarkIsWrittenAgain(t *testing.T) {
	gt := newGateTest(t, gatedJoinTestPod(true, true, false), true)

	gt.join(t)
	assert.Equal(t, 1, gt.patches)
	require.NotNil(t, gt.podMark(t))
}

// A pod built with no gate gets no mark: nothing reads it.
func TestAPodWithNoGateGetsNoMark(t *testing.T) {
	gt := newGateTest(t, gatedJoinTestPod(false, true, false), false)

	assert.Equal(t, humiov1alpha1.HumioNodePhaseActive, gt.join(t))
	assert.Equal(t, 0, gt.patches)
	assert.Nil(t, gt.podMark(t))
}

// A gated pod whose mark cannot be written stays out of traffic. The node must not read as joined,
// or the next batch starts while this pod gets no traffic. One Event names the cause. Every pass
// retries, and the node joins once the permission returns.
func TestAMarkThatCannotBeWrittenHoldsTheNode(t *testing.T) {
	gt := newGateTest(t, gatedJoinTestPod(true, true, false), false)
	gt.forbid = true

	assert.Equal(t, humiov1alpha1.HumioNodePhaseProvisioning, gt.join(t))
	joined := meta.FindStatusCondition(gt.hn.Status.Conditions, humiov1alpha1.HumioNodeConditionJoined)
	require.NotNil(t, joined)
	assert.Equal(t, metav1.ConditionFalse, joined.Status)
	assert.Equal(t, humiov1alpha1.HumioNodeJoinedReasonGateNotWritable, joined.Reason)
	require.Len(t, gt.recorder.Events, 1)
	assert.Contains(t, <-gt.recorder.Events, "JoinGateNotWritable")

	assert.Equal(t, humiov1alpha1.HumioNodePhaseProvisioning, gt.join(t))
	assert.Equal(t, 2, gt.patches, "every pass retries the mark")
	assert.Empty(t, gt.recorder.Events, "the Event is written only when the reason changes")

	gt.forbid = false
	assert.Equal(t, humiov1alpha1.HumioNodePhaseActive, gt.join(t))
	assert.True(t, meta.IsStatusConditionTrue(gt.hn.Status.Conditions, humiov1alpha1.HumioNodeConditionJoined))
}

// While the mark stays refused, a pass must leave the status unchanged. A changing status is written
// on every pass, and each write starts the next pass at once.
func TestARefusedMarkLeavesTheStatusAsItIs(t *testing.T) {
	gt := newGateTest(t, gatedJoinTestPod(true, true, false), false)
	gt.forbid = true

	gt.join(t)
	before := gt.hn.Status.DeepCopy()
	gt.join(t)

	assert.True(t, equality.Semantic.DeepEqual(*before, gt.hn.Status),
		"a second refused pass changed the status: %v -> %v", before.Conditions, gt.hn.Status.Conditions)
}

// A gated pod whose containers are ready, but whose Timeout has not passed, gets no mark. Writing it
// at ContainersReady would put the pod in traffic before it joins.
func TestAPodThatHasNotJoinedGetsNoMark(t *testing.T) {
	pod := gatedJoinTestPod(true, true, false)
	pod.Status.Conditions[0].LastTransitionTime = metav1.NewTime(time.Now().Add(-10 * time.Second))
	gt := newGateTest(t, pod, false)
	var hc humiov1alpha1.HumioCluster
	require.NoError(t, gt.c.Get(context.Background(), client.ObjectKey{Namespace: testClusterNamespace, Name: testClusterName}, &hc))
	hc.Spec.JoinStrategy = humiov1alpha1.HumioNodeJoinStrategyTimeout
	hc.Spec.JoinTimeoutSeconds = 600
	require.NoError(t, gt.c.Update(context.Background(), &hc))

	assert.Equal(t, humiov1alpha1.HumioNodePhaseProvisioning, gt.join(t))
	assert.Equal(t, 0, gt.patches)
	assert.Nil(t, gt.podMark(t))
}
