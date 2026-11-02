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

package clusters

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	"github.com/humio/humio-operator/internal/controller"
	"github.com/humio/humio-operator/internal/controller/suite"
	"github.com/humio/humio-operator/internal/controller/versions"
	"github.com/humio/humio-operator/internal/kubernetes"
)

// These specs cover what HumioCluster does with a pod that a HumioNode owns and that no longer matches
// its pool.
//
// HumioCluster must not delete such a pod. It asks the owning HumioNode to replace it, by naming the
// pod in an annotation. It asks at most maxUnavailable nodes of a pool at a time.
//
// The pod list must still contain those pods. If the ownership test filters the list, a pool of owned
// pods looks up to date, never enters Upgrading, and reports success on the old version. Only the spec
// "still advances the wanted revision" fails in that case.
//
// This suite registers no HumioNodeReconciler, so each spec plants the pods by hand.
var _ = Describe("HumioCluster Controller replacing a HumioNode's pod", Label("envtest", "dummy", "real"), func() {
	Context("With every pod owned by a HumioNode", func() {
		It("Should still advance the wanted revision, and report Upgrading", func() {
			ctx := context.Background()
			hc, poolName := createReplacementFixture(ctx, "revadvance", 1)
			defer suite.CleanupCluster(ctx, k8sClient, hc)

			revisionBefore := poolRevision(ctx, hc, poolName)

			plantOutdatedPodsForEveryRecord(ctx, hc, poolName)

			// The revision follows a change to the spec, not the age of a pod. Change the image, as an upgrade
			// does. Without a spec change the wanted hash never moves.
			suite.UsingClusterBy(hc.Name, "Changing the image, as an upgrade does")
			// Use a version that the operator accepts. A tag below the supported minimum sends the cluster to
			// ConfigError, and the upgrade path is not exercised.
			changeClusterImage(ctx, hc, versions.UpgradeJumpHumioVersion())

			suite.UsingClusterBy(hc.Name, "Confirming the pool reports Upgrading")
			// A pool that never reaches this state never opens the gate that advances the revision. The two
			// assertions below check the two parts of that one fault.
			Eventually(func() string {
				return poolState(ctx, hc, poolName)
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioClusterStateUpgrading),
				"a pool whose every pod is owned by a HumioNode must still notice an out-of-date pod")

			suite.UsingClusterBy(hc.Name, "Confirming the wanted revision advances")
			Eventually(func() int {
				return poolRevision(ctx, hc, poolName)
			}, testTimeout, suite.TestInterval).Should(BeNumerically(">", revisionBefore),
				"without a new revision every managed node stays on the old settings for ever, and the "+
					"operator reports success")
		})

		It("Should ask the owning HumioNode to replace the pod, and delete nothing", func() {
			ctx := context.Background()
			hc, poolName := createReplacementFixture(ctx, "askowner", 1)
			defer suite.CleanupCluster(ctx, k8sClient, hc)

			planted := plantOutdatedPodsForEveryRecord(ctx, hc, poolName)
			Expect(planted).To(HaveLen(1))
			podName := planted[0]

			suite.UsingClusterBy(hc.Name, "Confirming the owning HumioNode is asked to replace that pod")
			Eventually(func() []string {
				return replacementRequestsInPool(ctx, hc, poolName)
			}, testTimeout, suite.TestInterval).Should(ConsistOf(podName))

			suite.UsingClusterBy(hc.Name, "Confirming the pod itself is left alone")
			// The request is the required result. Deleting the pod as well is the fault this change removes.
			Consistently(func() bool {
				forceReconcile(ctx, humioNodesInPool(ctx, hc, poolName))
				var pod corev1.Pod
				err := k8sClient.Get(ctx, client.ObjectKey{Namespace: hc.Namespace, Name: podName}, &pod)
				return err == nil && pod.DeletionTimestamp == nil
			}, "5s", suite.TestInterval).Should(BeTrue(),
				"HumioCluster must not delete a pod a HumioNode owns")
		})
	})

	Context("With three pods owned by HumioNodes", func() {
		It("Should ask no more nodes than maxUnavailable allows", func() {
			ctx := context.Background()
			hc, poolName := createReplacementFixtureWithMaxUnavailable(ctx, "limit", 3, 2)
			defer suite.CleanupCluster(ctx, k8sClient, hc)

			records := humioNodesInPool(ctx, hc, poolName)
			Expect(records).To(HaveLen(3))

			// The loop looks at only maxUnavailable pods, so with no node out this passes without any limit.
			// So one node is already out: it holds a request and its pod has gone. Two candidates remain
			// and one place is free.
			suite.UsingClusterBy(hc.Name, "Putting one node mid-replacement, with no pod")
			annotateHumioNodeRequest(ctx, &records[0], "pod-out-of-service")

			suite.UsingClusterBy(hc.Name, "Giving the other two nodes out-of-date pods")
			candidates := []string{
				plantOutdatedPod(ctx, hc, poolName, &records[1], "candidate-b"),
				plantOutdatedPod(ctx, hc, poolName, &records[2], "candidate-c"),
			}

			suite.UsingClusterBy(hc.Name, "Confirming exactly one more request is made")
			Eventually(func() int {
				return len(replacementRequestsInPool(ctx, hc, poolName))
			}, testTimeout, suite.TestInterval).Should(Equal(2))

			suite.UsingClusterBy(hc.Name, "Confirming it stays at two")
			Consistently(func() int {
				forceReconcile(ctx, humioNodesInPool(ctx, hc, poolName))
				return len(replacementRequestsInPool(ctx, hc, poolName))
			}, "5s", suite.TestInterval).Should(Equal(2),
				"at most maxUnavailable nodes of a pool are replaced at a time")

			suite.UsingClusterBy(hc.Name, "Confirming both candidate pods survive")
			for _, podName := range candidates {
				var pod corev1.Pod
				Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: hc.Namespace, Name: podName}, &pod)).To(Succeed())
				Expect(pod.DeletionTimestamp).To(BeNil(), "pod %s should not have been deleted", podName)
			}
		})

		It("Should refuse a second node while another already holds a request", func() {
			ctx := context.Background()
			// A limit of one: the node already out fills the only place.
			hc, poolName := createReplacementFixtureWithMaxUnavailable(ctx, "phaselag", 2, 1)
			defer suite.CleanupCluster(ctx, k8sClient, hc)

			records := humioNodesInPool(ctx, hc, poolName)
			Expect(records).To(HaveLen(2))

			// One node is part way through a replacement. It holds a request, and its pod is gone. The other
			// node has an out-of-date pod, and it is the only candidate the deletion list can offer.
			// Do not give both nodes an out-of-date pod. The loop stops at the first owned pod, and that pod
			// may be the one already asked for. List results have no fixed order, so the spec would pass by chance.
			suite.UsingClusterBy(hc.Name, "Putting one node mid-replacement, with no pod")
			annotateHumioNodeRequest(ctx, &records[0], "already-gone-pod")

			suite.UsingClusterBy(hc.Name, "Giving the other node an out-of-date pod")
			plantOutdatedPod(ctx, hc, poolName, &records[1], "candidate")

			suite.UsingClusterBy(hc.Name, "Confirming the second node is NOT asked")
			// A replacement takes its node out of service for as long as the shutdown needs. Two nodes
			// must not stop together.
			Consistently(func() []string {
				forceReconcile(ctx, humioNodesInPool(ctx, hc, poolName))
				return replacementRequestsInPool(ctx, hc, poolName)
			}, "5s", suite.TestInterval).Should(ConsistOf("already-gone-pod"),
				"the pool's one place is taken, and the limit must read the request rather than the "+
					"phase: the request is written first")

			suite.UsingClusterBy(hc.Name, "Confirming no record reports Replacing")
			// No HumioNodeReconciler runs in this suite, so every record still reports Active. A real cluster
			// reports the same when its local copy of the data is a little behind. A limit that read the phase
			// would ask the second node then.
			for _, hn := range humioNodesInPool(ctx, hc, poolName) {
				Expect(hn.Status.Phase).NotTo(Equal(humiov1alpha1.HumioNodePhaseReplacing))
			}
		})
	})

	Context("With a request already outstanding", func() {
		It("Should overwrite the same node's request when the pod it names has gone", func() {
			ctx := context.Background()
			hc, poolName := createReplacementFixture(ctx, "fixforward", 1)
			defer suite.CleanupCluster(ctx, k8sClient, hc)

			planted := plantOutdatedPodsForEveryRecord(ctx, hc, poolName)
			Expect(planted).To(HaveLen(1))

			suite.UsingClusterBy(hc.Name, "Waiting for the first request")
			Eventually(func() []string {
				return replacementRequestsInPool(ctx, hc, poolName)
			}, testTimeout, suite.TestInterval).Should(ConsistOf(planted[0]))

			records := humioNodesInPool(ctx, hc, poolName)
			Expect(records).To(HaveLen(1))

			// Stand in for a replacement that started and is now out of date itself. A second settings change
			// does this. The request must be rewritable, or a bad first value stops the pool for good.
			suite.UsingClusterBy(hc.Name, "Replacing the pod with a second, also out of date")
			Expect(k8sClient.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Namespace: hc.Namespace, Name: planted[0]}})).To(Succeed())
			secondPod := plantOutdatedPod(ctx, hc, poolName, &records[0], "second")

			suite.UsingClusterBy(hc.Name, "Confirming the SAME node's request now names the new pod")
			Eventually(func() []string {
				return replacementRequestsInPool(ctx, hc, poolName)
			}, testTimeout, suite.TestInterval).Should(ConsistOf(secondPod),
				"a node already holding a request must be able to receive a corrected one, or a bad "+
					"setting blocks the repair that would fix it")
		})

		It("Should not ask a node that is being removed", func() {
			ctx := context.Background()
			hc, poolName := createReplacementFixture(ctx, "removalwins", 1)
			defer suite.CleanupCluster(ctx, k8sClient, hc)

			records := humioNodesInPool(ctx, hc, poolName)
			Expect(records).To(HaveLen(1))

			suite.UsingClusterBy(hc.Name, "Reporting the node as Removing")
			record := records[0]
			record.Status.Phase = humiov1alpha1.HumioNodePhaseRemoving
			Expect(k8sClient.Status().Update(ctx, &record)).To(Succeed())

			plantOutdatedPod(ctx, hc, poolName, &record, "outdated")

			suite.UsingClusterBy(hc.Name, "Confirming no request is made")
			// The node is leaving, so replacing its pod first wastes work. It would also let two parts of the
			// code delete one pod.
			Consistently(func() int {
				forceReconcile(ctx, humioNodesInPool(ctx, hc, poolName))
				return len(replacementRequestsInPool(ctx, hc, poolName))
			}, "5s", suite.TestInterval).Should(Equal(0))
		})
	})

	Context("With a pool holding both kinds of pod", func() {
		It("Should replace the legacy pod and leave the owned one to its HumioNode", func() {
			ctx := context.Background()
			hc, poolName := createReplacementFixture(ctx, "mixedpool", 1)
			defer suite.CleanupCluster(ctx, k8sClient, hc)

			records := humioNodesInPool(ctx, hc, poolName)
			Expect(records).To(HaveLen(1))

			ownedPod := plantOutdatedPod(ctx, hc, poolName, &records[0], "owned")
			legacyPod := plantOutdatedPod(ctx, hc, poolName, nil, "legacy")

			suite.UsingClusterBy(hc.Name, "Confirming the legacy pod is deleted")
			// The old path keeps working on the pods it still owns. If it stopped for the whole pool, those
			// pods would stay on their old settings.
			Eventually(func() bool {
				var pod corev1.Pod
				err := k8sClient.Get(ctx, client.ObjectKey{Namespace: hc.Namespace, Name: legacyPod}, &pod)
				return err != nil || pod.DeletionTimestamp != nil
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			suite.UsingClusterBy(hc.Name, "Confirming the owned pod survives")
			Consistently(func() bool {
				forceReconcile(ctx, humioNodesInPool(ctx, hc, poolName))
				var pod corev1.Pod
				err := k8sClient.Get(ctx, client.ObjectKey{Namespace: hc.Namespace, Name: ownedPod}, &pod)
				return err == nil && pod.DeletionTimestamp == nil
			}, "5s", suite.TestInterval).Should(BeTrue())
		})

		It("Should leave an evicted owned pod to its HumioNode", func() {
			ctx := context.Background()
			hc, poolName := createReplacementFixture(ctx, "evictedowned", 1)
			defer suite.CleanupCluster(ctx, k8sClient, hc)

			records := humioNodesInPool(ctx, hc, poolName)
			Expect(records).To(HaveLen(1))

			ownedPod := plantOutdatedPod(ctx, hc, poolName, &records[0], "owned")

			// The old code reads this label to decide that a pod has handed over its data. It normally deletes
			// such a pod at once.
			suite.UsingClusterBy(hc.Name, "Marking the owned pod as evicted")
			Eventually(func() error {
				var pod corev1.Pod
				if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: hc.Namespace, Name: ownedPod}, &pod); err != nil {
					return err
				}
				pod.Labels[kubernetes.PodMarkedForDataEviction] = kubernetes.PodMarkedForDataEvictionOn
				return k8sClient.Update(ctx, &pod)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(hc.Name, "Confirming it is not deleted here")
			Consistently(func() bool {
				forceReconcile(ctx, humioNodesInPool(ctx, hc, poolName))
				var pod corev1.Pod
				err := k8sClient.Get(ctx, client.ObjectKey{Namespace: hc.Namespace, Name: ownedPod}, &pod)
				return err == nil && pod.DeletionTimestamp == nil
			}, "5s", suite.TestInterval).Should(BeTrue(),
				"only the owning HumioNode removes this pod, and only after LogScale has been told")
		})
	})

	Context("With a pool that has gone out of reach", func() {
		It("Should still ask a node in a different pool", func() {
			ctx := context.Background()
			hc, poolName := createReplacementFixture(ctx, "otherpool", 1)
			defer suite.CleanupCluster(ctx, k8sClient, hc)

			records := humioNodesInPool(ctx, hc, poolName)
			Expect(records).To(HaveLen(1))

			// A node of this pool is part way through a replacement. The limit counts one pool and must not
			// reach into another. An ingest-only pool holds no stored data, so it must not stop other pools.
			suite.UsingClusterBy(hc.Name, "Putting the only node of the default pool mid-replacement")
			annotateHumioNodeRequest(ctx, &records[0], "already-gone-pod")

			suite.UsingClusterBy(hc.Name, "Adding a second pool with its own node")
			secondPool := addSecondPool(ctx, hc)

			Eventually(func() int {
				return len(humioNodesInPool(ctx, hc, secondPool))
			}, testTimeout, suite.TestInterval).Should(Equal(1))
			secondRecords := humioNodesInPool(ctx, hc, secondPool)

			plantOutdatedPod(ctx, hc, secondPool, &secondRecords[0], "othercandidate")

			suite.UsingClusterBy(hc.Name, "Confirming the second pool's node IS asked")
			Eventually(func() []string {
				return replacementRequestsInPool(ctx, hc, secondPool)
			}, testTimeout, suite.TestInterval).Should(HaveLen(1),
				"the limit is per pool. A replacement in one pool must not stop another pool")
		})

		It("Should not remove a node that is replacing its pod when the count drops", func() {
			ctx := context.Background()
			hc, poolName := createReplacementFixture(ctx, "surplusskip", 2)
			defer suite.CleanupCluster(ctx, k8sClient, hc)

			records := humioNodesInPool(ctx, hc, poolName)
			Expect(records).To(HaveLen(2))

			// The surplus loop takes the newest node, so make that the node part way through a replacement.
			// If the older one is marked, this spec passes with no skip.
			newest := newestRecord(records)
			suite.UsingClusterBy(hc.Name, "Putting the newest node mid-replacement")
			annotateHumioNodeRequest(ctx, newest, "already-gone-pod")

			suite.UsingClusterBy(hc.Name, "Scaling the pool down by one")
			changeNodeCount(ctx, hc, 1)

			suite.UsingClusterBy(hc.Name, "Confirming the other node is removed instead")
			// Without the skip, the removal waits for a pod that is not there. The pool then loses a node that
			// was only meant to restart.
			Eventually(func() int {
				return len(humioNodesInPool(ctx, hc, poolName))
			}, testTimeout, suite.TestInterval).Should(Equal(1))

			remaining := humioNodesInPool(ctx, hc, poolName)
			Expect(remaining).To(HaveLen(1))
			Expect(remaining[0].Name).To(Equal(newest.Name),
				"the node replacing its pod must survive the scale-down")
		})
	})
})

// createReplacementFixture creates a cluster with the HumioNode CR path enabled and waits for its
// records to exist.
// It does not wait for Running. With the flag on, HumioCluster creates no pods, and no
// HumioNodeReconciler runs here, so the cluster never reaches Running.
func createReplacementFixture(ctx context.Context, name string, nodeCount int) (*humiov1alpha1.HumioCluster, string) {
	return createReplacementFixtureWithMaxUnavailable(ctx, name, nodeCount, nodeCount)
}

// createReplacementFixtureWithMaxUnavailable is createReplacementFixture with a maxUnavailable that
// differs from the node count.
func createReplacementFixtureWithMaxUnavailable(ctx context.Context, name string, nodeCount, maxUnavailable int) (*humiov1alpha1.HumioCluster, string) {
	key := types.NamespacedName{
		Name:      fmt.Sprintf("hnreplace-%s-%s", name, kubernetes.RandomString()),
		Namespace: testProcessNamespace,
	}

	hc := suite.ConstructBasicSingleNodeHumioCluster(key, true)
	hc.Spec.OperatorFeatureFlags.EnableHumioNodeCRs = true
	hc.Spec.NodeCount = ptr.To(int32(nodeCount)) // #nosec G115 -- a spec's node count is a small literal
	// No record joins in this suite, so the batch must hold the whole pool.
	hc.Spec.JoinBatchSize = int32(nodeCount) // #nosec G115 -- same
	if nodeCount > 1 {
		// maxUnavailable is also the replacement limit. Other specs pass nodeCount, so it never limits them.
		hc.Spec.UpdateStrategy = &humiov1alpha1.HumioUpdateStrategy{
			Type:           humiov1alpha1.HumioClusterUpdateStrategyRollingUpdate,
			MaxUnavailable: &intstr.IntOrString{Type: intstr.Int, IntVal: int32(maxUnavailable)}, // #nosec G115 -- same
		}
	}

	suite.UsingClusterBy(key.Name, "Creating the HumioCluster with the HumioNode CR path enabled")
	suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, hc, true, "", testTimeout)
	suite.SimulateHumioBootstrapTokenCreatingSecretAndUpdatingStatus(ctx, key, k8sClient, testTimeout, hc)

	poolName := key.Name // the default pool's full name is the cluster name

	EventuallyWithOffset(1, func() int {
		return len(humioNodesInPool(ctx, hc, poolName))
	}, testTimeout, suite.TestInterval).Should(Equal(nodeCount))

	return hc, poolName
}

// newestRecord returns the most recently created HumioNode, which is the one the surplus loop takes.
func newestRecord(records []humiov1alpha1.HumioNode) *humiov1alpha1.HumioNode {
	newest := &records[0]
	for idx := range records {
		if records[idx].CreationTimestamp.After(newest.CreationTimestamp.Time) {
			newest = &records[idx]
		}
	}
	return newest
}

// changeNodeCount scales the cluster's default pool, retrying on conflict.
func changeNodeCount(ctx context.Context, hc *humiov1alpha1.HumioCluster, nodeCount int32) {
	ExpectWithOffset(1, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var updated humiov1alpha1.HumioCluster
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(hc), &updated); err != nil {
			return err
		}
		updated.Spec.NodeCount = ptr.To(nodeCount)
		return k8sClient.Update(ctx, &updated)
	})).To(Succeed())
}

// addSecondPool adds a named node pool with one node, and returns its full cluster-prefixed name.
//
// A second pool makes the per-pool limit testable. With one pool, a cluster-wide limit and a
// per-pool limit behave the same.
func addSecondPool(ctx context.Context, hc *humiov1alpha1.HumioCluster) string {
	const rawName = "second"

	ExpectWithOffset(1, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var updated humiov1alpha1.HumioCluster
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(hc), &updated); err != nil {
			return err
		}
		updated.Spec.NodePools = append(updated.Spec.NodePools, humiov1alpha1.HumioNodePoolSpec{
			Name: rawName,
			HumioNodeConfig: humiov1alpha1.HumioNodeConfig{
				NodeCount: ptr.To(int32(1)),
				// A pool entry inherits neither the image nor the affinity of the top-level spec. Without the
				// image the operator uses its bundled version. Without affinity it adds an amd64 selector that
				// never schedules on Apple Silicon.
				Image:                hc.Spec.Image,
				Affinity:             hc.Spec.Affinity,
				DisableInitContainer: hc.Spec.DisableInitContainer,
				DataVolumeSource:     hc.Spec.DataVolumeSource,
				DataVolumePersistentVolumeClaimSpecTemplate: hc.Spec.DataVolumePersistentVolumeClaimSpecTemplate,
			},
		})
		return k8sClient.Update(ctx, &updated)
	})).To(Succeed())

	return fmt.Sprintf("%s-%s", hc.Name, rawName)
}

// forceReconcile writes a harmless annotation on one HumioNode, which wakes the HumioCluster reconciler.
// Every Consistently in this file calls it. This suite leaves RequeuePeriod at zero, so a reconcile
// happens only on a watch event. Without a poke, a Consistently asserts against an idle controller.
// HumioCluster owns HumioNode with no generation predicate, so any update wakes it. No code reads
// the key used here.
func forceReconcile(ctx context.Context, records []humiov1alpha1.HumioNode) {
	if len(records) == 0 {
		return
	}
	_ = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var hn humiov1alpha1.HumioNode
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(&records[0]), &hn); err != nil {
			return nil
		}
		if hn.Annotations == nil {
			hn.Annotations = map[string]string{}
		}
		hn.Annotations["example.com/test-poke"] = fmt.Sprintf("%d", time.Now().UnixNano())
		return k8sClient.Update(ctx, &hn)
	})
}

// annotateHumioNodeRequest writes a replacement request on one HumioNode by hand. It stands in for a
// replacement that HumioCluster has already asked for.
// A spec can then set up "one node is mid-replacement" without depending on which pod the deletion
// list offers first. List results have no order.
func annotateHumioNodeRequest(ctx context.Context, owner *humiov1alpha1.HumioNode, podName string) {
	ExpectWithOffset(1, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var hn humiov1alpha1.HumioNode
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(owner), &hn); err != nil {
			return err
		}
		if hn.Annotations == nil {
			hn.Annotations = map[string]string{}
		}
		hn.Annotations[controller.ReplacePodAnnotation] = podName
		return k8sClient.Update(ctx, &hn)
	})).To(Succeed())
}

// changeClusterImage sets a new image on the cluster, retrying on conflict.
// This moves the wanted pod hash, and the wanted revision follows the hash. An out-of-date pod
// alone advances nothing.
func changeClusterImage(ctx context.Context, hc *humiov1alpha1.HumioCluster, image string) {
	ExpectWithOffset(1, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var updated humiov1alpha1.HumioCluster
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(hc), &updated); err != nil {
			return err
		}
		updated.Spec.Image = image
		return k8sClient.Update(ctx, &updated)
	})).To(Succeed())
}

// humioNodesInPool returns every HumioNode of the pool, terminating ones included.
func humioNodesInPool(ctx context.Context, hc *humiov1alpha1.HumioCluster, poolName string) []humiov1alpha1.HumioNode {
	humioNodes, err := kubernetes.ListHumioNodes(ctx, k8sClient, hc.Namespace,
		kubernetes.LabelsForHumioNode(hc.Name, poolName))
	if err != nil {
		return nil
	}
	return humioNodes
}

// replacementRequestsInPool returns the pod names that the pool's HumioNodes have been asked to replace.
// It returns names, not a count, so an assertion can check which pod was named.
func replacementRequestsInPool(ctx context.Context, hc *humiov1alpha1.HumioCluster, poolName string) []string {
	var requested []string
	for _, hn := range humioNodesInPool(ctx, hc, poolName) {
		if podName := hn.Annotations[controller.ReplacePodAnnotation]; podName != "" {
			requested = append(requested, podName)
		}
	}
	return requested
}

// poolState returns the pool's recorded state, or "" when it has no entry yet.
func poolState(ctx context.Context, hc *humiov1alpha1.HumioCluster, poolName string) string {
	for _, pool := range poolStatus(ctx, hc) {
		if pool.Name == poolName {
			return pool.State
		}
	}
	return ""
}

// poolRevision returns the pool's wanted pod revision, or -1 when it has no entry yet.
func poolRevision(ctx context.Context, hc *humiov1alpha1.HumioCluster, poolName string) int {
	for _, pool := range poolStatus(ctx, hc) {
		if pool.Name == poolName {
			return pool.DesiredPodRevision
		}
	}
	return -1
}

func poolStatus(ctx context.Context, hc *humiov1alpha1.HumioCluster) []humiov1alpha1.HumioNodePoolStatus {
	var updated humiov1alpha1.HumioCluster
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(hc), &updated); err != nil {
		return nil
	}
	return updated.Status.NodePoolStatus
}

// plantOutdatedPodsForEveryRecord gives each HumioNode of the pool an out-of-date pod, and returns the
// pod names.
func plantOutdatedPodsForEveryRecord(ctx context.Context, hc *humiov1alpha1.HumioCluster, poolName string) []string {
	records := humioNodesInPool(ctx, hc, poolName)
	planted := make([]string, 0, len(records))
	for idx := range records {
		planted = append(planted, plantOutdatedPod(ctx, hc, poolName, &records[idx], fmt.Sprintf("owned-%d", idx)))
	}
	return planted
}

// plantOutdatedPod creates one pod of the pool that does not match what the pool wants, and returns its
// name. Pass a HumioNode to make the pod owned by that node, or nil for a legacy pod.
// The suite registers no HumioNodeReconciler, so the pods are planted and not grown.
// The pod carries an old image and revision 1. This is the state after a version change, and it puts
// the pod on the list of pods to replace.
// For an owned pod it also writes status.podName on the HumioNode. HumioCluster uses that field to
// find the owning node. Without it no request is made.
func plantOutdatedPod(ctx context.Context, hc *humiov1alpha1.HumioCluster, poolName string, owner *humiov1alpha1.HumioNode, suffix string) string {
	labels := kubernetes.MatchingLabelsForHumioNodePool(hc.Name, poolName)
	podLabels := map[string]string{}
	for key, value := range labels {
		podLabels[key] = value
	}
	podLabels[kubernetes.PodMarkedForDataEviction] = kubernetes.PodMarkedForDataEvictionOff
	if owner != nil {
		podLabels[kubernetes.HumioNodeLabelName] = owner.Name
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s-%s", poolName, suffix),
			Namespace: hc.Namespace,
			Labels:    podLabels,
			Annotations: map[string]string{
				controller.PodRevisionAnnotation:        "1",
				controller.BootstrapTokenHashAnnotation: "planted",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:  controller.HumioContainerName,
				Image: "humio/humio-core:1.0.0-outdated",
			}},
		},
	}
	ExpectWithOffset(1, k8sClient.Create(ctx, pod)).To(Succeed())

	// A pod with no status reads as unschedulable. The old path then narrows its candidates to the bad
	// pods, which is a different path from the one under test.
	ExpectWithOffset(1, suite.MarkPodAsRunningIfUsingEnvtest(ctx, k8sClient, *pod, hc.Name)).To(Succeed())

	if owner != nil {
		ExpectWithOffset(1, retryStatusPodName(ctx, owner, pod.Name)).To(Succeed())
	}
	return pod.Name
}

// retryStatusPodName records the planted pod on its HumioNode, re-reading the record first.
func retryStatusPodName(ctx context.Context, owner *humiov1alpha1.HumioNode, podName string) error {
	var hn humiov1alpha1.HumioNode
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(owner), &hn); err != nil {
		return err
	}
	hn.Status.PodName = podName
	return k8sClient.Status().Update(ctx, &hn)
}

// eventsFor returns the message of every Event with the given reason for this cluster.
// The suite wires a real Recorder. Without one, every Event call site returns early.
func eventsFor(ctx context.Context, hc *humiov1alpha1.HumioCluster, reason string) []string {
	var events corev1.EventList
	if err := k8sClient.List(ctx, &events, client.InNamespace(hc.Namespace)); err != nil {
		return nil
	}
	var messages []string
	for idx := range events.Items {
		event := events.Items[idx]
		if event.Reason == reason && event.InvolvedObject.Name == hc.Name {
			messages = append(messages, event.Message)
		}
	}
	return messages
}

// plantOutdatedPodWithClaim plants an out-of-date owned pod that mounts a claim.
// A pod that mounts a claim keeps the LogScale identity file, which makes a role change dangerous.
// Set the claim when the pod is created. The API server rejects a change to the volumes of a pod.
func plantOutdatedPodWithClaim(ctx context.Context, hc *humiov1alpha1.HumioCluster, poolName string, owner *humiov1alpha1.HumioNode, suffix, runningNodeRoles string) string {
	labels := kubernetes.MatchingLabelsForHumioNodePool(hc.Name, poolName)
	podLabels := map[string]string{}
	for key, value := range labels {
		podLabels[key] = value
	}
	podLabels[kubernetes.PodMarkedForDataEviction] = kubernetes.PodMarkedForDataEvictionOff
	podLabels[kubernetes.HumioNodeLabelName] = owner.Name

	container := corev1.Container{
		Name:  controller.HumioContainerName,
		Image: "humio/humio-core:1.0.0-outdated",
	}
	if runningNodeRoles != "" {
		container.Env = []corev1.EnvVar{{Name: "NODE_ROLES", Value: runningNodeRoles}}
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s-%s", poolName, suffix),
			Namespace: hc.Namespace,
			Labels:    podLabels,
			Annotations: map[string]string{
				controller.PodRevisionAnnotation:        "1",
				controller.BootstrapTokenHashAnnotation: "planted",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{container},
			Volumes: []corev1.Volume{{
				Name: "humio-data",
				VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
						ClaimName: fmt.Sprintf("%s-%s-claim", poolName, suffix),
					},
				},
			}},
		},
	}
	ExpectWithOffset(1, k8sClient.Create(ctx, pod)).To(Succeed())
	ExpectWithOffset(1, suite.MarkPodAsRunningIfUsingEnvtest(ctx, k8sClient, *pod, hc.Name)).To(Succeed())
	ExpectWithOffset(1, retryStatusPodName(ctx, owner, pod.Name)).To(Succeed())
	return pod.Name
}

// setWantedNodeRoles changes what the pool wants NODE_ROLES to be.
func setWantedNodeRoles(ctx context.Context, hc *humiov1alpha1.HumioCluster, nodeRoles string) {
	ExpectWithOffset(1, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var updated humiov1alpha1.HumioCluster
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(hc), &updated); err != nil {
			return err
		}
		updated.Spec.EnvironmentVariables = append(updated.Spec.EnvironmentVariables,
			corev1.EnvVar{Name: "NODE_ROLES", Value: nodeRoles})
		return k8sClient.Update(ctx, &updated)
	})).To(Succeed())
}

// plantStuckOwnedPod plants an owned pod that cannot start.
// It sets the pod to Pending, with a PodScheduled condition of False and the reason Unschedulable.
// The old path uses this to tell a pod that will not come up from one that is still starting. It
// then narrows its candidates to the bad pods, and the pool stops there.
// A pod with no conditions is only not ready. It never reaches the bad-pod list.
func plantStuckOwnedPod(ctx context.Context, hc *humiov1alpha1.HumioCluster, poolName string, owner *humiov1alpha1.HumioNode, suffix string) string {
	labels := kubernetes.MatchingLabelsForHumioNodePool(hc.Name, poolName)
	podLabels := map[string]string{}
	for key, value := range labels {
		podLabels[key] = value
	}
	podLabels[kubernetes.PodMarkedForDataEviction] = kubernetes.PodMarkedForDataEvictionOff
	podLabels[kubernetes.HumioNodeLabelName] = owner.Name

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s-%s", poolName, suffix),
			Namespace: hc.Namespace,
			Labels:    podLabels,
			Annotations: map[string]string{
				controller.PodRevisionAnnotation:        "1",
				controller.BootstrapTokenHashAnnotation: "planted",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:  controller.HumioContainerName,
				Image: "humio/humio-core:1.0.0-outdated",
			}},
		},
	}
	ExpectWithOffset(1, k8sClient.Create(ctx, pod)).To(Succeed())

	// The condition below puts this pod on the bad-pod list. Without it the pod is only not ready.
	// Use Eventually, not RetryOnConflict. k8sClient reads through the manager's cache, so a read right
	// after the Create can report NotFound, and RetryOnConflict does not retry that.
	EventuallyWithOffset(1, func() error {
		var live corev1.Pod
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}, &live); err != nil {
			return err
		}
		live.Status.Phase = corev1.PodPending
		live.Status.Conditions = []corev1.PodCondition{{
			Type:   corev1.PodScheduled,
			Status: corev1.ConditionFalse,
			Reason: controller.PodConditionReasonUnschedulable,
		}}
		return k8sClient.Status().Update(ctx, &live)
	}, testTimeout, suite.TestInterval).Should(Succeed())

	ExpectWithOffset(1, retryStatusPodName(ctx, owner, pod.Name)).To(Succeed())
	return pod.Name
}

var _ = Describe("HumioCluster Controller refusing to replace a pod", Label("envtest", "dummy", "real"), func() {
	Context("With a pod that keeps its disk and a changed node role", func() {
		It("Should refuse the replacement and say the disk must be wiped", func() {
			ctx := context.Background()
			hc, poolName := createReplacementFixture(ctx, "roleclaim", 1)
			defer suite.CleanupCluster(ctx, k8sClient, hc)

			records := humioNodesInPool(ctx, hc, poolName)
			Expect(records).To(HaveLen(1))

			// The pod runs as a storage node, and the pool now wants ingest-only. LogScale refuses to start a
			// node whose role changed while its disk survived.
			// Adding the variable also changes the wanted pod, so no image change is needed.
			plantOutdatedPodWithClaim(ctx, hc, poolName, &records[0], "roleowned", "")
			setWantedNodeRoles(ctx, hc, "ingestonly")

			Eventually(func() []string {
				forceReconcile(ctx, humioNodesInPool(ctx, hc, poolName))
				return eventsFor(ctx, hc, "NodeRoleChangeRefused")
			}, testTimeout, suite.TestInterval).ShouldNot(BeEmpty())

			Expect(eventsFor(ctx, hc, "NodeRoleChangeRefused")[0]).To(ContainSubstring("wipe"))
			Expect(replacementRequestsInPool(ctx, hc, poolName)).To(BeEmpty(),
				"no replacement may be requested while the role change would stop LogScale booting")
		})
	})

	Context("With a pod that keeps no disk and a changed node role", func() {
		It("Should replace the pod as usual", func() {
			ctx := context.Background()
			hc, poolName := createReplacementFixture(ctx, "rolenoclaim", 1)
			defer suite.CleanupCluster(ctx, k8sClient, hc)

			records := humioNodesInPool(ctx, hc, poolName)
			Expect(records).To(HaveLen(1))

			// No claim, so the identity file dies with the pod. The replacement joins as a new node and the
			// role change is harmless. Refusing here would block a change that works.
			plantOutdatedPod(ctx, hc, poolName, &records[0], "roleowned")
			setWantedNodeRoles(ctx, hc, "ingestonly")

			Eventually(func() []string {
				forceReconcile(ctx, humioNodesInPool(ctx, hc, poolName))
				return replacementRequestsInPool(ctx, hc, poolName)
			}, testTimeout, suite.TestInterval).ShouldNot(BeEmpty())

			Expect(eventsFor(ctx, hc, "NodeRoleChangeRefused")).To(BeEmpty())
		})
	})

	Context("With a replacement pod that cannot start", func() {
		It("Should say the pool has stopped on that node", func() {
			ctx := context.Background()
			hc, poolName := createReplacementFixture(ctx, "stuck", 1)
			defer suite.CleanupCluster(ctx, k8sClient, hc)

			records := humioNodesInPool(ctx, hc, poolName)
			Expect(records).To(HaveLen(1))

			// The planted pod carries an Unschedulable condition, so the old path narrows its candidates to the
			// bad pods and the pool stops here. Without a message, an operator sees only "waiting on pods",
			// which a healthy slow start also reports.
			plantStuckOwnedPod(ctx, hc, poolName, &records[0], "stuckowned")

			Eventually(func() []string {
				forceReconcile(ctx, humioNodesInPool(ctx, hc, poolName))
				return eventsFor(ctx, hc, "ReplacementWillNotStart")
			}, testTimeout, suite.TestInterval).ShouldNot(BeEmpty())

			Expect(eventsFor(ctx, hc, "ReplacementWillNotStart")[0]).To(ContainSubstring(records[0].Name))
		})
	})
})
