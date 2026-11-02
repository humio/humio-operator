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

package humionodes

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	"github.com/humio/humio-operator/internal/controller"
	"github.com/humio/humio-operator/internal/controller/suite"
	"github.com/humio/humio-operator/internal/controller/versions"
	"github.com/humio/humio-operator/internal/helpers"
	"github.com/humio/humio-operator/internal/humio"
	"github.com/humio/humio-operator/internal/kubernetes"
)

// humioNodeLabel is the lookup label that createPod sets on every pod owned by a HumioNode.
// findOwnedPod uses it to narrow the list. The ownerReference UID check proves ownership.
const humioNodeLabel = "humio.com/humionode"

// newFixtureCluster returns a HumioCluster to use as a HumioNode fixture.
// It replaces the PVC data volume with an EmptyDir. With PVCs enabled, pod construction looks for
// a free PVC and fails when none exists. The two fields exclude each other, so clear the template.
// DisableInitContainer avoids the need for an init service-account secret.
// TLS is off. With spec.TLS unset and cert-manager installed, TLS turns on, and createPod fails
// because only HumioClusterReconciler creates the node Certificate.
func newFixtureCluster(key types.NamespacedName) *humiov1alpha1.HumioCluster {
	hc := suite.ConstructBasicSingleNodeHumioCluster(key, true)
	hc.Spec.DataVolumePersistentVolumeClaimSpecTemplate = corev1.PersistentVolumeClaimSpec{}
	hc.Spec.DataVolumeSource = corev1.VolumeSource{
		EmptyDir: &corev1.EmptyDirVolumeSource{},
	}
	hc.Spec.DisableInitContainer = true
	hc.Spec.TLS = &humiov1alpha1.HumioClusterTLSSpec{Enabled: ptr.To(false)}
	return hc
}

// createFixtureCluster creates the HumioCluster and stands in for the HumioCluster controllers
// that this suite does not register.
// newPodAttachments needs a HumioBootstrapToken with a filled status, and the humio ServiceAccount.
// The three Simulate calls create them, in this order. Keep all three:
// SimulateHumioBootstrapTokenCreatingSecretAndUpdatingStatus only waits for the resource.
// Envtest runs no ServiceAccount admission plugin, so it accepts a missing ServiceAccount.
// A real cluster does not.
// The expectedState is not HumioClusterStateRunning, so CreateAndBootstrapCluster returns after
// Create. No HumioClusterReconciler runs here, so only the HumioNode reconciler creates pods.
func createFixtureCluster(ctx context.Context, key types.NamespacedName) *humiov1alpha1.HumioCluster {
	return bootstrapFixtureCluster(ctx, key, newFixtureCluster(key))
}

// newPvcFixtureCluster returns a fixture whose data volume is a PersistentVolumeClaim. It clears
// DataVolumeSource because the two fields exclude each other. It disables the init container and
// TLS for the reasons that newFixtureCluster gives.
// Only a pool with claims can lose data by mounting the wrong one, so only there does the
// remembered-claim rule matter.
func newPvcFixtureCluster(key types.NamespacedName) *humiov1alpha1.HumioCluster {
	hc := suite.ConstructBasicSingleNodeHumioCluster(key, true)
	hc.Spec.DataVolumeSource = corev1.VolumeSource{}
	hc.Spec.DisableInitContainer = true
	hc.Spec.TLS = &humiov1alpha1.HumioClusterTLSSpec{Enabled: ptr.To(false)}
	return hc
}

// createPvcFixtureCluster creates a claim-backed fixture cluster.
func createPvcFixtureCluster(ctx context.Context, key types.NamespacedName) *humiov1alpha1.HumioCluster {
	return bootstrapFixtureCluster(ctx, key, newPvcFixtureCluster(key))
}

// bootstrapFixtureCluster creates hc and stands in for the HumioCluster controllers that this suite
// does not register. See createFixtureCluster.
func bootstrapFixtureCluster(ctx context.Context, key types.NamespacedName, hc *humiov1alpha1.HumioCluster) *humiov1alpha1.HumioCluster {
	suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, hc, true, "", testTimeout)
	suite.SimulateHumioClusterCreatingBootstrapToken(ctx, k8sClient, hc)
	suite.SimulateHumioClusterCreatingServiceAccount(ctx, k8sClient, hc)
	suite.SimulateHumioBootstrapTokenCreatingSecretAndUpdatingStatus(ctx, key, k8sClient, testTimeout, hc)

	return hc
}

// createPoolClaim creates one claim with the default pool's labels, so pvcListForNodePool returns it.
// It stays Pending, because envtest has no provisioner. filterSchedulablePVCs accepts a Pending claim.
func createPoolClaim(ctx context.Context, hc *humiov1alpha1.HumioCluster, name string) {
	labels := kubernetes.LabelsForHumio(hc.Name)
	labels[kubernetes.NodePoolLabelName] = hc.Name

	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: hc.Namespace,
			Labels:    labels,
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			},
		},
	}
	Expect(k8sClient.Create(ctx, pvc)).To(Succeed())
}

// claimOfPod returns the claim the pod mounts for its data volume, or "".
func claimOfPod(pod corev1.Pod) string {
	for _, volume := range pod.Spec.Volumes {
		if volume.Name == controller.HumioDataVolumeName && volume.PersistentVolumeClaim != nil {
			return volume.PersistentVolumeClaim.ClaimName
		}
	}
	return ""
}

// newBasicHumioNode returns a HumioNode for the cluster's default pool.
// NodePoolName holds the full cluster-prefixed pool name. For the default pool this is the cluster
// name. A raw suffix or "" leaves the node in Provisioning for ever.
func newBasicHumioNode(clusterKey types.NamespacedName, clusterName string) *humiov1alpha1.HumioNode {
	return &humiov1alpha1.HumioNode{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s-node-0", clusterKey.Name),
			Namespace: clusterKey.Namespace,
		},
		Spec: humiov1alpha1.HumioNodeSpec{
			ClusterName:  clusterName,
			NodePoolName: clusterName,
		},
	}
}

// waitForOnePod waits until the HumioNode has exactly one pod, and returns it.
func waitForOnePod(ctx context.Context, hn *humiov1alpha1.HumioNode) corev1.Pod {
	EventuallyWithOffset(1, func() int {
		return len(podsForHumioNode(ctx, hn.Namespace, hn.Name))
	}, testTimeout, suite.TestInterval).Should(Equal(1))
	return podsForHumioNode(ctx, hn.Namespace, hn.Name)[0]
}

// annotateHumioNode writes a replacement request (ReplacePodAnnotation) for the named pod on the
// live HumioNode, retrying on conflict.
// It reads the object again, because the reconciler has usually changed the caller's copy.
func annotateHumioNode(ctx context.Context, hn *humiov1alpha1.HumioNode, value string) {
	ExpectWithOffset(1, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var updated humiov1alpha1.HumioNode
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(hn), &updated); err != nil {
			return err
		}
		if updated.Annotations == nil {
			updated.Annotations = map[string]string{}
		}
		updated.Annotations[controller.ReplacePodAnnotation] = value
		return k8sClient.Update(ctx, &updated)
	})).To(Succeed())
}

// evictionSetCalls counts the mark and unmark calls that the mock client recorded.
// Every replacement spec compares this before and after. A replacement must tell LogScale nothing,
// because marking a node for eviction stops LogScale from holding its data over the restart.
func evictionSetCalls() int {
	mock, isMock := testHumioClient.(*humio.MockClientConfig)
	ExpectWithOffset(1, isMock).To(BeTrue(), "this suite runs the mock LogScale client")
	return mock.SetIsBeingEvictedCallCount()
}

// newClaimSquatterPod returns a pod of the same node pool that mounts claimName and belongs to no
// HumioNode. It stands in for a node that has not released its disk yet.
// It copies the pool labels from an existing pod and drops the HumioNode lookup label. The pool
// labels let createOwnedPod see the pod, because it checks the pool's pod list for claim holders.
func newClaimSquatterPod(poolPod corev1.Pod, claimName string) *corev1.Pod {
	labels := map[string]string{}
	for key, value := range poolPod.Labels {
		if key != humioNodeLabel {
			labels[key] = value
		}
	}

	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s-squatter", poolPod.Name),
			Namespace: poolPod.Namespace,
			Labels:    labels,
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:  "pause",
				Image: "registry.k8s.io/pause:3.9",
			}},
			Volumes: []corev1.Volume{{
				Name: controller.HumioDataVolumeName,
				VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
						ClaimName: claimName,
					},
				},
			}},
		},
	}
}

// podsForHumioNode returns the pods with this HumioNode's lookup label, whatever their owner.
// A raw count shows that exactly one pod was created and that the foreign pod was not adopted.
func podsForHumioNode(ctx context.Context, namespace, humioNodeName string) []corev1.Pod {
	pods, err := kubernetes.ListPods(ctx, k8sClient, namespace,
		client.MatchingLabels{humioNodeLabel: humioNodeName})
	Expect(err).NotTo(HaveOccurred())
	return pods
}

// foreignFinalizer stands in for a finalizer owned by somebody else. It keeps a deleted HumioNode
// listable after our finalizer is released, so a spec can see what the reconciler does with a
// terminating object.
const foreignFinalizer = "example.com/test-hold"

// finalizersOf reads the CR's current finalizer list, or nil if it is gone.
func finalizersOf(ctx context.Context, hn *humiov1alpha1.HumioNode) []string {
	var updated humiov1alpha1.HumioNode
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(hn), &updated); err != nil {
		return nil
	}
	return updated.GetFinalizers()
}

// countFinalizer counts how many times the lifecycle finalizer occurs. A missing guard adds a
// duplicate entry, and a boolean cannot show that.
func countFinalizer(ctx context.Context, hn *humiov1alpha1.HumioNode) int {
	var count int
	for _, f := range finalizersOf(ctx, hn) {
		if f == controller.HumioNodeFinalizer {
			count++
		}
	}
	return count
}

// touchHumioNode writes an annotation to force a reconcile.
// This suite leaves RequeuePeriod at zero, so a reconcile happens only on a watch event. A
// Consistently without a real event asserts against an idle controller and passes whatever the code
// does. An annotation is allowed on a terminating object, because it changes only metadata.
// A CR that is already gone is not an error here. Let the assertion after the touch report it, so
// the failure points at the right line.
func touchHumioNode(ctx context.Context, hn *humiov1alpha1.HumioNode, value string) {
	ExpectWithOffset(1, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var updated humiov1alpha1.HumioNode
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(hn), &updated); err != nil {
			if k8serrors.IsNotFound(err) {
				return nil
			}
			return err
		}
		annotations := updated.GetAnnotations()
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations["test.humio.com/touch"] = value
		updated.SetAnnotations(annotations)
		return k8sClient.Update(ctx, &updated)
	})).To(Succeed())
}

// statusOf reads the CR's status, or the zero value if the CR is gone. This suits Eventually,
// where a CR that is not created yet or is already collected is an expected state.
func statusOf(ctx context.Context, hn *humiov1alpha1.HumioNode) humiov1alpha1.HumioNodeStatus {
	var updated humiov1alpha1.HumioNode
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(hn), &updated); err != nil {
		return humiov1alpha1.HumioNodeStatus{}
	}
	return updated.Status
}

// newDrainTimeoutHumioNode builds a HumioNode that waits instead of terminating at once.
// Every caller passes a timeout of one hour. An hour cannot pass inside a 30 s Eventually, so
// "the CR is still here" and "the CR went" are clear. A short timeout would race the assertions.
func newDrainTimeoutHumioNode(clusterKey types.NamespacedName, poolName string, timeoutSeconds int32) *humiov1alpha1.HumioNode {
	return &humiov1alpha1.HumioNode{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s-node-0", clusterKey.Name),
			Namespace: clusterKey.Namespace,
		},
		Spec: humiov1alpha1.HumioNodeSpec{
			ClusterName:         clusterKey.Name,
			NodePoolName:        poolName,
			EvictionStrategy:    humiov1alpha1.HumioNodeEvictionStrategyDrainTimeout,
			DrainTimeoutSeconds: timeoutSeconds,
		},
	}
}

// setForceFinalize applies the escape annotation, so a waiting CR can be collected at the end of a spec.
// Use it in DeferCleanup. It exercises the documented operator remedy, and an hour-long wait
// would otherwise hold the CR until the suite ends.
func setForceFinalize(ctx context.Context, hn *humiov1alpha1.HumioNode) {
	_ = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var updated humiov1alpha1.HumioNode
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(hn), &updated); err != nil {
			return nil
		}
		annotations := updated.GetAnnotations()
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[controller.ForceFinalizerAnnotation] = controller.ForceFinalizerAnnotationValue
		updated.SetAnnotations(annotations)
		return k8sClient.Update(ctx, &updated)
	})
}

var _ = Describe("HumioNode Controller", Label("envtest", "dummy", "real"), func() {
	Context("Real pod construction", func() {
		It("Should create exactly one pod owned by the HumioNode", func() {
			ctx := context.Background()
			clusterKey := types.NamespacedName{
				Name:      fmt.Sprintf("humionode-create-%s", kubernetes.RandomString()),
				Namespace: testProcessNamespace,
			}

			suite.UsingClusterBy(clusterKey.Name, "Creating the fixture HumioCluster")
			hc := createFixtureCluster(ctx, clusterKey)

			suite.UsingClusterBy(clusterKey.Name, "Creating a HumioNode for the default node pool")
			// NodePoolName is the full cluster-prefixed pool name. For the default pool it is the
			// cluster name. Any other value leaves the node in Provisioning.
			hn := &humiov1alpha1.HumioNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("%s-node-0", clusterKey.Name),
					Namespace: clusterKey.Namespace,
				},
				Spec: humiov1alpha1.HumioNodeSpec{
					ClusterName:  hc.Name,
					NodePoolName: hc.Name,
				},
			}
			Expect(k8sClient.Create(ctx, hn)).To(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Confirming exactly one pod is created")
			Eventually(func() int {
				return len(podsForHumioNode(ctx, hn.Namespace, hn.Name))
			}, testTimeout, suite.TestInterval).Should(Equal(1))

			pods := podsForHumioNode(ctx, hn.Namespace, hn.Name)
			pod := pods[0]

			suite.UsingClusterBy(clusterKey.Name, "Confirming the pod is a real LogScale pod")
			// Any pod satisfies the count above, so check the image. A pause container would pass
			// every other check.
			Expect(pod.Labels).NotTo(HaveKey("humio.com/dev-placeholder"))
			Expect(pod.Spec.Containers).NotTo(BeEmpty())
			Expect(pod.Spec.Containers[0].Image).To(ContainSubstring("humio"))

			suite.UsingClusterBy(clusterKey.Name, "Confirming the HumioNode owns the pod")
			Expect(pod.OwnerReferences).NotTo(BeEmpty())
			var ownedByHumioNode bool
			for _, ref := range pod.OwnerReferences {
				if ref.UID == hn.UID {
					ownedByHumioNode = true
				}
			}
			Expect(ownedByHumioNode).To(BeTrue(),
				"pod %s should carry an ownerReference with the HumioNode's UID", pod.Name)

			suite.UsingClusterBy(clusterKey.Name, "Confirming the pod carries the join readiness gate")
			// envtest authorizes every request, so the permission check allows the gate here.
			Expect(pod.Spec.ReadinessGates).To(ContainElement(
				corev1.PodReadinessGate{ConditionType: controller.HumioNodeJoinedPodCondition}))

			suite.UsingClusterBy(clusterKey.Name, "Confirming the pod name is generated, not the CR name")
			// The name comes from findHumioNodeNameAndCertHash, not from hn.Name.
			Expect(pod.Name).NotTo(Equal(hn.Name))
			Expect(pod.Name).To(HavePrefix(hc.Name))

			suite.UsingClusterBy(clusterKey.Name, "Confirming status.podName records the generated name")
			Eventually(func() string {
				var updated humiov1alpha1.HumioNode
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(hn), &updated); err != nil {
					return ""
				}
				return updated.Status.PodName
			}, testTimeout, suite.TestInterval).Should(Equal(pod.Name))
		})

		It("Should build the pod with the image from the pool's imageSource", func() {
			ctx := context.Background()
			clusterKey := types.NamespacedName{
				Name:      fmt.Sprintf("humionode-imagesource-%s", kubernetes.RandomString()),
				Namespace: testProcessNamespace,
			}

			suite.UsingClusterBy(clusterKey.Name, "Creating the imageSource ConfigMap")
			sourceImage := versions.UpgradePatchBestEffortNewVersion()
			configMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: clusterKey.Name + "-image", Namespace: clusterKey.Namespace},
				Data:       map[string]string{"tag": sourceImage},
			}
			Expect(k8sClient.Create(ctx, configMap)).To(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Creating a HumioCluster that takes its image from the ConfigMap")
			hc := newFixtureCluster(clusterKey)
			hc.Spec.Image = ""
			hc.Spec.ImageSource = &humiov1alpha1.HumioImageSource{
				ConfigMapRef: &corev1.ConfigMapKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: configMap.Name},
					Key:                  "tag",
				},
			}
			hc = bootstrapFixtureCluster(ctx, clusterKey, hc)

			hn := &humiov1alpha1.HumioNode{
				ObjectMeta: metav1.ObjectMeta{Name: clusterKey.Name + "-node-0", Namespace: clusterKey.Namespace},
				Spec:       humiov1alpha1.HumioNodeSpec{ClusterName: hc.Name, NodePoolName: hc.Name},
			}
			Expect(k8sClient.Create(ctx, hn)).To(Succeed())

			// HumioCluster builds its wanted pod with this image. A pod with any other image reads as
			// out of date, so HumioCluster removes it, and the HumioNode builds the wrong one again.
			suite.UsingClusterBy(clusterKey.Name, "Confirming the pod runs the image from the ConfigMap")
			Eventually(func() int {
				return len(podsForHumioNode(ctx, hn.Namespace, hn.Name))
			}, testTimeout, suite.TestInterval).Should(Equal(1))
			pod := podsForHumioNode(ctx, hn.Namespace, hn.Name)[0]
			Expect(pod.Spec.Containers).NotTo(BeEmpty())
			Expect(pod.Spec.Containers[0].Image).To(Equal(sourceImage))
		})

		It("Should not create a second pod on repeated reconciles", func() {
			ctx := context.Background()
			clusterKey := types.NamespacedName{
				Name:      fmt.Sprintf("humionode-noduplicate-%s", kubernetes.RandomString()),
				Namespace: testProcessNamespace,
			}

			suite.UsingClusterBy(clusterKey.Name, "Creating the fixture HumioCluster")
			hc := createFixtureCluster(ctx, clusterKey)

			hn := &humiov1alpha1.HumioNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("%s-node-0", clusterKey.Name),
					Namespace: clusterKey.Namespace,
				},
				Spec: humiov1alpha1.HumioNodeSpec{
					ClusterName:  hc.Name,
					NodePoolName: hc.Name,
				},
			}
			Expect(k8sClient.Create(ctx, hn)).To(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Waiting for the first pod")
			Eventually(func() int {
				return len(podsForHumioNode(ctx, hn.Namespace, hn.Name))
			}, testTimeout, suite.TestInterval).Should(Equal(1))

			suite.UsingClusterBy(clusterKey.Name, "Forcing repeated reconciles via annotation bumps")
			// The pod name suffix is random. A reconcile that builds a pod before the cache shows the first
			// pod creates a second pod. An annotation write makes the reconciler run again.
			// RetryOnConflict handles the conflict with the status writes of the reconciler.
			for i := 0; i < 3; i++ {
				Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
					var updated humiov1alpha1.HumioNode
					if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(hn), &updated); err != nil {
						return err
					}
					if updated.Annotations == nil {
						updated.Annotations = map[string]string{}
					}
					updated.Annotations["test.humio.com/reconcile-nudge"] = fmt.Sprintf("%d", i)
					return k8sClient.Update(ctx, &updated)
				})).To(Succeed())
			}

			suite.UsingClusterBy(clusterKey.Name, "Confirming the pod count stays at one")
			// Use Consistently: a duplicate that appears and is removed later is still a fault.
			Consistently(func() int {
				return len(podsForHumioNode(ctx, hn.Namespace, hn.Name))
			}, "5s", suite.TestInterval).Should(Equal(1))
		})

		It("Should ignore a label-matching pod owned by a different HumioNode UID", func() {
			ctx := context.Background()
			clusterKey := types.NamespacedName{
				Name:      fmt.Sprintf("humionode-staleowner-%s", kubernetes.RandomString()),
				Namespace: testProcessNamespace,
			}

			suite.UsingClusterBy(clusterKey.Name, "Creating the fixture HumioCluster")
			hc := createFixtureCluster(ctx, clusterKey)

			humioNodeName := fmt.Sprintf("%s-node-0", clusterKey.Name)

			// The lookup label value is hn.Name. A HumioNode that is deleted and created again
			// with the same name can match the old pod. Adopting it reports the phase of a pod
			// that is about to go and creates no replacement.
			// A pod planted before the HumioNode exists stands in for the old pod.
			suite.UsingClusterBy(clusterKey.Name, "Planting a label-matching pod owned by a foreign UID")
			foreignOwner := &humiov1alpha1.HumioNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("%s-foreign", humioNodeName),
					Namespace: clusterKey.Namespace,
				},
				Spec: humiov1alpha1.HumioNodeSpec{
					ClusterName:  hc.Name,
					NodePoolName: hc.Name,
				},
			}
			Expect(k8sClient.Create(ctx, foreignOwner)).To(Succeed())

			stalePod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("%s-stale", humioNodeName),
					Namespace: clusterKey.Namespace,
					Labels: map[string]string{
						// same label value the real HumioNode will look for
						humioNodeLabel: humioNodeName,
					},
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: humiov1alpha1.GroupVersion.String(),
						Kind:       "HumioNode",
						Name:       foreignOwner.Name,
						UID:        foreignOwner.UID,
					}},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  "stale",
						Image: "registry.k8s.io/pause:3.10",
					}},
				},
			}
			Expect(k8sClient.Create(ctx, stalePod)).To(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Creating the HumioNode that shares the label value")
			hn := &humiov1alpha1.HumioNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      humioNodeName,
					Namespace: clusterKey.Namespace,
				},
				Spec: humiov1alpha1.HumioNodeSpec{
					ClusterName:  hc.Name,
					NodePoolName: hc.Name,
				},
			}
			Expect(k8sClient.Create(ctx, hn)).To(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Confirming a second pod is created rather than the stale one adopted")
			Eventually(func() int {
				return len(podsForHumioNode(ctx, hn.Namespace, humioNodeName))
			}, testTimeout, suite.TestInterval).Should(Equal(2))

			suite.UsingClusterBy(clusterKey.Name, "Confirming status.podName is NOT the stale pod")
			Eventually(func() string {
				var updated humiov1alpha1.HumioNode
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(hn), &updated); err != nil {
					return ""
				}
				return updated.Status.PodName
			}, testTimeout, suite.TestInterval).ShouldNot(BeEmpty())

			var updated humiov1alpha1.HumioNode
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(hn), &updated)).To(Succeed())
			Expect(updated.Status.PodName).NotTo(Equal(stalePod.Name),
				"the reconciler adopted a pod owned by a different HumioNode UID; the label "+
					"match must be confirmed against ownerReferences")
		})
		It("Should recreate exactly one pod when its pod is deleted externally", func() {
			ctx := context.Background()
			clusterKey := types.NamespacedName{
				Name:      fmt.Sprintf("humionode-recreate-%s", kubernetes.RandomString()),
				Namespace: testProcessNamespace,
			}

			suite.UsingClusterBy(clusterKey.Name, "Creating the fixture HumioCluster")
			hc := createFixtureCluster(ctx, clusterKey)

			hn := &humiov1alpha1.HumioNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("%s-node-0", clusterKey.Name),
					Namespace: clusterKey.Namespace,
				},
				Spec: humiov1alpha1.HumioNodeSpec{
					ClusterName:  hc.Name,
					NodePoolName: hc.Name,
				},
			}
			Expect(k8sClient.Create(ctx, hn)).To(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Waiting for the first pod")
			Eventually(func() int {
				return len(podsForHumioNode(ctx, hn.Namespace, hn.Name))
			}, testTimeout, suite.TestInterval).Should(Equal(1))

			original := podsForHumioNode(ctx, hn.Namespace, hn.Name)[0]

			// This is the half of the claim that needs a running HumioNode reconciler. The other half, that
			// HumioCluster does not also create a pod, is covered in suite/clusters.
			suite.UsingClusterBy(clusterKey.Name, "Deleting the pod out from under the HumioNode")
			Expect(k8sClient.Delete(ctx, &original)).To(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Confirming a replacement appears with a new name")
			Eventually(func() bool {
				pods := podsForHumioNode(ctx, hn.Namespace, hn.Name)
				return len(pods) == 1 && pods[0].Name != original.Name
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			replacement := podsForHumioNode(ctx, hn.Namespace, hn.Name)[0]

			suite.UsingClusterBy(clusterKey.Name, "Confirming the same HumioNode owns the replacement")
			var ownedByHumioNode bool
			for _, ref := range replacement.OwnerReferences {
				if ref.UID == hn.UID {
					ownedByHumioNode = true
				}
			}
			Expect(ownedByHumioNode).To(BeTrue(),
				"the replacement pod %s should be owned by the same HumioNode", replacement.Name)

			suite.UsingClusterBy(clusterKey.Name, "Confirming the count settles at one rather than churning")
			// The reconciler recreates its pod whenever the pod disappears, with no backoff.
			// Use Consistently: it separates "recreated once" from "recreated again and again". A churning
			// implementation passes the Eventually above.
			Consistently(func() int {
				return len(podsForHumioNode(ctx, hn.Namespace, hn.Name))
			}, "10s", suite.TestInterval).Should(Equal(1))

			suite.UsingClusterBy(clusterKey.Name, "Confirming status.podName tracks the replacement")
			Eventually(func() string {
				var updated humiov1alpha1.HumioNode
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(hn), &updated); err != nil {
					return ""
				}
				return updated.Status.PodName
			}, testTimeout, suite.TestInterval).Should(Equal(replacement.Name))
		})
	})

	// The lifecycle finalizer makes an eviction strategy possible. Without it the pod is gone before any
	// drain can run. The strategies below decide how long the finalizer is held.
	Context("Lifecycle finalizer", func() {
		It("Should add the finalizer exactly once, and not re-add it after release", func() {
			ctx := context.Background()
			clusterKey := types.NamespacedName{
				Name:      fmt.Sprintf("humionode-final-%s", kubernetes.RandomString()),
				Namespace: testProcessNamespace,
			}

			suite.UsingClusterBy(clusterKey.Name, "Creating the fixture HumioCluster")
			hc := createFixtureCluster(ctx, clusterKey)

			hn := &humiov1alpha1.HumioNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("%s-node-0", clusterKey.Name),
					Namespace: clusterKey.Namespace,
				},
				Spec: humiov1alpha1.HumioNodeSpec{
					ClusterName:  hc.Name,
					NodePoolName: hc.Name,
				},
			}
			Expect(k8sClient.Create(ctx, hn)).To(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Confirming the lifecycle finalizer is added")
			Eventually(func() []string {
				return finalizersOf(ctx, hn)
			}, testTimeout, suite.TestInterval).Should(ContainElement(controller.HumioNodeFinalizer))

			// The finalizer is a list, and append is unconditional, so a missing ContainsElement guard adds
			// duplicates and gives no error. Force reconciles: RequeuePeriod is zero in this suite, so a bare
			// Consistently asserts against an idle controller.
			suite.UsingClusterBy(clusterKey.Name, "Forcing further reconciles, then confirming the finalizer is not duplicated")
			for i := 0; i < 3; i++ {
				touchHumioNode(ctx, hn, fmt.Sprintf("touch-%d", i))
			}
			Consistently(func() int {
				return countFinalizer(ctx, hn)
			}, "5s", suite.TestInterval).Should(Equal(1))

			// A foreign finalizer keeps the object listable after ours is released, so the assertions below can
			// read a terminating CR. Without it the CR disappears and nothing remains to inspect.
			suite.UsingClusterBy(clusterKey.Name, "Adding a foreign finalizer so the CR outlives ours")
			Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
				var updated humiov1alpha1.HumioNode
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(hn), &updated); err != nil {
					return err
				}
				updated.SetFinalizers(append(updated.GetFinalizers(), foreignFinalizer))
				return k8sClient.Update(ctx, &updated)
			})).To(Succeed())

			// Let the namespace drain even if an assertion below fails.
			DeferCleanup(func() {
				_ = retry.RetryOnConflict(retry.DefaultRetry, func() error {
					var updated humiov1alpha1.HumioNode
					if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(hn), &updated); err != nil {
						return nil
					}
					updated.SetFinalizers(nil)
					return k8sClient.Update(ctx, &updated)
				})
			})

			suite.UsingClusterBy(clusterKey.Name, "Deleting the HumioNode")
			Expect(k8sClient.Delete(ctx, hn)).To(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Confirming our finalizer is released")
			// This assertion proves that the DeletionTimestamp guard is needed. It fails if the deletion branch
			// is never reached: the CR then keeps our finalizer and stays Terminating.
			Eventually(func() []string {
				return finalizersOf(ctx, hn)
			}, testTimeout, suite.TestInterval).ShouldNot(ContainElement(controller.HumioNodeFinalizer))

			suite.UsingClusterBy(clusterKey.Name, "Confirming the CR is still present, held by the foreign finalizer")
			Expect(finalizersOf(ctx, hn)).To(ContainElement(foreignFinalizer))

			// This assertion cannot fail. It stays as a regression tripwire, not as proof.
			// The API server refuses to add a finalizer to an object that is being deleted:
			//
			// 	metadata.finalizers: Forbidden: no new finalizers can be added if the object is
			// 	being deleted
			//
			// and the list stays unchanged. An unguarded add only costs one failing Update for each reconcile,
			// which no API read can see. So reordering the branches does not fail this spec. The assertion
			// above holds the guard in place.
			suite.UsingClusterBy(clusterKey.Name, "Forcing reconciles of the terminating CR, then confirming the finalizer stays absent")
			for i := 0; i < 3; i++ {
				touchHumioNode(ctx, hn, fmt.Sprintf("terminating-touch-%d", i))
			}
			Consistently(func() int {
				return countFinalizer(ctx, hn)
			}, "5s", suite.TestInterval).Should(Equal(0))
		})

		// Immediate deletes at once, with no notice to LogScale. A CR that never passed admission uses it,
		// so an unconfigured node takes this path.
		It("Should delete the pod and release the finalizer at once for Immediate", func() {
			ctx := context.Background()
			clusterKey := types.NamespacedName{
				Name:      fmt.Sprintf("humionode-imm-%s", kubernetes.RandomString()),
				Namespace: testProcessNamespace,
			}

			suite.UsingClusterBy(clusterKey.Name, "Creating the fixture HumioCluster")
			hc := createFixtureCluster(ctx, clusterKey)

			hn := &humiov1alpha1.HumioNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("%s-node-0", clusterKey.Name),
					Namespace: clusterKey.Namespace,
				},
				Spec: humiov1alpha1.HumioNodeSpec{
					ClusterName:      hc.Name,
					NodePoolName:     hc.Name,
					EvictionStrategy: humiov1alpha1.HumioNodeEvictionStrategyImmediate,
				},
			}
			Expect(k8sClient.Create(ctx, hn)).To(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Waiting for the pod and the finalizer")
			Eventually(func() int {
				return len(podsForHumioNode(ctx, hn.Namespace, hn.Name))
			}, testTimeout, suite.TestInterval).Should(Equal(1))
			Eventually(func() []string {
				return finalizersOf(ctx, hn)
			}, testTimeout, suite.TestInterval).Should(ContainElement(controller.HumioNodeFinalizer))

			// Read the status before the delete. The CR is gone afterwards.
			podName := podsForHumioNode(ctx, hn.Namespace, hn.Name)[0].Name

			suite.UsingClusterBy(clusterKey.Name, "Deleting the HumioNode")
			Expect(k8sClient.Delete(ctx, hn)).To(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Confirming the CR is removed")
			Eventually(func() bool {
				var updated humiov1alpha1.HumioNode
				err := k8sClient.Get(ctx, client.ObjectKeyFromObject(hn), &updated)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			// The reconciler deleted this pod. In envtest nothing else could have: no garbage collector runs,
			// so the owner-reference cascade never fires.
			// Accept NotFound as well as a deletionTimestamp. Envtest has no scheduler, so the pod has no
			// spec.nodeName, and the API server deletes such a pod at once.
			suite.UsingClusterBy(clusterKey.Name, "Confirming the pod was explicitly deleted")
			Eventually(func() bool {
				var pod corev1.Pod
				err := k8sClient.Get(ctx, types.NamespacedName{Name: podName, Namespace: hn.Namespace}, &pod)
				if k8serrors.IsNotFound(err) {
					return true
				}
				return err == nil && pod.DeletionTimestamp != nil
			}, testTimeout, suite.TestInterval).Should(BeTrue(),
				"the pod is still live, so nothing deleted it: envtest has no GC, so the cascade cannot be the cause")
		})

		// Use DrainTimeout, not Immediate. Only a strategy that waits can show that the escape cut the wait short.
		// Add the annotation after the finalizer is present. The add-branch also checks the skip
		// annotation, so a CR that has the annotation from the start never gets a finalizer, and this spec
		// would wait for one. The annotation is an escape for a removal that is already stuck.
		It("Should release the finalizer at once when force-finalize is set, whatever the strategy", func() {
			ctx := context.Background()
			clusterKey := types.NamespacedName{
				Name:      fmt.Sprintf("humionode-force-%s", kubernetes.RandomString()),
				Namespace: testProcessNamespace,
			}

			suite.UsingClusterBy(clusterKey.Name, "Creating the fixture HumioCluster")
			hc := createFixtureCluster(ctx, clusterKey)

			hn := &humiov1alpha1.HumioNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("%s-node-0", clusterKey.Name),
					Namespace: clusterKey.Namespace,
				},
				Spec: humiov1alpha1.HumioNodeSpec{
					ClusterName:  hc.Name,
					NodePoolName: hc.Name,
					// Use the strategy that waits, so the escape has something to cut short.
					EvictionStrategy:    humiov1alpha1.HumioNodeEvictionStrategyDrainTimeout,
					DrainTimeoutSeconds: 3600,
				},
			}
			Expect(k8sClient.Create(ctx, hn)).To(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Waiting for the finalizer")
			Eventually(func() []string {
				return finalizersOf(ctx, hn)
			}, testTimeout, suite.TestInterval).Should(ContainElement(controller.HumioNodeFinalizer))

			suite.UsingClusterBy(clusterKey.Name, "Setting the force-finalize annotation on the live CR")
			Eventually(func() error {
				var updated humiov1alpha1.HumioNode
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(hn), &updated); err != nil {
					return err
				}
				if updated.Annotations == nil {
					updated.Annotations = map[string]string{}
				}
				updated.Annotations[controller.ForceFinalizerAnnotation] = controller.ForceFinalizerAnnotationValue
				return k8sClient.Update(ctx, &updated)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Deleting the HumioNode")
			Expect(k8sClient.Delete(ctx, hn)).To(Succeed())

			// The timeout is one hour. Any result but a prompt removal means the annotation was ignored.
			suite.UsingClusterBy(clusterKey.Name, "Confirming the CR is removed without waiting out the timeout")
			Eventually(func() bool {
				var updated humiov1alpha1.HumioNode
				err := k8sClient.Get(ctx, client.ObjectKeyFromObject(hn), &updated)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})
	})

	// DrainTimeout is a bounded wait with no LogScale call, because this strategy asks for no
	// partition handoff. The bound always ends.
	Context("DrainTimeout eviction", func() {

		It("Should hold the finalizer and the pod while the timeout runs", func() {
			ctx := context.Background()
			clusterKey := types.NamespacedName{
				Name:      fmt.Sprintf("humionode-wait-%s", kubernetes.RandomString()),
				Namespace: testProcessNamespace,
			}

			suite.UsingClusterBy(clusterKey.Name, "Creating the fixture HumioCluster")
			hc := createFixtureCluster(ctx, clusterKey)

			hn := newDrainTimeoutHumioNode(clusterKey, hc.Name, 3600)
			Expect(k8sClient.Create(ctx, hn)).To(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Waiting for the pod and the finalizer")
			Eventually(func() int {
				return len(podsForHumioNode(ctx, hn.Namespace, hn.Name))
			}, testTimeout, suite.TestInterval).Should(Equal(1))
			Eventually(func() []string {
				return finalizersOf(ctx, hn)
			}, testTimeout, suite.TestInterval).Should(ContainElement(controller.HumioNodeFinalizer))

			podName := podsForHumioNode(ctx, hn.Namespace, hn.Name)[0].Name

			suite.UsingClusterBy(clusterKey.Name, "Deleting the HumioNode")
			Expect(k8sClient.Delete(ctx, hn)).To(Succeed())

			// The wait begins. It is recorded in status, so it survives a restart.
			suite.UsingClusterBy(clusterKey.Name, "Confirming phase becomes Removing and drainStartedAt is stamped")
			Eventually(func() humiov1alpha1.HumioNodePhase {
				return statusOf(ctx, hn).Phase
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioNodePhaseRemoving))
			Eventually(func() *metav1.Time {
				return statusOf(ctx, hn).DrainStartedAt
			}, testTimeout, suite.TestInterval).ShouldNot(BeNil())

			firstStamp := statusOf(ctx, hn).DrainStartedAt.DeepCopy()

			// The timeout is one hour, so nothing may be released or deleted yet. Force reconciles, because
			// this suite reconciles only on watch events.
			suite.UsingClusterBy(clusterKey.Name, "Forcing reconciles, then confirming nothing is released or deleted")
			for i := 0; i < 3; i++ {
				touchHumioNode(ctx, hn, fmt.Sprintf("waiting-%d", i))
			}
			Consistently(func() int {
				return countFinalizer(ctx, hn)
			}, "5s", suite.TestInterval).Should(Equal(1))

			var pod corev1.Pod
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: podName, Namespace: hn.Namespace}, &pod)).To(Succeed())
			Expect(pod.DeletionTimestamp).To(BeNil(), "the pod was deleted before the timeout expired")

			// Check that the start time does not move. A new stamp on each reconcile resets the elapsed time
			// to zero, so the timeout never ends and the node hangs.
			// Wait before the touch. metav1.Time has a resolution of one second, so a new stamp in the same
			// second looks like no new stamp. Cross a second boundary, or this assertion passes when it should fail.
			time.Sleep(1100 * time.Millisecond)
			touchHumioNode(ctx, hn, "stamp-check")

			suite.UsingClusterBy(clusterKey.Name, "Confirming drainStartedAt was NOT re-stamped")
			Consistently(func() time.Time {
				stamp := statusOf(ctx, hn).DrainStartedAt
				if stamp == nil {
					return time.Time{}
				}
				return stamp.Time
			}, "3s", suite.TestInterval).Should(BeTemporally("==", firstStamp.Time))

			// Let the CR go, so the namespace can drain.
			DeferCleanup(func() {
				setForceFinalize(ctx, hn)
			})
		})

		// This spec covers an expired wait, a resumed wait, and the release order.
		// drainStartedAt is set two hours in the past. An operator restart is a reconcile that finds a
		// stamp it did not write. The timeout is one hour, so a correct implementation sees an expired
		// wait. An implementation that stamps again waits another hour, and the spec times out.
		It("Should delete the pod after the timeout and release only once the pod is gone", func() {
			ctx := context.Background()
			clusterKey := types.NamespacedName{
				Name:      fmt.Sprintf("humionode-expired-%s", kubernetes.RandomString()),
				Namespace: testProcessNamespace,
			}

			suite.UsingClusterBy(clusterKey.Name, "Creating the fixture HumioCluster")
			hc := createFixtureCluster(ctx, clusterKey)

			hn := newDrainTimeoutHumioNode(clusterKey, hc.Name, 3600)
			Expect(k8sClient.Create(ctx, hn)).To(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Waiting for the pod and the finalizer")
			Eventually(func() int {
				return len(podsForHumioNode(ctx, hn.Namespace, hn.Name))
			}, testTimeout, suite.TestInterval).Should(Equal(1))
			Eventually(func() []string {
				return finalizersOf(ctx, hn)
			}, testTimeout, suite.TestInterval).Should(ContainElement(controller.HumioNodeFinalizer))

			podName := podsForHumioNode(ctx, hn.Namespace, hn.Name)[0].Name

			// A finalizer on the pod keeps it Terminating after the reconciler deletes it. Without it the pod
			// vanishes at once in envtest (no scheduler), and the spec cannot see "the CR waits for the pod".
			suite.UsingClusterBy(clusterKey.Name, "Holding the pod open with a finalizer")
			Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
				var pod corev1.Pod
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: podName, Namespace: hn.Namespace}, &pod); err != nil {
					return err
				}
				pod.SetFinalizers(append(pod.GetFinalizers(), foreignFinalizer))
				return k8sClient.Update(ctx, &pod)
			})).To(Succeed())

			releasePodFinalizer := func() {
				_ = retry.RetryOnConflict(retry.DefaultRetry, func() error {
					var pod corev1.Pod
					if err := k8sClient.Get(ctx, types.NamespacedName{Name: podName, Namespace: hn.Namespace}, &pod); err != nil {
						return nil
					}
					pod.SetFinalizers(nil)
					return k8sClient.Update(ctx, &pod)
				})
			}
			DeferCleanup(func() {
				releasePodFinalizer()
				setForceFinalize(ctx, hn)
			})

			suite.UsingClusterBy(clusterKey.Name, "Pre-stamping drainStartedAt two hours in the past")
			Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
				var updated humiov1alpha1.HumioNode
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(hn), &updated); err != nil {
					return err
				}
				past := metav1.NewTime(time.Now().Add(-2 * time.Hour))
				updated.Status.Phase = humiov1alpha1.HumioNodePhaseRemoving
				updated.Status.DrainStartedAt = &past
				return k8sClient.Status().Update(ctx, &updated)
			})).To(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Deleting the HumioNode")
			Expect(k8sClient.Delete(ctx, hn)).To(Succeed())

			// The wait is expired, so the pod must be deleted and not waited on.
			suite.UsingClusterBy(clusterKey.Name, "Confirming the pod is deleted")
			Eventually(func() *metav1.Time {
				var pod corev1.Pod
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: podName, Namespace: hn.Namespace}, &pod); err != nil {
					return nil
				}
				return pod.DeletionTimestamp
			}, testTimeout, suite.TestInterval).ShouldNot(BeNil())

			// Release order. The pod is Terminating and held, so the CR must still be waiting. An implementation
			// that releases as soon as it sends the delete passes every assertion above and fails this one.
			suite.UsingClusterBy(clusterKey.Name, "Confirming the CR still waits while the pod terminates")
			for i := 0; i < 3; i++ {
				touchHumioNode(ctx, hn, fmt.Sprintf("terminating-pod-%d", i))
			}
			Consistently(func() int {
				return countFinalizer(ctx, hn)
			}, "5s", suite.TestInterval).Should(Equal(1))

			suite.UsingClusterBy(clusterKey.Name, "Releasing the pod, then confirming the CR is collected")
			releasePodFinalizer()
			Eventually(func() bool {
				var updated humiov1alpha1.HumioNode
				err := k8sClient.Get(ctx, client.ObjectKeyFromObject(hn), &updated)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		// An absent pod releases the finalizer at once, without serving out the wait.
		// This is safe only because DrainTimeout sends no LogScale call. A strategy that drives a real
		// eviction must not copy it: a pod that a person deleted says nothing about partition handoff.
		// The HumioNode names a pool that does not exist, so createOwnedPod returns no pod and none is
		// created. The pod is absent, and the recreate loop cannot race the spec.
		It("Should release at once when the pod is already absent, without waiting out the timeout", func() {
			ctx := context.Background()
			clusterKey := types.NamespacedName{
				Name:      fmt.Sprintf("humionode-nopod-%s", kubernetes.RandomString()),
				Namespace: testProcessNamespace,
			}

			suite.UsingClusterBy(clusterKey.Name, "Creating the fixture HumioCluster")
			_ = createFixtureCluster(ctx, clusterKey)

			hn := newDrainTimeoutHumioNode(clusterKey, clusterKey.Name, 3600)
			hn.Spec.NodePoolName = "no-such-pool"
			Expect(k8sClient.Create(ctx, hn)).To(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Waiting for the finalizer, and confirming no pod exists")
			Eventually(func() []string {
				return finalizersOf(ctx, hn)
			}, testTimeout, suite.TestInterval).Should(ContainElement(controller.HumioNodeFinalizer))
			Expect(podsForHumioNode(ctx, hn.Namespace, hn.Name)).To(BeEmpty())

			suite.UsingClusterBy(clusterKey.Name, "Deleting the HumioNode")
			Expect(k8sClient.Delete(ctx, hn)).To(Succeed())

			// The timeout is one hour. Any result but a prompt removal means the implementation waited for a
			// pod that does not exist.
			suite.UsingClusterBy(clusterKey.Name, "Confirming the CR is removed without waiting")
			Eventually(func() bool {
				var updated humiov1alpha1.HumioNode
				err := k8sClient.Get(ctx, client.ObjectKeyFromObject(hn), &updated)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})
	})

	// Both specs make the remembered claim the one that a free-claim search would not pick.
	// FindNextAvailablePvc sorts by name and returns the first free claim. A node rebuilt while only
	// its own claim is free gets that claim back by chance, and the spec passes with no rule. So each
	// spec adds a second free claim that sorts first.
	Context("Disk reuse on a replacement", func() {
		It("Should reuse the claim in status.volumeClaimName, and not a free claim that sorts earlier", func() {
			ctx := context.Background()
			clusterKey := types.NamespacedName{
				Name:      fmt.Sprintf("humionode-samedisk-%s", kubernetes.RandomString()),
				Namespace: testProcessNamespace,
			}

			suite.UsingClusterBy(clusterKey.Name, "Creating a claim-backed fixture HumioCluster")
			hc := createPvcFixtureCluster(ctx, clusterKey)

			// Use one claim, so the first pod of the node has no choice to make.
			rememberedClaim := fmt.Sprintf("zzz-%s", clusterKey.Name)
			suite.UsingClusterBy(clusterKey.Name, "Creating the only claim the node can take")
			createPoolClaim(ctx, hc, rememberedClaim)

			hn := &humiov1alpha1.HumioNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("%s-node-0", clusterKey.Name),
					Namespace: clusterKey.Namespace,
				},
				Spec: humiov1alpha1.HumioNodeSpec{
					ClusterName:  hc.Name,
					NodePoolName: hc.Name,
				},
			}
			Expect(k8sClient.Create(ctx, hn)).To(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Confirming the first pod mounts that claim")
			Eventually(func() string {
				pods := podsForHumioNode(ctx, hn.Namespace, hn.Name)
				if len(pods) != 1 {
					return ""
				}
				return claimOfPod(pods[0])
			}, testTimeout, suite.TestInterval).Should(Equal(rememberedClaim))

			suite.UsingClusterBy(clusterKey.Name, "Confirming status records the claim")
			Eventually(func() string {
				var updated humiov1alpha1.HumioNode
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(hn), &updated); err != nil {
					return ""
				}
				return updated.Status.VolumeClaimName
			}, testTimeout, suite.TestInterval).Should(Equal(rememberedClaim))

			// This claim sorts before the remembered one and is free. A node that takes any free claim takes
			// this one, and loses the data on the other.
			decoyClaim := fmt.Sprintf("aaa-%s", clusterKey.Name)
			suite.UsingClusterBy(clusterKey.Name, "Adding a free claim that sorts earlier")
			createPoolClaim(ctx, hc, decoyClaim)

			firstPod := podsForHumioNode(ctx, hn.Namespace, hn.Name)[0]
			suite.UsingClusterBy(clusterKey.Name, "Deleting the pod so the node rebuilds it")
			Expect(k8sClient.Delete(ctx, &firstPod)).To(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Confirming the replacement mounts the SAME claim")
			Eventually(func() string {
				for _, pod := range podsForHumioNode(ctx, hn.Namespace, hn.Name) {
					if pod.Name != firstPod.Name {
						return claimOfPod(pod)
					}
				}
				return ""
			}, testTimeout, suite.TestInterval).Should(Equal(rememberedClaim),
				"the replacement must reuse %s. Taking %s would make this a different LogScale node",
				rememberedClaim, decoyClaim)
		})

		It("Should wait rather than take another claim while its own is still mounted", func() {
			ctx := context.Background()
			clusterKey := types.NamespacedName{
				Name:      fmt.Sprintf("humionode-heldisk-%s", kubernetes.RandomString()),
				Namespace: testProcessNamespace,
			}

			suite.UsingClusterBy(clusterKey.Name, "Creating a claim-backed fixture HumioCluster")
			hc := createPvcFixtureCluster(ctx, clusterKey)

			rememberedClaim := fmt.Sprintf("zzz-%s", clusterKey.Name)
			suite.UsingClusterBy(clusterKey.Name, "Creating the only claim the node can take")
			createPoolClaim(ctx, hc, rememberedClaim)

			hn := &humiov1alpha1.HumioNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("%s-node-0", clusterKey.Name),
					Namespace: clusterKey.Namespace,
				},
				Spec: humiov1alpha1.HumioNodeSpec{
					ClusterName:  hc.Name,
					NodePoolName: hc.Name,
				},
			}
			Expect(k8sClient.Create(ctx, hn)).To(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Waiting for the first pod and its recorded claim")
			Eventually(func() string {
				var updated humiov1alpha1.HumioNode
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(hn), &updated); err != nil {
					return ""
				}
				return updated.Status.VolumeClaimName
			}, testTimeout, suite.TestInterval).Should(Equal(rememberedClaim))

			firstPod := podsForHumioNode(ctx, hn.Namespace, hn.Name)[0]

			decoyClaim := fmt.Sprintf("aaa-%s", clusterKey.Name)
			suite.UsingClusterBy(clusterKey.Name, "Adding a free claim that sorts earlier")
			createPoolClaim(ctx, hc, decoyClaim)

			// A pod of the same pool that this HumioNode does not own, mounting the remembered claim. It stands
			// in for a node that has not released its disk yet.
			suite.UsingClusterBy(clusterKey.Name, "Creating a foreign pod that mounts the remembered claim")
			squatter := newClaimSquatterPod(firstPod, rememberedClaim)
			Expect(k8sClient.Create(ctx, squatter)).To(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Deleting the node's own pod")
			Expect(k8sClient.Delete(ctx, &firstPod)).To(Succeed())
			Eventually(func() bool {
				var gone corev1.Pod
				err := k8sClient.Get(ctx, client.ObjectKeyFromObject(&firstPod), &gone)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			suite.UsingClusterBy(clusterKey.Name, "Confirming the node builds no replacement at all")
			// A node that took the free claim would create a pod here. That pod would be a different LogScale
			// node and would hold none of this node's data.
			Consistently(func() int {
				touchHumioNode(ctx, hn, fmt.Sprintf("held-%d", time.Now().UnixNano()))
				return len(podsForHumioNode(ctx, hn.Namespace, hn.Name))
			}, time.Second*10, suite.TestInterval).Should(Equal(0),
				"the node must wait for %s to be released, not take %s", rememberedClaim, decoyClaim)
		})
	})

	// HumioCluster grants a replacement by naming the pod in an annotation. The node then replaces that pod.
	// Every spec here checks that no eviction call is made. A pod that keeps its disk comes back as the
	// same LogScale node, and its own shutdown asks the cluster to hold its data. Marking the node for
	// eviction switches that off.
	// The assertion looks like a regression check, because nothing adds the call today. It stops somebody
	// from adding the call later because "tell LogScale" sounds right.
	Context("Replacing a pod on request", func() {
		It("Should delete the named pod, report Replacing, and tell LogScale nothing", func() {
			ctx := context.Background()
			clusterKey := types.NamespacedName{
				Name:      fmt.Sprintf("humionode-replace-%s", kubernetes.RandomString()),
				Namespace: testProcessNamespace,
			}

			suite.UsingClusterBy(clusterKey.Name, "Creating the fixture HumioCluster")
			hc := createFixtureCluster(ctx, clusterKey)

			hn := newBasicHumioNode(clusterKey, hc.Name)
			Expect(k8sClient.Create(ctx, hn)).To(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Waiting for the first pod")
			firstPod := waitForOnePod(ctx, hn)

			evictionCallsBefore := evictionSetCalls()

			suite.UsingClusterBy(clusterKey.Name, "Naming that pod in a replacement request")
			annotateHumioNode(ctx, hn, firstPod.Name)

			suite.UsingClusterBy(clusterKey.Name, "Confirming the named pod is deleted")
			Eventually(func() bool {
				var gone corev1.Pod
				err := k8sClient.Get(ctx, client.ObjectKeyFromObject(&firstPod), &gone)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			suite.UsingClusterBy(clusterKey.Name, "Confirming a replacement is built with a new name")
			Eventually(func() bool {
				for _, pod := range podsForHumioNode(ctx, hn.Namespace, hn.Name) {
					if pod.Name != firstPod.Name {
						return true
					}
				}
				return false
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			suite.UsingClusterBy(clusterKey.Name, "Confirming no eviction call was made")
			Expect(evictionSetCalls()).To(Equal(evictionCallsBefore),
				"a replacement must send LogScale no eviction call. Marking the node would stop "+
					"LogScale holding its data over the restart")
		})

		It("Should keep the request until the replacement has joined, then clear it and report Active", func() {
			// The spec needs a pod that stays not Ready until the test marks it Ready. Only envtest gives
			// that, because it runs no kubelet. Elsewhere the kubelet decides when the pod is Ready.
			if !helpers.UseEnvtest() {
				Skip("needs a pod that stays not Ready until the spec marks it Ready; only envtest gives that")
			}
			ctx := context.Background()
			clusterKey := types.NamespacedName{
				Name:      fmt.Sprintf("humionode-clearreq-%s", kubernetes.RandomString()),
				Namespace: testProcessNamespace,
			}

			suite.UsingClusterBy(clusterKey.Name, "Creating the fixture HumioCluster")
			hc := createFixtureCluster(ctx, clusterKey)

			hn := newBasicHumioNode(clusterKey, hc.Name)
			Expect(k8sClient.Create(ctx, hn)).To(Succeed())

			firstPod := waitForOnePod(ctx, hn)

			suite.UsingClusterBy(clusterKey.Name, "Naming that pod in a replacement request")
			annotateHumioNode(ctx, hn, firstPod.Name)

			suite.UsingClusterBy(clusterKey.Name, "Waiting for the replacement pod, which is not Ready")
			var replacement corev1.Pod
			Eventually(func() bool {
				for _, pod := range podsForHumioNode(ctx, hn.Namespace, hn.Name) {
					if pod.Name != firstPod.Name {
						replacement = pod
						return true
					}
				}
				return false
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			// Envtest runs no kubelet, so the pod stays not Ready until the spec marks it Ready.
			suite.UsingClusterBy(clusterKey.Name, "Confirming the request is KEPT while the replacement is not Ready")
			Consistently(func() map[string]string {
				touchHumioNode(ctx, hn, fmt.Sprintf("notready-%d", time.Now().UnixNano()))
				var updated humiov1alpha1.HumioNode
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(hn), &updated); err != nil {
					return nil
				}
				return updated.Annotations
			}, time.Second*5, suite.TestInterval).Should(HaveKey(controller.ReplacePodAnnotation),
				"clearing the request early releases the next node in the pool while this one is "+
					"still starting, so the pool loses two nodes at once")

			suite.UsingClusterBy(clusterKey.Name, "Marking the replacement Ready")
			Expect(suite.MarkPodAsRunningIfUsingEnvtest(ctx, k8sClient, replacement, hc.Name)).To(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Confirming the request is cleared and the phase is Active")
			Eventually(func() humiov1alpha1.HumioNodePhase {
				var updated humiov1alpha1.HumioNode
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(hn), &updated); err != nil {
					return ""
				}
				if _, held := updated.Annotations[controller.ReplacePodAnnotation]; held {
					return "still-requested"
				}
				return updated.Status.Phase
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioNodePhaseActive))

			suite.UsingClusterBy(clusterKey.Name, "Confirming the API server merged the join mark into the pod's conditions")
			Eventually(func() map[corev1.PodConditionType]corev1.ConditionStatus {
				var pod corev1.Pod
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(&replacement), &pod); err != nil {
					return nil
				}
				conditions := map[corev1.PodConditionType]corev1.ConditionStatus{}
				for _, cond := range pod.Status.Conditions {
					conditions[cond.Type] = cond.Status
				}
				return conditions
			}, testTimeout, suite.TestInterval).Should(And(
				HaveKeyWithValue(controller.HumioNodeJoinedPodCondition, corev1.ConditionTrue),
				HaveKeyWithValue(corev1.ContainersReady, corev1.ConditionTrue)))
		})

		It("Should refuse a change of the cluster or the pool of a HumioNode", func() {
			ctx := context.Background()
			clusterKey := types.NamespacedName{
				Name:      fmt.Sprintf("humionode-immutable-%s", kubernetes.RandomString()),
				Namespace: testProcessNamespace,
			}
			hn := newBasicHumioNode(clusterKey, clusterKey.Name)
			Expect(k8sClient.Create(ctx, hn)).To(Succeed())

			for _, change := range []func(*humiov1alpha1.HumioNode){
				func(node *humiov1alpha1.HumioNode) { node.Spec.ClusterName = "another-cluster" },
				func(node *humiov1alpha1.HumioNode) { node.Spec.NodePoolName = "another-pool" },
			} {
				// The reconciler writes the HumioNode too, so retry on a conflict.
				var updateErr error
				Eventually(func() bool {
					var updated humiov1alpha1.HumioNode
					if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(hn), &updated); err != nil {
						return false
					}
					change(&updated)
					updateErr = k8sClient.Update(ctx, &updated)
					return !k8serrors.IsConflict(updateErr)
				}, testTimeout, suite.TestInterval).Should(BeTrue())
				Expect(k8serrors.IsInvalid(updateErr)).To(BeTrue(), "the API server must refuse the change, got %v", updateErr)
			}

			var stored humiov1alpha1.HumioNode
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(hn), &stored)).To(Succeed())
			Expect(stored.Spec.ClusterName).To(Equal(hn.Spec.ClusterName))
			Expect(stored.Spec.NodePoolName).To(Equal(hn.Spec.NodePoolName))
		})

		It("Should refuse to delete the pod when it could not rebuild one", func() {
			ctx := context.Background()
			clusterKey := types.NamespacedName{
				Name:      fmt.Sprintf("humionode-norebuild-%s", kubernetes.RandomString()),
				Namespace: testProcessNamespace,
			}

			suite.UsingClusterBy(clusterKey.Name, "Creating the fixture HumioCluster with a second node pool")
			fixture := newFixtureCluster(clusterKey)
			fixture.Spec.NodePools = []humiov1alpha1.HumioNodePoolSpec{{
				Name:            "extra",
				HumioNodeConfig: *fixture.Spec.HumioNodeConfig.DeepCopy(),
			}}
			hc := bootstrapFixtureCluster(ctx, clusterKey, fixture)

			hn := newBasicHumioNode(clusterKey, hc.Name)
			hn.Spec.NodePoolName = hc.Name + "-extra"
			Expect(k8sClient.Create(ctx, hn)).To(Succeed())

			ownPod := waitForOnePod(ctx, hn)

			// Remove the node's pool from the cluster, then ask the node to replace its pod. A removed or
			// renamed node pool produces this state while a request is open.
			// The node must not delete the pod. Building a pod reads the pool, so the node would delete its
			// own pod and wait for ever. Keeping the old pod running can be recovered: put the pool back and
			// the operator manages the node again.
			suite.UsingClusterBy(clusterKey.Name, "Removing the node's pool from the cluster")
			Eventually(func() error {
				var updated humiov1alpha1.HumioCluster
				if err := k8sClient.Get(ctx, clusterKey, &updated); err != nil {
					return err
				}
				updated.Spec.NodePools = nil
				return k8sClient.Update(ctx, &updated)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Asking it to replace that pod")
			annotateHumioNode(ctx, hn, ownPod.Name)

			suite.UsingClusterBy(clusterKey.Name, "Confirming the pod is left running")
			// Touch the record on each poll. RequeuePeriod is zero in this suite, so a reconcile happens only on
			// a watch event. Without a change, this assertion can pass against an idle controller.
			Consistently(func() bool {
				touchHumioNode(ctx, hn, fmt.Sprintf("norebuild-%d", time.Now().UnixNano()))
				var pod corev1.Pod
				err := k8sClient.Get(ctx, client.ObjectKeyFromObject(&ownPod), &pod)
				return err == nil && pod.DeletionTimestamp == nil
			}, time.Second*5, suite.TestInterval).Should(BeTrue(),
				"deleting this pod loses the node for good, because nothing could rebuild it")
		})

		It("Should delete nothing when the request names a pod it does not own", func() {
			ctx := context.Background()
			clusterKey := types.NamespacedName{
				Name:      fmt.Sprintf("humionode-notmine-%s", kubernetes.RandomString()),
				Namespace: testProcessNamespace,
			}

			suite.UsingClusterBy(clusterKey.Name, "Creating the fixture HumioCluster")
			hc := createFixtureCluster(ctx, clusterKey)

			hn := newBasicHumioNode(clusterKey, hc.Name)
			Expect(k8sClient.Create(ctx, hn)).To(Succeed())

			ownPod := waitForOnePod(ctx, hn)

			// A pod of the same pool that this node does not own. Deleting it would be the fault this feature
			// prevents: one part of the operator kills the node of another part.
			suite.UsingClusterBy(clusterKey.Name, "Creating a pod this node does not own")
			foreign := newClaimSquatterPod(ownPod, "")
			foreign.Spec.Volumes = nil
			Expect(k8sClient.Create(ctx, foreign)).To(Succeed())

			evictionCallsBefore := evictionSetCalls()

			suite.UsingClusterBy(clusterKey.Name, "Naming the foreign pod in a replacement request")
			annotateHumioNode(ctx, hn, foreign.Name)

			suite.UsingClusterBy(clusterKey.Name, "Confirming both pods survive")
			Consistently(func() bool {
				touchHumioNode(ctx, hn, fmt.Sprintf("notmine-%d", time.Now().UnixNano()))
				var stillForeign, stillOwn corev1.Pod
				foreignAlive := k8sClient.Get(ctx, client.ObjectKeyFromObject(foreign), &stillForeign) == nil &&
					stillForeign.DeletionTimestamp == nil
				ownAlive := k8sClient.Get(ctx, client.ObjectKeyFromObject(&ownPod), &stillOwn) == nil &&
					stillOwn.DeletionTimestamp == nil
				return foreignAlive && ownAlive
			}, time.Second*5, suite.TestInterval).Should(BeTrue(),
				"a request naming somebody else's pod must delete nothing at all")

			suite.UsingClusterBy(clusterKey.Name, "Confirming no eviction call was made")
			Expect(evictionSetCalls()).To(Equal(evictionCallsBefore))
		})

		It("Should build a new pod when another node's pod has taken the requested name", func() {
			// With TLS a new pod takes the name of the first free node certificate. When two pods of a pool
			// are out at once, another node's new pod can take the name of the pod this node replaced.
			ctx := context.Background()
			clusterKey := types.NamespacedName{
				Name:      fmt.Sprintf("humionode-namereuse-%s", kubernetes.RandomString()),
				Namespace: testProcessNamespace,
			}

			suite.UsingClusterBy(clusterKey.Name, "Creating the fixture HumioCluster")
			hc := createFixtureCluster(ctx, clusterKey)

			hn := newBasicHumioNode(clusterKey, hc.Name)
			Expect(k8sClient.Create(ctx, hn)).To(Succeed())
			oldPod := waitForOnePod(ctx, hn)

			suite.UsingClusterBy(clusterKey.Name, "Creating a pod of another node under the requested name")
			foreign := newClaimSquatterPod(oldPod, "")
			foreign.Spec.Volumes = nil
			Expect(k8sClient.Create(ctx, foreign)).To(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Requesting the replacement of the old pod by UID, under the name the foreign pod now has")
			Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
				var updated humiov1alpha1.HumioNode
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(hn), &updated); err != nil {
					return err
				}
				if updated.Annotations == nil {
					updated.Annotations = map[string]string{}
				}
				updated.Annotations[controller.ReplacePodAnnotation] = foreign.Name
				updated.Annotations[controller.ReplacePodUIDAnnotation] = string(oldPod.UID)
				return k8sClient.Update(ctx, &updated)
			})).To(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Removing the old pod, as the replacement had done")
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &oldPod))).To(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Confirming the node builds a new pod of its own")
			Eventually(func() bool {
				touchHumioNode(ctx, hn, fmt.Sprintf("namereuse-%d", time.Now().UnixNano()))
				for _, pod := range podsForHumioNode(ctx, hn.Namespace, hn.Name) {
					if pod.UID != oldPod.UID {
						return true
					}
				}
				return false
			}, testTimeout, suite.TestInterval).Should(BeTrue(),
				"a pod of another node under the requested name must not stop this node for ever")

			var stillForeign corev1.Pod
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(foreign), &stillForeign)).To(Succeed())
			Expect(stillForeign.DeletionTimestamp).To(BeNil(), "the foreign pod must not be deleted")
		})
	})
})
