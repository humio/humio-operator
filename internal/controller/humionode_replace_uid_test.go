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

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	"github.com/humio/humio-operator/internal/helpers"
	"github.com/humio/humio-operator/internal/humio"
)

// With TLS a new pod takes the name of the first free node certificate, and after a deletion that is
// the deleted pod's own. So the replacement pod has the name the replacement request gives. These tests
// cover how the node tells the two pods apart: by the UID in the request, never by name.
//

const oldPodUID = types.UID("uid-old-pod")
const newPodUID = types.UID("uid-new-pod")

// replaceUIDTest holds a node that has a replacement request for repairTestPodName, and a pod of that
// name which the node owns and can rebuild.
type replaceUIDTest struct {
	hc  *humiov1alpha1.HumioCluster
	hn  *humiov1alpha1.HumioNode
	pod *corev1.Pod
}

func newReplaceUIDTest(podUID types.UID, ready bool) replaceUIDTest {
	hc := &humiov1alpha1.HumioCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "humiocluster", Namespace: testClusterNamespace},
		Spec: humiov1alpha1.HumioClusterSpec{HumioNodeConfig: humiov1alpha1.HumioNodeConfig{
			EnvironmentVariables: []corev1.EnvVar{{Name: EnvVarNodeRoles, Value: "all"}},
			DataVolumePersistentVolumeClaimSpecTemplate: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			},
		}},
	}
	hnp := NewHumioNodeManagerFromHumioCluster(hc)

	hn := newRepairTestHumioNode("humionode-replace")
	hn.Spec.NodePoolName = hnp.GetNodePoolName()
	hn.Annotations = map[string]string{ReplacePodAnnotation: repairTestPodName}
	hn.Status.Phase = humiov1alpha1.HumioNodePhaseActive
	hn.Status.PodName = repairTestPodName
	hn.Status.VolumeClaimName = repairTestClaimName
	// A known number, so the pass makes no call to the pod.
	hn.Status.NodeID = 3

	pod := newRepairTestPod(hn, corev1.PodRunning)
	pod.UID = podUID
	pod.Spec.Containers = []corev1.Container{{
		Name: HumioContainerName,
		Env:  []corev1.EnvVar{{Name: EnvVarNodeRoles, Value: "all"}},
	}}
	// A pod joins on ContainersReady. Ready waits for the join when the pod has a readiness gate. This
	// pod has no gate. With ready true, the kubelet has already marked it Ready.
	pod.Status.Conditions = gatedJoinTestPod(false, ready, false).Status.Conditions
	if ready {
		// A fake client runs no kubelet, so the test sets Ready. The pool is released only on Ready.
		pod.Status.Conditions = append(pod.Status.Conditions,
			corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionTrue})
	}

	return replaceUIDTest{hc: hc, hn: hn, pod: pod}
}

// reconcileOnce runs one pass and returns the stored node, and whether the pod still exists and is
// not terminating.
func (tt replaceUIDTest) reconcileOnce(t *testing.T, funcs interceptor.Funcs) (humiov1alpha1.HumioNode, bool) {
	t.Helper()
	fakeClient := fake.NewClientBuilder().WithScheme(humioNodeFinalizerScheme(t)).
		WithObjects(tt.hc, tt.hn, tt.pod).
		WithStatusSubresource(&humiov1alpha1.HumioNode{}).
		WithInterceptorFuncs(funcs).
		Build()
	reconciler := &HumioNodeReconciler{
		Client:       fakeClient,
		APIReader:    fakeClient,
		CommonConfig: CommonConfig{EnableFinalizers: helpers.BoolPtr(true)},
		HumioClient:  humio.NewMockClient(),
		BaseLogger:   logr.Discard(),
		Log:          logr.Discard(),
	}

	_, _ = reconciler.Reconcile(context.Background(),
		reconcile.Request{NamespacedName: client.ObjectKeyFromObject(tt.hn)})

	var stored humiov1alpha1.HumioNode
	assert.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(tt.hn), &stored))
	var pod corev1.Pod
	err := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(tt.pod), &pod)
	if err != nil && !k8serrors.IsNotFound(err) {
		t.Fatalf("reading the pod: %v", err)
	}
	return stored, err == nil && pod.DeletionTimestamp == nil
}

// withRequestForTheOldPod sets the UID half of the replacement request to oldPodUID.
func (tt replaceUIDTest) withRequestForTheOldPod() replaceUIDTest {
	tt.hn.Annotations[ReplacePodUIDAnnotation] = string(oldPodUID)
	return tt
}

// joinedButNotReady leaves the pod as the HumioNode leaves it when it joins: the join gate, and the join
// condition written. The kubelet has not yet set Ready true. With readyEntry false the pod has no Ready
// condition at all, which is the state before the kubelet first writes it.
func (tt replaceUIDTest) joinedButNotReady(readyEntry bool) replaceUIDTest {
	tt.pod.Spec.ReadinessGates = []corev1.PodReadinessGate{{ConditionType: HumioNodeJoinedPodCondition}}
	conditions := []corev1.PodCondition{{Type: HumioNodeJoinedPodCondition, Status: corev1.ConditionTrue}}
	for _, cond := range tt.pod.Status.Conditions {
		if cond.Type != corev1.PodReady {
			conditions = append(conditions, cond)
		}
	}
	if readyEntry {
		conditions = append(conditions, corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionFalse})
	}
	tt.pod.Status.Conditions = conditions
	return tt
}

// TestReplacementKeepsANewPodThatReusesTheOldName covers the loop itself. The request names the pod
// with UID oldPodUID, and the new pod has the same name and another UID. The node must keep the new
// pod, and end the replacement once that pod is ready.
func TestReplacementKeepsANewPodThatReusesTheOldName(t *testing.T) {
	t.Run("the new pod is ready, so the replacement ends", func(t *testing.T) {
		tt := newReplaceUIDTest(newPodUID, true).withRequestForTheOldPod()
		tt.hn.Status.Phase = humiov1alpha1.HumioNodePhaseReplacing

		stored, podKept := tt.reconcileOnce(t, interceptor.Funcs{})

		assert.True(t, podKept, "the new pod has the requested name but not the requested UID")
		assert.NotContains(t, stored.Annotations, ReplacePodAnnotation, "the new pod is ready, so the pool is released")
		assert.NotContains(t, stored.Annotations, ReplacePodUIDAnnotation, "both halves of the request go together")
	})

	t.Run("the new pod is not ready, so the replacement goes on", func(t *testing.T) {
		tt := newReplaceUIDTest(newPodUID, false).withRequestForTheOldPod()
		tt.hn.Status.Phase = humiov1alpha1.HumioNodePhaseReplacing

		stored, podKept := tt.reconcileOnce(t, interceptor.Funcs{})

		assert.True(t, podKept, "the new pod has the requested name but not the requested UID")
		assert.Equal(t, repairTestPodName, stored.Annotations[ReplacePodAnnotation],
			"the pool stays held until the new pod is ready")
		assert.Equal(t, string(oldPodUID), stored.Annotations[ReplacePodUIDAnnotation])
	})

	for _, tc := range []struct {
		name       string
		readyEntry bool
	}{
		{name: "the new pod has joined but is not Ready, so the pool stays held", readyEntry: true},
		{name: "the new pod has joined and has no Ready condition yet, so the pool stays held", readyEntry: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tt := newReplaceUIDTest(newPodUID, true).withRequestForTheOldPod().joinedButNotReady(tc.readyEntry)
			tt.hn.Status.Phase = humiov1alpha1.HumioNodePhaseReplacing

			stored, podKept := tt.reconcileOnce(t, interceptor.Funcs{})

			assert.True(t, podKept)
			assert.Equal(t, humiov1alpha1.HumioNodePhaseActive, stored.Status.Phase)
			assert.Equal(t, repairTestPodName, stored.Annotations[ReplacePodAnnotation],
				"releasing now lets the next node of the pool be taken down while this pod is still out of the Service")
		})
	}

	t.Run("the requested UID is the pod's own, so the pod is the old one and goes", func(t *testing.T) {
		tt := newReplaceUIDTest(oldPodUID, true).withRequestForTheOldPod()

		stored, podKept := tt.reconcileOnce(t, interceptor.Funcs{})

		assert.False(t, podKept)
		assert.Equal(t, humiov1alpha1.HumioNodePhaseReplacing, stored.Status.Phase)
	})
}

// TestReplacementWithNoUIDWritesThePodsUIDBeforeTheDelete covers a request from an operator that wrote no UID.
// The node writes its pod's UID into the request before the delete. Otherwise, under TLS, the next pod has the same name,
// reads as the pod to replace, and the node deletes it for ever.
func TestReplacementWithNoUIDWritesThePodsUIDBeforeTheDelete(t *testing.T) {
	t.Run("the delete works", func(t *testing.T) {
		tt := newReplaceUIDTest(oldPodUID, true)

		stored, podKept := tt.reconcileOnce(t, interceptor.Funcs{})

		assert.False(t, podKept, "the requested pod is replaced")
		assert.Equal(t, humiov1alpha1.HumioNodePhaseReplacing, stored.Status.Phase)
		assert.Equal(t, string(oldPodUID), stored.Annotations[ReplacePodUIDAnnotation])
	})

	t.Run("the delete fails", func(t *testing.T) {
		tt := newReplaceUIDTest(oldPodUID, true)
		failDelete := interceptor.Funcs{
			Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
				return errors.New("delete refused for the test")
			},
		}

		stored, podKept := tt.reconcileOnce(t, failDelete)

		assert.True(t, podKept)
		assert.Equal(t, string(oldPodUID), stored.Annotations[ReplacePodUIDAnnotation],
			"the UID is written before the delete is tried")
	})
}

// TestAFailedReleaseKeepsTheWholeRequest covers the end of a replacement. One write removes both halves of the request,
// so a failed write leaves both, and the next pass ends the replacement.
func TestAFailedReleaseKeepsTheWholeRequest(t *testing.T) {
	tt := newReplaceUIDTest(newPodUID, true).withRequestForTheOldPod()
	tt.hn.Status.Phase = humiov1alpha1.HumioNodePhaseReplacing
	failNodeUpdate := interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, isNode := obj.(*humiov1alpha1.HumioNode); isNode {
				return errors.New("update refused for the test")
			}
			return c.Update(ctx, obj, opts...)
		},
	}

	stored, podKept := tt.reconcileOnce(t, failNodeUpdate)

	assert.True(t, podKept)
	assert.Equal(t, repairTestPodName, stored.Annotations[ReplacePodAnnotation])
	assert.Equal(t, string(oldPodUID), stored.Annotations[ReplacePodUIDAnnotation])
}

// TestTheClaimIsRememberedBeforeThePodIsDeleted covers a record from an operator that kept no claim name,
// so the field is empty until a full pass. The record must store the pod's claim before a replacement or repair deletes the pod.
// Otherwise the next pod can take a spare claim and return as a new LogScale node with no data.
func TestTheClaimIsRememberedBeforeThePodIsDeleted(t *testing.T) {
	t.Run("a replacement", func(t *testing.T) {
		tt := newReplaceUIDTest(oldPodUID, true).withRequestForTheOldPod()
		tt.hn.Status.VolumeClaimName = ""

		stored, podKept := tt.reconcileOnce(t, interceptor.Funcs{})

		assert.False(t, podKept, "the requested pod is replaced")
		assert.Equal(t, repairTestClaimName, stored.Status.VolumeClaimName)
	})

	t.Run("a repair", func(t *testing.T) {
		hn := newRepairTestHumioNode("humionode-repair-claim")
		pod := newRepairTestPod(hn, corev1.PodFailed)

		c := reconcileRepairTest(t, hn, pod)

		var stored humiov1alpha1.HumioNode
		assert.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(hn), &stored))
		assert.True(t, repairTestPodIsGone(t, c), "the failed pod is deleted")
		assert.Equal(t, repairTestClaimName, stored.Status.VolumeClaimName)
	})
}
