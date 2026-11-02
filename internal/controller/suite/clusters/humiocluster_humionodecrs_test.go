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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	"github.com/humio/humio-operator/internal/controller"
	"github.com/humio/humio-operator/internal/controller/suite"
	"github.com/humio/humio-operator/internal/kubernetes"
)

// These specs cover the enableHumioNodeCRs path. They check that HumioCluster reads the flag,
// creates HumioNode CRs instead of pods, and gives each CR the needed fields.
// Unit tests for node counting are in internal/controller/humiocluster_humionodes_test.go.
// Do not plant a bare pod here: HumioCluster deletes it as mismatched, because it has no pod
// revision annotation.
// This suite registers no HumioNodeReconciler, so "no pods were created" is about HumioCluster alone.
var _ = Describe("HumioCluster Controller HumioNode CR path", Label("envtest", "dummy", "real"), func() {
	Context("With enableHumioNodeCRs", func() {
		It("Should create HumioNode CRs and no pods", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      fmt.Sprintf("humionodecrs-%s", kubernetes.RandomString()),
				Namespace: testProcessNamespace,
			}

			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.OperatorFeatureFlags.EnableHumioNodeCRs = true

			// expectedState is not Running. With the flag on, HumioCluster creates no pods, so the
			// cluster cannot converge.
			suite.UsingClusterBy(key.Name, "Creating the HumioCluster with the HumioNode CR path enabled")
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, "", testTimeout)
			suite.SimulateHumioBootstrapTokenCreatingSecretAndUpdatingStatus(ctx, key, k8sClient, testTimeout, toCreate)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			poolName := key.Name // the default pool's full name is the cluster name

			suite.UsingClusterBy(key.Name, "Confirming one HumioNode CR is created per node")
			Eventually(func() int {
				humioNodes, err := kubernetes.ListHumioNodes(ctx, k8sClient, key.Namespace,
					kubernetes.LabelsForHumioNode(key.Name, poolName))
				if err != nil {
					return -1
				}
				return len(humioNodes)
			}, testTimeout, suite.TestInterval).Should(Equal(1))

			humioNodes, err := kubernetes.ListHumioNodes(ctx, k8sClient, key.Namespace,
				kubernetes.LabelsForHumioNode(key.Name, poolName))
			Expect(err).NotTo(HaveOccurred())
			hn := humioNodes[0]

			suite.UsingClusterBy(key.Name, "Confirming the CR carries the full cluster-prefixed pool name")
			// A raw suffix or an empty name leaves every node of the pool in Provisioning. Check
			// it at the source.
			Expect(hn.Spec.ClusterName).To(Equal(key.Name))
			Expect(hn.Spec.NodePoolName).To(Equal(poolName))

			suite.UsingClusterBy(key.Name, "Confirming HumioCluster owns the CR")
			Expect(hn.OwnerReferences).To(HaveLen(1))
			Expect(hn.OwnerReferences[0].UID).To(Equal(toCreate.UID))
			Expect(hn.OwnerReferences[0].Kind).To(Equal("HumioCluster"))

			suite.UsingClusterBy(key.Name, "Confirming the CR name fits the pod label it becomes")
			Expect(len(hn.Name)).To(BeNumerically("<=", kubernetes.MaxHumioNodeNameLength))

			suite.UsingClusterBy(key.Name, "Confirming HumioCluster created no pods")
			// Use Consistently: any pod is a fault. No HumioNodeReconciler runs, so a pod in this
			// pool comes from the legacy path.
			Consistently(func() int {
				pods, err := kubernetes.ListPods(ctx, k8sClient, key.Namespace,
					kubernetes.MatchingLabelsForHumioNodePool(key.Name, poolName))
				if err != nil {
					return -1
				}
				return len(pods)
			}, "5s", suite.TestInterval).Should(Equal(0))
		})

		It("Should create pods and no CRs when the flag is off", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      fmt.Sprintf("humionodecrs-off-%s", kubernetes.RandomString()),
				Namespace: testProcessNamespace,
			}

			// This is the mirror of the spec above. The first spec passes if HumioCluster creates
			// CRs whatever the flag says. This spec fails then.
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.OperatorFeatureFlags.EnableHumioNodeCRs = false

			suite.UsingClusterBy(key.Name, "Creating the HumioCluster with the flag off")
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, "", testTimeout)
			suite.SimulateHumioBootstrapTokenCreatingSecretAndUpdatingStatus(ctx, key, k8sClient, testTimeout, toCreate)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			poolName := key.Name

			suite.UsingClusterBy(key.Name, "Confirming a pod is created by the legacy path")
			Eventually(func() int {
				pods, err := kubernetes.ListPods(ctx, k8sClient, key.Namespace,
					kubernetes.MatchingLabelsForHumioNodePool(key.Name, poolName))
				if err != nil {
					return -1
				}
				return len(pods)
			}, testTimeout, suite.TestInterval).Should(Equal(1))

			suite.UsingClusterBy(key.Name, "Confirming no HumioNode CR is created")
			Consistently(func() int {
				humioNodes, err := kubernetes.ListHumioNodes(ctx, k8sClient, key.Namespace,
					kubernetes.LabelsForHumioNode(key.Name, poolName))
				if err != nil {
					return -1
				}
				return len(humioNodes)
			}, "5s", suite.TestInterval).Should(Equal(0))
		})
		It("Should delete a surplus HumioNode CR on scale-down", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      fmt.Sprintf("humionodecrs-down-%s", kubernetes.RandomString()),
				Namespace: testProcessNamespace,
			}

			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.OperatorFeatureFlags.EnableHumioNodeCRs = true
			toCreate.Spec.NodeCount = ptr.To(int32(2))

			suite.UsingClusterBy(key.Name, "Creating a two-node cluster on the HumioNode CR path")
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, "", testTimeout)
			suite.SimulateHumioBootstrapTokenCreatingSecretAndUpdatingStatus(ctx, key, k8sClient, testTimeout, toCreate)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			poolName := key.Name
			// Count the CRs that are not being deleted, as the reconciler does.
			// WARNING: envtest runs no garbage collector. A foreground cascade leaves the CR listed
			// with a deletionTimestamp, so the raw List length never shows a deletion.
			countLiveCRs := func() int {
				humioNodes, err := kubernetes.ListHumioNodes(ctx, k8sClient, key.Namespace,
					kubernetes.LabelsForHumioNode(key.Name, poolName))
				if err != nil {
					return -1
				}
				var live int
				for idx := range humioNodes {
					if humioNodes[idx].DeletionTimestamp == nil {
						live++
					}
				}
				return live
			}

			suite.UsingClusterBy(key.Name, "Waiting for two CRs")
			Eventually(countLiveCRs, testTimeout, suite.TestInterval).Should(Equal(2))

			suite.UsingClusterBy(key.Name, "Scaling the pool down by one")
			Eventually(func() error {
				var updated humiov1alpha1.HumioCluster
				if err := k8sClient.Get(ctx, key, &updated); err != nil {
					return err
				}
				updated.Spec.NodeCount = ptr.To(int32(1))
				return k8sClient.Update(ctx, &updated)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Confirming exactly one CR is deleted and it settles there")
			Eventually(countLiveCRs, testTimeout, suite.TestInterval).Should(Equal(1))
			// Consistently is the real check. An implementation that counts a terminating CR as
			// live deletes the next CR and empties the pool. Eventually(1) passes on the way to 0.
			Consistently(countLiveCRs, "10s", suite.TestInterval).Should(Equal(1))
		})

		// The scale-down to zero on the CR path is not tested here. The legacy-path spec below covers it.

		// This spec checks that constructHumioNode reads the eviction strategy through the per-pool
		// accessors. The accessor unit test alone cannot show this: a hard-coded Immediate on the CR passes it.
		// The spec uses two pools and sets the strategy only at the top level, because nodePools[].spec
		// inherits nothing. The named pool must show the CRD default and the default pool must show the
		// configured value. Keep both assertions. Each one catches a defect that the other one misses.
		It("Should stamp the pool's resolved eviction strategy on each CR", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      fmt.Sprintf("humionodecrs-evict-%s", kubernetes.RandomString()),
				Namespace: testProcessNamespace,
			}

			toCreate := constructBasicMultiNodePoolHumioCluster(key, 1)
			toCreate.Spec.OperatorFeatureFlags.EnableHumioNodeCRs = true
			toCreate.Spec.EvictionStrategy = humiov1alpha1.HumioNodeEvictionStrategyDrainTimeout
			toCreate.Spec.DrainTimeoutSeconds = 42

			// Bootstrap the flag-on way, not with createAndBootstrapMultiNodePoolCluster. With the flag on,
			// HumioCluster creates no pods, so no pool reaches Running and a wait for that state times out.
			suite.UsingClusterBy(key.Name, "Creating a two-pool cluster with a top-level eviction strategy")
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, "", testTimeout)
			suite.SimulateHumioBootstrapTokenCreatingSecretAndUpdatingStatus(ctx, key, k8sClient, testTimeout, toCreate)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			namedPool := controller.NewHumioNodeManagerFromHumioNodePool(toCreate, &toCreate.Spec.NodePools[0])
			firstCRInPool := func(poolName string) func() *humiov1alpha1.HumioNode {
				return func() *humiov1alpha1.HumioNode {
					humioNodes, err := kubernetes.ListHumioNodes(ctx, k8sClient, key.Namespace,
						kubernetes.LabelsForHumioNode(key.Name, poolName))
					if err != nil || len(humioNodes) == 0 {
						return nil
					}
					return &humioNodes[0]
				}
			}

			suite.UsingClusterBy(key.Name, "Confirming the default pool's CR carries the configured strategy")
			Eventually(firstCRInPool(key.Name), testTimeout, suite.TestInterval).ShouldNot(BeNil())
			defaultPoolCR := firstCRInPool(key.Name)()
			Expect(defaultPoolCR.Spec.EvictionStrategy).To(Equal(humiov1alpha1.HumioNodeEvictionStrategyDrainTimeout))
			Expect(defaultPoolCR.Spec.DrainTimeoutSeconds).To(Equal(int32(42)))

			suite.UsingClusterBy(key.Name, "Confirming the named pool's CR carries the CRD default, not the top-level value")
			Eventually(firstCRInPool(namedPool.GetNodePoolName()), testTimeout, suite.TestInterval).ShouldNot(BeNil())
			namedPoolCR := firstCRInPool(namedPool.GetNodePoolName())()
			// The named pool sets no strategy, so the API server applies the CRD default, Drain. This check
			// goes through admission. The GetEvictionStrategy unit tests build a pool by hand and see the
			// Go fallback, Immediate.
			Expect(namedPoolCR.Spec.EvictionStrategy).To(Equal(humiov1alpha1.HumioNodeEvictionStrategyDrain))
			Expect(namedPoolCR.Spec.DrainTimeoutSeconds).To(Equal(humiov1alpha1.DefaultDrainTimeoutSeconds))
		})
	})

	// This spec checks the empty-pool handling end to end on the legacy path (flag off).
	// It asserts two things in one spec: the status entry survives, and the pool still empties.
	// A spec that checks only the first passes on the status fix alone and hides a pool that keeps
	// its pods. Do not split the assertions.
	//
	// The spec uses two node pools and scales the second one to zero. validateNodeCount sums
	// nodeCount across all pools and fails the cluster with ConfigError when the total drops below the
	// replication factor. A single-pool cluster cannot scale to zero.
	Context("With a node pool scaled to zero", Label("envtest", "dummy", "real"), func() {
		It("Should empty the pool and keep its status entry", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      fmt.Sprintf("emptypool-%s", kubernetes.RandomString()),
				Namespace: testProcessNamespace,
			}

			toCreate := constructBasicMultiNodePoolHumioCluster(key, 1)
			toCreate.Spec.OperatorFeatureFlags.EnableHumioNodeCRs = false

			suite.UsingClusterBy(key.Name, "Creating a two-pool cluster on the legacy path")
			createAndBootstrapMultiNodePoolCluster(ctx, k8sClient, testHumioClient, toCreate)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			secondaryPool := controller.NewHumioNodeManagerFromHumioNodePool(toCreate, &toCreate.Spec.NodePools[0])
			poolName := secondaryPool.GetNodePoolName()

			// Count the pods that are not being deleted. envtest runs no kubelet, so a deleted pod
			// stays listed with its deletionTimestamp.
			countLivePods := func() int {
				pods, err := kubernetes.ListPods(ctx, k8sClient, key.Namespace,
					kubernetes.MatchingLabelsForHumioNodePool(key.Name, poolName))
				if err != nil {
					return -1
				}
				var live int
				for idx := range pods {
					if pods[idx].DeletionTimestamp == nil {
						live++
					}
				}
				return live
			}
			hasPoolStatusEntry := func() bool {
				var updated humiov1alpha1.HumioCluster
				if err := k8sClient.Get(ctx, key, &updated); err != nil {
					return false
				}
				for _, poolStatus := range updated.Status.NodePoolStatus {
					if poolStatus.Name == poolName {
						return true
					}
				}
				return false
			}

			suite.UsingClusterBy(key.Name, "Waiting for the secondary pool's pod and status entry")
			Eventually(countLivePods, testTimeout, suite.TestInterval).Should(Equal(1))
			Eventually(hasPoolStatusEntry, testTimeout, suite.TestInterval).Should(BeTrue())

			suite.UsingClusterBy(key.Name, "Scaling the secondary pool to zero")
			Eventually(func() error {
				var updated humiov1alpha1.HumioCluster
				if err := k8sClient.Get(ctx, key, &updated); err != nil {
					return err
				}
				// Set HumioNodeConfig.NodeCount. HumioNodePoolSpec.NodeCount is the scale-subresource
				// field, and GetNodeCount() reads the embedded config.
				updated.Spec.NodePools[0].HumioNodeConfig.NodeCount = ptr.To(int32(0))
				return k8sClient.Update(ctx, &updated)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Confirming the pool empties")
			Eventually(countLivePods, testTimeout, suite.TestInterval).Should(Equal(0))

			suite.UsingClusterBy(key.Name, "Confirming the status entry survives at zero")
			// Use Consistently. An entry that is removed and added again passes Eventually(BeTrue).
			// Only holding it over many reconciles shows that it is kept.
			Consistently(hasPoolStatusEntry, "15s", suite.TestInterval).Should(BeTrue())
		})
	})
})

// These specs run in envtest only. Nobody has run them in the dummy or real gates.
var _ = Describe("HumioCluster Controller HumioNode CRs with the flag turned off", Label("envtest"), func() {
	It("Should scale down a second pool while a HumioNode CR of the first pool is still being removed", func() {
		ctx := context.Background()
		key := types.NamespacedName{
			Name:      fmt.Sprintf("humionodecrs-twopools-%s", kubernetes.RandomString()),
			Namespace: testProcessNamespace,
		}
		mainPool := key.Name
		secondPool := key.Name + "-second"

		toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
		toCreate.Spec.OperatorFeatureFlags.EnableHumioNodeCRs = true
		toCreate.Spec.NodeCount = ptr.To(int32(3))
		// This suite runs no HumioNode reconciler, so no record ever joins. A batch of 3 builds all three
		// records in one pass; the default of 2 would stop at two.
		toCreate.Spec.JoinBatchSize = 3
		secondSpec := suite.ConstructBasicNodeSpecForHumioCluster(key)
		secondSpec.NodeCount = ptr.To(int32(3))
		secondSpec.JoinBatchSize = 3
		toCreate.Spec.NodePools = []humiov1alpha1.HumioNodePoolSpec{{Name: "second", HumioNodeConfig: secondSpec}}

		suite.UsingClusterBy(key.Name, "Creating the cluster with two pools of HumioNode CRs")
		suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, "", testTimeout)
		suite.SimulateHumioBootstrapTokenCreatingSecretAndUpdatingStatus(ctx, key, k8sClient, testTimeout, toCreate)
		defer suite.CleanupCluster(ctx, k8sClient, toCreate)

		const holdFinalizer = "test.humio.com/hold"
		listCRs := func(pool string) []humiov1alpha1.HumioNode {
			humioNodes, err := kubernetes.ListHumioNodes(ctx, k8sClient, key.Namespace,
				kubernetes.LabelsForHumioNode(key.Name, pool))
			Expect(err).NotTo(HaveOccurred())
			return humioNodes
		}
		countCRs := func(pool string) (live, terminating int) {
			for _, hn := range listCRs(pool) {
				if hn.DeletionTimestamp == nil {
					live++
				} else {
					terminating++
				}
			}
			return live, terminating
		}
		// The suite never sets a requeue period. Poke a CR of the second pool before each count, so
		// HumioCluster runs just before the count.
		poke := 0
		pokeAndCountSecondPool := func() int {
			for _, hn := range listCRs(secondPool) {
				if hn.DeletionTimestamp != nil {
					continue
				}
				poke++
				if hn.Annotations == nil {
					hn.Annotations = map[string]string{}
				}
				hn.Annotations["test.humio.com/poke"] = fmt.Sprintf("%d", poke)
				_ = k8sClient.Update(ctx, &hn)
				break
			}
			live, _ := countCRs(secondPool)
			return live
		}
		setNodeCounts := func(main, second int32) {
			Eventually(func() error {
				var updated humiov1alpha1.HumioCluster
				if err := k8sClient.Get(ctx, key, &updated); err != nil {
					return err
				}
				updated.Spec.NodeCount = ptr.To(main)
				updated.Spec.NodePools[0].HumioNodeConfig.NodeCount = ptr.To(second)
				return k8sClient.Update(ctx, &updated)
			}, testTimeout, suite.TestInterval).Should(Succeed())
		}
		setHold := func(hold bool) {
			for _, hn := range listCRs(mainPool) {
				Eventually(func() error {
					var fresh humiov1alpha1.HumioNode
					if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: hn.Namespace, Name: hn.Name}, &fresh); err != nil {
						return err
					}
					var kept []string
					for _, f := range fresh.Finalizers {
						if f != holdFinalizer {
							kept = append(kept, f)
						}
					}
					if hold {
						kept = append(kept, holdFinalizer)
					}
					fresh.Finalizers = kept
					return k8sClient.Update(ctx, &fresh)
				}, testTimeout, suite.TestInterval).Should(Succeed())
			}
		}

		Eventually(func() int { live, _ := countCRs(mainPool); return live }, testTimeout, suite.TestInterval).Should(Equal(3))
		Eventually(func() int { live, _ := countCRs(secondPool); return live }, testTimeout, suite.TestInterval).Should(Equal(3))

		suite.UsingClusterBy(key.Name, "Control: with nothing held, the second pool scales from three to two")
		setNodeCounts(3, 2)
		Eventually(pokeAndCountSecondPool, testTimeout, suite.TestInterval).Should(Equal(2))

		// This suite runs no HumioNode reconciler, so no drain finalizer exists. A hold finalizer takes its
		// place. It keeps a removed CR terminating, as a Drain does while LogScale holds data only on that node.
		// The main pool goes down by two. With a surplus of one, the terminating CR covers the whole
		// surplus, so the second pool is never held back.
		suite.UsingClusterBy(key.Name, "Holding the main pool's CRs, then scaling the main pool down by two and the second by one")
		setHold(true)
		defer setHold(false)
		setNodeCounts(1, 1)
		Eventually(func() string {
			live, terminating := countCRs(mainPool)
			return fmt.Sprintf("live=%d terminating=%d", live, terminating)
		}, testTimeout, suite.TestInterval).Should(Equal("live=2 terminating=1"))

		// The main pool waits for its CR, one removal at a time. The second pool must not wait with it.
		// Otherwise one Drain that never ends stops the whole cluster.
		suite.UsingClusterBy(key.Name, "The second pool must scale down while the main pool waits")
		Eventually(pokeAndCountSecondPool, testTimeout, suite.TestInterval).Should(Equal(1))
	})
})
