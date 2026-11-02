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

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	"github.com/humio/humio-operator/internal/helpers"
	"github.com/humio/humio-operator/internal/humio"
	"github.com/humio/humio-operator/internal/kubernetes"
)

// A HumioNode repairs its own pod when that pod can never serve again. HumioCluster's old clean-up
// loop deletes such pods, but it must not touch a pod a HumioNode owns, and nothing else asks for a
// new one. Without these repairs the node reports Provisioning for ever and the pool is one node short.
//
// These are plain go test functions. Other files in this package call RunSpecs, so run them by name.

const repairTestPodName = "humiocluster-core-repair"
const repairTestClaimName = "humiocluster-core-claim"

// newRepairTestHumioNode returns a live HumioNode naming a pool no cluster provides, so the rebuild
// after a repair is a no-op and the test sees only the repair.
func newRepairTestHumioNode(name string) *humiov1alpha1.HumioNode {
	return &humiov1alpha1.HumioNode{
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			Namespace:  testClusterNamespace,
			Finalizers: []string{HumioNodeFinalizer},
			UID:        types.UID("uid-" + name),
		},
		Spec: humiov1alpha1.HumioNodeSpec{ClusterName: "humiocluster", NodePoolName: "no-such-pool"},
	}
}

// newRepairTestPod returns the node's own pod in the given phase, mounting repairTestClaimName.
func newRepairTestPod(hn *humiov1alpha1.HumioNode, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      repairTestPodName,
			Namespace: hn.Namespace,
			Labels:    map[string]string{kubernetes.HumioNodeLabelName: hn.Name},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: humiov1alpha1.GroupVersion.String(),
				Kind:       "HumioNode",
				Name:       hn.Name,
				UID:        hn.UID,
			}},
		},
		Spec: corev1.PodSpec{Volumes: []corev1.Volume{{
			Name: HumioDataVolumeName,
			VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
				ClaimName: repairTestClaimName,
			}},
		}}},
		Status: corev1.PodStatus{Phase: phase},
	}
}

// newTerminatingClaim returns the claim with a deletion timestamp that stays, as pvc-protection holds a
// claim a pod still refers to.
func newTerminatingClaim(namespace string) *corev1.PersistentVolumeClaim {
	now := metav1.Now()
	return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
		Name:              repairTestClaimName,
		Namespace:         namespace,
		DeletionTimestamp: &now,
		Finalizers:        []string{"kubernetes.io/pvc-protection"},
	}}
}

func reconcileRepairTest(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()

	hc := &humiov1alpha1.HumioCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "humiocluster", Namespace: testClusterNamespace},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(humioNodeFinalizerScheme(t)).
		WithObjects(append(objects, hc)...).
		WithStatusSubresource(&humiov1alpha1.HumioNode{}).
		Build()
	reconciler := &HumioNodeReconciler{
		Client:       fakeClient,
		APIReader:    fakeClient,
		CommonConfig: CommonConfig{EnableFinalizers: helpers.BoolPtr(true)},
		BaseLogger:   logr.Discard(),
		Log:          logr.Discard(),
	}

	for _, obj := range objects {
		if hn, isNode := obj.(*humiov1alpha1.HumioNode); isNode {
			_, err := reconciler.Reconcile(context.Background(),
				reconcile.Request{NamespacedName: client.ObjectKeyFromObject(hn)})
			assert.NoError(t, err)
		}
	}
	return fakeClient
}

func repairTestPodIsGone(t *testing.T, c client.Client) bool {
	t.Helper()
	var pod corev1.Pod
	err := c.Get(context.Background(), client.ObjectKey{Namespace: testClusterNamespace, Name: repairTestPodName}, &pod)
	return err != nil || pod.DeletionTimestamp != nil
}

// TestHumioNodeRebuildsAPodThatStoppedForGood covers a pod the kubelet evicted, or any pod in a
// terminal phase. The pod object stays, so a node that builds a pod only when it finds none waits for
// ever. Its claim still exists, so the rebuild returns as the same LogScale node, with its data.
func TestHumioNodeRebuildsAPodThatStoppedForGood(t *testing.T) {
	for _, phase := range []corev1.PodPhase{corev1.PodFailed, corev1.PodSucceeded} {
		t.Run(string(phase), func(t *testing.T) {
			hn := newRepairTestHumioNode("humionode-terminal")
			pod := newRepairTestPod(hn, phase)
			pod.Status.Reason = "Evicted"

			c := reconcileRepairTest(t, hn, pod)
			assert.True(t, repairTestPodIsGone(t, c),
				"a pod that can never run again must be deleted, so the node builds a new one")
		})
	}
}

// TestHumioNodeDeletesItsPendingPodWhenTheClaimIsBeingDeleted covers a disk on a machine that is gone.
// The pod waits for a machine that will never return, and pvc-protection keeps the claim while the pod
// refers to it. Deleting the pod is what lets the claim go.
func TestHumioNodeDeletesItsPendingPodWhenTheClaimIsBeingDeleted(t *testing.T) {
	hn := newRepairTestHumioNode("humionode-lost-disk")
	c := reconcileRepairTest(t, hn, newRepairTestPod(hn, corev1.PodPending), newTerminatingClaim(hn.Namespace))
	assert.True(t, repairTestPodIsGone(t, c), "the pod holds the claim that is going, so it must go first")
}

// TestHumioNodeKeepsItsPodInEveryOtherCase is the control for the two tests above. Without it, a
// reconciler that deletes every pod would pass them both.
func TestHumioNodeKeepsItsPodInEveryOtherCase(t *testing.T) {
	for _, tc := range []struct {
		name  string
		phase corev1.PodPhase
		claim *corev1.PersistentVolumeClaim
	}{
		{name: "pending, claim not being deleted", phase: corev1.PodPending,
			claim: &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
				Name: repairTestClaimName, Namespace: testClusterNamespace}}},
		{name: "running, claim being deleted", phase: corev1.PodRunning,
			claim: newTerminatingClaim(testClusterNamespace)},
		{name: "pending, claim not found", phase: corev1.PodPending},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hn := newRepairTestHumioNode("humionode-keep")
			objects := []client.Object{hn, newRepairTestPod(hn, tc.phase)}
			if tc.claim != nil {
				objects = append(objects, tc.claim)
			}
			c := reconcileRepairTest(t, objects...)
			assert.False(t, repairTestPodIsGone(t, c), "a pod that may still run must be left alone")
		})
	}
}

// rememberedClaimTest builds a reconciler whose cache and API server can disagree about the claim.
func rememberedClaimTest(t *testing.T, cached, live []client.Object) (*HumioNodeReconciler,
	*HumioNodePool, *humiov1alpha1.HumioNode, *record.FakeRecorder) {
	t.Helper()

	hc := &humiov1alpha1.HumioCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "humiocluster", Namespace: testClusterNamespace},
	}
	hnp := NewHumioNodeManagerFromHumioCluster(hc)
	withPoolLabels := func(objects []client.Object) []client.Object {
		for _, obj := range objects {
			obj.SetLabels(hnp.GetNodePoolLabels())
		}
		return objects
	}
	scheme := humioNodeFinalizerScheme(t)
	recorder := record.NewFakeRecorder(10)
	hn := newRepairTestHumioNode("humionode-remembered")
	hn.Status.VolumeClaimName = repairTestClaimName

	// The node is in the cached client, because forgetting a lost claim writes its status.
	return &HumioNodeReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(append(withPoolLabels(cached), hn)...).
			WithStatusSubresource(&humiov1alpha1.HumioNode{}).Build(),
		APIReader:  fake.NewClientBuilder().WithScheme(scheme).WithObjects(withPoolLabels(live)...).Build(),
		Recorder:   recorder,
		BaseLogger: logr.Discard(),
		Log:        logr.Discard(),
	}, hnp, hn, recorder
}

// TestRequireRememberedClaimForgetsAClaimThatIsGone covers the end of a lost disk. The claim is gone
// for good, so waiting for it waits for ever. The node takes a fresh claim and returns as a new
// LogScale node with no data, and an Event says so.
func TestRequireRememberedClaimForgetsAClaimThatIsGone(t *testing.T) {
	reconciler, hnp, hn, recorder := rememberedClaimTest(t, nil, nil)

	source, err := reconciler.requireRememberedClaim(context.Background(), hnp, hn, nil)
	assert.NoError(t, err, "a claim the API server does not have must not stop the rebuild")
	assert.Nil(t, source.PersistentVolumeClaim, "no claim is required, so the node takes a free one")
	assert.Len(t, recorder.Events, 1, "a node that returns with no data must say so")
}

// TestRequireRememberedClaimWaitsWhileTheCacheMayBeBehind is the rule that protects the data. The cache
// can miss a claim that exists. Forgetting it then puts the node on a new disk, and loses its data.
func TestRequireRememberedClaimWaitsWhileTheCacheMayBeBehind(t *testing.T) {
	claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
		Name: repairTestClaimName, Namespace: testClusterNamespace}}
	reconciler, hnp, hn, recorder := rememberedClaimTest(t, nil, []client.Object{claim})

	_, err := reconciler.requireRememberedClaim(context.Background(), hnp, hn, nil)
	assert.Error(t, err, "the API server still has the claim, so the node must wait for the cache")
	assert.Empty(t, recorder.Events)
}

// TestRequireRememberedClaimWaitsWhileTheClaimIsBeingDeleted covers the gap before a lost claim goes.
// Building on a claim that is being deleted gives a pod that can never start.
func TestRequireRememberedClaimWaitsWhileTheClaimIsBeingDeleted(t *testing.T) {
	claim := newTerminatingClaim(testClusterNamespace)
	reconciler, hnp, hn, _ := rememberedClaimTest(t, []client.Object{claim}, []client.Object{claim.DeepCopy()})

	_, err := reconciler.requireRememberedClaim(context.Background(), hnp, hn, nil)
	assert.Error(t, err, "the claim is going, so the node must wait until it has gone")
}

// TestClaimsRememberedByOtherNodes covers the claims a node must never take as "free". A node that is
// replacing its pod leaves its claim unmounted for a while. A node that takes it boots on the other
// node's disk, with the other node's LogScale identity, and the other node then waits for ever.
func TestClaimsRememberedByOtherNodes(t *testing.T) {
	node := func(name, pool, claim string) *humiov1alpha1.HumioNode {
		hn := &humiov1alpha1.HumioNode{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testClusterNamespace},
			Spec:       humiov1alpha1.HumioNodeSpec{NodePoolName: pool},
		}
		hn.Status.VolumeClaimName = claim
		return hn
	}
	self := node("self", "pool-a", "claim-self")
	fakeClient := fake.NewClientBuilder().WithScheme(humioNodeFinalizerScheme(t)).WithObjects(
		self,
		node("replacing", "pool-a", "claim-replacing"),
		node("new", "pool-a", ""),
		node("other-pool", "pool-b", "claim-other-pool"),
	).WithStatusSubresource(&humiov1alpha1.HumioNode{}).Build()
	reconciler := &HumioNodeReconciler{Client: fakeClient, BaseLogger: logr.Discard(), Log: logr.Discard()}

	got, err := reconciler.claimsRememberedByOtherNodes(context.Background(), self)
	assert.NoError(t, err)
	assert.Equal(t, map[string]struct{}{"claim-replacing": {}}, got,
		"only the claims of OTHER nodes in the SAME pool are held")
}

// TestReplacementChecksTheDepartedPodOnce covers the check that tells whether LogScale held a replaced
// node's data. It must run once, after the old pod has gone. The rebuild can wait for minutes while the
// old pod still holds the claim, and a check on every pass then repeats a LogScale call and its warning
// about every five seconds.
func TestReplacementChecksTheDepartedPodOnce(t *testing.T) {
	const departedPod = "humiocluster-core-departed"
	hc := &humiov1alpha1.HumioCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "humiocluster", Namespace: testClusterNamespace},
		Spec: humiov1alpha1.HumioClusterSpec{HumioNodeConfig: humiov1alpha1.HumioNodeConfig{
			DataVolumePersistentVolumeClaimSpecTemplate: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			},
		}},
	}
	hnp := NewHumioNodeManagerFromHumioCluster(hc)

	hn := newRepairTestHumioNode("humionode-departed")
	hn.Spec.NodePoolName = hnp.GetNodePoolName()
	hn.Annotations = map[string]string{ReplacePodAnnotation: departedPod}
	hn.Status.Phase = humiov1alpha1.HumioNodePhaseReplacing
	hn.Status.PodName = departedPod
	hn.Status.VolumeClaimName = repairTestClaimName
	// The departed pod's node number, learned while it ran. The check reads LogScale by that number.
	hn.Status.NodeID = 3

	// Another pod of the pool still mounts the claim, so the rebuild must wait.
	holder := newRepairTestPod(hn, corev1.PodRunning)
	holder.Name = "humiocluster-core-holder"
	holder.Labels = hnp.GetNodePoolLabels()
	holder.OwnerReferences = nil

	adminToken := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      hc.Name + "-" + kubernetes.ServiceTokenSecretNameSuffix,
			Namespace: hc.Namespace,
		},
		Data: map[string][]byte{"token": []byte("test-token")},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(humioNodeFinalizerScheme(t)).
		WithObjects(hc, hn, holder, adminToken).
		WithStatusSubresource(&humiov1alpha1.HumioNode{}).
		Build()
	mockClient := humio.NewMockClient()
	reconciler := &HumioNodeReconciler{
		Client:       fakeClient,
		APIReader:    fakeClient,
		CommonConfig: CommonConfig{EnableFinalizers: helpers.BoolPtr(true)},
		HumioClient:  mockClient,
		BaseLogger:   logr.Discard(),
		Log:          logr.Discard(),
	}

	for i := 0; i < 3; i++ {
		_, err := reconciler.Reconcile(context.Background(),
			reconcile.Request{NamespacedName: client.ObjectKeyFromObject(hn)})
		assert.Error(t, err, "the claim is still held, so every pass must wait")
	}

	assert.Equal(t, 1, mockClient.Eviction.ClusterReads,
		"the departed pod is checked once, not on every pass of the wait")
}

// TestLostClaimIsReportedOnce covers a node whose remembered claim is gone for good, while the rest of
// its rebuild fails. Here the bootstrap token is missing, so every pass fails after the claim step and
// retries. The node must forget the claim at once. Otherwise every retry asks the API server again,
// and writes the same warning and the same Event again.
func TestLostClaimIsReportedOnce(t *testing.T) {
	hc := &humiov1alpha1.HumioCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "humiocluster", Namespace: testClusterNamespace},
		Spec: humiov1alpha1.HumioClusterSpec{HumioNodeConfig: humiov1alpha1.HumioNodeConfig{
			DataVolumePersistentVolumeClaimSpecTemplate: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			},
		}},
	}
	hnp := NewHumioNodeManagerFromHumioCluster(hc)

	hn := newRepairTestHumioNode("humionode-lost-claim")
	hn.Spec.NodePoolName = hnp.GetNodePoolName()
	hn.Status.Phase = humiov1alpha1.HumioNodePhaseProvisioning
	hn.Status.VolumeClaimName = repairTestClaimName

	fakeClient := fake.NewClientBuilder().WithScheme(humioNodeFinalizerScheme(t)).
		WithObjects(hc, hn).
		WithStatusSubresource(&humiov1alpha1.HumioNode{}).
		Build()
	recorder := record.NewFakeRecorder(10)
	reconciler := &HumioNodeReconciler{
		Client:       fakeClient,
		APIReader:    fakeClient,
		CommonConfig: CommonConfig{EnableFinalizers: helpers.BoolPtr(true)},
		HumioClient:  humio.NewMockClient(),
		Recorder:     recorder,
		BaseLogger:   logr.Discard(),
		Log:          logr.Discard(),
	}

	for i := 0; i < 3; i++ {
		_, err := reconciler.Reconcile(context.Background(),
			reconcile.Request{NamespacedName: client.ObjectKeyFromObject(hn)})
		assert.Error(t, err, "no bootstrap token exists, so every build must fail after the claim step")
	}

	lost := 0
	for len(recorder.Events) > 0 {
		if event := <-recorder.Events; strings.Contains(event, "VolumeClaimLost") {
			lost++
		}
	}
	assert.Equal(t, 1, lost, "a lost claim is reported once, not on every retry")

	var stored humiov1alpha1.HumioNode
	assert.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(hn), &stored))
	assert.Empty(t, stored.Status.VolumeClaimName, "the node forgets a claim the API server reports gone")
}

// TestReplacementChecksTheNodeRoleAgain covers a node role change that arrives after HumioCluster asked
// for a replacement. HumioCluster checked the role when it wrote the request. The pool can change
// before the node acts on it. LogScale refuses to start a node whose role changed on a surviving disk,
// so the node must check again before it deletes the pod it cannot rebuild.
//
// The first case is the control: with the role unchanged, the same fixture does delete the pod.
func TestReplacementChecksTheNodeRoleAgain(t *testing.T) {
	tests := []struct {
		name        string
		wantedRoles string
		wantDeleted bool
	}{
		{name: "the role is unchanged, so the pod is replaced", wantedRoles: "all", wantDeleted: true},
		{name: "the role changed after the request, so the pod is kept", wantedRoles: "ingestonly", wantDeleted: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hc := &humiov1alpha1.HumioCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "humiocluster", Namespace: testClusterNamespace},
				Spec: humiov1alpha1.HumioClusterSpec{HumioNodeConfig: humiov1alpha1.HumioNodeConfig{
					EnvironmentVariables: []corev1.EnvVar{{Name: EnvVarNodeRoles, Value: tt.wantedRoles}},
					DataVolumePersistentVolumeClaimSpecTemplate: corev1.PersistentVolumeClaimSpec{
						AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					},
				}},
			}
			hnp := NewHumioNodeManagerFromHumioCluster(hc)

			hn := newRepairTestHumioNode("humionode-role")
			hn.Spec.NodePoolName = hnp.GetNodePoolName()
			hn.Annotations = map[string]string{ReplacePodAnnotation: repairTestPodName}
			hn.Status.Phase = humiov1alpha1.HumioNodePhaseActive
			hn.Status.PodName = repairTestPodName
			hn.Status.VolumeClaimName = repairTestClaimName

			pod := newRepairTestPod(hn, corev1.PodRunning)
			pod.Spec.Containers = []corev1.Container{{
				Name: HumioContainerName,
				Env:  []corev1.EnvVar{{Name: EnvVarNodeRoles, Value: "all"}},
			}}

			fakeClient := fake.NewClientBuilder().WithScheme(humioNodeFinalizerScheme(t)).
				WithObjects(hc, hn, pod).
				WithStatusSubresource(&humiov1alpha1.HumioNode{}).
				Build()
			recorder := record.NewFakeRecorder(10)
			reconciler := &HumioNodeReconciler{
				Client:       fakeClient,
				APIReader:    fakeClient,
				CommonConfig: CommonConfig{EnableFinalizers: helpers.BoolPtr(true)},
				HumioClient:  humio.NewMockClient(),
				Recorder:     recorder,
				BaseLogger:   logr.Discard(),
				Log:          logr.Discard(),
			}

			_, _ = reconciler.Reconcile(context.Background(),
				reconcile.Request{NamespacedName: client.ObjectKeyFromObject(hn)})

			var stored humiov1alpha1.HumioNode
			assert.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(hn), &stored))
			podErr := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(pod), &corev1.Pod{})

			refused := 0
			for len(recorder.Events) > 0 {
				if event := <-recorder.Events; strings.Contains(event, "NodeRoleChangeRefused") {
					refused++
				}
			}

			if tt.wantDeleted {
				assert.True(t, k8serrors.IsNotFound(podErr), "the control case must delete the pod")
				assert.Equal(t, humiov1alpha1.HumioNodePhaseReplacing, stored.Status.Phase)
				assert.Equal(t, 0, refused)
			} else {
				assert.NoError(t, podErr, "a pod whose replacement could not start must be kept")
				assert.NotEqual(t, humiov1alpha1.HumioNodePhaseReplacing, stored.Status.Phase)
				assert.Equal(t, 1, refused, "the refusal must be visible to an operator")
			}
		})
	}
}

// TestNodeRoleChangedCannotReadARoleFromEnvFrom covers NODE_ROLES set only through
// environmentVariablesSource. The guard cannot read a ConfigMap or a Secret, so it must not report
// "unchanged". A changed role there still replaces the pod, through the env-var-source hash, and
// LogScale then refuses to start the new pod on its old disk.
func TestNodeRoleChangedCannotReadARoleFromEnvFrom(t *testing.T) {
	envFrom := []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
		LocalObjectReference: corev1.LocalObjectReference{Name: "roles"}}}}
	hc := &humiov1alpha1.HumioCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "humiocluster", Namespace: testClusterNamespace},
		Spec: humiov1alpha1.HumioClusterSpec{HumioNodeConfig: humiov1alpha1.HumioNodeConfig{
			EnvironmentVariablesSource: envFrom,
		}},
	}
	hnp := NewHumioNodeManagerFromHumioCluster(hc)

	hn := newRepairTestHumioNode("humionode-envfrom")
	pod := newRepairTestPod(hn, corev1.PodRunning)
	pod.Spec.Containers = []corev1.Container{{Name: HumioContainerName, EnvFrom: envFrom}}
	assert.NotEmpty(t, dataVolumeClaimName(pod), "the fixture pod must keep a disk, or the guard does not apply")

	_, _, changed, known := nodeRoleChanged(hnp, pod)
	assert.False(t, changed)
	assert.False(t, known, "a role read through envFrom cannot be compared, so the result must be unknown")
}

// TestHumioNodeKeepsItsClaimWhenItsPoolIsMissing covers a node with no pod whose pool is gone from the
// spec, for example after a pool name typo. The node cannot build a pod, but it must remember its claim.
// If the pool comes back, a node that forgot its claim can take another disk and return as a new
// LogScale node, and the old node's data is left behind.
func TestHumioNodeKeepsItsClaimWhenItsPoolIsMissing(t *testing.T) {
	hc := &humiov1alpha1.HumioCluster{ObjectMeta: metav1.ObjectMeta{Name: "humiocluster", Namespace: testClusterNamespace}}
	hn := newRepairTestHumioNode("humionode-nopool")
	hn.Status.Phase = humiov1alpha1.HumioNodePhaseProvisioning
	hn.Status.VolumeClaimName = repairTestClaimName

	fakeClient := fake.NewClientBuilder().WithScheme(humioNodeFinalizerScheme(t)).
		WithObjects(hc, hn).
		WithStatusSubresource(&humiov1alpha1.HumioNode{}).
		Build()
	reconciler := &HumioNodeReconciler{
		Client:       fakeClient,
		APIReader:    fakeClient,
		CommonConfig: CommonConfig{EnableFinalizers: helpers.BoolPtr(true)},
		HumioClient:  humio.NewMockClient(),
		BaseLogger:   logr.Discard(),
		Log:          logr.Discard(),
	}

	_, err := reconciler.Reconcile(context.Background(),
		reconcile.Request{NamespacedName: client.ObjectKeyFromObject(hn)})
	assert.NoError(t, err)

	var stored humiov1alpha1.HumioNode
	assert.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(hn), &stored))
	assert.Equal(t, repairTestClaimName, stored.Status.VolumeClaimName,
		"a node that cannot build a pod must not forget its claim")
}
