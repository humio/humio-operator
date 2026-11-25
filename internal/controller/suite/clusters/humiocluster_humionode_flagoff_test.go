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

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	"github.com/humio/humio-operator/internal/controller/suite"
	"github.com/humio/humio-operator/internal/helpers"
	"github.com/humio/humio-operator/internal/kubernetes"
)

var _ = Describe("HumioCluster Controller HumioNode CR path, flag turned off", Label("envtest", "dummy", "real"), func() {
	It("Should keep the pool when the flag goes off, and remove HumioNode CRs first on scale-down", func() {
		ctx := context.Background()
		key := types.NamespacedName{
			Name:      fmt.Sprintf("humionodecrs-flagoff-%s", kubernetes.RandomString()),
			Namespace: testProcessNamespace,
		}
		poolName := key.Name

		toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
		toCreate.Spec.OperatorFeatureFlags.EnableHumioNodeCRs = false

		suite.UsingClusterBy(key.Name, "Creating the cluster with the flag off, so its one pod is a legacy pod")
		suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, "", testTimeout)
		suite.SimulateHumioBootstrapTokenCreatingSecretAndUpdatingStatus(ctx, key, k8sClient, testTimeout, toCreate)
		defer suite.CleanupCluster(ctx, k8sClient, toCreate)

		liveCRs := func() []humiov1alpha1.HumioNode {
			humioNodes, err := kubernetes.ListHumioNodes(ctx, k8sClient, key.Namespace,
				kubernetes.LabelsForHumioNode(key.Name, poolName))
			Expect(err).NotTo(HaveOccurred())
			var live []humiov1alpha1.HumioNode
			for idx := range humioNodes {
				if humioNodes[idx].DeletionTimestamp == nil {
					live = append(live, humioNodes[idx])
				}
			}
			return live
		}
		countLegacyPods := func() int {
			pods, err := kubernetes.ListPods(ctx, k8sClient, key.Namespace,
				kubernetes.MatchingLabelsForHumioNodePool(key.Name, poolName))
			Expect(err).NotTo(HaveOccurred())
			var legacy int
			for idx := range pods {
				if _, owned := pods[idx].Labels[kubernetes.HumioNodeLabelName]; !owned {
					legacy++
				}
			}
			return legacy
		}
		// The suite sets no requeue period, so HumioCluster reconciles only on a watch event.
		// An annotation on a HumioNode wakes it, so each poll checks a controller that has just run.
		poke := 0
		pokeAndCount := func() string {
			if live := liveCRs(); len(live) > 0 {
				poke++
				hn := live[0]
				if hn.Annotations == nil {
					hn.Annotations = map[string]string{}
				}
				hn.Annotations["test.humio.com/poke"] = fmt.Sprintf("%d", poke)
				_ = k8sClient.Update(ctx, &hn)
			}
			return fmt.Sprintf("crs=%d legacyPods=%d", len(liveCRs()), countLegacyPods())
		}
		setSpec := func(flag bool, nodeCount int32) {
			Eventually(func() error {
				var updated humiov1alpha1.HumioCluster
				if err := k8sClient.Get(ctx, key, &updated); err != nil {
					return err
				}
				updated.Spec.OperatorFeatureFlags.EnableHumioNodeCRs = flag
				updated.Spec.NodeCount = ptr.To(nodeCount)
				return k8sClient.Update(ctx, &updated)
			}, testTimeout, suite.TestInterval).Should(Succeed())
		}

		suite.UsingClusterBy(key.Name, "Waiting for the legacy pod")
		Eventually(countLegacyPods, testTimeout, suite.TestInterval).Should(Equal(1))

		suite.UsingClusterBy(key.Name, "Turning the flag on and scaling to three, which adds two HumioNode CRs")
		setSpec(true, 3)
		Eventually(func() int { return len(liveCRs()) }, testTimeout, suite.TestInterval).Should(Equal(2))
		Expect(countLegacyPods()).To(Equal(1))

		// This suite runs no HumioNode reconciler, so neither CR gets a pod. A CR is in this state
		// while it replaces its pod. A legacy path that counts only pods builds two legacy pods.
		// The removal path must leave both CRs alone.
		suite.UsingClusterBy(key.Name, "Turning the flag off: nothing may be added or removed")
		setSpec(false, 3)
		// Every poll pokes a reconcile, so the window is measured in reconciles, not wall time: envtest
		// polls every 250ms, so 5s still covers ~20 reconciles. Kind polls every 1s and keeps 15s.
		Consistently(pokeAndCount, flagOffHoldWindow(), suite.TestInterval).Should(Equal("crs=2 legacyPods=1"))

		suite.UsingClusterBy(key.Name, "Scaling to one with the flag off: the HumioNode CRs go first")
		setSpec(false, 1)
		Eventually(pokeAndCount, testTimeout, suite.TestInterval).Should(Equal("crs=0 legacyPods=1"))
		Consistently(pokeAndCount, "5s", suite.TestInterval).Should(Equal("crs=0 legacyPods=1"))
	})
})

// flagOffHoldWindow keeps the number of poked reconciles in the "nothing may change" window about
// the same across modes. See suite.TestInterval.
func flagOffHoldWindow() time.Duration {
	if helpers.UseEnvtest() {
		return 5 * time.Second
	}
	return 15 * time.Second
}
