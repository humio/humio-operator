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

package resources

import (
	"context"
	"fmt"

	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	"github.com/humio/humio-operator/internal/controller"
	"github.com/humio/humio-operator/internal/controller/suite"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("HumioSyntheticMonitor Controller", Label("envtest", "dummy", "real"), func() {
	// The suite registers the reconciler the way a caller would that sets only the required
	// fields, so this also covers the defaults SetupWithManager fills in.
	It("should run the health probe and report Ready", func() {
		ctx := context.Background()
		key := types.NamespacedName{
			Name:      fmt.Sprintf("synthetic-monitor-health-%d", GinkgoParallelProcess()),
			Namespace: clusterKey.Namespace,
		}
		toCreate := &humiov1alpha1.HumioSyntheticMonitor{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			Spec: humiov1alpha1.HumioSyntheticMonitorSpec{
				ManagedClusterName: clusterKey.Name,
				HealthProbe:        &humiov1alpha1.HealthProbeSpec{Enabled: true},
			},
		}

		suite.UsingClusterBy(clusterKey.Name, "HumioSyntheticMonitor: Creating a monitor with the health probe enabled")
		Expect(k8sClient.Create(ctx, toCreate)).To(Succeed())
		DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })

		suite.UsingClusterBy(clusterKey.Name, "HumioSyntheticMonitor: Waiting for the health probe to pass")
		Eventually(func(g Gomega) {
			fetched := &humiov1alpha1.HumioSyntheticMonitor{}
			g.Expect(k8sClient.Get(ctx, key, fetched)).To(Succeed())
			g.Expect(fetched.Status.HealthProbe).NotTo(BeNil())
			g.Expect(fetched.Status.HealthProbe.LastSuccess).To(BeTrue())
			ready := meta.FindStatusCondition(fetched.Status.Conditions, humiov1alpha1.HumioSyntheticMonitorConditionTypeReady)
			g.Expect(ready).NotTo(BeNil())
			g.Expect(ready.Status).To(Equal(metav1.ConditionTrue))
		}, testTimeout, suite.TestInterval).Should(Succeed())

		suite.UsingClusterBy(clusterKey.Name, "HumioSyntheticMonitor: Deleting the monitor")
		Expect(k8sClient.Delete(ctx, toCreate)).To(Succeed())
		Eventually(func() bool {
			return k8serrors.IsNotFound(k8sClient.Get(ctx, key, &humiov1alpha1.HumioSyntheticMonitor{}))
		}, testTimeout, suite.TestInterval).Should(BeTrue())
	})

	// With managedRepository the monitor names no repository or token: the operator creates them,
	// the repository and ingest token controllers create them in LogScale and write the Secret,
	// and the ingest probe then passes. Deleting the monitor leaves all three in place.
	It("should create the managed repository, ingest token and Secret, and keep them after the monitor is deleted", func() {
		ctx := context.Background()
		key := types.NamespacedName{
			Name:      fmt.Sprintf("synthetic-monitor-managed-%d", GinkgoParallelProcess()),
			Namespace: clusterKey.Namespace,
		}
		managedKey := types.NamespacedName{Name: key.Name + "-synthetic", Namespace: key.Namespace}
		secretKey := types.NamespacedName{Name: key.Name + "-synthetic-ingest-token", Namespace: key.Namespace}
		toCreate := &humiov1alpha1.HumioSyntheticMonitor{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			Spec: humiov1alpha1.HumioSyntheticMonitorSpec{
				ManagedClusterName: clusterKey.Name,
				ManagedRepository:  true,
				IngestProbe:        &humiov1alpha1.IngestProbeSpec{Enabled: true},
				// The search probe and export land in the managed repository too; the search must
				// not run before LogScale has the repository.
				SearchProbe:    &humiov1alpha1.SearchProbeSpec{Enabled: true},
				LogScaleExport: &humiov1alpha1.LogScaleExportSpec{Enabled: true},
			},
		}
		// allowDataDeletion is false on the managed objects, so their finalizers refuse to delete
		// them from LogScale; force-finalize removes only the Kubernetes objects.
		DeferCleanup(func() {
			for _, obj := range []client.Object{&humiov1alpha1.HumioIngestToken{}, &humiov1alpha1.HumioRepository{}} {
				if k8sClient.Get(ctx, managedKey, obj) != nil {
					continue
				}
				obj.SetAnnotations(map[string]string{controller.ForceFinalizerAnnotation: "true"})
				_ = k8sClient.Update(ctx, obj)
				cleanupK8sResource(k8sClient, obj, testTimeout)
			}
		})

		suite.UsingClusterBy(clusterKey.Name, "HumioSyntheticMonitor: Creating a monitor with managedRepository and no repository or token")
		Expect(k8sClient.Create(ctx, toCreate)).To(Succeed())

		suite.UsingClusterBy(clusterKey.Name, "HumioSyntheticMonitor: Waiting for the managed repository, token and Secret")
		Eventually(func(g Gomega) {
			repo := &humiov1alpha1.HumioRepository{}
			g.Expect(k8sClient.Get(ctx, managedKey, repo)).To(Succeed())
			g.Expect(repo.Status.State).To(Equal(humiov1alpha1.HumioRepositoryStateExists))
			g.Expect(repo.OwnerReferences).To(BeEmpty())
			token := &humiov1alpha1.HumioIngestToken{}
			g.Expect(k8sClient.Get(ctx, managedKey, token)).To(Succeed())
			g.Expect(token.Status.State).To(Equal(humiov1alpha1.HumioIngestTokenStateExists))
			g.Expect(token.Spec.RepositoryName).To(Equal(managedKey.Name))
			secret := &corev1.Secret{}
			g.Expect(k8sClient.Get(ctx, secretKey, secret)).To(Succeed())
			g.Expect(secret.Data).To(HaveKey("token"))
		}, testTimeout, suite.TestInterval).Should(Succeed())

		suite.UsingClusterBy(clusterKey.Name, "HumioSyntheticMonitor: Waiting for the ingest probe to post with the managed token")
		Eventually(func(g Gomega) {
			fetched := &humiov1alpha1.HumioSyntheticMonitor{}
			g.Expect(k8sClient.Get(ctx, key, fetched)).To(Succeed())
			g.Expect(fetched.Status.IngestProbe).NotTo(BeNil())
			g.Expect(fetched.Status.IngestProbe.EventID).NotTo(BeEmpty(), "an event is posted and pending verification")
		}, testTimeout, suite.TestInterval).Should(Succeed())

		suite.UsingClusterBy(clusterKey.Name, "HumioSyntheticMonitor: The first search runs against the existing repository and passes")
		Eventually(func(g Gomega) {
			fetched := &humiov1alpha1.HumioSyntheticMonitor{}
			g.Expect(k8sClient.Get(ctx, key, fetched)).To(Succeed())
			g.Expect(fetched.Status.SearchProbe).NotTo(BeNil())
			g.Expect(fetched.Status.SearchProbe.LastFailureReason).To(BeEmpty(), "no config_error from a search before the repository existed")
			g.Expect(fetched.Status.SearchProbe.LastSuccess).To(BeTrue())
		}, testTimeout, suite.TestInterval).Should(Succeed())

		suite.UsingClusterBy(clusterKey.Name, "HumioSyntheticMonitor: Deleting the monitor keeps the managed objects")
		Expect(k8sClient.Delete(ctx, toCreate)).To(Succeed())
		Eventually(func() bool {
			return k8serrors.IsNotFound(k8sClient.Get(ctx, key, &humiov1alpha1.HumioSyntheticMonitor{}))
		}, testTimeout, suite.TestInterval).Should(BeTrue())
		Consistently(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, managedKey, &humiov1alpha1.HumioRepository{})).To(Succeed())
			g.Expect(k8sClient.Get(ctx, managedKey, &humiov1alpha1.HumioIngestToken{})).To(Succeed())
			g.Expect(k8sClient.Get(ctx, secretKey, &corev1.Secret{})).To(Succeed())
		}, 3*suite.TestInterval, suite.TestInterval).Should(Succeed())
	})
})
