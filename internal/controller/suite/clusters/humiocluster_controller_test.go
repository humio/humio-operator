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
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	cmapi "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	"github.com/humio/humio-operator/internal/controller"
	"github.com/humio/humio-operator/internal/controller/suite"
	"github.com/humio/humio-operator/internal/controller/versions"
	"github.com/humio/humio-operator/internal/helpers"
	"github.com/humio/humio-operator/internal/kubernetes"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	humioContainerName       = "humio"
	pdfRenderServiceURLEnvar = "DEFAULT_PDF_RENDER_SERVICE_URL"
)

var _ = Describe("HumioCluster Controller", func() {

	BeforeEach(func() {
		// failed test runs that don't clean up leave resources behind.
		testHumioClient.ClearHumioClientConnections("")
	})

	AfterEach(func() {
		// Add any teardown steps that needs to be executed after each test
		testHumioClient.ClearHumioClientConnections("")
	})

	// Add Tests for OpenAPI validation (or additional CRD features) specified in
	// your API definition.
	// Avoid adding tests for vanilla CRUD operations because they would
	// test Kubernetes API server, which isn't the goal here.
	Context("Humio Cluster Simple", Label("envtest", "dummy", "real"), func() {
		It("Should bootstrap cluster correctly", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-simple",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.NodeCount = ptr.To(int32(2))

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			suite.UsingClusterBy(key.Name, "Confirming managedFields")
			Eventually(func() string {
				clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				if len(clusterPods) > 0 {
					for idx, entry := range clusterPods[0].GetManagedFields() {
						if entry.Manager == "humio-operator" {
							return string(clusterPods[0].GetManagedFields()[idx].FieldsV1.GetRawBytes())
						}
					}
				}
				return ""
			}, testTimeout, suite.TestInterval).Should(Not(BeEmpty()))
		})
	})

	Context("Humio Cluster With Multiple Node Pools", Label("envtest", "dummy", "real"), func() {
		It("Should bootstrap multi node cluster correctly", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-multi-node-pool",
				Namespace: testProcessNamespace,
			}
			toCreate := constructBasicMultiNodePoolHumioCluster(key, 1)

			suite.UsingClusterBy(key.Name, "Disabling node pool feature AllowedAPIRequestTypes to validate that it can be unset")
			toCreate.Spec.NodePools[0].NodePoolFeatures = humiov1alpha1.HumioNodePoolFeatures{AllowedAPIRequestTypes: &[]string{""}}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			createAndBootstrapMultiNodePoolCluster(ctx, k8sClient, testHumioClient, toCreate)

			Eventually(func() error {
				_, err := kubernetes.GetService(ctx, k8sClient, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetServiceName(), key.Namespace)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() error {
				_, err := kubernetes.GetService(ctx, k8sClient, controller.NewHumioNodeManagerFromHumioNodePool(toCreate, &toCreate.Spec.NodePools[0]).GetServiceName(), key.Namespace)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())

			updatedHumioCluster := humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Confirming pod labels do not contain disabled node pool feature")
			Eventually(func() map[string]string {
				clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioNodePool(&updatedHumioCluster, &updatedHumioCluster.Spec.NodePools[0]).GetPodLabels())
				if len(clusterPods) > 0 {
					return clusterPods[0].Labels
				}
				return map[string]string{"humio.com/feature": "OperatorInternal"}
			}, testTimeout, suite.TestInterval).Should(Not(HaveKeyWithValue("humio.com/feature", "OperatorInternal")))

			suite.UsingClusterBy(key.Name, "Scaling down the cluster node count successfully")
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.NodeCount = ptr.To(int32(0))
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Verifying the main service is deleted")
			Eventually(func() bool {
				_, err := kubernetes.GetService(ctx, k8sClient, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetServiceName(), key.Namespace)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			defer suite.CleanupCluster(ctx, k8sClient, toCreate)
		})
	})

	Context("Humio Cluster With Node Pools Only", Label("envtest", "dummy", "real"), func() {
		It("Should bootstrap nodepools only cluster correctly", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-node-pool-only",
				Namespace: testProcessNamespace,
			}
			toCreate := constructBasicMultiNodePoolHumioCluster(key, 2)
			toCreate.Spec.NodeCount = ptr.To(int32(0))
			toCreate.Spec.DataVolumeSource = corev1.VolumeSource{}
			toCreate.Spec.DataVolumePersistentVolumeClaimSpecTemplate = corev1.PersistentVolumeClaimSpec{}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			createAndBootstrapMultiNodePoolCluster(ctx, k8sClient, testHumioClient, toCreate)

			_, err := kubernetes.GetService(ctx, k8sClient, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetServiceName(), key.Namespace)
			Expect(k8serrors.IsNotFound(err)).Should(BeTrue())

			defer suite.CleanupCluster(ctx, k8sClient, toCreate)
		})
	})

	Context("Humio Cluster Without Init Container", Label("envtest", "dummy", "real"), func() {
		It("Should bootstrap cluster correctly", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-no-init-container",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.DisableInitContainer = true

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)
		})
	})

	Context("Humio Cluster Multi Organizations", Label("envtest", "dummy", "real"), func() {
		It("Should bootstrap cluster correctly", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-multi-org",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.EnvironmentVariables = append(toCreate.Spec.EnvironmentVariables, corev1.EnvVar{
				Name:  "ENABLE_ORGANIZATIONS",
				Value: "true",
			})
			toCreate.Spec.EnvironmentVariables = append(toCreate.Spec.EnvironmentVariables, corev1.EnvVar{
				Name:  "ORGANIZATION_MODE",
				Value: "multiv2",
			})

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)
		})
	})

	Context("Humio Cluster Unsupported Version", Label("envtest", "dummy", "real"), func() {
		It("Creating cluster with unsupported version", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-err-unsupp-vers",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.Image = versions.OldUnsupportedHumioVersion()

			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateConfigError, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)
			var updatedHumioCluster humiov1alpha1.HumioCluster
			suite.UsingClusterBy(key.Name, "should indicate cluster configuration error")
			Eventually(func() string {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil && !k8serrors.IsNotFound(err) {
					Expect(err).Should(Succeed())
				}
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioClusterStateConfigError))

			suite.UsingClusterBy(key.Name, "should describe cluster configuration error")
			Eventually(func() string {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil && !k8serrors.IsNotFound(err) {
					Expect(err).Should(Succeed())
				}
				return updatedHumioCluster.Status.Message
			}, testTimeout, suite.TestInterval).Should(Equal(fmt.Sprintf("Humio version must be at least %s: unsupported Humio version: %s", controller.HumioVersionMinimumSupported, strings.Split(strings.Split(versions.OldUnsupportedHumioVersion(), ":")[1], "-")[0])))
		})
	})

	Context("Humio Cluster ExtraKafkaConfigs with LogScale 1.225.0+", Label("envtest", "dummy", "real"), func() {
		It("Should reject extraKafkaConfigs with version 1.225.0+ and show migration instructions", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-kafka-config-error",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.Image = "humio/humio-core:1.225.0"
			toCreate.Spec.ExtraKafkaConfigs = "security.protocol=SSL\nbootstrap.servers=kafka:9092"

			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateConfigError, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			var updatedHumioCluster humiov1alpha1.HumioCluster
			suite.UsingClusterBy(key.Name, "should indicate cluster configuration error")
			Eventually(func() string {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil && !k8serrors.IsNotFound(err) {
					Expect(err).Should(Succeed())
				}
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioClusterStateConfigError))

			suite.UsingClusterBy(key.Name, "should contain migration instructions in error message")
			Eventually(func() string {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil && !k8serrors.IsNotFound(err) {
					Expect(err).Should(Succeed())
				}
				return updatedHumioCluster.Status.Message
			}, testTimeout, suite.TestInterval).Should(ContainSubstring("extraKafkaConfigs is not supported in LogScale 1.225.0+"))

			suite.UsingClusterBy(key.Name, "error message should contain KAFKA_COMMON_SECURITY_PROTOCOL env var")
			Expect(updatedHumioCluster.Status.Message).Should(ContainSubstring("KAFKA_COMMON_SECURITY_PROTOCOL"))

			suite.UsingClusterBy(key.Name, "error message should contain KAFKA_COMMON_BOOTSTRAP_SERVERS env var")
			Expect(updatedHumioCluster.Status.Message).Should(ContainSubstring("KAFKA_COMMON_BOOTSTRAP_SERVERS"))

			suite.UsingClusterBy(key.Name, "error message should contain SSL value")
			Expect(updatedHumioCluster.Status.Message).Should(ContainSubstring("value: SSL"))

			suite.UsingClusterBy(key.Name, "error message should reference migration docs")
			Expect(updatedHumioCluster.Status.Message).Should(ContainSubstring("operator 0.34.0"))

			suite.UsingClusterBy(key.Name, "error message should reference spec.commonEnvironmentVariables")
			Expect(updatedHumioCluster.Status.Message).Should(ContainSubstring("spec.commonEnvironmentVariables"))
		})

		It("Should allow extraKafkaConfigs with version < 1.225.0 (before removal)", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-kafka-config-ok",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			// Use default version (1.159.1) which is < 1.225.0 and should allow extraKafkaConfigs
			// extraKafkaConfigs is already set to "security.protocol=PLAINTEXT" by ConstructBasicSingleNodeHumioCluster

			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			var updatedHumioCluster humiov1alpha1.HumioCluster
			suite.UsingClusterBy(key.Name, "should reach running state (not ConfigError)")
			Eventually(func() string {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil && !k8serrors.IsNotFound(err) {
					Expect(err).Should(Succeed())
				}
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioClusterStateRunning))

			suite.UsingClusterBy(key.Name, "should have EXTRA_KAFKA_CONFIGS_FILE env var in pods")
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			Expect(clusterPods).ToNot(BeEmpty())

			foundEnvVar := false
			for _, container := range clusterPods[0].Spec.Containers {
				if container.Name == humioContainerName {
					for _, env := range container.Env {
						if env.Name == "EXTRA_KAFKA_CONFIGS_FILE" {
							foundEnvVar = true
							break
						}
					}
				}
			}
			Expect(foundEnvVar).To(BeTrue(), "EXTRA_KAFKA_CONFIGS_FILE env var should be present for version < 1.225.0")
		})
	})

	Context("Humio Cluster Update Image", Label("envtest", "dummy", "real"), func() {
		It("Update should correctly replace pods to use new image", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-update-image",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.Image = versions.OldSupportedHumioVersion()
			toCreate.Spec.NodeCount = ptr.To(int32(2))

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			var updatedHumioCluster humiov1alpha1.HumioCluster
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(toCreate.Spec.Image))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "1"))
			}
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(1))

			suite.UsingClusterBy(key.Name, "Updating the cluster image successfully")
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.Image = versions.UpgradeJumpHumioVersion()
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateUpgrading))

			ensurePodsSimultaneousRestart(ctx, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster), 2)

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRunning))

			suite.UsingClusterBy(key.Name, "Confirming pod revision is the same for all pods and the cluster itself")
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(2))

			updatedClusterPods, _ := kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetPodLabels())
			Expect(updatedClusterPods).To(HaveLen(int(*toCreate.Spec.NodeCount)))
			for _, pod := range updatedClusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(versions.UpgradeJumpHumioVersion()))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "2"))
			}

			if helpers.TLSEnabled(&updatedHumioCluster) {
				suite.UsingClusterBy(key.Name, "Ensuring pod names are not changed")
				Expect(podNames(clusterPods)).To(Equal(podNames(updatedClusterPods)))
			}
		})
	})

	// PDF Render Service Integration Tests
	Context("HumioCluster with PDF Render Service integration", Label("envtest", "dummy", "real"), func() {
		It("should configure PDF service API endpoint URL when ENABLE_SCHEDULED_REPORT is set", func() {
			ctx := context.Background()
			testId := kubernetes.RandomString()
			clusterKey := types.NamespacedName{
				Name:      fmt.Sprintf("hc-pdf-integration-%s", testId),
				Namespace: testProcessNamespace,
			}
			pdfKey := types.NamespacedName{
				Name:      fmt.Sprintf("independent-pdf-service-%s", testId),
				Namespace: testProcessNamespace,
			}

			// Create a HumioCluster with ENABLE_SCHEDULED_REPORT=true first to enable PDF service processing
			By("Creating HumioCluster with ENABLE_SCHEDULED_REPORT and DEFAULT_PDF_RENDER_SERVICE_URL for API interaction")
			hc := suite.ConstructBasicSingleNodeHumioCluster(clusterKey, true)
			hc.Spec.CommonEnvironmentVariables = append(
				hc.Spec.CommonEnvironmentVariables,
				corev1.EnvVar{
					Name:  "ENABLE_SCHEDULED_REPORT",
					Value: "true",
				},
				corev1.EnvVar{
					Name: pdfRenderServiceURLEnvar,
					Value: fmt.Sprintf("http://%s.%s:%d",
						helpers.PdfRenderServiceChildName(pdfKey.Name), pdfKey.Namespace, controller.DefaultPdfRenderServicePort),
				},
			)

			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, hc, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, hc)

			// Create an independent PDF Render Service (now that enabler cluster exists)
			By("Creating an independent HumioPdfRenderService")
			customImg := versions.DefaultPDFRenderServiceImage()
			pdfCR := suite.CreatePdfRenderServiceAndWait(ctx, k8sClient, pdfKey, customImg, false, testTimeout)
			defer suite.CleanupPdfRenderServiceCR(ctx, k8sClient, pdfCR)

			By("Verifying the PDF Render Service Deployment uses the specified image")
			deploymentKey := types.NamespacedName{
				Name:      helpers.PdfRenderServiceChildName(pdfKey.Name),
				Namespace: pdfKey.Namespace,
			}
			Eventually(func() string {
				deployment := &appsv1.Deployment{}
				if err := k8sClient.Get(ctx, deploymentKey, deployment); err != nil {
					return ""
				}
				if len(deployment.Spec.Template.Spec.Containers) == 0 {
					return ""
				}
				return deployment.Spec.Template.Spec.Containers[0].Image
			}, testTimeout, suite.TestInterval).Should(Equal(customImg))

			By("Verifying HumioCluster reaches Running state with PDF service API integration")
			Eventually(func() string {
				var cluster humiov1alpha1.HumioCluster
				if err := k8sClient.Get(ctx, clusterKey, &cluster); err != nil {
					return ""
				}
				return cluster.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioClusterStateRunning))

			By("Verifying Ready condition is set correctly")
			Eventually(func() bool {
				var cluster humiov1alpha1.HumioCluster
				if err := k8sClient.Get(ctx, clusterKey, &cluster); err != nil {
					return false
				}
				readyCondition := meta.FindStatusCondition(cluster.Status.Conditions,
					humiov1alpha1.ClusterConditionTypeReady)
				return readyCondition != nil &&
					readyCondition.Status == metav1.ConditionTrue &&
					readyCondition.Reason == humiov1alpha1.ClusterReasonRunning
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			By("Verifying ENABLE_SCHEDULED_REPORT and DEFAULT_PDF_RENDER_SERVICE_URL are correctly set in HumioCluster pods")
			Eventually(func() bool {
				clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, clusterKey.Namespace, controller.NewHumioNodeManagerFromHumioCluster(hc).GetPodLabels())
				if len(clusterPods) == 0 {
					return false
				}

				for _, pod := range clusterPods {
					humioContainerIndex, err := kubernetes.GetContainerIndexByName(pod, humioContainerName)
					if err != nil {
						continue
					}

					humioContainer := pod.Spec.Containers[humioContainerIndex]
					hasScheduledReport := false
					hasPdfServiceURL := false
					expectedURL := fmt.Sprintf("http://%s.%s:%d",
						helpers.PdfRenderServiceChildName(pdfKey.Name), pdfKey.Namespace, controller.DefaultPdfRenderServicePort)

					for _, env := range humioContainer.Env {
						if env.Name == "ENABLE_SCHEDULED_REPORT" && env.Value == "true" {
							hasScheduledReport = true
						}
						if env.Name == "DEFAULT_PDF_RENDER_SERVICE_URL" && env.Value == expectedURL {
							hasPdfServiceURL = true
						}
					}

					// All pods should have both environment variables
					if !hasScheduledReport || !hasPdfServiceURL {
						return false
					}
				}

				return true
			}, testTimeout, suite.TestInterval).Should(BeTrue(),
				"HumioCluster should have ENABLE_SCHEDULED_REPORT=true and correct DEFAULT_PDF_RENDER_SERVICE_URL in pod env vars")

			By("Verifying PDF service can be reached from HumioCluster perspective")
			pdfServiceName := helpers.PdfRenderServiceChildName(pdfKey.Name)
			Eventually(func() bool {
				service := &corev1.Service{}
				serviceKey := types.NamespacedName{
					Name:      pdfServiceName,
					Namespace: pdfKey.Namespace,
				}
				return k8sClient.Get(ctx, serviceKey, service) == nil
			}, testTimeout, suite.TestInterval).Should(BeTrue(),
				"PDF service should be accessible via Kubernetes service for HumioCluster integration")
		})
	})

	// Independent PDF Service Test
	Context("PDF Render Service operates independently", Label("envtest", "dummy", "real"), func() {
		It("should operate independently of specific HumioCluster instances", func() {
			ctx := context.Background()
			testId := kubernetes.RandomString()
			clusterKey := types.NamespacedName{
				Name:      fmt.Sprintf("hc-pdf-independent-%s", testId),
				Namespace: testProcessNamespace,
			}
			pdfKey := types.NamespacedName{
				Name:      fmt.Sprintf("independent-pdf-service-%s", testId),
				Namespace: testProcessNamespace,
			}

			// Create a HumioCluster with ENABLE_SCHEDULED_REPORT=true first to enable PDF service processing
			enablerClusterKey := types.NamespacedName{
				Name:      fmt.Sprintf("enabler-cluster-independent-%s", testId),
				Namespace: testProcessNamespace,
			}
			enablerHumioCluster := suite.ConstructBasicSingleNodeHumioCluster(enablerClusterKey, true)
			enablerHumioCluster.Spec.CommonEnvironmentVariables = append(
				enablerHumioCluster.Spec.CommonEnvironmentVariables,
				corev1.EnvVar{
					Name:  "ENABLE_SCHEDULED_REPORT",
					Value: "true",
				},
			)
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, enablerHumioCluster, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, enablerHumioCluster)

			By("creating an independent HumioPdfRenderService")
			pdfCR := suite.CreatePdfRenderServiceAndWait(ctx, k8sClient, pdfKey,
				versions.DefaultPDFRenderServiceImage(), false, testTimeout)
			defer suite.CleanupPdfRenderServiceCR(ctx, k8sClient, pdfCR)

			By("bootstrapping HumioCluster that can interact with the service via API endpoint")
			hc := suite.ConstructBasicSingleNodeHumioCluster(clusterKey, true) // true = with license
			// Since the PDF service operates independently, HumioCluster interacts via API endpoint
			hc.Spec.CommonEnvironmentVariables = append(
				hc.Spec.CommonEnvironmentVariables,
				corev1.EnvVar{
					Name:  "ENABLE_SCHEDULED_REPORT",
					Value: "true",
				},
				corev1.EnvVar{
					Name: pdfRenderServiceURLEnvar,
					Value: fmt.Sprintf("http://%s.%s:%d",
						helpers.PdfRenderServiceChildName(pdfKey.Name), pdfKey.Namespace, controller.DefaultPdfRenderServicePort),
				},
			)

			// Create and bootstrap the cluster (includes license handling)
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, hc, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, hc)

			// Verify the cluster has the correct environment variables for PDF API integration
			By("Verifying ENABLE_SCHEDULED_REPORT and DEFAULT_PDF_RENDER_SERVICE_URL API endpoint are set correctly in Humio pods")
			Eventually(func(g Gomega) {
				pods, err := kubernetes.ListPods(ctx, k8sClient, clusterKey.Namespace,
					controller.NewHumioNodeManagerFromHumioCluster(hc).GetPodLabels())
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(pods).NotTo(BeEmpty())

				for _, pod := range pods {
					var enableReportFound, pdfUrlFound bool
					for _, container := range pod.Spec.Containers {
						if container.Name == humioContainerName {
							for _, envVar := range container.Env {
								if envVar.Name == "ENABLE_SCHEDULED_REPORT" && envVar.Value == "true" {
									enableReportFound = true
								}
								if envVar.Name == pdfRenderServiceURLEnvar {
									pdfUrlFound = true
									g.Expect(envVar.Value).To(ContainSubstring(pdfKey.Name))
								}
							}
						}
					}
					g.Expect(enableReportFound).To(BeTrue())
					g.Expect(pdfUrlFound).To(BeTrue())
				}
			}, testTimeout, suite.TestInterval).Should(Succeed())

			By("Verifying PDF service continues operating independently when HumioCluster is deleted")
			suite.CleanupCluster(ctx, k8sClient, hc)

			// PDF service should still be running
			Eventually(func() string {
				var pdfService humiov1alpha1.HumioPdfRenderService
				if err := k8sClient.Get(ctx, pdfKey, &pdfService); err != nil {
					return ""
				}
				return pdfService.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioPdfRenderServiceStateRunning))
		})
	})

	// TLS Configuration Success Test
	Context("PDF Render Service with TLS configuration", Label("envtest", "dummy", "real"), func() {
		const (
			standardTimeout = 60 * time.Second // Increased for cert-manager provisioning
			quickInterval   = 250 * time.Millisecond
		)

		When("TLS is enabled for HumioPdfRenderService", func() {
			It("should allow HumioCluster to reach Running state when referencing a TLS PDF service", func() {
				ctx := context.Background()
				testId := kubernetes.RandomString()
				clusterKey := types.NamespacedName{
					Name:      fmt.Sprintf("hc-pdf-tls-%s", testId),
					Namespace: testProcessNamespace,
				}
				pdfKey := types.NamespacedName{
					Name:      fmt.Sprintf("pdf-svc-tls-%s", testId),
					Namespace: testProcessNamespace,
				}

				By("Creating HumioCluster with ENABLE_SCHEDULED_REPORT and TLS PDF service reference")
				hc := suite.ConstructBasicSingleNodeHumioCluster(clusterKey, true)
				// Explicitly disable TLS for HumioCluster to avoid HTTPS health probe issues
				// This is needed because by default TLS is enabled when cert-manager is available
				hc.Spec.TLS = &humiov1alpha1.HumioClusterTLSSpec{
					Enabled: helpers.BoolPtr(false),
				}
				hc.Spec.CommonEnvironmentVariables = append(
					hc.Spec.CommonEnvironmentVariables,
					corev1.EnvVar{
						Name:  "ENABLE_SCHEDULED_REPORT",
						Value: "true",
					},
					corev1.EnvVar{
						Name: pdfRenderServiceURLEnvar,
						// Note: Using HTTPS URL even though PDF render service doesn't support TLS yet
						// This tests that the HumioCluster can be configured with a TLS PDF service URL
						Value: fmt.Sprintf("https://%s.%s:%d",
							helpers.PdfRenderServiceChildName(pdfKey.Name), pdfKey.Namespace, controller.DefaultPdfRenderServicePort),
					},
				)

				suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, hc, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
				defer suite.CleanupCluster(ctx, k8sClient, hc)

				By("Creating TLS-enabled HumioPdfRenderService")
				pdfCR := suite.CreatePdfRenderServiceAndWait(ctx, k8sClient, pdfKey,
					versions.DefaultPDFRenderServiceImage(), true, testTimeout) // true - enable TLS
				defer suite.CleanupPdfRenderServiceCR(ctx, k8sClient, pdfCR)

				By("Verifying PDF deployment exists and uses HTTP probes")
				deploymentKey := types.NamespacedName{
					Name:      helpers.PdfRenderServiceChildName(pdfKey.Name),
					Namespace: pdfKey.Namespace,
				}
				Eventually(func(g Gomega) {
					var deployment appsv1.Deployment
					g.Expect(k8sClient.Get(ctx, deploymentKey, &deployment)).To(Succeed())

					// Verify HTTP probes are used
					g.Expect(deployment.Spec.Template.Spec.Containers).To(HaveLen(1), "Should have exactly one container")
					container := deployment.Spec.Template.Spec.Containers[0]

					// Check liveness probe uses HTTP
					g.Expect(container.LivenessProbe).ToNot(BeNil(), "Liveness probe should be set")
					g.Expect(container.LivenessProbe.HTTPGet).ToNot(BeNil(), "Liveness probe should use HTTP")
					g.Expect(container.LivenessProbe.TCPSocket).To(BeNil(), "Liveness probe should not use TCP")

					// Check readiness probe uses HTTP
					g.Expect(container.ReadinessProbe).ToNot(BeNil(), "Readiness probe should be set")
					g.Expect(container.ReadinessProbe.HTTPGet).ToNot(BeNil(), "Readiness probe should use HTTP")
					g.Expect(container.ReadinessProbe.TCPSocket).To(BeNil(), "Readiness probe should not use TCP")
				}, testTimeout, quickInterval).Should(Succeed())

				By("Ensuring PDF deployment becomes ready in test environments")
				suite.EnsurePdfRenderDeploymentReady(ctx, k8sClient, deploymentKey, testTimeout)

				By("Waiting for PDF service to reach Running state")
				Eventually(func(g Gomega) {
					var pdf humiov1alpha1.HumioPdfRenderService
					g.Expect(k8sClient.Get(ctx, pdfKey, &pdf)).To(Succeed())
					g.Expect(pdf.Status.State).To(Equal(humiov1alpha1.HumioPdfRenderServiceStateRunning))
				}, testTimeout, quickInterval).Should(Succeed())

				By("Verifying HumioCluster reaches Running state")
				Eventually(func() string {
					var cluster humiov1alpha1.HumioCluster
					_ = k8sClient.Get(ctx, clusterKey, &cluster)
					return cluster.Status.State
				}, testTimeout, quickInterval).Should(Equal(humiov1alpha1.HumioClusterStateRunning))

				By("Verifying PDF service remains stable")
				// Wait a moment for any triggered reconciliations to complete
				time.Sleep(2 * time.Second)
				Eventually(func() string {
					var pdf humiov1alpha1.HumioPdfRenderService
					err := k8sClient.Get(ctx, pdfKey, &pdf)
					if err != nil {
						return fmt.Sprintf("Error getting PDF service: %v", err)
					}
					// Debug: Print current state and expected state
					fmt.Printf("DEBUG PDF SERVICE: Current PDF state: '%s', Expected: '%s'\n", pdf.Status.State, humiov1alpha1.HumioPdfRenderServiceStateRunning)
					return pdf.Status.State
				}, testTimeout, quickInterval).Should(Equal(humiov1alpha1.HumioPdfRenderServiceStateRunning))
			})
		})

		When("TLS is disabled for HumioPdfRenderService", func() {
			It("should allow HumioCluster to reach Running state when referencing a non-TLS PDF service", func() {
				ctx := context.Background()
				testId := kubernetes.RandomString()
				clusterKey := types.NamespacedName{
					Name:      fmt.Sprintf("hc-pdf-no-tls-%s", testId),
					Namespace: testProcessNamespace,
				}
				pdfKey := types.NamespacedName{
					Name:      fmt.Sprintf("pdf-svc-no-tls-%s", testId),
					Namespace: testProcessNamespace,
				}

				// Create enabler cluster first
				enablerClusterKey := types.NamespacedName{
					Name:      fmt.Sprintf("enabler-cluster-no-tls-%s", testId),
					Namespace: testProcessNamespace,
				}
				enablerHumioCluster := suite.ConstructBasicSingleNodeHumioCluster(enablerClusterKey, true)
				enablerHumioCluster.Spec.CommonEnvironmentVariables = append(
					enablerHumioCluster.Spec.CommonEnvironmentVariables,
					corev1.EnvVar{
						Name:  "ENABLE_SCHEDULED_REPORT",
						Value: "true",
					},
				)
				suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, enablerHumioCluster, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
				defer suite.CleanupCluster(ctx, k8sClient, enablerHumioCluster)

				By("Creating non-TLS HumioPdfRenderService")
				pdfCR := suite.CreatePdfRenderServiceAndWait(ctx, k8sClient, pdfKey,
					versions.DefaultPDFRenderServiceImage(), false, testTimeout) // false for no TLS
				defer suite.CleanupPdfRenderServiceCR(ctx, k8sClient, pdfCR)

				By("Verifying PDF deployment uses HTTP")
				deploymentKey := types.NamespacedName{
					Name:      helpers.PdfRenderServiceChildName(pdfKey.Name),
					Namespace: pdfKey.Namespace,
				}
				Eventually(func(g Gomega) {
					var deployment appsv1.Deployment
					g.Expect(k8sClient.Get(ctx, deploymentKey, &deployment)).To(Succeed())

					// Verify HTTP is used in both liveness and readiness probes for non-TLS service
					g.Expect(deployment.Spec.Template.Spec.Containers).To(HaveLen(1), "Should have exactly one container")
					container := deployment.Spec.Template.Spec.Containers[0]

					// Check liveness probe uses HTTP
					g.Expect(container.LivenessProbe).ToNot(BeNil(), "Liveness probe should be set")
					g.Expect(container.LivenessProbe.HTTPGet).ToNot(BeNil(), "Liveness probe should use HTTP for non-TLS service")
					g.Expect(container.LivenessProbe.HTTPGet.Scheme).To(Equal(corev1.URISchemeHTTP), "Liveness probe should use HTTP scheme")
					g.Expect(container.LivenessProbe.TCPSocket).To(BeNil(), "Liveness probe should not use TCP for non-TLS service")

					// Check readiness probe uses HTTP
					g.Expect(container.ReadinessProbe).ToNot(BeNil(), "Readiness probe should be set")
					g.Expect(container.ReadinessProbe.HTTPGet).ToNot(BeNil(), "Readiness probe should use HTTP for non-TLS service")
					g.Expect(container.ReadinessProbe.HTTPGet.Scheme).To(Equal(corev1.URISchemeHTTP), "Readiness probe should use HTTP scheme")
					g.Expect(container.ReadinessProbe.TCPSocket).To(BeNil(), "Readiness probe should not use TCP for non-TLS service")
				}, testTimeout, quickInterval).Should(Succeed())

				By("Creating HumioCluster that references the non-TLS PDF service")
				hc := suite.ConstructBasicSingleNodeHumioCluster(clusterKey, true)
				hc.Spec.CommonEnvironmentVariables = append(
					hc.Spec.CommonEnvironmentVariables,
					corev1.EnvVar{
						Name:  "ENABLE_SCHEDULED_REPORT",
						Value: "true",
					},
					corev1.EnvVar{
						Name: pdfRenderServiceURLEnvar,
						Value: fmt.Sprintf("http://%s.%s:%d",
							helpers.PdfRenderServiceChildName(pdfKey.Name), pdfKey.Namespace, controller.DefaultPdfRenderServicePort),
					},
				)

				suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, hc, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
				defer suite.CleanupCluster(ctx, k8sClient, hc)

				By("Verifying HumioCluster reaches Running state")
				Eventually(func() string {
					var cluster humiov1alpha1.HumioCluster
					_ = k8sClient.Get(ctx, clusterKey, &cluster)
					return cluster.Status.State
				}, testTimeout, quickInterval).Should(Equal(humiov1alpha1.HumioClusterStateRunning))

				By("Verifying PDF service remains stable")
				Eventually(func() string {
					var pdf humiov1alpha1.HumioPdfRenderService
					_ = k8sClient.Get(ctx, pdfKey, &pdf)
					return pdf.Status.State
				}, testTimeout, quickInterval).Should(Equal(humiov1alpha1.HumioPdfRenderServiceStateRunning))
			})
		})
	})

	Context("Humio Cluster Update Failed Pods", Label("envtest", "dummy", "real"), func() {
		It("Update should correctly replace pods that are in a failed state", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-update-failed",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.UpdateStrategy = &humiov1alpha1.HumioUpdateStrategy{
				Type: humiov1alpha1.HumioClusterUpdateStrategyRollingUpdate,
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			originalAffinity := toCreate.Spec.Affinity

			updatedHumioCluster := humiov1alpha1.HumioCluster{}
			Eventually(func() error {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				return nil
			}, testTimeout, suite.TestInterval).Should(Succeed())

			var updatedClusterPods []corev1.Pod
			updatedClusterPods, _ = kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetPodLabels())
			for _, pod := range updatedClusterPods {
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "1"))
			}

			suite.UsingClusterBy(key.Name, "Updating the cluster resources successfully with broken affinity")
			Eventually(func() error {
				updatedHumioCluster := humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.HumioNodeConfig.Affinity = corev1.Affinity{
					NodeAffinity: &corev1.NodeAffinity{
						RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
							NodeSelectorTerms: []corev1.NodeSelectorTerm{
								{
									MatchExpressions: []corev1.NodeSelectorRequirement{
										{
											Key:      "some-none-existent-label",
											Operator: corev1.NodeSelectorOpIn,
											Values:   []string{"does-not-exist"},
										},
									},
								},
							},
						},
					},
				}
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}).Should(Succeed())

			Eventually(func() string {
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRestarting))

			ensurePodsGoPending(ctx, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster), 2, 1)

			Eventually(func() int {
				var pendingPodsCount int
				updatedClusterPods, _ = kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetPodLabels())
				for _, pod := range updatedClusterPods {
					if pod.Status.Phase == corev1.PodPending {
						for _, condition := range pod.Status.Conditions {
							if condition.Type == corev1.PodScheduled {
								if condition.Status == corev1.ConditionFalse && condition.Reason == controller.PodConditionReasonUnschedulable {
									pendingPodsCount++
								}
							}
						}
					}
				}
				return pendingPodsCount
			}, testTimeout, 250*time.Millisecond).Should(Equal(1))

			suite.UsingClusterBy(key.Name, "Updating the cluster resources successfully with working affinity")
			Eventually(func() error {
				updatedHumioCluster := humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.HumioNodeConfig.Affinity = originalAffinity
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			// Keep marking revision 2 as unschedulable as operator may delete it multiple times due to being unschedulable over and over
			Eventually(func() []corev1.Pod {
				podsMarkedAsPending := []corev1.Pod{}

				currentPods, err := kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetPodLabels())
				if err != nil {
					// wrap error in pod object, so that we can still see the error if the Eventually() fails
					return []corev1.Pod{
						{
							ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%v", err)},
						},
					}
				}
				for _, pod := range currentPods {
					if pod.Spec.Affinity != nil &&
						pod.Spec.Affinity.NodeAffinity != nil &&
						pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution != nil &&
						len(pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms) > 0 &&
						len(pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchExpressions) > 0 {

						if pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchExpressions[0].Key == "some-none-existent-label" {
							_ = markPodAsPendingUnschedulableIfUsingEnvtest(ctx, k8sClient, pod, key.Name)
						}
					}
				}

				return podsMarkedAsPending
			}, testTimeout, suite.TestInterval).Should(BeEmpty())

			ensurePodsRollingRestart(ctx, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster), 3, 1)

			Eventually(func() string {
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRunning))
		})
	})

	Context("Humio Cluster Update Image Rolling Restart", Label("envtest", "dummy", "real"), func() {
		It("Update should correctly replace pods to use new image in a rolling fashion", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-update-image-rolling",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.Image = versions.OldSupportedHumioVersion()
			toCreate.Spec.NodeCount = ptr.To(int32(2))
			toCreate.Spec.UpdateStrategy = &humiov1alpha1.HumioUpdateStrategy{
				Type: humiov1alpha1.HumioClusterUpdateStrategyRollingUpdate,
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			var updatedHumioCluster humiov1alpha1.HumioCluster
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(toCreate.Spec.Image))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "1"))
			}
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(1))

			suite.UsingClusterBy(key.Name, "Updating the cluster image successfully")
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.Image = versions.UpgradeJumpHumioVersion()
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateUpgrading))

			suite.UsingClusterBy(key.Name, "Pods upgrade in a rolling fashion because update strategy is explicitly set to rolling update")
			ensurePodsRollingRestart(ctx, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster), 2, 1)

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRunning))

			suite.UsingClusterBy(key.Name, "Confirming pod revision is the same for all pods and the cluster itself")
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(2))

			updatedClusterPods, _ := kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetPodLabels())
			Expect(updatedClusterPods).To(HaveLen(int(*toCreate.Spec.NodeCount)))
			for _, pod := range updatedClusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(versions.UpgradeJumpHumioVersion()))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "2"))
			}

			if helpers.TLSEnabled(&updatedHumioCluster) {
				suite.UsingClusterBy(key.Name, "Ensuring pod names are not changed")
				Expect(podNames(clusterPods)).To(Equal(podNames(updatedClusterPods)))
			}
		})
	})

	Context("Humio Cluster Update Image Update Strategy OnDelete", Label("envtest", "dummy", "real"), func() {
		It("Update should not replace pods on image update when update strategy OnDelete is used", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-update-image-on-delete",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.Image = versions.OldSupportedHumioVersion()
			toCreate.Spec.NodeCount = ptr.To(int32(2))
			toCreate.Spec.UpdateStrategy = &humiov1alpha1.HumioUpdateStrategy{
				Type: humiov1alpha1.HumioClusterUpdateStrategyOnDelete,
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			var updatedHumioCluster humiov1alpha1.HumioCluster
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(toCreate.Spec.Image))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "1"))
			}
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(1))

			suite.UsingClusterBy(key.Name, "Updating the cluster image successfully")
			updatedImage := versions.DefaultHumioImageVersion()
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.Image = updatedImage
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateUpgrading))

			suite.UsingClusterBy(key.Name, "Confirming pods have not been recreated")
			updatedClusterPods, _ := kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetPodLabels())
			Expect(updatedClusterPods).To(HaveLen(int(*toCreate.Spec.NodeCount)))
			for _, pod := range updatedClusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(toCreate.Spec.Image))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "1"))
			}

			suite.UsingClusterBy(key.Name, "Simulating manual deletion of pods")
			for _, pod := range updatedClusterPods {
				Expect(k8sClient.Delete(ctx, &pod)).To(Succeed())
			}

			Eventually(func() []corev1.Pod {
				var clusterPods []corev1.Pod
				clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetPodLabels())
				_ = suite.MarkPodsAsRunningIfUsingEnvtest(ctx, k8sClient, clusterPods, key.Name)
				return clusterPods
			}, testTimeout, suite.TestInterval).Should(HaveLen(int(*toCreate.Spec.NodeCount)))

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRunning))

			suite.UsingClusterBy(key.Name, "Confirming pod revision is the same for all pods and the cluster itself")
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(2))

			updatedClusterPods, _ = kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetPodLabels())
			Expect(updatedClusterPods).To(HaveLen(int(*toCreate.Spec.NodeCount)))
			for _, pod := range updatedClusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(updatedImage))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "2"))
			}

			if helpers.TLSEnabled(&updatedHumioCluster) {
				suite.UsingClusterBy(key.Name, "Ensuring pod names are not changed")
				Expect(podNames(clusterPods)).To(Equal(podNames(updatedClusterPods)))
			}
		})
	})

	Context("Humio Cluster Update Image Rolling Best Effort Patch", Label("envtest", "dummy", "real"), func() {
		It("Update should correctly replace pods to use new image in a rolling fashion for patch updates", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-update-image-rolling-patch",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.Image = versions.UpgradePatchBestEffortOldVersion()
			toCreate.Spec.NodeCount = ptr.To(int32(2))
			toCreate.Spec.UpdateStrategy = &humiov1alpha1.HumioUpdateStrategy{
				Type: humiov1alpha1.HumioClusterUpdateStrategyRollingUpdateBestEffort,
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			var updatedHumioCluster humiov1alpha1.HumioCluster
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(toCreate.Spec.Image))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "1"))
			}
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(1))

			suite.UsingClusterBy(key.Name, "Updating the cluster image successfully")
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.Image = versions.UpgradePatchBestEffortNewVersion()
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateUpgrading))

			suite.UsingClusterBy(key.Name, "Pods upgrade in a rolling fashion because the new version is a patch release")
			ensurePodsRollingRestart(ctx, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster), 2, 1)

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRunning))

			suite.UsingClusterBy(key.Name, "Confirming pod revision is the same for all pods and the cluster itself")
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(2))

			updatedClusterPods, _ := kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetPodLabels())
			Expect(updatedClusterPods).To(HaveLen(int(*toCreate.Spec.NodeCount)))
			for _, pod := range updatedClusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(versions.UpgradePatchBestEffortNewVersion()))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "2"))
			}

			if helpers.TLSEnabled(&updatedHumioCluster) {
				suite.UsingClusterBy(key.Name, "Ensuring pod names are not changed")
				Expect(podNames(clusterPods)).To(Equal(podNames(updatedClusterPods)))
			}
		})
	})

	Context("Humio Cluster Update Image Best Effort Version Jump", Label("envtest", "dummy", "real"), func() {
		It("Update should correctly replace pods in parallel to use new image for version jump updates", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-update-image-vj",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.Image = versions.UpgradeRollingBestEffortVersionJumpOldVersion()
			toCreate.Spec.NodeCount = ptr.To(int32(2))
			toCreate.Spec.UpdateStrategy = &humiov1alpha1.HumioUpdateStrategy{
				Type: humiov1alpha1.HumioClusterUpdateStrategyRollingUpdateBestEffort,
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			var updatedHumioCluster humiov1alpha1.HumioCluster
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(toCreate.Spec.Image))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "1"))
			}
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(1))

			suite.UsingClusterBy(key.Name, "Updating the cluster image successfully")
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.Image = versions.UpgradeRollingBestEffortVersionJumpNewVersion()
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateUpgrading))

			suite.UsingClusterBy(key.Name, "Pods upgrade at the same time because the new version is more than one"+
				"minor revision greater than the previous version")
			ensurePodsSimultaneousRestart(ctx, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster), 2)

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRunning))

			suite.UsingClusterBy(key.Name, "Confirming pod revision is the same for all pods and the cluster itself")
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(2))

			updatedClusterPods, _ := kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetPodLabels())
			Expect(updatedClusterPods).To(HaveLen(int(*toCreate.Spec.NodeCount)))
			for _, pod := range updatedClusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(versions.UpgradeRollingBestEffortVersionJumpNewVersion()))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "2"))
			}

			if helpers.TLSEnabled(&updatedHumioCluster) {
				suite.UsingClusterBy(key.Name, "Ensuring pod names are not changed")
				Expect(podNames(clusterPods)).To(Equal(podNames(updatedClusterPods)))
			}
		})
	})

	Context("Humio Cluster Update EXTERNAL_URL", Label("dummy", "real"), func() {
		It("Update should correctly replace pods to use the new EXTERNAL_URL in a non-rolling fashion", func() {
			if helpers.UseCertManager() {
				key := types.NamespacedName{
					Name:      "humiocluster-update-ext-url",
					Namespace: testProcessNamespace,
				}
				toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
				toCreate.Spec.TLS = &humiov1alpha1.HumioClusterTLSSpec{Enabled: helpers.BoolPtr(false)}

				suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
				ctx := context.Background()
				suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
				defer suite.CleanupCluster(ctx, k8sClient, toCreate)

				var updatedHumioCluster humiov1alpha1.HumioCluster
				clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				for _, pod := range clusterPods {
					humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
					Expect(pod.Spec.Containers[humioIndex].Env).To(ContainElement(corev1.EnvVar{
						Name:  "EXTERNAL_URL",
						Value: "http://$(POD_NAME).humiocluster-update-ext-url-headless.$(POD_NAMESPACE):$(HUMIO_PORT)",
					}))
					Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "1"))
				}
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(1))

				suite.UsingClusterBy(key.Name, "Waiting for pods to be Running")
				Eventually(func() int {
					var runningPods int
					clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetPodLabels())
					for _, pod := range clusterPods {
						if pod.Status.Phase == corev1.PodRunning {
							runningPods++
						}
					}
					return runningPods
				}, testTimeout, suite.TestInterval).Should(Equal(int(*toCreate.Spec.NodeCount)))

				suite.UsingClusterBy(key.Name, "Updating the cluster TLS successfully")
				Eventually(func() error {
					updatedHumioCluster = humiov1alpha1.HumioCluster{}
					err := k8sClient.Get(ctx, key, &updatedHumioCluster)
					if err != nil {
						return err
					}
					updatedHumioCluster.Spec.TLS.Enabled = helpers.BoolPtr(true)
					return k8sClient.Update(ctx, &updatedHumioCluster)
				}, testTimeout, suite.TestInterval).Should(Succeed())

				ensurePodsSimultaneousRestart(ctx, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster), 2)

				Eventually(func() string {
					updatedHumioCluster = humiov1alpha1.HumioCluster{}
					Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
					return updatedHumioCluster.Status.State
				}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRunning))

				suite.UsingClusterBy(key.Name, "Confirming pod revision is the same for all pods and the cluster itself")
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(2))

				updatedClusterPods, _ := kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetPodLabels())
				Expect(updatedClusterPods).To(HaveLen(int(*toCreate.Spec.NodeCount)))
				for _, pod := range updatedClusterPods {
					humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
					Expect(pod.Spec.Containers[humioIndex].Env).To(ContainElement(corev1.EnvVar{
						Name:  "EXTERNAL_URL",
						Value: "https://$(POD_NAME).humiocluster-update-ext-url-headless.$(POD_NAMESPACE):$(HUMIO_PORT)",
					}))
					Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "2"))
				}
			}
		})
	})

	Context("Humio Cluster Update Image Multi Node Pool", Label("envtest", "dummy", "real"), func() {
		It("Update should correctly replace pods to use new image in multiple node pools", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-update-image-np",
				Namespace: testProcessNamespace,
			}
			originalImage := versions.OldSupportedHumioVersion()
			toCreate := constructBasicMultiNodePoolHumioCluster(key, 1)
			toCreate.Spec.Image = originalImage
			toCreate.Spec.NodeCount = ptr.To(int32(1))
			toCreate.Spec.NodePools[0].NodeCount = 1
			toCreate.Spec.NodePools[0].Image = originalImage

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			createAndBootstrapMultiNodePoolCluster(ctx, k8sClient, testHumioClient, toCreate)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			var updatedHumioCluster humiov1alpha1.HumioCluster
			suite.UsingClusterBy(key.Name, "Simulating migration from non-node pools or orphaned node pools")
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Status.NodePoolStatus = append(updatedHumioCluster.Status.NodePoolStatus, humiov1alpha1.HumioNodePoolStatus{Name: "orphaned", State: humiov1alpha1.HumioClusterStateUpgrading})
				return k8sClient.Status().Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(toCreate.Spec.Image))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "1"))
			}
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(1))

			suite.UsingClusterBy(key.Name, "Updating the cluster image on the main node pool successfully")
			updatedImage := versions.UpgradeJumpHumioVersion()
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.Image = updatedImage
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateUpgrading))

			mostSeenNodePoolsWithUpgradingState := 0
			forever := make(chan struct{})
			ctx2, cancel := context.WithCancel(context.Background())
			go monitorMaxNumberNodePoolsWithSpecificNodePoolStatus(ctx2, k8sClient, key, forever, &mostSeenNodePoolsWithUpgradingState, humiov1alpha1.HumioClusterStateUpgrading)

			ensurePodsSimultaneousRestart(ctx, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster), 2)

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRunning))

			suite.UsingClusterBy(key.Name, "Confirming pod revision is the same for main pods and the cluster itself")
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(2))

			updatedClusterPods, _ := kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetPodLabels())
			Expect(updatedClusterPods).To(HaveLen(int(*toCreate.Spec.NodeCount)))
			for _, pod := range updatedClusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(updatedImage))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "2"))
			}

			suite.UsingClusterBy(key.Name, "Confirming pod revision did not change for the other node pool")
			nonUpdatedClusterPods, _ := kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, controller.NewHumioNodeManagerFromHumioNodePool(&updatedHumioCluster, &updatedHumioCluster.Spec.NodePools[0]).GetPodLabels())
			Expect(nonUpdatedClusterPods).To(HaveLen(int(toCreate.Spec.NodePools[0].NodeCount)))
			Expect(updatedHumioCluster.Spec.NodePools[0].Image).To(Equal(originalImage))
			for _, pod := range nonUpdatedClusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(originalImage))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "1"))
			}

			suite.UsingClusterBy(key.Name, "Updating the cluster image on the additional node pool successfully")
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.NodePools[0].Image = updatedImage
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateUpgrading))

			ensurePodsSimultaneousRestart(ctx, controller.NewHumioNodeManagerFromHumioNodePool(&updatedHumioCluster, &updatedHumioCluster.Spec.NodePools[0]), 2)

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRunning))

			suite.UsingClusterBy(key.Name, "Confirming pod revision is the same for all pods and the cluster itself")
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioNodePool(&updatedHumioCluster, &updatedHumioCluster.Spec.NodePools[0]).GetDesiredPodRevision()).To(BeEquivalentTo(2))

			updatedClusterPods, _ = kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, controller.NewHumioNodeManagerFromHumioNodePool(&updatedHumioCluster, &updatedHumioCluster.Spec.NodePools[0]).GetPodLabels())
			Expect(updatedClusterPods).To(HaveLen(int(toCreate.Spec.NodePools[0].NodeCount)))
			for _, pod := range updatedClusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(updatedImage))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "2"))
			}

			suite.UsingClusterBy(key.Name, "Confirming pod revision did not change for the main node pool")

			updatedClusterPods, _ = kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetPodLabels())
			Expect(updatedClusterPods).To(HaveLen(int(*toCreate.Spec.NodeCount)))
			for _, pod := range updatedClusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(updatedImage))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "2"))
			}

			cancel()
			<-forever
			Expect(mostSeenNodePoolsWithUpgradingState).To(BeNumerically("==", 1))

			if helpers.TLSEnabled(&updatedHumioCluster) {
				suite.UsingClusterBy(key.Name, "Ensuring pod names are not changed")
				Expect(podNames(clusterPods)).To(Equal(podNames(updatedClusterPods)))
			}
		})
	})

	Context("Humio Cluster Create with Image Source", Label("envtest", "dummy", "real"), func() {
		It("Should correctly create cluster from image source", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-create-image-source",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.Image = ""
			toCreate.Spec.NodeCount = ptr.To(int32(2))
			toCreate.Spec.ImageSource = &humiov1alpha1.HumioImageSource{
				ConfigMapRef: &corev1.ConfigMapKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: "image-source-create",
					},
					Key: "tag",
				},
			}

			ctx := context.Background()
			var updatedHumioCluster humiov1alpha1.HumioCluster

			suite.UsingClusterBy(key.Name, "Creating the imageSource configmap")
			updatedImage := versions.UpgradePatchBestEffortNewVersion()
			envVarSourceConfigMap := corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "image-source-create",
					Namespace: key.Namespace,
				},
				Data: map[string]string{"tag": updatedImage},
			}
			Expect(k8sClient.Create(ctx, &envVarSourceConfigMap)).To(Succeed())

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRunning))

			Eventually(func() error {
				bootstrapToken, err := suite.GetHumioBootstrapToken(ctx, key, k8sClient)
				Expect(bootstrapToken.Status.BootstrapImage).To(BeEquivalentTo(updatedImage))
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
		})
	})

	Context("Humio Cluster Update Image Source", Label("envtest", "dummy", "real"), func() {
		It("Update should correctly replace pods to use new image", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-update-image-source",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.Image = versions.UpgradePatchBestEffortOldVersion()
			toCreate.Spec.NodeCount = ptr.To(int32(2))

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())

			suite.UsingClusterBy(key.Name, "Adding missing imageSource to pod spec")
			var updatedHumioCluster humiov1alpha1.HumioCluster
			Eventually(func() error {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil && !k8serrors.IsNotFound(err) {
					Expect(err).Should(Succeed())
				}
				updatedHumioCluster.Spec.ImageSource = &humiov1alpha1.HumioImageSource{
					ConfigMapRef: &corev1.ConfigMapKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: "image-source-missing",
						},
						Key: "tag",
					},
				}
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Confirming the HumioCluster goes into ConfigError state since the configmap does not exist")
			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioClusterStateConfigError))

			suite.UsingClusterBy(key.Name, "Confirming the HumioCluster describes the reason the cluster is in ConfigError state")
			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.Message
			}, testTimeout, suite.TestInterval).Should(Equal("failed to set imageFromSource: ConfigMap \"image-source-missing\" not found"))

			suite.UsingClusterBy(key.Name, "Creating the imageSource configmap")
			updatedImage := versions.UpgradePatchBestEffortNewVersion()
			envVarSourceConfigMap := corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "image-source",
					Namespace: key.Namespace,
				},
				Data: map[string]string{"tag": updatedImage},
			}
			Expect(k8sClient.Create(ctx, &envVarSourceConfigMap)).To(Succeed())

			suite.UsingClusterBy(key.Name, "Updating imageSource of pod spec")
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.ImageSource = &humiov1alpha1.HumioImageSource{
					ConfigMapRef: &corev1.ConfigMapKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: "image-source",
						},
						Key: "tag",
					},
				}
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			ensurePodsSimultaneousRestart(ctx, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster), 2)

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRunning))

			suite.UsingClusterBy(key.Name, "Confirming pod revision is the same for all pods and the cluster itself")
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(2))

			updatedClusterPods, _ := kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetPodLabels())
			Expect(updatedClusterPods).To(HaveLen(int(*toCreate.Spec.NodeCount)))
			for _, pod := range updatedClusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(updatedImage))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "2"))
			}

			if helpers.TLSEnabled(&updatedHumioCluster) {
				suite.UsingClusterBy(key.Name, "Ensuring pod names are not changed")
				Expect(podNames(clusterPods)).To(Equal(podNames(updatedClusterPods)))
			}
		})
	})

	Context("Humio Cluster Update Using Wrong Image", Label("envtest", "dummy", "real"), func() {
		It("Update should correctly replace pods after using wrong image", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-update-wrong-image",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.NodeCount = ptr.To(int32(2))

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			var updatedHumioCluster humiov1alpha1.HumioCluster
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(toCreate.Spec.Image))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "1"))
			}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(1))

			suite.UsingClusterBy(key.Name, "Updating the cluster image unsuccessfully with broken image")
			updatedImage := fmt.Sprintf("%s-missing-image", versions.DefaultHumioImageVersion())
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.Image = updatedImage
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateUpgrading))

			suite.UsingClusterBy(key.Name, "Waiting until pods are started with the bad image")
			Eventually(func() int {
				var badPodCount int
				clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetPodLabels())
				suite.UsingClusterBy(key.Name, fmt.Sprintf("Found of %d pods", len(clusterPods)))
				for _, pod := range clusterPods {
					humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
					suite.UsingClusterBy(key.Name, fmt.Sprintf("Pod %s uses image %s and is using revision %s", pod.Name, pod.Spec.Containers[humioIndex].Image, pod.Annotations[controller.PodRevisionAnnotation]))
					if pod.Spec.Containers[humioIndex].Image == updatedImage && pod.Annotations[controller.PodRevisionAnnotation] == "2" {
						badPodCount++
					}
				}
				return badPodCount
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(int(*toCreate.Spec.NodeCount)))

			suite.UsingClusterBy(key.Name, "Simulating mock pods to be scheduled")
			clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				_ = markPodAsPendingImagePullBackOffIfUsingEnvtest(ctx, k8sClient, pod, key.Name)
			}

			suite.UsingClusterBy(key.Name, "Waiting for humio cluster state to be Upgrading")
			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateUpgrading))

			suite.UsingClusterBy(key.Name, "Updating the cluster image successfully with working image")
			updatedImage = versions.DefaultHumioImageVersion()
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.Image = updatedImage
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateUpgrading))

			ensurePodsSimultaneousRestart(ctx, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster), 3)

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRunning))

			suite.UsingClusterBy(key.Name, "Confirming pod revision is the same for all pods and the cluster itself")
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(3))

			updatedClusterPods, _ := kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetPodLabels())
			Expect(updatedClusterPods).To(HaveLen(int(*toCreate.Spec.NodeCount)))
			for _, pod := range updatedClusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(updatedImage))
				Expect(pod.Annotations[controller.PodRevisionAnnotation]).To(Equal("3"))
			}

			if helpers.TLSEnabled(&updatedHumioCluster) {
				suite.UsingClusterBy(key.Name, "Ensuring pod names are not changed")
				Expect(podNames(clusterPods)).To(Equal(podNames(updatedClusterPods)))
			}
		})
	})

	Context("Humio Cluster Update Helper Image", Label("envtest", "dummy", "real"), func() {
		It("Update should correctly replace pods to use new image", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-update-helper-image",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.UpdateStrategy = &humiov1alpha1.HumioUpdateStrategy{
				Type: humiov1alpha1.HumioClusterUpdateStrategyRollingUpdate,
			}
			toCreate.Spec.HelperImage = ""
			toCreate.Spec.NodeCount = ptr.To(int32(2))

			suite.UsingClusterBy(key.Name, "Creating a cluster with default helper image")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			suite.UsingClusterBy(key.Name, "Validating pod uses default helper image as init container")
			Eventually(func() string {
				clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				_ = suite.MarkPodsAsRunningIfUsingEnvtest(ctx, k8sClient, clusterPods, key.Name)

				for _, pod := range clusterPods {
					initIdx, _ := kubernetes.GetInitContainerIndexByName(pod, controller.InitContainerName)
					return pod.Spec.InitContainers[initIdx].Image
				}
				return ""
			}, testTimeout, suite.TestInterval).Should(Equal(versions.DefaultHelperImageVersion()))

			annotationsMap := make(map[string]string)
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				annotationsMap[controller.PodHashAnnotation] = pod.Annotations[controller.PodHashAnnotation]
				annotationsMap[controller.PodOperatorManagedFieldsHashAnnotation] = pod.Annotations[controller.PodOperatorManagedFieldsHashAnnotation]
			}
			Expect(annotationsMap[controller.PodHashAnnotation]).To(Not(BeEmpty()))
			Expect(annotationsMap[controller.PodOperatorManagedFieldsHashAnnotation]).To(Not(BeEmpty()))

			suite.UsingClusterBy(key.Name, "Overriding helper image")
			var updatedHumioCluster humiov1alpha1.HumioCluster
			upgradedHelperImage := versions.UpgradeHelperImageVersion()
			Eventually(func() error {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.HelperImage = upgradedHelperImage
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Restarting the cluster in a rolling fashion")
			ensurePodsRollingRestart(ctx, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster), 2, 1)

			suite.UsingClusterBy(key.Name, "Validating pod is recreated using the explicitly defined helper image as init container")
			Eventually(func() string {
				clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				for _, pod := range clusterPods {
					initIdx, _ := kubernetes.GetInitContainerIndexByName(pod, controller.InitContainerName)
					return pod.Spec.InitContainers[initIdx].Image
				}
				return ""
			}, testTimeout, suite.TestInterval).Should(Equal(upgradedHelperImage))

			suite.UsingClusterBy(key.Name, "Validating both pod hash and pod managed fields annotations have changed")
			updatedAnnotationsMap := make(map[string]string)
			updatedClusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range updatedClusterPods {
				updatedAnnotationsMap[controller.PodHashAnnotation] = pod.Annotations[controller.PodHashAnnotation]
				updatedAnnotationsMap[controller.PodOperatorManagedFieldsHashAnnotation] = pod.Annotations[controller.PodOperatorManagedFieldsHashAnnotation]
			}
			Expect(updatedAnnotationsMap[controller.PodHashAnnotation]).To(Not(BeEmpty()))
			Expect(updatedAnnotationsMap[controller.PodOperatorManagedFieldsHashAnnotation]).To(Not(BeEmpty()))

			Expect(annotationsMap[controller.PodHashAnnotation]).To(Not(Equal(updatedAnnotationsMap[controller.PodHashAnnotation])))
			Expect(annotationsMap[controller.PodOperatorManagedFieldsHashAnnotation]).To(Not(Equal(updatedAnnotationsMap[controller.PodOperatorManagedFieldsHashAnnotation])))

			if helpers.TLSEnabled(&updatedHumioCluster) {
				suite.UsingClusterBy(key.Name, "Ensuring pod names are not changed")
				Expect(podNames(clusterPods)).To(Equal(podNames(updatedClusterPods)))
			}

			suite.UsingClusterBy(key.Name, "Setting helper image back to the default")
			defaultHelperImage := versions.DefaultHelperImageVersion()
			Eventually(func() error {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.HelperImage = defaultHelperImage
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Restarting the cluster in a rolling fashion")
			ensurePodsRollingRestart(ctx, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster), 3, 1)

			suite.UsingClusterBy(key.Name, "Validating pod is recreated using the explicitly defined default helper image as init container")
			Eventually(func() string {
				clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				for _, pod := range clusterPods {
					initIdx, _ := kubernetes.GetInitContainerIndexByName(pod, controller.InitContainerName)
					return pod.Spec.InitContainers[initIdx].Image
				}
				return ""
			}, testTimeout, suite.TestInterval).Should(Equal(defaultHelperImage))

			suite.UsingClusterBy(key.Name, "Validating pod hash annotation changed and pod managed fields annotation has not changed")
			updated2AnnotationsMap := make(map[string]string)
			updated2ClusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range updated2ClusterPods {
				updated2AnnotationsMap[controller.PodHashAnnotation] = pod.Annotations[controller.PodHashAnnotation]
				updated2AnnotationsMap[controller.PodOperatorManagedFieldsHashAnnotation] = pod.Annotations[controller.PodOperatorManagedFieldsHashAnnotation]
			}
			Expect(updated2AnnotationsMap[controller.PodHashAnnotation]).To(Not(BeEmpty()))
			Expect(updated2AnnotationsMap[controller.PodOperatorManagedFieldsHashAnnotation]).To(Not(BeEmpty()))

			Expect(updatedAnnotationsMap[controller.PodHashAnnotation]).To(Not(Equal(updated2AnnotationsMap[controller.PodHashAnnotation])))
			Expect(updatedAnnotationsMap[controller.PodOperatorManagedFieldsHashAnnotation]).To(Equal(updated2AnnotationsMap[controller.PodOperatorManagedFieldsHashAnnotation]))

			if helpers.TLSEnabled(&updatedHumioCluster) {
				suite.UsingClusterBy(key.Name, "Ensuring pod names are not changed")
				Expect(podNames(clusterPods)).To(Equal(podNames(updated2ClusterPods)))
			}
		})
	})

	Context("Humio Cluster Rotate Bootstrap Token", Label("envtest", "dummy", "real"), func() {
		It("Update should correctly replace pods to use new bootstrap token", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-rotate-bootstrap-token",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.UpdateStrategy = &humiov1alpha1.HumioUpdateStrategy{
				Type: humiov1alpha1.HumioClusterUpdateStrategyRollingUpdate,
			}
			toCreate.Spec.NodeCount = ptr.To(int32(2))

			suite.UsingClusterBy(key.Name, "Creating a cluster")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			suite.UsingClusterBy(key.Name, "Validating pod bootstrap token annotation hash")
			Eventually(func() string {
				clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				_ = suite.MarkPodsAsRunningIfUsingEnvtest(ctx, k8sClient, clusterPods, key.Name)

				if len(clusterPods) > 0 {
					return clusterPods[0].Annotations[controller.BootstrapTokenHashAnnotation]
				}
				return ""
			}, testTimeout, suite.TestInterval).Should(Not(Equal("")))

			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			bootstrapTokenHashValue := clusterPods[0].Annotations[controller.BootstrapTokenHashAnnotation]

			suite.UsingClusterBy(key.Name, "Rotating bootstrap token")
			var bootstrapTokenSecret corev1.Secret

			bootstrapTokenSecretKey := types.NamespacedName{
				Name:      fmt.Sprintf("%s-%s", key.Name, kubernetes.BootstrapTokenSecretNameSuffix),
				Namespace: key.Namespace,
			}
			Expect(k8sClient.Get(ctx, bootstrapTokenSecretKey, &bootstrapTokenSecret)).To(Succeed())
			bootstrapTokenSecret.Data["hashedToken"] = []byte("some new token")
			Expect(k8sClient.Update(ctx, &bootstrapTokenSecret)).To(Succeed())

			var updatedHumioCluster humiov1alpha1.HumioCluster
			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRestarting))

			suite.UsingClusterBy(key.Name, "Restarting the cluster in a rolling fashion")
			ensurePodsRollingRestart(ctx, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster), 2, 1)

			suite.UsingClusterBy(key.Name, "Validating pod is recreated with the new bootstrap token hash annotation")
			Eventually(func() string {
				clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				_ = suite.MarkPodsAsRunningIfUsingEnvtest(ctx, k8sClient, clusterPods, key.Name)

				if len(clusterPods) > 0 {
					return clusterPods[0].Annotations[controller.BootstrapTokenHashAnnotation]
				}
				return ""
			}, testTimeout, suite.TestInterval).Should(Not(Equal(bootstrapTokenHashValue)))

			updatedClusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())

			if helpers.TLSEnabled(&updatedHumioCluster) {
				suite.UsingClusterBy(key.Name, "Ensuring pod names are not changed")
				Expect(podNames(clusterPods)).To(Equal(podNames(updatedClusterPods)))
			}
		})
	})

	Context("Humio Cluster Update Environment Variable", Label("envtest", "dummy", "real"), func() {
		It("Should correctly replace pods to use new environment variable", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-update-envvar",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.UpdateStrategy = &humiov1alpha1.HumioUpdateStrategy{
				Type: humiov1alpha1.HumioClusterUpdateStrategyRollingUpdate,
			}
			toCreate.Spec.NodeCount = ptr.To(int32(2))
			toCreate.Spec.EnvironmentVariables = []corev1.EnvVar{
				{
					Name:  "test",
					Value: "",
				},
				{
					Name:  "KAFKA_SERVERS",
					Value: "humio-cp-kafka-0.humio-cp-kafka-headless.default:9092",
				},
				{
					Name:  "HUMIO_KAFKA_TOPIC_PREFIX",
					Value: key.Name,
				},
				{
					Name:  "AUTHENTICATION_METHOD",
					Value: "oauth",
				},
				{
					Name:  "ENABLE_IOC_SERVICE",
					Value: "false",
				},
				{
					Name:  "HUMIO_JVM_LOG_OPTS",
					Value: "-Xlog:gc+jni=debug:stdout -Xlog:gc*:stdout:time,tags",
				},
				{
					Name:  "HUMIO_OPTS",
					Value: "-Dakka.log-config-on-start=on -Dlog4j2.formatMsgNoLookups=true -Dzookeeper.client.secure=false",
				},
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			var updatedHumioCluster humiov1alpha1.HumioCluster
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Env).Should(ContainElement(toCreate.Spec.EnvironmentVariables[0]))
			}

			suite.UsingClusterBy(key.Name, "Updating the environment variable successfully")
			updatedEnvironmentVariables := []corev1.EnvVar{
				{
					Name:  "test",
					Value: "update",
				},
				{
					Name:  "KAFKA_SERVERS",
					Value: "humio-cp-kafka-0.humio-cp-kafka-headless.default:9092",
				},
				{
					Name:  "HUMIO_KAFKA_TOPIC_PREFIX",
					Value: key.Name,
				},
				{
					Name:  "AUTHENTICATION_METHOD",
					Value: "oauth",
				},
				{
					Name:  "ENABLE_IOC_SERVICE",
					Value: "false",
				},
				{
					Name:  "HUMIO_JVM_LOG_OPTS",
					Value: "-Xlog:gc+jni=debug:stdout -Xlog:gc*:stdout:time,tags",
				},
				{
					Name:  "HUMIO_OPTS",
					Value: "-Dakka.log-config-on-start=on -Dlog4j2.formatMsgNoLookups=true -Dzookeeper.client.secure=false",
				},
			}

			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.EnvironmentVariables = updatedEnvironmentVariables
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRestarting))

			suite.UsingClusterBy(key.Name, "Restarting the cluster in a rolling fashion")
			ensurePodsRollingRestart(ctx, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster), 2, 1)

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRunning))

			Eventually(func() bool {
				clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetPodLabels())
				Expect(clusterPods).To(HaveLen(int(*toCreate.Spec.NodeCount)))

				for _, pod := range clusterPods {
					humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
					Expect(pod.Spec.Containers[humioIndex].Env).Should(ContainElement(updatedEnvironmentVariables[0]))
				}
				return true
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			updatedClusterPods, _ := kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetPodLabels())
			if helpers.TLSEnabled(&updatedHumioCluster) {
				suite.UsingClusterBy(key.Name, "Ensuring pod names are not changed")
				Expect(podNames(clusterPods)).To(Equal(podNames(updatedClusterPods)))
			}
		})
	})

	Context("Humio Cluster Update Environment Variable Multi Node Pool", Label("envtest", "dummy", "real"), func() {
		It("Should correctly replace pods to use new environment variable for multi node pool clusters", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-update-envvar-np",
				Namespace: testProcessNamespace,
			}
			toCreate := constructBasicMultiNodePoolHumioCluster(key, 1)
			toCreate.Spec.UpdateStrategy = &humiov1alpha1.HumioUpdateStrategy{
				Type: humiov1alpha1.HumioClusterUpdateStrategyRollingUpdate,
			}
			toCreate.Spec.NodeCount = ptr.To(int32(1))
			toCreate.Spec.NodePools[0].NodeCount = 1
			toCreate.Spec.CommonEnvironmentVariables = []corev1.EnvVar{
				{
					Name:  "COMMON_ENV_VAR",
					Value: "value",
				},
				{
					Name:  "HUMIO_OPTS",
					Value: "-Dakka.log-config-on-start=on -Dlog4j2.formatMsgNoLookups=true -Dzookeeper.client.secure=false",
				},
				{
					Name:  "KAFKA_SERVERS",
					Value: "humio-cp-kafka-0.humio-cp-kafka-headless.default:9092",
				},
				{
					Name:  "HUMIO_KAFKA_TOPIC_PREFIX",
					Value: key.Name,
				},
				{
					Name:  "AUTHENTICATION_METHOD",
					Value: "oauth",
				},
				{
					Name:  "ENABLE_IOC_SERVICE",
					Value: "false",
				},
				{
					Name:  "test",
					Value: "common",
				},
			}
			toCreate.Spec.EnvironmentVariables = []corev1.EnvVar{
				{
					Name:  "test",
					Value: "",
				},
				{
					Name:  "HUMIO_OPTS",
					Value: "-Dakka.log-config-on-start=on -Dlog4j2.formatMsgNoLookups=true -Dzookeeper.client.secure=false",
				},
				{
					Name:  "KAFKA_SERVERS",
					Value: "humio-cp-kafka-0.humio-cp-kafka-headless.default:9092",
				},
				{
					Name:  "HUMIO_KAFKA_TOPIC_PREFIX",
					Value: key.Name,
				},
				{
					Name:  "AUTHENTICATION_METHOD",
					Value: "oauth",
				},
				{
					Name:  "ENABLE_IOC_SERVICE",
					Value: "false",
				},
			}
			toCreate.Spec.NodePools[0].EnvironmentVariables = []corev1.EnvVar{
				{
					Name:  "test",
					Value: "np",
				},
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			createAndBootstrapMultiNodePoolCluster(ctx, k8sClient, testHumioClient, toCreate)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			mainNodePoolManager := controller.NewHumioNodeManagerFromHumioCluster(toCreate)
			customNodePoolManager := controller.NewHumioNodeManagerFromHumioNodePool(toCreate, &toCreate.Spec.NodePools[0])

			expectedCommonVars := []corev1.EnvVar{
				{
					Name:  "COMMON_ENV_VAR",
					Value: "value",
				},
				{
					Name:  "KAFKA_SERVERS",
					Value: "humio-cp-kafka-0.humio-cp-kafka-headless.default:9092",
				},
			}
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, mainNodePoolManager.GetPodLabels())
			Expect(clusterPods).To(HaveLen(int(*toCreate.Spec.NodeCount)))
			for _, pod := range clusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Env).To(ContainElements(append(expectedCommonVars, corev1.EnvVar{
					Name: "test", Value: ""})))
			}

			customClusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, customNodePoolManager.GetPodLabels())
			Expect(clusterPods).To(HaveLen(int(*toCreate.Spec.NodeCount)))
			for _, pod := range customClusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Env).To(ContainElements(append(expectedCommonVars, corev1.EnvVar{
					Name: "test", Value: "np"})))
			}

			suite.UsingClusterBy(key.Name, "Updating the environment variable on main node pool successfully")
			updatedCommonEnvironmentVariables := []corev1.EnvVar{
				{
					Name:  "COMMON_ENV_VAR",
					Value: "value",
				},
				{
					Name:  "HUMIO_OPTS",
					Value: "-Dakka.log-config-on-start=on -Dlog4j2.formatMsgNoLookups=true -Dzookeeper.client.secure=false",
				},
				{
					Name:  "KAFKA_SERVERS",
					Value: "humio-cp-kafka-0.humio-cp-kafka-headless.default:9092",
				},
				{
					Name:  "HUMIO_KAFKA_TOPIC_PREFIX",
					Value: key.Name,
				},
				{
					Name:  "AUTHENTICATION_METHOD",
					Value: "oauth",
				},
				{
					Name:  "ENABLE_IOC_SERVICE",
					Value: "false",
				},
			}
			updatedEnvironmentVariables := []corev1.EnvVar{
				{
					Name:  "test",
					Value: "update",
				},
				{
					Name:  "HUMIO_OPTS",
					Value: "-Dakka.log-config-on-start=on -Dlog4j2.formatMsgNoLookups=true -Dzookeeper.client.secure=false",
				},
				{
					Name:  "KAFKA_SERVERS",
					Value: "humio-cp-kafka-0.humio-cp-kafka-headless.default:9092",
				},
				{
					Name:  "HUMIO_KAFKA_TOPIC_PREFIX",
					Value: key.Name,
				},
				{
					Name:  "AUTHENTICATION_METHOD",
					Value: "oauth",
				},
				{
					Name:  "ENABLE_IOC_SERVICE",
					Value: "false",
				},
			}

			var updatedHumioCluster humiov1alpha1.HumioCluster
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.CommonEnvironmentVariables = updatedCommonEnvironmentVariables
				updatedHumioCluster.Spec.EnvironmentVariables = updatedEnvironmentVariables
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRestarting))

			mostSeenNodePoolsWithRestartingState := 0
			forever := make(chan struct{})
			ctx2, cancel := context.WithCancel(context.Background())
			go monitorMaxNumberNodePoolsWithSpecificNodePoolStatus(ctx2, k8sClient, key, forever, &mostSeenNodePoolsWithRestartingState, humiov1alpha1.HumioClusterStateRestarting)

			suite.UsingClusterBy(key.Name, "Restarting the cluster in a rolling fashion")
			ensurePodsRollingRestart(ctx, mainNodePoolManager, 2, 1)

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRunning))

			Eventually(func() bool {
				clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, mainNodePoolManager.GetPodLabels())
				Expect(clusterPods).To(HaveLen(int(*toCreate.Spec.NodeCount)))

				for _, pod := range clusterPods {
					humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
					Expect(pod.Spec.Containers[humioIndex].Env).Should(ContainElement(updatedEnvironmentVariables[0]))
				}
				return true
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			updatedClusterPods, _ := kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, mainNodePoolManager.GetPodLabels())
			if helpers.TLSEnabled(&updatedHumioCluster) {
				suite.UsingClusterBy(key.Name, "Ensuring pod names are not changed")
				Expect(podNames(clusterPods)).To(Equal(podNames(updatedClusterPods)))
			}

			suite.UsingClusterBy(key.Name, "Confirming pod revision did not change for the other node pool")
			additionalNodePoolManager := controller.NewHumioNodeManagerFromHumioNodePool(&updatedHumioCluster, &updatedHumioCluster.Spec.NodePools[0])

			nonUpdatedClusterPods, _ := kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, additionalNodePoolManager.GetPodLabels())
			Expect(nonUpdatedClusterPods).To(HaveLen(int(toCreate.Spec.NodePools[0].NodeCount)))
			Expect(updatedHumioCluster.Spec.NodePools[0].EnvironmentVariables).To(Equal(toCreate.Spec.NodePools[0].EnvironmentVariables))
			for _, pod := range nonUpdatedClusterPods {
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "1"))
			}

			clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, additionalNodePoolManager.GetPodLabels())

			suite.UsingClusterBy(key.Name, "Updating the environment variable on additional node pool successfully")
			updatedEnvironmentVariables = []corev1.EnvVar{
				{
					Name:  "test",
					Value: "update",
				},
				{
					Name:  "HUMIO_OPTS",
					Value: "-Dakka.log-config-on-start=on -Dlog4j2.formatMsgNoLookups=true -Dzookeeper.client.secure=false",
				},
				{
					Name:  "KAFKA_SERVERS",
					Value: "humio-cp-kafka-0.humio-cp-kafka-headless.default:9092",
				},
				{
					Name:  "HUMIO_KAFKA_TOPIC_PREFIX",
					Value: key.Name,
				},
				{
					Name:  "AUTHENTICATION_METHOD",
					Value: "oauth",
				},
				{
					Name:  "ENABLE_IOC_SERVICE",
					Value: "false",
				},
			}
			npUpdatedEnvironmentVariables := []corev1.EnvVar{
				{
					Name:  "test",
					Value: "np-update",
				},
			}

			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.NodePools[0].EnvironmentVariables = npUpdatedEnvironmentVariables
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRestarting))

			suite.UsingClusterBy(key.Name, "Restarting the cluster in a rolling fashion")
			ensurePodsRollingRestart(ctx, additionalNodePoolManager, 2, 1)

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRunning))

			Eventually(func() bool {
				clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, additionalNodePoolManager.GetPodLabels())
				Expect(clusterPods).To(HaveLen(int(*toCreate.Spec.NodeCount)))

				for _, pod := range clusterPods {
					humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
					Expect(pod.Spec.Containers[humioIndex].Env).Should(ContainElements(npUpdatedEnvironmentVariables))
				}
				return true
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			updatedClusterPods, _ = kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, additionalNodePoolManager.GetPodLabels())
			if helpers.TLSEnabled(&updatedHumioCluster) {
				suite.UsingClusterBy(key.Name, "Ensuring pod names are not changed")
				Expect(podNames(clusterPods)).To(Equal(podNames(updatedClusterPods)))
			}

			cancel()
			<-forever
			Expect(mostSeenNodePoolsWithRestartingState).To(BeNumerically("==", 1))

			suite.UsingClusterBy(key.Name, "Confirming pod revision did not change for the other main pool")

			nonUpdatedClusterPods, _ = kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, mainNodePoolManager.GetPodLabels())
			Expect(nonUpdatedClusterPods).To(HaveLen(int(*toCreate.Spec.NodeCount)))
			for _, pod := range nonUpdatedClusterPods {
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "2"))
			}
		})
	})

	Context("Humio Cluster Ingress", Label("envtest", "dummy", "real"), func() {
		It("Should correctly update ingresses to use new annotations variable", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-ingress",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.Hostname = "humio.example.com"
			toCreate.Spec.ESHostname = "humio-es.humio.com"
			toCreate.Spec.Ingress = humiov1alpha1.HumioClusterIngressSpec{
				Enabled:    true,
				Controller: "nginx",
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			suite.UsingClusterBy(key.Name, "Waiting for ingresses to be created")
			desiredIngresses := []*networkingv1.Ingress{
				controller.ConstructGeneralIngress(toCreate, toCreate.Spec.Hostname),
				controller.ConstructStreamingQueryIngress(toCreate, toCreate.Spec.Hostname),
				controller.ConstructIngestIngress(toCreate, toCreate.Spec.Hostname),
				controller.ConstructESIngestIngress(toCreate, toCreate.Spec.ESHostname),
			}

			var foundIngressList []networkingv1.Ingress
			Eventually(func() []networkingv1.Ingress {
				foundIngressList, _ = kubernetes.ListIngresses(ctx, k8sClient, key.Namespace, kubernetes.MatchingLabelsForHumio(toCreate.Name))
				return foundIngressList
			}, testTimeout, suite.TestInterval).Should(HaveLen(4))

			// Kubernetes 1.18 introduced a new field, PathType. For older versions PathType is returned as nil,
			// so we explicitly set the value before comparing ingress objects.
			// When minimum supported Kubernetes version is 1.18, we can drop this.
			pathTypeImplementationSpecific := networkingv1.PathTypeImplementationSpecific
			for ingressIdx, ingress := range foundIngressList {
				for ruleIdx, rule := range ingress.Spec.Rules {
					for pathIdx := range rule.HTTP.Paths {
						if foundIngressList[ingressIdx].Spec.Rules[ruleIdx].HTTP.Paths[pathIdx].PathType == nil {
							foundIngressList[ingressIdx].Spec.Rules[ruleIdx].HTTP.Paths[pathIdx].PathType = &pathTypeImplementationSpecific
						}
					}
				}
			}

			Expect(foundIngressList).Should(HaveLen(4))
			for _, desiredIngress := range desiredIngresses {
				for _, foundIngress := range foundIngressList {
					if desiredIngress.Name == foundIngress.Name {
						Expect(foundIngress.Annotations).To(BeEquivalentTo(desiredIngress.Annotations))
						Expect(foundIngress.Spec).To(BeEquivalentTo(desiredIngress.Spec))
					}
				}
			}

			suite.UsingClusterBy(key.Name, "Adding an additional ingress annotation successfully")
			var existingHumioCluster humiov1alpha1.HumioCluster
			Eventually(func() error {
				Expect(k8sClient.Get(ctx, key, &existingHumioCluster)).Should(Succeed())
				existingHumioCluster.Spec.Ingress.Annotations = map[string]string{"humio.com/new-important-annotation": "true"}
				return k8sClient.Update(ctx, &existingHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() bool {
				ingresses, _ := kubernetes.ListIngresses(ctx, k8sClient, key.Namespace, kubernetes.MatchingLabelsForHumio(toCreate.Name))
				for _, ingress := range ingresses {
					if _, ok := ingress.Annotations["humio.com/new-important-annotation"]; !ok {
						return false
					}
				}
				return true
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			Eventually(func() ([]networkingv1.Ingress, error) {
				return kubernetes.ListIngresses(ctx, k8sClient, key.Namespace, kubernetes.MatchingLabelsForHumio(toCreate.Name))
			}, testTimeout, suite.TestInterval).Should(HaveLen(4))

			suite.UsingClusterBy(key.Name, "Changing ingress hostnames successfully")
			Eventually(func() error {
				Expect(k8sClient.Get(ctx, key, &existingHumioCluster)).Should(Succeed())
				existingHumioCluster.Spec.Hostname = "humio2.example.com"
				existingHumioCluster.Spec.ESHostname = "humio2-es.example.com"
				return k8sClient.Update(ctx, &existingHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			desiredIngresses = []*networkingv1.Ingress{
				controller.ConstructGeneralIngress(&existingHumioCluster, existingHumioCluster.Spec.Hostname),
				controller.ConstructStreamingQueryIngress(&existingHumioCluster, existingHumioCluster.Spec.Hostname),
				controller.ConstructIngestIngress(&existingHumioCluster, existingHumioCluster.Spec.Hostname),
				controller.ConstructESIngestIngress(&existingHumioCluster, existingHumioCluster.Spec.ESHostname),
			}
			Eventually(func() bool {
				ingresses, _ := kubernetes.ListIngresses(ctx, k8sClient, key.Namespace, kubernetes.MatchingLabelsForHumio(toCreate.Name))
				for _, ingress := range ingresses {
					for _, rule := range ingress.Spec.Rules {
						if rule.Host != "humio2.example.com" && rule.Host != "humio2-es.example.com" {
							return false
						}
					}
				}
				return true
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			foundIngressList, _ = kubernetes.ListIngresses(ctx, k8sClient, key.Namespace, kubernetes.MatchingLabelsForHumio(toCreate.Name))

			// Kubernetes 1.18 introduced a new field, PathType. For older versions PathType is returned as nil,
			// so we explicitly set the value before comparing ingress objects.
			// When minimum supported Kubernetes version is 1.18, we can drop this.
			for ingressIdx, ingress := range foundIngressList {
				for ruleIdx, rule := range ingress.Spec.Rules {
					for pathIdx := range rule.HTTP.Paths {
						if foundIngressList[ingressIdx].Spec.Rules[ruleIdx].HTTP.Paths[pathIdx].PathType == nil {
							foundIngressList[ingressIdx].Spec.Rules[ruleIdx].HTTP.Paths[pathIdx].PathType = &pathTypeImplementationSpecific
						}
					}
				}
			}

			for _, desiredIngress := range desiredIngresses {
				for _, foundIngress := range foundIngressList {
					if desiredIngress.Name == foundIngress.Name {
						Expect(foundIngress.Annotations).To(BeEquivalentTo(desiredIngress.Annotations))
						Expect(foundIngress.Spec).To(BeEquivalentTo(desiredIngress.Spec))
					}
				}
			}

			suite.UsingClusterBy(key.Name, "Removing an ingress annotation successfully")
			Eventually(func() error {
				Expect(k8sClient.Get(ctx, key, &existingHumioCluster)).Should(Succeed())
				delete(existingHumioCluster.Spec.Ingress.Annotations, "humio.com/new-important-annotation")
				return k8sClient.Update(ctx, &existingHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() bool {
				ingresses, _ := kubernetes.ListIngresses(ctx, k8sClient, key.Namespace, kubernetes.MatchingLabelsForHumio(toCreate.Name))
				for _, ingress := range ingresses {
					if _, ok := ingress.Annotations["humio.com/new-important-annotation"]; ok {
						return true
					}
				}
				return false
			}, testTimeout, suite.TestInterval).Should(BeFalse())

			foundIngressList, _ = kubernetes.ListIngresses(ctx, k8sClient, key.Namespace, kubernetes.MatchingLabelsForHumio(toCreate.Name))
			for _, foundIngress := range foundIngressList {
				Expect(foundIngress.Annotations).ShouldNot(HaveKey("humio.com/new-important-annotation"))
			}

			suite.UsingClusterBy(key.Name, "Disabling ingress successfully")
			Eventually(func() error {
				Expect(k8sClient.Get(ctx, key, &existingHumioCluster)).Should(Succeed())
				existingHumioCluster.Spec.Ingress.Enabled = false
				return k8sClient.Update(ctx, &existingHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() ([]networkingv1.Ingress, error) {
				return kubernetes.ListIngresses(ctx, k8sClient, key.Namespace, kubernetes.MatchingLabelsForHumio(toCreate.Name))
			}, testTimeout, suite.TestInterval).Should(BeEmpty())
		})
	})

	Context("Humio Cluster Pod Annotations", Label("envtest", "dummy", "real"), func() {
		It("Should be correctly annotated", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-pods",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.PodAnnotations = map[string]string{"humio.com/new-important-annotation": "true"}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			Eventually(func() bool {
				clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, toCreate.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				Expect(clusterPods).To(HaveLen(int(*toCreate.Spec.NodeCount)))

				for _, pod := range clusterPods {
					Expect(pod.Annotations["humio.com/new-important-annotation"]).Should(Equal("true"))
					Expect(pod.Annotations["productName"]).Should(Equal("humio"))
				}
				return true
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})
	})

	Context("Humio Cluster Pod Labels", Label("envtest", "dummy", "real"), func() {
		It("Should be correctly annotated", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-labels",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.PodLabels = map[string]string{"humio.com/new-important-label": "true"}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			Eventually(func() bool {
				clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, toCreate.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				Expect(clusterPods).To(HaveLen(int(*toCreate.Spec.NodeCount)))

				for _, pod := range clusterPods {
					Expect(pod.Labels["humio.com/new-important-label"]).Should(Equal("true"))
					Expect(pod.Labels["app.kubernetes.io/managed-by"]).Should(Equal("humio-operator"))
					Expect(pod.Labels["humio.com/feature"]).Should(Equal("OperatorInternal"))
				}
				return true
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})
	})

	Context("Humio Cluster Custom Service", Label("envtest", "dummy", "real"), func() {
		It("Should correctly use default service", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-custom-svc",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			svc, _ := kubernetes.GetService(ctx, k8sClient, key.Name, key.Namespace)
			Expect(svc.Spec.Type).To(BeIdenticalTo(corev1.ServiceTypeClusterIP))
			for _, port := range svc.Spec.Ports {
				if port.Name == controller.HumioPortName {
					Expect(port.Port).Should(Equal(int32(controller.HumioPort)))
				}
				if port.Name == controller.ElasticPortName {
					Expect(port.Port).Should(Equal(int32(controller.ElasticPort)))
				}
			}
			var updatedHumioCluster humiov1alpha1.HumioCluster
			suite.UsingClusterBy(key.Name, "Updating service type")
			Eventually(func() error {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.HumioServiceType = corev1.ServiceTypeLoadBalancer
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			// Wait for the new HumioCluster to finish any existing reconcile loop by waiting for the
			// status.observedGeneration to equal at least that of the current resource version. This will avoid race
			// conditions where the HumioCluster is updated and service is deleted midway through reconciliation.
			suite.WaitForReconcileToSync(ctx, key, k8sClient, &updatedHumioCluster, testTimeout)
			Expect(k8sClient.Delete(ctx, controller.ConstructService(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster)))).To(Succeed())

			suite.UsingClusterBy(key.Name, "Confirming we can see the updated HumioCluster object")
			Eventually(func() corev1.ServiceType {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Spec.HumioServiceType
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(corev1.ServiceTypeLoadBalancer))

			Eventually(func() types.UID {
				newSvc, _ := kubernetes.GetService(ctx, k8sClient, key.Name, key.Namespace)
				suite.UsingClusterBy(key.Name, fmt.Sprintf("Waiting for Service to get recreated. ServiceBeforeDeletion.Metadata=%#+v, CurrentServiceFromAPI.Metadata=%#+v", svc.ObjectMeta, newSvc.ObjectMeta))
				return newSvc.UID
			}, testTimeout, suite.TestInterval).ShouldNot(BeEquivalentTo(svc.UID))

			Eventually(func() corev1.ServiceType {
				svc, _ = kubernetes.GetService(ctx, k8sClient, key.Name, key.Namespace)
				return svc.Spec.Type
			}, testTimeout, suite.TestInterval).Should(Equal(corev1.ServiceTypeLoadBalancer))

			suite.UsingClusterBy(key.Name, "Updating Humio port")
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.HumioServicePort = 443
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			// TODO: Right now the service is not updated properly, so we delete it ourselves to make the operator recreate the service
			// Wait for the new HumioCluster to finish any existing reconcile loop by waiting for the
			// status.observedGeneration to equal at least that of the current resource version. This will avoid race
			// conditions where the HumioCluster is updated and service is deleted mid-way through a reconcile.
			suite.WaitForReconcileToSync(ctx, key, k8sClient, &updatedHumioCluster, testTimeout)
			Expect(k8sClient.Delete(ctx, controller.ConstructService(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster)))).To(Succeed())

			suite.UsingClusterBy(key.Name, "Confirming service gets recreated with correct Humio port")
			Eventually(func() types.UID {
				newSvc, _ := kubernetes.GetService(ctx, k8sClient, key.Name, key.Namespace)
				suite.UsingClusterBy(key.Name, fmt.Sprintf("Waiting for Service to get recreated. ServiceBeforeDeletion.Metadata=%#+v, CurrentServiceFromAPI.Metadata=%#+v", svc.ObjectMeta, newSvc.ObjectMeta))
				return newSvc.UID
			}, testTimeout, suite.TestInterval).ShouldNot(BeEquivalentTo(svc.UID))

			Eventually(func() int32 {
				svc, _ = kubernetes.GetService(ctx, k8sClient, key.Name, key.Namespace)
				for _, port := range svc.Spec.Ports {
					if port.Name == controller.HumioPortName {
						return port.Port
					}
				}
				return -1
			}, testTimeout, suite.TestInterval).Should(Equal(int32(443)))

			suite.UsingClusterBy(key.Name, "Updating ES port")
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				updatedHumioCluster.Spec.HumioESServicePort = 9201
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			// TODO: Right now the service is not updated properly, so we delete it ourselves to make the operator recreate the service
			// Wait for the new HumioCluster to finish any existing reconcile loop by waiting for the
			// status.observedGeneration to equal at least that of the current resource version. This will avoid race
			// conditions where the HumioCluster is updated and service is deleted mid-way through a reconcile.
			suite.WaitForReconcileToSync(ctx, key, k8sClient, &updatedHumioCluster, testTimeout)
			Expect(k8sClient.Delete(ctx, controller.ConstructService(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster)))).To(Succeed())

			suite.UsingClusterBy(key.Name, "Confirming service gets recreated with correct ES port")
			Eventually(func() types.UID {
				newSvc, _ := kubernetes.GetService(ctx, k8sClient, key.Name, key.Namespace)
				suite.UsingClusterBy(key.Name, fmt.Sprintf("Waiting for Service to get recreated. ServiceBeforeDeletion.Metadata=%#+v, CurrentServiceFromAPI.Metadata=%#+v", svc.ObjectMeta, newSvc.ObjectMeta))
				return newSvc.UID
			}, testTimeout, suite.TestInterval).ShouldNot(BeEquivalentTo(svc.UID))

			Eventually(func() int32 {
				svc, _ = kubernetes.GetService(ctx, k8sClient, key.Name, key.Namespace)
				for _, port := range svc.Spec.Ports {
					if port.Name == controller.ElasticPortName {
						return port.Port
					}
				}
				return -1
			}, testTimeout, suite.TestInterval).Should(Equal(int32(9201)))

			svc, _ = kubernetes.GetService(ctx, k8sClient, key.Name, key.Namespace)
			Expect(svc.Annotations).To(BeNil())

			suite.UsingClusterBy(key.Name, "Updating service annotations")
			updatedAnnotationKey := "new-annotation"
			updatedAnnotationValue := "new-value"
			Eventually(func() error {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.HumioServiceAnnotations = map[string]string{updatedAnnotationKey: updatedAnnotationValue}
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Confirming we can see the updated service annotations")
			Eventually(func() map[string]string {
				service := controller.ConstructService(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster))
				Expect(k8sClient.Get(ctx, key, service)).To(Succeed())
				return service.Annotations
			}, testTimeout, suite.TestInterval).Should(HaveKeyWithValue(updatedAnnotationKey, updatedAnnotationValue))

			suite.UsingClusterBy(key.Name, "Updating service labels")
			updatedLabelsKey := "new-label"
			updatedLabelsValue := "new-value"
			Eventually(func() error {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.HumioServiceLabels = map[string]string{updatedLabelsKey: updatedLabelsValue}
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Confirming we can see the updated service labels")
			Eventually(func() map[string]string {
				service := controller.ConstructService(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster))
				Expect(k8sClient.Get(ctx, key, service)).To(Succeed())
				return service.Labels
			}, testTimeout, suite.TestInterval).Should(HaveKeyWithValue(updatedLabelsKey, updatedLabelsValue))

			// The selector is not controlled through the spec, but with the addition of node pools, the operator adds
			// a new selector. This test confirms the operator will be able to migrate to different selectors on the
			// service.
			suite.UsingClusterBy(key.Name, "Updating service selector for migration to node pools")
			service := controller.ConstructService(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster))
			Expect(k8sClient.Get(ctx, key, service)).To(Succeed())
			delete(service.Spec.Selector, "humio.com/node-pool")
			Expect(k8sClient.Update(ctx, service)).To(Succeed())

			suite.WaitForReconcileToSync(ctx, key, k8sClient, &updatedHumioCluster, testTimeout)

			Eventually(func() map[string]string {
				service := controller.ConstructService(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster))
				Expect(k8sClient.Get(ctx, key, service)).To(Succeed())
				return service.Spec.Selector
			}, testTimeout, suite.TestInterval).Should(HaveKeyWithValue("humio.com/node-pool", key.Name))

			suite.UsingClusterBy(key.Name, "Confirming headless service has the correct HTTP and ES ports")
			headlessSvc, _ := kubernetes.GetService(ctx, k8sClient, fmt.Sprintf("%s-headless", key.Name), key.Namespace)
			Expect(headlessSvc.Spec.Type).To(BeIdenticalTo(corev1.ServiceTypeClusterIP))
			for _, port := range headlessSvc.Spec.Ports {
				if port.Name == controller.HumioPortName {
					Expect(port.Port).Should(Equal(int32(controller.HumioPort)))
				}
				if port.Name == controller.ElasticPortName {
					Expect(port.Port).Should(Equal(int32(controller.ElasticPort)))
				}
			}

			headlessSvc, _ = kubernetes.GetService(ctx, k8sClient, key.Name, key.Namespace)
			Expect(svc.Annotations).To(BeNil())

			suite.UsingClusterBy(key.Name, "Updating headless service annotations")
			Eventually(func() error {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.HumioHeadlessServiceAnnotations = map[string]string{updatedAnnotationKey: updatedAnnotationValue}
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Confirming we can see the updated service annotations")
			Eventually(func() map[string]string {
				Expect(k8sClient.Get(ctx, key, headlessSvc)).Should(Succeed())
				return headlessSvc.Annotations
			}, testTimeout, suite.TestInterval).Should(HaveKeyWithValue(updatedAnnotationKey, updatedAnnotationValue))

			suite.UsingClusterBy(key.Name, "Updating headless service labels")
			Eventually(func() error {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.HumioHeadlessServiceLabels = map[string]string{updatedLabelsKey: updatedLabelsValue}
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Confirming we can see the updated service labels")
			Eventually(func() map[string]string {
				Expect(k8sClient.Get(ctx, key, headlessSvc)).Should(Succeed())
				return headlessSvc.Labels
			}, testTimeout, suite.TestInterval).Should(HaveKeyWithValue(updatedLabelsKey, updatedLabelsValue))

			suite.UsingClusterBy(key.Name, "Confirming internal service has the correct HTTP and ES ports")
			internalSvc, _ := kubernetes.GetService(ctx, k8sClient, fmt.Sprintf("%s-internal", key.Name), key.Namespace)
			Expect(internalSvc.Spec.Type).To(BeIdenticalTo(corev1.ServiceTypeClusterIP))
			for _, port := range internalSvc.Spec.Ports {
				if port.Name == controller.HumioPortName {
					Expect(port.Port).Should(Equal(int32(controller.HumioPort)))
				}
				if port.Name == controller.ElasticPortName {
					Expect(port.Port).Should(Equal(int32(controller.ElasticPort)))
				}
			}
			internalSvc, _ = kubernetes.GetService(ctx, k8sClient, fmt.Sprintf("%s-internal", key.Name), key.Namespace)
			Expect(internalSvc.Annotations).To(BeNil())

			suite.UsingClusterBy(key.Name, "Confirming internal service has the correct selector")
			Eventually(func() map[string]string {
				internalSvc, _ := kubernetes.GetService(ctx, k8sClient, fmt.Sprintf("%s-internal", key.Name), key.Namespace)
				return internalSvc.Spec.Selector
			}, testTimeout, suite.TestInterval).Should(HaveKeyWithValue("humio.com/feature", "OperatorInternal"))
		})
	})

	Context("Humio Cluster Prometheus Metrics Port", Label("envtest", "dummy", "real"), func() {
		It("Should expose metrics container port 9090 when PROMETHEUS_METRICS_PORT is set to default", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-prom-default",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.EnvironmentVariables = append(toCreate.Spec.EnvironmentVariables, corev1.EnvVar{
				Name:  "PROMETHEUS_METRICS_PORT",
				Value: "9090",
			})

			suite.UsingClusterBy(key.Name, "Creating the cluster with PROMETHEUS_METRICS_PORT=9090")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			suite.UsingClusterBy(key.Name, "Verifying pod container port is 9090")
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			Expect(clusterPods).ToNot(BeEmpty())
			for _, pod := range clusterPods {
				humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				foundMetricsPort := false
				for _, port := range pod.Spec.Containers[humioIdx].Ports {
					if port.Name == controller.PrometheusMetricsPortName {
						Expect(port.ContainerPort).To(Equal(int32(9090)))
						foundMetricsPort = true
					}
				}
				Expect(foundMetricsPort).To(BeTrue())
			}
		})

		It("Should not expose metrics container port when PROMETHEUS_METRICS_PORT is not set", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-prom-unset",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)

			suite.UsingClusterBy(key.Name, "Creating the cluster without PROMETHEUS_METRICS_PORT")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			suite.UsingClusterBy(key.Name, "Verifying no metrics container port exists")
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			Expect(clusterPods).ToNot(BeEmpty())
			for _, pod := range clusterPods {
				humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				for _, port := range pod.Spec.Containers[humioIdx].Ports {
					Expect(port.Name).ToNot(Equal(controller.PrometheusMetricsPortName))
				}
			}
		})
	})

	Context("Humio Cluster Container Arguments", Label("envtest", "dummy", "real"), func() {
		It("Should correctly configure container arguments and ephemeral disks env var with default vhost selection method", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-container-args",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully without ephemeral disks")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			hnp := controller.NewHumioNodeManagerFromHumioCluster(toCreate)
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, hnp.GetPodLabels())
			for _, pod := range clusterPods {
				humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIdx].Args).To(Equal([]string{"-c", "export CORES=$(getconf _NPROCESSORS_ONLN) && export HUMIO_OPTS=\"$HUMIO_OPTS -XX:ActiveProcessorCount=$(getconf _NPROCESSORS_ONLN)\" && export ZONE=$(cat /shared/availability-zone) && exec bash /app/humio/run.sh"}))
			}

			suite.UsingClusterBy(key.Name, "Updating node uuid prefix which includes ephemeral disks and zone")
			var updatedHumioCluster humiov1alpha1.HumioCluster

			Eventually(func() error {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.EnvironmentVariables = append(toCreate.Spec.EnvironmentVariables, corev1.EnvVar{Name: "USING_EPHEMERAL_DISKS", Value: "true"})
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			hnp = controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster)
			expectedContainerArgString := "export CORES=$(getconf _NPROCESSORS_ONLN) && export HUMIO_OPTS=\"$HUMIO_OPTS -XX:ActiveProcessorCount=$(getconf _NPROCESSORS_ONLN)\" && export ZONE=$(cat /shared/availability-zone) && exec bash /app/humio/run.sh"

			Eventually(func() []string {
				clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, hnp.GetPodLabels())
				if len(clusterPods) > 0 {
					humioIdx, _ := kubernetes.GetContainerIndexByName(clusterPods[0], controller.HumioContainerName)
					return clusterPods[0].Spec.Containers[humioIdx].Args
				}
				return []string{}
			}, testTimeout, suite.TestInterval).Should(BeEquivalentTo([]string{"-c", expectedContainerArgString}))
		})
	})

	Context("Humio Cluster Container Arguments Without Zone", Label("envtest", "dummy", "real"), func() {
		It("Should correctly configure container arguments", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-container-without-zone-args",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)
			hnp := controller.NewHumioNodeManagerFromHumioCluster(toCreate)
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, hnp.GetPodLabels())
			for _, pod := range clusterPods {
				humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIdx].Args).To(Equal([]string{"-c", "export CORES=$(getconf _NPROCESSORS_ONLN) && export HUMIO_OPTS=\"$HUMIO_OPTS -XX:ActiveProcessorCount=$(getconf _NPROCESSORS_ONLN)\" && export ZONE=$(cat /shared/availability-zone) && exec bash /app/humio/run.sh"}))
			}

			suite.UsingClusterBy(key.Name, "Updating node uuid prefix which includes ephemeral disks but not zone")
			var updatedHumioCluster humiov1alpha1.HumioCluster

			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.EnvironmentVariables = append(toCreate.Spec.EnvironmentVariables, corev1.EnvVar{Name: "USING_EPHEMERAL_DISKS", Value: "true"})
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			expectedContainerArgString := "export CORES=$(getconf _NPROCESSORS_ONLN) && export HUMIO_OPTS=\"$HUMIO_OPTS -XX:ActiveProcessorCount=$(getconf _NPROCESSORS_ONLN)\" && export ZONE=$(cat /shared/availability-zone) && exec bash /app/humio/run.sh"
			Eventually(func() []string {
				clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				if len(clusterPods) > 0 {
					humioIdx, _ := kubernetes.GetContainerIndexByName(clusterPods[0], controller.HumioContainerName)
					return clusterPods[0].Spec.Containers[humioIdx].Args
				}
				return []string{}
			}, testTimeout, suite.TestInterval).Should(BeEquivalentTo([]string{"-c", expectedContainerArgString}))
		})
	})

	Context("Humio Cluster Service Account Annotations", Label("envtest", "dummy", "real"), func() {
		It("Should correctly handle service account annotations", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-sa-annotations",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)
			humioServiceAccountName := fmt.Sprintf("%s-%s", key.Name, controller.HumioServiceAccountNameSuffix)

			Eventually(func() error {
				_, err := kubernetes.GetServiceAccount(ctx, k8sClient, humioServiceAccountName, key.Namespace)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			serviceAccount, _ := kubernetes.GetServiceAccount(ctx, k8sClient, humioServiceAccountName, key.Namespace)
			Expect(serviceAccount.Annotations).Should(BeNil())

			suite.UsingClusterBy(key.Name, "Adding an annotation successfully")
			var updatedHumioCluster humiov1alpha1.HumioCluster
			Eventually(func() error {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.HumioServiceAccountAnnotations = map[string]string{"some-annotation": "true"}
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Eventually(func() bool {
				serviceAccount, _ = kubernetes.GetServiceAccount(ctx, k8sClient, humioServiceAccountName, key.Namespace)
				_, ok := serviceAccount.Annotations["some-annotation"]
				return ok
			}, testTimeout, suite.TestInterval).Should(BeTrue())
			Expect(serviceAccount.Annotations["some-annotation"]).Should(Equal("true"))

			suite.UsingClusterBy(key.Name, "Removing all annotations successfully")
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.HumioServiceAccountAnnotations = nil
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Eventually(func() map[string]string {
				serviceAccount, _ = kubernetes.GetServiceAccount(ctx, k8sClient, humioServiceAccountName, key.Namespace)
				return serviceAccount.Annotations
			}, testTimeout, suite.TestInterval).Should(BeNil())
		})
	})

	Context("Humio Cluster Pod Security Context", Label("envtest", "dummy", "real"), func() {
		It("Should correctly handle pod security context", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-podsecuritycontext",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.UpdateStrategy = &humiov1alpha1.HumioUpdateStrategy{
				Type: humiov1alpha1.HumioClusterUpdateStrategyRollingUpdate,
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				Expect(pod.Spec.SecurityContext).To(Equal(controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodSecurityContext()))
			}
			suite.UsingClusterBy(key.Name, "Updating Pod Security Context to be empty")
			var updatedHumioCluster humiov1alpha1.HumioCluster
			Eventually(func() error {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.PodSecurityContext = &corev1.PodSecurityContext{}
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			ensurePodsRollingRestart(ctx, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster), 2, 1)

			Eventually(func() bool {
				clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				for _, pod := range clusterPods {
					if !reflect.DeepEqual(pod.Spec.SecurityContext, &corev1.PodSecurityContext{}) {
						return false
					}
				}
				return true
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				Expect(pod.Spec.SecurityContext).To(Equal(&corev1.PodSecurityContext{}))
			}

			suite.UsingClusterBy(key.Name, "Updating Pod Security Context to be non-empty")
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.PodSecurityContext = &corev1.PodSecurityContext{RunAsNonRoot: helpers.BoolPtr(true)}
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Restarting the cluster in a rolling fashion")
			ensurePodsRollingRestart(ctx, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster), 3, 1)

			Eventually(func() corev1.PodSecurityContext {
				clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				for _, pod := range clusterPods {
					return *pod.Spec.SecurityContext
				}
				return corev1.PodSecurityContext{}
			}, testTimeout, suite.TestInterval).Should(BeEquivalentTo(corev1.PodSecurityContext{RunAsNonRoot: helpers.BoolPtr(true)}))

			clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				Expect(pod.Spec.SecurityContext).To(Equal(&corev1.PodSecurityContext{RunAsNonRoot: helpers.BoolPtr(true)}))
			}
		})
	})

	Context("Humio Cluster Container Security Context", Label("envtest", "dummy", "real"), func() {
		It("Should correctly handle container security context", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-containersecuritycontext",
				Namespace: testProcessNamespace,
			} // State: <empty> -> Running -> ConfigError -> Running -> Restarting -> Running -> Restarting -> Running
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.UpdateStrategy = &humiov1alpha1.HumioUpdateStrategy{
				Type: humiov1alpha1.HumioClusterUpdateStrategyRollingUpdate,
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIdx].SecurityContext).To(Equal(controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetContainerSecurityContext()))
			}
			suite.UsingClusterBy(key.Name, "Updating Container Security Context to be empty")
			var updatedHumioCluster humiov1alpha1.HumioCluster
			Eventually(func() error {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.ContainerSecurityContext = &corev1.SecurityContext{}
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			ensurePodsRollingRestart(ctx, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster), 2, 1)

			Eventually(func() bool {
				clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				for _, pod := range clusterPods {
					humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
					if !reflect.DeepEqual(pod.Spec.Containers[humioIdx].SecurityContext, &corev1.SecurityContext{}) {
						return false
					}
				}
				return true
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIdx].SecurityContext).To(Equal(&corev1.SecurityContext{}))
			}

			suite.UsingClusterBy(key.Name, "Updating Container Security Context to be non-empty")
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.ContainerSecurityContext = &corev1.SecurityContext{
					Capabilities: &corev1.Capabilities{
						Add: []corev1.Capability{
							"NET_ADMIN",
						},
					},
				}
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Restarting the cluster in a rolling fashion")
			ensurePodsRollingRestart(ctx, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster), 3, 1)

			Eventually(func() corev1.SecurityContext {
				clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())

				for _, pod := range clusterPods {
					humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
					return *pod.Spec.Containers[humioIdx].SecurityContext
				}
				return corev1.SecurityContext{}
			}, testTimeout, suite.TestInterval).Should(Equal(corev1.SecurityContext{
				Capabilities: &corev1.Capabilities{
					Add: []corev1.Capability{
						"NET_ADMIN",
					},
				},
			}))

			clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIdx].SecurityContext).To(Equal(&corev1.SecurityContext{
					Capabilities: &corev1.Capabilities{
						Add: []corev1.Capability{
							"NET_ADMIN",
						},
					},
				}))
			}
		})
	})

	Context("Humio Cluster Container Probes", Label("envtest", "dummy", "real"), func() {
		It("Should correctly handle container probes", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-probes",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.UpdateStrategy = &humiov1alpha1.HumioUpdateStrategy{
				Type: humiov1alpha1.HumioClusterUpdateStrategyRollingUpdate,
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIdx].ReadinessProbe).To(Equal(controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetContainerReadinessProbe()))
				Expect(pod.Spec.Containers[humioIdx].LivenessProbe).To(Equal(controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetContainerLivenessProbe()))
				Expect(pod.Spec.Containers[humioIdx].StartupProbe).To(Equal(controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetContainerStartupProbe()))
			}
			suite.UsingClusterBy(key.Name, "Updating Container probes to be empty")
			var updatedHumioCluster humiov1alpha1.HumioCluster
			Eventually(func() error {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.ContainerReadinessProbe = &corev1.Probe{}
				updatedHumioCluster.Spec.ContainerLivenessProbe = &corev1.Probe{}
				updatedHumioCluster.Spec.ContainerStartupProbe = &corev1.Probe{}
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Confirming pods have the updated revision")
			ensurePodsRollingRestart(ctx, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster), 2, 1)

			suite.UsingClusterBy(key.Name, "Confirming pods do not have a readiness probe set")
			Eventually(func() *corev1.Probe {
				clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				for _, pod := range clusterPods {
					humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
					return pod.Spec.Containers[humioIdx].ReadinessProbe
				}
				return &corev1.Probe{
					ProbeHandler: corev1.ProbeHandler{
						Exec: &corev1.ExecAction{Command: []string{"no-pods-found"}},
					},
				}
			}, testTimeout, suite.TestInterval).Should(BeNil())

			suite.UsingClusterBy(key.Name, "Confirming pods do not have a liveness probe set")
			Eventually(func() *corev1.Probe {
				clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				for _, pod := range clusterPods {
					humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
					return pod.Spec.Containers[humioIdx].LivenessProbe
				}
				return &corev1.Probe{
					ProbeHandler: corev1.ProbeHandler{
						Exec: &corev1.ExecAction{Command: []string{"no-pods-found"}},
					},
				}
			}, testTimeout, suite.TestInterval).Should(BeNil())

			suite.UsingClusterBy(key.Name, "Confirming pods do not have a startup probe set")
			Eventually(func() *corev1.Probe {
				clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				for _, pod := range clusterPods {
					humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
					return pod.Spec.Containers[humioIdx].StartupProbe
				}
				return &corev1.Probe{
					ProbeHandler: corev1.ProbeHandler{
						Exec: &corev1.ExecAction{Command: []string{"no-pods-found"}},
					},
				}
			}, testTimeout, suite.TestInterval).Should(BeNil())

			suite.UsingClusterBy(key.Name, "Updating Container probes to be non-empty")
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.ContainerReadinessProbe = &corev1.Probe{
					ProbeHandler: corev1.ProbeHandler{
						HTTPGet: &corev1.HTTPGetAction{
							Path:   "/api/v1/config",
							Port:   intstr.IntOrString{IntVal: controller.HumioPort},
							Scheme: getProbeScheme(&updatedHumioCluster),
						},
					},
					InitialDelaySeconds: 60,
					PeriodSeconds:       10,
					TimeoutSeconds:      4,
					SuccessThreshold:    2,
					FailureThreshold:    20,
				}
				updatedHumioCluster.Spec.ContainerLivenessProbe = &corev1.Probe{
					ProbeHandler: corev1.ProbeHandler{
						HTTPGet: &corev1.HTTPGetAction{
							Path:   "/api/v1/config",
							Port:   intstr.IntOrString{IntVal: controller.HumioPort},
							Scheme: getProbeScheme(&updatedHumioCluster),
						},
					},
					InitialDelaySeconds: 60,
					PeriodSeconds:       10,
					TimeoutSeconds:      4,
					SuccessThreshold:    1,
					FailureThreshold:    20,
				}
				updatedHumioCluster.Spec.ContainerStartupProbe = &corev1.Probe{
					ProbeHandler: corev1.ProbeHandler{
						HTTPGet: &corev1.HTTPGetAction{
							Path:   "/api/v1/config",
							Port:   intstr.IntOrString{IntVal: controller.HumioPort},
							Scheme: getProbeScheme(&updatedHumioCluster),
						},
					},
					PeriodSeconds:    10,
					TimeoutSeconds:   4,
					SuccessThreshold: 1,
					FailureThreshold: 30,
				}
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Restarting the cluster in a rolling fashion")
			ensurePodsRollingRestart(ctx, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster), 2, 1)

			Eventually(func() *corev1.Probe {
				clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())

				for _, pod := range clusterPods {
					humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
					return pod.Spec.Containers[humioIdx].ReadinessProbe
				}
				return &corev1.Probe{}
			}, testTimeout, suite.TestInterval).Should(Equal(&corev1.Probe{
				ProbeHandler: corev1.ProbeHandler{
					HTTPGet: &corev1.HTTPGetAction{
						Path:   "/api/v1/config",
						Port:   intstr.IntOrString{IntVal: controller.HumioPort},
						Scheme: getProbeScheme(&updatedHumioCluster),
					},
				},
				InitialDelaySeconds: 60,
				PeriodSeconds:       10,
				TimeoutSeconds:      4,
				SuccessThreshold:    2,
				FailureThreshold:    20,
			}))

			Eventually(func() *corev1.Probe {
				clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())

				for _, pod := range clusterPods {
					humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
					return pod.Spec.Containers[humioIdx].LivenessProbe
				}
				return &corev1.Probe{}
			}, testTimeout, suite.TestInterval).Should(Equal(&corev1.Probe{
				ProbeHandler: corev1.ProbeHandler{
					HTTPGet: &corev1.HTTPGetAction{
						Path:   "/api/v1/config",
						Port:   intstr.IntOrString{IntVal: controller.HumioPort},
						Scheme: getProbeScheme(&updatedHumioCluster),
					},
				},
				InitialDelaySeconds: 60,
				PeriodSeconds:       10,
				TimeoutSeconds:      4,
				SuccessThreshold:    1,
				FailureThreshold:    20,
			}))

			Eventually(func() *corev1.Probe {
				clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())

				for _, pod := range clusterPods {
					humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
					return pod.Spec.Containers[humioIdx].StartupProbe
				}
				return &corev1.Probe{}
			}, testTimeout, suite.TestInterval).Should(Equal(&corev1.Probe{
				ProbeHandler: corev1.ProbeHandler{
					HTTPGet: &corev1.HTTPGetAction{
						Path:   "/api/v1/config",
						Port:   intstr.IntOrString{IntVal: controller.HumioPort},
						Scheme: getProbeScheme(&updatedHumioCluster),
					},
				},
				PeriodSeconds:    10,
				TimeoutSeconds:   4,
				SuccessThreshold: 1,
				FailureThreshold: 30,
			}))

			clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIdx].ReadinessProbe).To(Equal(&corev1.Probe{
					ProbeHandler: corev1.ProbeHandler{
						HTTPGet: &corev1.HTTPGetAction{
							Path:   "/api/v1/config",
							Port:   intstr.IntOrString{IntVal: controller.HumioPort},
							Scheme: getProbeScheme(&updatedHumioCluster),
						},
					},
					InitialDelaySeconds: 60,
					PeriodSeconds:       10,
					TimeoutSeconds:      4,
					SuccessThreshold:    2,
					FailureThreshold:    20,
				}))
				Expect(pod.Spec.Containers[humioIdx].LivenessProbe).To(Equal(&corev1.Probe{
					ProbeHandler: corev1.ProbeHandler{
						HTTPGet: &corev1.HTTPGetAction{
							Path:   "/api/v1/config",
							Port:   intstr.IntOrString{IntVal: controller.HumioPort},
							Scheme: getProbeScheme(&updatedHumioCluster),
						},
					},
					InitialDelaySeconds: 60,
					PeriodSeconds:       10,
					TimeoutSeconds:      4,
					SuccessThreshold:    1,
					FailureThreshold:    20,
				}))
				Expect(pod.Spec.Containers[humioIdx].StartupProbe).To(Equal(&corev1.Probe{
					ProbeHandler: corev1.ProbeHandler{
						HTTPGet: &corev1.HTTPGetAction{
							Path:   "/api/v1/config",
							Port:   intstr.IntOrString{IntVal: controller.HumioPort},
							Scheme: getProbeScheme(&updatedHumioCluster),
						},
					},
					PeriodSeconds:    10,
					TimeoutSeconds:   4,
					SuccessThreshold: 1,
					FailureThreshold: 30,
				}))
			}
		})
	})

	Context("Humio Cluster Extra Kafka Configs", Label("envtest", "dummy", "real"), func() {
		It("Should correctly handle extra kafka configs (version-aware behavior)", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-extrakafkaconfigs",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			// This test validates version-aware EXTRA_KAFKA_CONFIGS_FILE behavior
			// - LogScale < 1.225.0: Uses file-based Kafka configuration (backward compatibility)
			// - LogScale >= 1.225.0: Skips file-based config to prevent startup failures

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully with extra kafka configs")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIdx].Env).To(ContainElement(corev1.EnvVar{
					Name:  "EXTRA_KAFKA_CONFIGS_FILE",
					Value: fmt.Sprintf("/var/lib/humio/extra-kafka-configs-configmap/%s", controller.ExtraKafkaPropertiesFilename),
				}))
			}

			suite.UsingClusterBy(key.Name, "Confirming pods have additional volume mounts for extra kafka configs")
			Eventually(func() []corev1.VolumeMount {
				clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				for _, pod := range clusterPods {
					humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
					return pod.Spec.Containers[humioIdx].VolumeMounts
				}
				return []corev1.VolumeMount{}
			}, testTimeout, suite.TestInterval).Should(ContainElement(corev1.VolumeMount{
				Name:      "extra-kafka-configs",
				ReadOnly:  true,
				MountPath: "/var/lib/humio/extra-kafka-configs-configmap",
			}))

			suite.UsingClusterBy(key.Name, "Confirming pods have additional volumes for extra kafka configs")
			mode := int32(420)
			Eventually(func() []corev1.Volume {
				clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				for _, pod := range clusterPods {
					return pod.Spec.Volumes
				}
				return []corev1.Volume{}
			}, testTimeout, suite.TestInterval).Should(ContainElement(corev1.Volume{
				Name: "extra-kafka-configs",
				VolumeSource: corev1.VolumeSource{
					ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetExtraKafkaConfigsConfigMapName(),
						},
						DefaultMode: &mode,
					},
				},
			}))

			suite.UsingClusterBy(key.Name, "Confirming config map contains desired extra kafka configs")
			configMap, _ := kubernetes.GetConfigMap(ctx, k8sClient, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetExtraKafkaConfigsConfigMapName(), key.Namespace)
			Expect(configMap.Data[controller.ExtraKafkaPropertiesFilename]).To(Equal(toCreate.Spec.ExtraKafkaConfigs))

			var updatedHumioCluster humiov1alpha1.HumioCluster
			updatedExtraKafkaConfigs := "client.id=EXAMPLE"
			Eventually(func() error {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.ExtraKafkaConfigs = updatedExtraKafkaConfigs
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() string {
				configMap, _ := kubernetes.GetConfigMap(ctx, k8sClient, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetExtraKafkaConfigsConfigMapName(), key.Namespace)
				return configMap.Data[controller.ExtraKafkaPropertiesFilename]

			}, testTimeout, suite.TestInterval).Should(Equal(updatedExtraKafkaConfigs))

			suite.UsingClusterBy(key.Name, "Removing extra kafka configs")
			Eventually(func() error {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.ExtraKafkaConfigs = ""
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Confirming pods do not have environment variable when config is removed")
			// When ExtraKafkaConfigs is empty, EXTRA_KAFKA_CONFIGS_FILE should be absent regardless of LogScale version
			Eventually(func() []corev1.EnvVar {
				clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				for _, pod := range clusterPods {
					humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
					return pod.Spec.Containers[humioIdx].Env
				}
				return []corev1.EnvVar{}
			}, testTimeout, suite.TestInterval).ShouldNot(ContainElement(corev1.EnvVar{
				Name:  "EXTRA_KAFKA_CONFIGS_FILE",
				Value: fmt.Sprintf("/var/lib/humio/extra-kafka-configs-configmap/%s", controller.ExtraKafkaPropertiesFilename),
			}))

			suite.UsingClusterBy(key.Name, "Confirming pods do not have additional volume mounts for extra kafka configs")
			Eventually(func() []corev1.VolumeMount {
				clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				for _, pod := range clusterPods {
					humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
					return pod.Spec.Containers[humioIdx].VolumeMounts
				}
				return []corev1.VolumeMount{}
			}, testTimeout, suite.TestInterval).ShouldNot(ContainElement(corev1.VolumeMount{
				Name:      "extra-kafka-configs",
				ReadOnly:  true,
				MountPath: "/var/lib/humio/extra-kafka-configs-configmap",
			}))

			suite.UsingClusterBy(key.Name, "Confirming pods do not have additional volumes for extra kafka configs")
			Eventually(func() []corev1.Volume {
				clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				for _, pod := range clusterPods {
					return pod.Spec.Volumes
				}
				return []corev1.Volume{}
			}, testTimeout, suite.TestInterval).ShouldNot(ContainElement(corev1.Volume{
				Name: "extra-kafka-configs",
				VolumeSource: corev1.VolumeSource{
					ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetExtraKafkaConfigsConfigMapName(),
						},
						DefaultMode: &mode,
					},
				},
			}))
		})
	})

	Context("Humio Cluster View Group Permissions", Label("envtest", "dummy", "real"), func() {
		It("Should correctly handle view group permissions", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-vgp",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.ViewGroupPermissions = `
{
  "views": {
    "REPO1": {
      "GROUP1": {
        "queryPrefix": "QUERY1",
        "canEditDashboards": true
      },
      "GROUP2": {
        "queryPrefix": "QUERY2",
        "canEditDashboards": false
      }
    },
    "REPO2": {
      "GROUP2": {
        "queryPrefix": "QUERY3"
      },
      "GROUP3": {
        "queryPrefix": "QUERY4"
      }
    }
  }
}
`
			suite.UsingClusterBy(key.Name, "Creating the cluster successfully with view group permissions")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			suite.UsingClusterBy(key.Name, "Confirming config map was created")
			Eventually(func() error {
				_, err := kubernetes.GetConfigMap(ctx, k8sClient, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetViewGroupPermissionsConfigMapName(), toCreate.Namespace)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Confirming pods have the expected environment variable, volume and volume mounts")
			mode := int32(420)
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIdx].Env).To(ContainElement(corev1.EnvVar{
					Name:  "READ_GROUP_PERMISSIONS_FROM_FILE",
					Value: "true",
				}))
				Expect(pod.Spec.Containers[humioIdx].VolumeMounts).To(ContainElement(corev1.VolumeMount{
					Name:      "view-group-permissions",
					ReadOnly:  true,
					MountPath: fmt.Sprintf("%s/%s", controller.HumioDataPath, controller.ViewGroupPermissionsFilename),
					SubPath:   controller.ViewGroupPermissionsFilename,
				}))
				Expect(pod.Spec.Volumes).To(ContainElement(corev1.Volume{
					Name: "view-group-permissions",
					VolumeSource: corev1.VolumeSource{
						ConfigMap: &corev1.ConfigMapVolumeSource{
							LocalObjectReference: corev1.LocalObjectReference{
								Name: controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetViewGroupPermissionsConfigMapName(),
							},
							DefaultMode: &mode,
						},
					},
				}))
			}

			suite.UsingClusterBy(key.Name, "Confirming config map contains desired view group permissions")
			configMap, _ := kubernetes.GetConfigMap(ctx, k8sClient, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetViewGroupPermissionsConfigMapName(), key.Namespace)
			Expect(configMap.Data[controller.ViewGroupPermissionsFilename]).To(Equal(toCreate.Spec.ViewGroupPermissions))

			var updatedHumioCluster humiov1alpha1.HumioCluster
			updatedViewGroupPermissions := `
{
  "views": {
    "REPO2": {
      "newgroup": {
        "queryPrefix": "newquery"
      }
    }
  }
}
`
			Eventually(func() error {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.ViewGroupPermissions = updatedViewGroupPermissions
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() string {
				configMap, _ := kubernetes.GetConfigMap(ctx, k8sClient, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetViewGroupPermissionsConfigMapName(), key.Namespace)
				return configMap.Data[controller.ViewGroupPermissionsFilename]
			}, testTimeout, suite.TestInterval).Should(Equal(updatedViewGroupPermissions))

			suite.UsingClusterBy(key.Name, "Removing view group permissions")
			Eventually(func() error {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.ViewGroupPermissions = ""
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Confirming pods do not have environment variable enabling view group permissions")
			Eventually(func() []corev1.EnvVar {
				clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				for _, pod := range clusterPods {
					humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
					return pod.Spec.Containers[humioIdx].Env
				}
				return []corev1.EnvVar{}
			}, testTimeout, suite.TestInterval).ShouldNot(ContainElement(corev1.EnvVar{
				Name:  "READ_GROUP_PERMISSIONS_FROM_FILE",
				Value: "true",
			}))

			suite.UsingClusterBy(key.Name, "Confirming pods do not have additional volume mounts for view group permissions")
			Eventually(func() []corev1.VolumeMount {
				clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				for _, pod := range clusterPods {
					humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
					return pod.Spec.Containers[humioIdx].VolumeMounts
				}
				return []corev1.VolumeMount{}
			}, testTimeout, suite.TestInterval).ShouldNot(ContainElement(corev1.VolumeMount{
				Name:      "view-group-permissions",
				ReadOnly:  true,
				MountPath: fmt.Sprintf("%s/%s", controller.HumioDataPath, controller.ViewGroupPermissionsFilename),
				SubPath:   controller.ViewGroupPermissionsFilename,
			}))

			suite.UsingClusterBy(key.Name, "Confirming pods do not have additional volumes for view group permissions")
			Eventually(func() []corev1.Volume {
				clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				for _, pod := range clusterPods {
					return pod.Spec.Volumes
				}
				return []corev1.Volume{}
			}, testTimeout, suite.TestInterval).ShouldNot(ContainElement(corev1.Volume{
				Name: "view-group-permissions",
				VolumeSource: corev1.VolumeSource{
					ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetViewGroupPermissionsConfigMapName(),
						},
						DefaultMode: &mode,
					},
				},
			}))

			suite.UsingClusterBy(key.Name, "Confirming config map was cleaned up")
			Eventually(func() bool {
				clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				_ = suite.MarkPodsAsRunningIfUsingEnvtest(ctx, k8sClient, clusterPods, key.Name)

				_, err := kubernetes.GetConfigMap(ctx, k8sClient, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetViewGroupPermissionsConfigMapName(), toCreate.Namespace)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})
	})

	Context("Humio Cluster Role Permissions", Label("envtest", "dummy", "real"), func() {
		It("Should correctly handle role permissions", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-rp",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.RolePermissions = `
{
  "roles": {
    "Admin": {
      "permissions": [
        "ChangeUserAccess",
        "ChangeDashboards",
        "ChangeFiles",
        "ChangeParsers",
        "ChangeSavedQueries",
        "ChangeDataDeletionPermissions",
        "ChangeDefaultSearchSettings",
        "ChangeS3ArchivingSettings",
        "ConnectView",
        "ReadAccess",
        "ChangeIngestTokens",
        "EventForwarding",
        "ChangeFdrFeeds"
      ]
    },
    "Searcher": {
      "permissions": [
        "ChangeTriggersAndActions",
        "ChangeFiles",
        "ChangeDashboards",
        "ChangeSavedQueries",
        "ReadAccess"
      ]
    }
  },
  "views": {
    "Audit Log": {
      "Devs DK": {
        "role": "Searcher",
        "queryPrefix": "secret=false"
      },
      "Support UK": {
        "role": "Admin",
        "queryPrefix": "*"
      }
    },
    "Web Log": {
      "Devs DK": {
        "role": "Admin",
        "queryPrefix": "*"
      },
      "Support UK": {
        "role": "Searcher",
        "queryPrefix": "*"
      }
    }
  }
}
`
			suite.UsingClusterBy(key.Name, "Creating the cluster successfully with role permissions")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			suite.UsingClusterBy(key.Name, "Confirming config map was created")
			Eventually(func() error {
				_, err := kubernetes.GetConfigMap(ctx, k8sClient, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetRolePermissionsConfigMapName(), toCreate.Namespace)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Confirming pods have the expected environment variable, volume and volume mounts")
			mode := int32(420)
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIdx].Env).To(ContainElement(corev1.EnvVar{
					Name:  "READ_GROUP_PERMISSIONS_FROM_FILE",
					Value: "true",
				}))
				Expect(pod.Spec.Containers[humioIdx].VolumeMounts).To(ContainElement(corev1.VolumeMount{
					Name:      "role-permissions",
					ReadOnly:  true,
					MountPath: fmt.Sprintf("%s/%s", controller.HumioDataPath, controller.RolePermissionsFilename),
					SubPath:   controller.RolePermissionsFilename,
				}))
				Expect(pod.Spec.Volumes).To(ContainElement(corev1.Volume{
					Name: "role-permissions",
					VolumeSource: corev1.VolumeSource{
						ConfigMap: &corev1.ConfigMapVolumeSource{
							LocalObjectReference: corev1.LocalObjectReference{
								Name: controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetRolePermissionsConfigMapName(),
							},
							DefaultMode: &mode,
						},
					},
				}))
			}

			suite.UsingClusterBy(key.Name, "Confirming config map contains desired role permissions")
			configMap, _ := kubernetes.GetConfigMap(ctx, k8sClient, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetRolePermissionsConfigMapName(), key.Namespace)
			Expect(configMap.Data[controller.RolePermissionsFilename]).To(Equal(toCreate.Spec.RolePermissions))

			var updatedHumioCluster humiov1alpha1.HumioCluster
			updatedRolePermissions := `
{
  "roles": {
    "Admin": {
      "permissions": [
        "ChangeUserAccess",
        "ChangeDashboards",
        "ChangeFiles",
        "ChangeParsers",
        "ChangeSavedQueries",
        "ChangeDataDeletionPermissions",
        "ChangeDefaultSearchSettings",
        "ChangeS3ArchivingSettings",
        "ConnectView",
        "ReadAccess",
        "ChangeIngestTokens",
        "EventForwarding",
        "ChangeFdrFeeds"
      ]
    },
    "Searcher": {
      "permissions": [
        "ChangeTriggersAndActions",
        "ChangeFiles",
        "ChangeDashboards",
        "ChangeSavedQueries",
        "ReadAccess"
      ]
    }
  },
  "views": {
    "Audit Log": {
      "Devs DK": {
        "role": "Searcher",
        "queryPrefix": "secret=false updated=true"
      },
      "Support UK": {
        "role": "Admin",
        "queryPrefix": "* updated=true"
      }
    },
    "Web Log": {
      "Devs DK": {
        "role": "Admin",
        "queryPrefix": "* updated=true"
      },
      "Support UK": {
        "role": "Searcher",
        "queryPrefix": "* updated=true"
      }
    }
  }
}
`
			Eventually(func() error {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.RolePermissions = updatedRolePermissions
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() string {
				configMap, _ := kubernetes.GetConfigMap(ctx, k8sClient, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetRolePermissionsConfigMapName(), key.Namespace)
				return configMap.Data[controller.RolePermissionsFilename]
			}, testTimeout, suite.TestInterval).Should(Equal(updatedRolePermissions))

			suite.UsingClusterBy(key.Name, "Removing role permissions")
			Eventually(func() error {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.RolePermissions = ""
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Confirming pods do not have environment variable enabling role permissions")
			Eventually(func() []corev1.EnvVar {
				clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				for _, pod := range clusterPods {
					humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
					return pod.Spec.Containers[humioIdx].Env
				}
				return []corev1.EnvVar{}
			}, testTimeout, suite.TestInterval).ShouldNot(ContainElement(corev1.EnvVar{
				Name:  "READ_GROUP_PERMISSIONS_FROM_FILE",
				Value: "true",
			}))

			suite.UsingClusterBy(key.Name, "Confirming pods do not have additional volume mounts for role permissions")
			Eventually(func() []corev1.VolumeMount {
				clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				for _, pod := range clusterPods {
					humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
					return pod.Spec.Containers[humioIdx].VolumeMounts
				}
				return []corev1.VolumeMount{}
			}, testTimeout, suite.TestInterval).ShouldNot(ContainElement(corev1.VolumeMount{
				Name:      "role-permissions",
				ReadOnly:  true,
				MountPath: fmt.Sprintf("%s/%s", controller.HumioDataPath, controller.RolePermissionsFilename),
				SubPath:   controller.RolePermissionsFilename,
			}))

			suite.UsingClusterBy(key.Name, "Confirming pods do not have additional volumes for role permissions")
			Eventually(func() []corev1.Volume {
				clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				for _, pod := range clusterPods {
					return pod.Spec.Volumes
				}
				return []corev1.Volume{}
			}, testTimeout, suite.TestInterval).ShouldNot(ContainElement(corev1.Volume{
				Name: "role-permissions",
				VolumeSource: corev1.VolumeSource{
					ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetRolePermissionsConfigMapName(),
						},
						DefaultMode: &mode,
					},
				},
			}))

			suite.UsingClusterBy(key.Name, "Confirming config map was cleaned up")
			Eventually(func() bool {
				clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				_ = suite.MarkPodsAsRunningIfUsingEnvtest(ctx, k8sClient, clusterPods, key.Name)

				_, err := kubernetes.GetConfigMap(ctx, k8sClient, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetRolePermissionsConfigMapName(), toCreate.Namespace)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})
	})

	Context("Humio Cluster Persistent Volumes", Label("envtest", "dummy", "real"), func() {
		It("Should correctly handle persistent volumes", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-pvc",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.UpdateStrategy = &humiov1alpha1.HumioUpdateStrategy{
				Type: humiov1alpha1.HumioClusterUpdateStrategyRollingUpdate,
			}
			toCreate.Spec.NodeCount = ptr.To(int32(2))
			toCreate.Spec.DataVolumePersistentVolumeClaimSpecTemplate = corev1.PersistentVolumeClaimSpec{}
			toCreate.Spec.DataVolumeSource = corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{},
			}

			suite.UsingClusterBy(key.Name, "Bootstrapping the cluster successfully without persistent volumes")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			Expect(kubernetes.ListPersistentVolumeClaims(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetNodePoolLabels())).To(BeEmpty())

			suite.UsingClusterBy(key.Name, "Updating cluster to use persistent volumes")
			var updatedHumioCluster humiov1alpha1.HumioCluster
			Eventually(func() error {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.DataVolumeSource = corev1.VolumeSource{}
				updatedHumioCluster.Spec.DataVolumePersistentVolumeClaimSpecTemplate = corev1.PersistentVolumeClaimSpec{
					AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceStorage: resource.MustParse("10Gi"),
						},
					},
				}
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}).Should(Succeed())

			Eventually(func() ([]corev1.PersistentVolumeClaim, error) {
				return kubernetes.ListPersistentVolumeClaims(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetNodePoolLabels())
			}, testTimeout, suite.TestInterval).Should(HaveLen(int(*toCreate.Spec.NodeCount)))

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRestarting))

			suite.UsingClusterBy(key.Name, "Restarting the cluster in a rolling fashion")
			ensurePodsRollingRestart(ctx, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster), 2, 1)

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRunning))

			suite.UsingClusterBy(key.Name, "Confirming pods are using PVC's and no PVC is left unused")
			pvcList, _ := kubernetes.ListPersistentVolumeClaims(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetNodePoolLabels())
			foundPodList, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetNodePoolLabels())
			for _, pod := range foundPodList {
				_, err := controller.FindPvcForPod(pvcList, pod)
				Expect(err).ShouldNot(HaveOccurred())
			}
			_, err := controller.FindNextAvailablePvc(pvcList, foundPodList, map[string]struct{}{})
			Expect(err).Should(HaveOccurred())
		})
	})

	Context("Humio Cluster Extra Volumes", Label("envtest", "dummy", "real"), func() {
		It("Should correctly handle extra volumes", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-extra-volumes",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			initialExpectedVolumesCount := 4                    // shared, humio-data, extra-kafka-configs, init-service-account-secret
			initialExpectedHumioContainerVolumeMountsCount := 3 // shared, humio-data, extra-kafka-configs

			if !helpers.UseEnvtest() {
				// k8s will automatically inject a service account token
				initialExpectedVolumesCount += 1                    // kube-api-access-<ID>
				initialExpectedHumioContainerVolumeMountsCount += 1 // kube-api-access-<ID>

				if helpers.TLSEnabled(toCreate) {
					initialExpectedVolumesCount += 1                    // tls-cert
					initialExpectedHumioContainerVolumeMountsCount += 1 // tls-cert
				}
			}

			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				Expect(pod.Spec.Volumes).To(HaveLen(initialExpectedVolumesCount))
				humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIdx].VolumeMounts).To(HaveLen(initialExpectedHumioContainerVolumeMountsCount))
			}

			suite.UsingClusterBy(key.Name, "Adding additional volumes")
			var updatedHumioCluster humiov1alpha1.HumioCluster
			mode := int32(420)
			extraVolume := corev1.Volume{
				Name: "gcp-storage-account-json-file",
				VolumeSource: corev1.VolumeSource{
					Secret: &corev1.SecretVolumeSource{ //nolint:gosec // G101: this is a k8s Secret volume reference, not a credential literal
						SecretName:  "gcp-storage-account-json-file",
						DefaultMode: &mode,
					},
				},
			}
			extraVolumeMount := corev1.VolumeMount{
				Name:      "gcp-storage-account-json-file",
				MountPath: "/var/lib/humio/gcp-storage-account-json-file",
				ReadOnly:  true,
			}

			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.ExtraVolumes = []corev1.Volume{extraVolume}
				updatedHumioCluster.Spec.ExtraHumioVolumeMounts = []corev1.VolumeMount{extraVolumeMount}
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Eventually(func() []corev1.Volume {
				clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				for _, pod := range clusterPods {
					return pod.Spec.Volumes
				}
				return []corev1.Volume{}
			}, testTimeout, suite.TestInterval).Should(HaveLen(initialExpectedVolumesCount + 1))
			Eventually(func() []corev1.VolumeMount {
				clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				for _, pod := range clusterPods {
					humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
					return pod.Spec.Containers[humioIdx].VolumeMounts
				}
				return []corev1.VolumeMount{}
			}, testTimeout, suite.TestInterval).Should(HaveLen(initialExpectedHumioContainerVolumeMountsCount + 1))
			clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				Expect(pod.Spec.Volumes).Should(ContainElement(extraVolume))
				humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIdx].VolumeMounts).Should(ContainElement(extraVolumeMount))
			}
		})
	})

	Context("Humio Cluster Custom Path", Label("envtest", "dummy", "real"), func() {
		It("Should correctly handle custom paths with ingress disabled", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-custom-path-ing-disabled",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.UpdateStrategy = &humiov1alpha1.HumioUpdateStrategy{
				Type: humiov1alpha1.HumioClusterUpdateStrategyRollingUpdate,
			}
			protocol := "http"
			if helpers.TLSEnabled(toCreate) {
				protocol = "https"
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			suite.UsingClusterBy(key.Name, "Confirming PUBLIC_URL is set to default value and PROXY_PREFIX_URL is not set")
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(controller.EnvVarValue(pod.Spec.Containers[humioIdx].Env, "PUBLIC_URL")).Should(Equal(fmt.Sprintf("%s://$(THIS_POD_IP):$(HUMIO_PORT)", protocol)))
				Expect(controller.EnvVarHasKey(pod.Spec.Containers[humioIdx].Env, "PROXY_PREFIX_URL")).To(BeFalse())
			}

			suite.UsingClusterBy(key.Name, "Updating humio cluster path")
			var updatedHumioCluster humiov1alpha1.HumioCluster
			Eventually(func() error {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.Path = "/logs"
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Confirming PROXY_PREFIX_URL have been configured on all pods")
			Eventually(func() bool {
				clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				for _, pod := range clusterPods {
					humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
					if !controller.EnvVarHasKey(pod.Spec.Containers[humioIdx].Env, "PROXY_PREFIX_URL") {
						return false
					}
				}
				return true
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			suite.UsingClusterBy(key.Name, "Confirming PUBLIC_URL and PROXY_PREFIX_URL have been correctly configured")
			clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(controller.EnvVarValue(pod.Spec.Containers[humioIdx].Env, "PUBLIC_URL")).Should(Equal(fmt.Sprintf("%s://$(THIS_POD_IP):$(HUMIO_PORT)/logs", protocol)))
				Expect(controller.EnvVarHasValue(pod.Spec.Containers[humioIdx].Env, "PROXY_PREFIX_URL", "/logs")).To(BeTrue())
			}

			suite.UsingClusterBy(key.Name, "Restarting the cluster in a rolling fashion")
			ensurePodsRollingRestart(ctx, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster), 2, 1)

			suite.UsingClusterBy(key.Name, "Confirming cluster returns to Running state")
			Eventually(func() string {
				clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetPodLabels())

				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioClusterStateRunning))
		})

		It("Should correctly handle custom paths with ingress enabled", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-custom-path-ing-enabled",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.UpdateStrategy = &humiov1alpha1.HumioUpdateStrategy{
				Type: humiov1alpha1.HumioClusterUpdateStrategyRollingUpdate,
			}
			toCreate.Spec.Hostname = "test-cluster.humio.com"
			toCreate.Spec.ESHostname = "test-cluster-es.humio.com"
			toCreate.Spec.Ingress = humiov1alpha1.HumioClusterIngressSpec{
				Enabled:    true,
				Controller: "nginx",
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			suite.UsingClusterBy(key.Name, "Confirming PUBLIC_URL is set to default value and PROXY_PREFIX_URL is not set")
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(controller.EnvVarValue(pod.Spec.Containers[humioIdx].Env, "PUBLIC_URL")).Should(Equal("https://test-cluster.humio.com"))
				Expect(controller.EnvVarHasKey(pod.Spec.Containers[humioIdx].Env, "PROXY_PREFIX_URL")).To(BeFalse())
			}

			suite.UsingClusterBy(key.Name, "Updating humio cluster path")
			var updatedHumioCluster humiov1alpha1.HumioCluster
			Eventually(func() error {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.Path = "/logs"
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Confirming PROXY_PREFIX_URL have been configured on all pods")
			Eventually(func() bool {
				clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				for _, pod := range clusterPods {
					humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
					if !controller.EnvVarHasKey(pod.Spec.Containers[humioIdx].Env, "PROXY_PREFIX_URL") {
						return false
					}
				}
				return true
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			suite.UsingClusterBy(key.Name, "Confirming PUBLIC_URL and PROXY_PREFIX_URL have been correctly configured")
			clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(controller.EnvVarValue(pod.Spec.Containers[humioIdx].Env, "PUBLIC_URL")).Should(Equal("https://test-cluster.humio.com/logs"))
				Expect(controller.EnvVarHasValue(pod.Spec.Containers[humioIdx].Env, "PROXY_PREFIX_URL", "/logs")).To(BeTrue())
			}

			suite.UsingClusterBy(key.Name, "Restarting the cluster in a rolling fashion")
			ensurePodsRollingRestart(ctx, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster), 2, 1)

			suite.UsingClusterBy(key.Name, "Confirming cluster returns to Running state")
			Eventually(func() string {
				clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetPodLabels())

				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioClusterStateRunning))
		})
	})

	// PDF Render Service callback base URL env wiring
	Context("PDF Render Callback Base URL", Label("envtest", "dummy", "real"), func() {
		It("should include PDF_RENDER_SERVICE_CALLBACK_BASE_URL in pods when explicitly set", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humiocluster-pdf-callback-set",
				Namespace: testProcessNamespace,
			}

			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			callback := "https://callback.example.com/base"
			toCreate.Spec.CommonEnvironmentVariables = append(
				toCreate.Spec.CommonEnvironmentVariables,
				corev1.EnvVar{Name: "PDF_RENDER_SERVICE_CALLBACK_BASE_URL", Value: callback},
			)

			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			Expect(clusterPods).NotTo(BeEmpty())
			for _, pod := range clusterPods {
				humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(controller.EnvVarHasValue(pod.Spec.Containers[humioIdx].Env, "PDF_RENDER_SERVICE_CALLBACK_BASE_URL", callback)).To(BeTrue())
			}
		})

		It("should omit PDF_RENDER_SERVICE_CALLBACK_BASE_URL when not provided", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humiocluster-pdf-callback-unset",
				Namespace: testProcessNamespace,
			}

			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)

			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			Expect(clusterPods).NotTo(BeEmpty())
			for _, pod := range clusterPods {
				humioIdx, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(controller.EnvVarHasKey(pod.Spec.Containers[humioIdx].Env, "PDF_RENDER_SERVICE_CALLBACK_BASE_URL")).To(BeFalse())
			}
		})
	})

	Context("Humio Cluster Config Errors", Label("envtest", "dummy", "real"), func() {
		It("Creating cluster with conflicting volume mount name", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-err-volmnt-name",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.ExtraHumioVolumeMounts = []corev1.VolumeMount{
				{
					Name: controller.HumioDataVolumeName,
				},
			}
			ctx := context.Background()
			Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)
			suite.CreateLicenseSecretIfNeeded(ctx, key, k8sClient, toCreate, true)

			var updatedHumioCluster humiov1alpha1.HumioCluster
			suite.UsingClusterBy(key.Name, "should indicate cluster configuration error")
			Eventually(func() string {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil && !k8serrors.IsNotFound(err) {
					Expect(err).Should(Succeed())
				}
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioClusterStateConfigError))

			suite.UsingClusterBy(key.Name, "should describe cluster configuration error")
			Eventually(func() string {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil && !k8serrors.IsNotFound(err) {
					Expect(err).Should(Succeed())
				}
				return updatedHumioCluster.Status.Message
			}, testTimeout, suite.TestInterval).Should(Equal("failed to validate pod spec: extraHumioVolumeMount conflicts with existing name: humio-data"))
		})
		It("Creating cluster with conflicting volume mount mount path", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-err-mount-path",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.ExtraHumioVolumeMounts = []corev1.VolumeMount{
				{
					Name:      "something-unique",
					MountPath: controller.HumioDataPath,
				},
			}
			ctx := context.Background()
			Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)
			suite.CreateLicenseSecretIfNeeded(ctx, key, k8sClient, toCreate, true)

			var updatedHumioCluster humiov1alpha1.HumioCluster
			suite.UsingClusterBy(key.Name, "should indicate cluster configuration error")
			Eventually(func() string {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil && !k8serrors.IsNotFound(err) {
					Expect(err).Should(Succeed())
				}
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioClusterStateConfigError))

			suite.UsingClusterBy(key.Name, "should describe cluster configuration error")
			Eventually(func() string {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil && !k8serrors.IsNotFound(err) {
					Expect(err).Should(Succeed())
				}
				return updatedHumioCluster.Status.Message
			}, testTimeout, suite.TestInterval).Should(Equal("failed to validate pod spec: extraHumioVolumeMount conflicts with existing mount path: /data/humio-data"))
		})
		It("Creating cluster with conflicting volume name", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-err-vol-name",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.ExtraVolumes = []corev1.Volume{
				{
					Name: controller.HumioDataVolumeName,
				},
			}
			ctx := context.Background()
			Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)
			suite.CreateLicenseSecretIfNeeded(ctx, key, k8sClient, toCreate, true)

			var updatedHumioCluster humiov1alpha1.HumioCluster
			suite.UsingClusterBy(key.Name, "should indicate cluster configuration error")
			Eventually(func() string {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil && !k8serrors.IsNotFound(err) {
					Expect(err).Should(Succeed())
				}
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioClusterStateConfigError))

			suite.UsingClusterBy(key.Name, "should describe cluster configuration error")
			Eventually(func() string {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil && !k8serrors.IsNotFound(err) {
					Expect(err).Should(Succeed())
				}
				return updatedHumioCluster.Status.Message
			}, testTimeout, suite.TestInterval).Should(Equal("failed to validate pod spec: extraVolume conflicts with existing name: humio-data"))
		})
		It("Creating cluster with higher replication factor than nodes", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-err-repl-factor",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.TargetReplicationFactor = 2
			toCreate.Spec.NodeCount = ptr.To(int32(1))

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)
			suite.CreateLicenseSecretIfNeeded(ctx, key, k8sClient, toCreate, true)

			var updatedHumioCluster humiov1alpha1.HumioCluster
			suite.UsingClusterBy(key.Name, "should indicate cluster configuration error")
			Eventually(func() string {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil && !k8serrors.IsNotFound(err) {
					Expect(err).Should(Succeed())
				}
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioClusterStateConfigError))

			suite.UsingClusterBy(key.Name, "should describe cluster configuration error")
			Eventually(func() string {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil && !k8serrors.IsNotFound(err) {
					Expect(err).Should(Succeed())
				}
				return updatedHumioCluster.Status.Message
			}, testTimeout, suite.TestInterval).Should(Equal("node count must be equal to or greater than the target replication factor: nodeCount is too low"))
		})
		It("Creating cluster with conflicting storage configuration", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-err-conflict-storage-conf",
				Namespace: testProcessNamespace,
			}
			toCreate := &humiov1alpha1.HumioCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioClusterSpec{
					HumioNodeConfig: humiov1alpha1.HumioNodeConfig{
						NodeCount: ptr.To(int32(3)),
						DataVolumeSource: corev1.VolumeSource{
							EmptyDir: &corev1.EmptyDirVolumeSource{},
						},
						DataVolumePersistentVolumeClaimSpecTemplate: corev1.PersistentVolumeClaimSpec{
							AccessModes: []corev1.PersistentVolumeAccessMode{
								corev1.ReadWriteOnce,
							},
							Resources: corev1.VolumeResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceStorage: *resource.NewQuantity(10*1024*1024*1024, resource.BinarySI),
								},
							},
						},
					},
				},
			}
			ctx := context.Background()
			Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			var updatedHumioCluster humiov1alpha1.HumioCluster
			suite.UsingClusterBy(key.Name, "should indicate cluster configuration error")
			Eventually(func() string {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil && !k8serrors.IsNotFound(err) {
					Expect(err).Should(Succeed())
				}
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioClusterStateConfigError))

			suite.UsingClusterBy(key.Name, "should describe cluster configuration error")
			Eventually(func() string {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil && !k8serrors.IsNotFound(err) {
					Expect(err).Should(Succeed())
				}
				return updatedHumioCluster.Status.Message
			}, testTimeout, suite.TestInterval).Should(Equal("conflicting storage configuration provided: exactly one of dataVolumeSource and dataVolumePersistentVolumeClaimSpecTemplate must be set"))
		})
		It("Creating cluster with conflicting storage configuration", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-err-no-storage-conf",
				Namespace: testProcessNamespace,
			}
			toCreate := &humiov1alpha1.HumioCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioClusterSpec{
					HumioNodeConfig: humiov1alpha1.HumioNodeConfig{NodeCount: ptr.To(int32(3))},
				},
			}
			ctx := context.Background()
			Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			var updatedHumioCluster humiov1alpha1.HumioCluster
			suite.UsingClusterBy(key.Name, "should indicate cluster configuration error")
			Eventually(func() string {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil && !k8serrors.IsNotFound(err) {
					Expect(err).Should(Succeed())
				}
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioClusterStateConfigError))

			suite.UsingClusterBy(key.Name, "should describe cluster configuration error")
			Eventually(func() string {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil && !k8serrors.IsNotFound(err) {
					Expect(err).Should(Succeed())
				}
				return updatedHumioCluster.Status.Message
			}, testTimeout, suite.TestInterval).Should(Equal("no storage configuration provided: exactly one of dataVolumeSource and dataVolumePersistentVolumeClaimSpecTemplate must be set"))
		})
	})

	Context("Humio Cluster Without TLS for Ingress", Label("envtest", "dummy", "real"), func() {
		It("Creating cluster without TLS for ingress", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-without-tls-ingress",
				Namespace: testProcessNamespace,
			}
			tlsDisabled := false
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.Ingress.Enabled = true
			toCreate.Spec.Ingress.Controller = "nginx"
			toCreate.Spec.Ingress.TLS = &tlsDisabled
			toCreate.Spec.Hostname = "example.humio.com"
			toCreate.Spec.ESHostname = "es-example.humio.com"

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			suite.UsingClusterBy(key.Name, "Confirming ingress objects do not have TLS configured")
			var ingresses []networkingv1.Ingress
			Eventually(func() ([]networkingv1.Ingress, error) {
				return kubernetes.ListIngresses(ctx, k8sClient, toCreate.Namespace, kubernetes.MatchingLabelsForHumio(toCreate.Name))
			}, testTimeout, suite.TestInterval).Should(HaveLen(4))

			ingresses, _ = kubernetes.ListIngresses(ctx, k8sClient, toCreate.Namespace, kubernetes.MatchingLabelsForHumio(toCreate.Name))
			for _, ingress := range ingresses {
				Expect(ingress.Spec.TLS).To(BeNil())
			}
		})
	})

	Context("Humio Cluster with additional hostnames for TLS", Label("dummy", "real"), func() {
		It("Creating cluster with additional hostnames for TLS", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-tls-additional-hostnames",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			if !helpers.TLSEnabled(toCreate) {
				return
			}
			toCreate.Spec.TLS = &humiov1alpha1.HumioClusterTLSSpec{
				Enabled: helpers.BoolPtr(true),
				ExtraHostnames: []string{
					"something.additional",
					"yet.another.something.additional",
				},
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			suite.UsingClusterBy(key.Name, "Confirming certificate objects contain the additional hostnames")

			Eventually(func() ([]cmapi.Certificate, error) {
				return kubernetes.ListCertificates(ctx, k8sClient, toCreate.Namespace, kubernetes.MatchingLabelsForHumio(toCreate.Name))
			}, testTimeout, suite.TestInterval).Should(HaveLen(2))

			var certificates []cmapi.Certificate
			certificates, err = kubernetes.ListCertificates(ctx, k8sClient, toCreate.Namespace, kubernetes.MatchingLabelsForHumio(toCreate.Name))
			Expect(err).To(Succeed())
			for _, certificate := range certificates {
				Expect(certificate.Spec.DNSNames).Should(ContainElements(toCreate.Spec.TLS.ExtraHostnames))
			}
		})
	})

	Context("Humio Cluster Ingress", Label("envtest", "dummy", "real"), func() {
		It("Should correctly handle ingress when toggling both ESHostname and Hostname on/off", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-ingress-hostname",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.Hostname = ""
			toCreate.Spec.ESHostname = ""
			toCreate.Spec.Ingress = humiov1alpha1.HumioClusterIngressSpec{
				Enabled:    true,
				Controller: "nginx",
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully without any Hostnames defined")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateConfigError, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			suite.UsingClusterBy(key.Name, "Confirming we did not create any ingresses")
			var foundIngressList []networkingv1.Ingress
			Eventually(func() []networkingv1.Ingress {
				foundIngressList, _ = kubernetes.ListIngresses(ctx, k8sClient, key.Namespace, kubernetes.MatchingLabelsForHumio(toCreate.Name))
				return foundIngressList
			}, testTimeout, suite.TestInterval).Should(BeEmpty())

			suite.UsingClusterBy(key.Name, "Setting the Hostname")
			var updatedHumioCluster humiov1alpha1.HumioCluster
			hostname := "test-cluster.humio.com"
			Eventually(func() error {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.Hostname = hostname
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.SimulateHumioBootstrapTokenCreatingSecretAndUpdatingStatus(ctx, key, k8sClient, testTimeout, &updatedHumioCluster)

			suite.UsingClusterBy(key.Name, "Confirming we only created ingresses with expected hostname")
			foundIngressList = []networkingv1.Ingress{}
			Eventually(func() []networkingv1.Ingress {
				foundIngressList, _ = kubernetes.ListIngresses(ctx, k8sClient, key.Namespace, kubernetes.MatchingLabelsForHumio(toCreate.Name))
				return foundIngressList
			}, testTimeout, suite.TestInterval).Should(HaveLen(3))
			foundIngressList, _ = kubernetes.ListIngresses(ctx, k8sClient, toCreate.Namespace, kubernetes.MatchingLabelsForHumio(toCreate.Name))
			for _, ingress := range foundIngressList {
				for _, rule := range ingress.Spec.Rules {
					Expect(rule.Host).To(Equal(updatedHumioCluster.Spec.Hostname))
				}
			}

			suite.UsingClusterBy(key.Name, "Setting the ESHostname")
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			esHostname := "test-cluster-es.humio.com"
			Eventually(func() error {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.ESHostname = esHostname
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Confirming ingresses for ES Hostname gets created")
			Eventually(func() []networkingv1.Ingress {
				foundIngressList, _ = kubernetes.ListIngresses(ctx, k8sClient, key.Namespace, kubernetes.MatchingLabelsForHumio(toCreate.Name))
				return foundIngressList
			}, testTimeout, suite.TestInterval).Should(HaveLen(4))

			var ingressHostnames []string
			for _, ingress := range foundIngressList {
				for _, rule := range ingress.Spec.Rules {
					ingressHostnames = append(ingressHostnames, rule.Host)
				}
			}
			Expect(ingressHostnames).To(ContainElement(esHostname))

			suite.UsingClusterBy(key.Name, "Removing the ESHostname")
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.ESHostname = ""
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Confirming ingresses for ES Hostname gets removed")
			Eventually(func() []networkingv1.Ingress {
				foundIngressList, _ = kubernetes.ListIngresses(ctx, k8sClient, key.Namespace, kubernetes.MatchingLabelsForHumio(toCreate.Name))
				return foundIngressList
			}, testTimeout, suite.TestInterval).Should(HaveLen(3))

			ingressHostnames = []string{}
			for _, ingress := range foundIngressList {
				for _, rule := range ingress.Spec.Rules {
					ingressHostnames = append(ingressHostnames, rule.Host)
				}
			}
			Expect(ingressHostnames).ToNot(ContainElement(esHostname))

			suite.UsingClusterBy(key.Name, "Creating the hostname secret")
			secretKeyRef := &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{
					Name: "hostname",
				},
				Key: "humio-hostname",
			}
			updatedHostname := "test-cluster-hostname-ref.humio.com"
			hostnameSecret := corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      secretKeyRef.Name,
					Namespace: key.Namespace,
				},
				StringData: map[string]string{secretKeyRef.Key: updatedHostname},
				Type:       corev1.SecretTypeOpaque,
			}
			Expect(k8sClient.Create(ctx, &hostnameSecret)).To(Succeed())

			suite.UsingClusterBy(key.Name, "Setting the HostnameSource")
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.Hostname = ""
				updatedHumioCluster.Spec.HostnameSource.SecretKeyRef = secretKeyRef
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Confirming we only created ingresses with expected hostname")
			foundIngressList = []networkingv1.Ingress{}
			Eventually(func() []networkingv1.Ingress {
				foundIngressList, _ = kubernetes.ListIngresses(ctx, k8sClient, key.Namespace, kubernetes.MatchingLabelsForHumio(toCreate.Name))
				return foundIngressList
			}, testTimeout, suite.TestInterval).Should(HaveLen(3))
			Eventually(func() string {
				ingressHosts := make(map[string]interface{})
				foundIngressList, _ = kubernetes.ListIngresses(ctx, k8sClient, toCreate.Namespace, kubernetes.MatchingLabelsForHumio(toCreate.Name))
				for _, ingress := range foundIngressList {
					for _, rule := range ingress.Spec.Rules {
						ingressHosts[rule.Host] = nil
					}
				}
				if len(ingressHosts) == 1 {
					for k := range ingressHosts {
						return k
					}
				}
				return fmt.Sprintf("%#v", ingressHosts)
			}, testTimeout, suite.TestInterval).Should(Equal(updatedHostname))

			suite.UsingClusterBy(key.Name, "Removing the HostnameSource")
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.HostnameSource.SecretKeyRef = nil
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Deleting the hostname secret")
			Expect(k8sClient.Delete(ctx, &hostnameSecret)).To(Succeed())

			suite.UsingClusterBy(key.Name, "Creating the es hostname secret")
			secretKeyRef = &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{
					Name: "es-hostname",
				},
				Key: "humio-es-hostname",
			}
			updatedESHostname := "test-cluster-es-hostname-ref.humio.com"
			esHostnameSecret := corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      secretKeyRef.Name,
					Namespace: key.Namespace,
				},
				StringData: map[string]string{secretKeyRef.Key: updatedESHostname},
				Type:       corev1.SecretTypeOpaque,
			}
			Expect(k8sClient.Create(ctx, &esHostnameSecret)).To(Succeed())

			suite.UsingClusterBy(key.Name, "Setting the ESHostnameSource")
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.ESHostname = ""
				updatedHumioCluster.Spec.ESHostnameSource.SecretKeyRef = secretKeyRef
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Confirming we only created ingresses with expected es hostname")
			foundIngressList = []networkingv1.Ingress{}
			Eventually(func() []networkingv1.Ingress {
				foundIngressList, _ = kubernetes.ListIngresses(ctx, k8sClient, key.Namespace, kubernetes.MatchingLabelsForHumio(toCreate.Name))
				return foundIngressList
			}, testTimeout, suite.TestInterval).Should(HaveLen(1))
			Eventually(func() string {
				ingressHosts := make(map[string]interface{})
				foundIngressList, _ = kubernetes.ListIngresses(ctx, k8sClient, toCreate.Namespace, kubernetes.MatchingLabelsForHumio(toCreate.Name))
				for _, ingress := range foundIngressList {
					for _, rule := range ingress.Spec.Rules {
						ingressHosts[rule.Host] = nil
					}
				}
				if len(ingressHosts) == 1 {
					for k := range ingressHosts {
						return k
					}
				}
				return fmt.Sprintf("%#v", ingressHosts)
			}, testTimeout, suite.TestInterval).Should(Equal(updatedESHostname))

			suite.UsingClusterBy(key.Name, "Removing the ESHostnameSource")
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil && !k8serrors.IsNotFound(err) {
					Expect(err).Should(Succeed())
				}
				updatedHumioCluster.Spec.ESHostnameSource.SecretKeyRef = nil
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Deleting the es hostname secret")
			Expect(k8sClient.Delete(ctx, &esHostnameSecret)).To(Succeed())
		})
	})

	Context("Humio Cluster with non-existent custom service accounts", Label("envtest", "dummy", "real"), func() {
		It("Should correctly handle non-existent humio service account by marking cluster as ConfigError", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-err-humio-service-account",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.HumioServiceAccountName = "non-existent-humio-service-account"

			suite.UsingClusterBy(key.Name, "Creating cluster with non-existent service accounts")
			ctx := context.Background()
			Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			Eventually(func() string {
				var cluster humiov1alpha1.HumioCluster
				err := k8sClient.Get(ctx, key, &cluster)
				if err != nil && !k8serrors.IsNotFound(err) {
					Expect(err).Should(Succeed())
				}
				return cluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateConfigError))

			By("Verifying Ready condition reflects the error")
			Eventually(func() bool {
				var cluster humiov1alpha1.HumioCluster
				if err := k8sClient.Get(ctx, key, &cluster); err != nil {
					return false
				}
				readyCondition := meta.FindStatusCondition(cluster.Status.Conditions,
					humiov1alpha1.ClusterConditionTypeReady)
				return readyCondition != nil &&
					readyCondition.Status == metav1.ConditionFalse &&
					readyCondition.Reason == humiov1alpha1.ClusterReasonConfigError
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})
		It("Should correctly handle non-existent init service account by marking cluster as ConfigError", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-err-init-service-account",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.HumioServiceAccountName = "non-existent-init-service-account"

			suite.UsingClusterBy(key.Name, "Creating cluster with non-existent service accounts")
			ctx := context.Background()
			Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			Eventually(func() string {
				var cluster humiov1alpha1.HumioCluster
				err := k8sClient.Get(ctx, key, &cluster)
				if err != nil && !k8serrors.IsNotFound(err) {
					Expect(err).Should(Succeed())
				}
				return cluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateConfigError))
		})
		It("Should correctly handle non-existent auth service account by marking cluster as ConfigError", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-err-auth-service-account",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.HumioServiceAccountName = "non-existent-auth-service-account"

			suite.UsingClusterBy(key.Name, "Creating cluster with non-existent service accounts")
			ctx := context.Background()
			Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			Eventually(func() string {
				var cluster humiov1alpha1.HumioCluster
				err := k8sClient.Get(ctx, key, &cluster)
				if err != nil && !k8serrors.IsNotFound(err) {
					Expect(err).Should(Succeed())
				}
				return cluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateConfigError))
		})
	})

	Context("Humio Cluster With Custom Service Accounts", Label("envtest", "dummy", "real"), func() {
		It("Creating cluster with custom service accounts", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-custom-service-accounts",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.InitServiceAccountName = "init-custom-service-account"
			toCreate.Spec.HumioServiceAccountName = "humio-custom-service-account"

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			suite.UsingClusterBy(key.Name, "Confirming init container is using the correct service account")
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				humioIdx, _ := kubernetes.GetInitContainerIndexByName(pod, controller.InitContainerName)
				var serviceAccountSecretVolumeName string
				for _, volumeMount := range pod.Spec.InitContainers[humioIdx].VolumeMounts {
					if volumeMount.MountPath == "/var/run/secrets/kubernetes.io/serviceaccount" {
						serviceAccountSecretVolumeName = volumeMount.Name
					}
				}
				Expect(serviceAccountSecretVolumeName).To(Not(BeEmpty()))
				for _, volume := range pod.Spec.Volumes {
					if volume.Name == serviceAccountSecretVolumeName {
						secret, err := kubernetes.GetSecret(ctx, k8sClient, volume.Secret.SecretName, key.Namespace)
						Expect(err).ShouldNot(HaveOccurred())
						Expect(secret.Annotations[corev1.ServiceAccountNameKey]).To(Equal(toCreate.Spec.InitServiceAccountName))
					}
				}
			}
			suite.UsingClusterBy(key.Name, "Confirming humio pod is using the correct service account")
			for _, pod := range clusterPods {
				Expect(pod.Spec.ServiceAccountName).To(Equal(toCreate.Spec.HumioServiceAccountName))
			}
		})

		It("Creating cluster with custom service accounts sharing the same name", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-custom-sa-same-name",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.InitServiceAccountName = "custom-service-account"
			toCreate.Spec.HumioServiceAccountName = "custom-service-account"

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			suite.UsingClusterBy(key.Name, "Confirming init container is using the correct service account")
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				humioIdx, _ := kubernetes.GetInitContainerIndexByName(pod, controller.InitContainerName)
				var serviceAccountSecretVolumeName string
				for _, volumeMount := range pod.Spec.InitContainers[humioIdx].VolumeMounts {
					if volumeMount.MountPath == "/var/run/secrets/kubernetes.io/serviceaccount" {
						serviceAccountSecretVolumeName = volumeMount.Name
					}
				}
				Expect(serviceAccountSecretVolumeName).To(Not(BeEmpty()))
				for _, volume := range pod.Spec.Volumes {
					if volume.Name == serviceAccountSecretVolumeName {
						secret, err := kubernetes.GetSecret(ctx, k8sClient, volume.Secret.SecretName, key.Namespace)
						Expect(err).ShouldNot(HaveOccurred())
						Expect(secret.Annotations[corev1.ServiceAccountNameKey]).To(Equal(toCreate.Spec.InitServiceAccountName))
					}
				}
			}
			suite.UsingClusterBy(key.Name, "Confirming humio pod is using the correct service account")
			for _, pod := range clusterPods {
				Expect(pod.Spec.ServiceAccountName).To(Equal(toCreate.Spec.HumioServiceAccountName))
			}
		})
	})

	Context("Humio Cluster With Service Annotations", Label("envtest", "dummy", "real"), func() {
		It("Creating cluster with custom service annotations", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-custom-svc-annotations",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.HumioServiceAnnotations = map[string]string{
				"service.beta.kubernetes.io/aws-load-balancer-type":                              "nlb",
				"service.beta.kubernetes.io/aws-load-balancer-cross-zone-load-balancing-enabled": "false",
				"service.beta.kubernetes.io/aws-load-balancer-ssl-cert":                          "arn:aws:acm:region:account:certificate/123456789012-1234-1234-1234-12345678",
				"service.beta.kubernetes.io/aws-load-balancer-backend-protocol":                  "ssl",
				"service.beta.kubernetes.io/aws-load-balancer-ssl-ports":                         "443",
				"service.beta.kubernetes.io/aws-load-balancer-internal":                          "0.0.0.0/0",
			}
			toCreate.Spec.HumioServiceAnnotations = map[string]string{
				"custom": "annotation",
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			suite.UsingClusterBy(key.Name, "Confirming service was created using the correct annotations")
			svc, err := kubernetes.GetService(ctx, k8sClient, toCreate.Name, toCreate.Namespace)
			Expect(err).ToNot(HaveOccurred())
			for k, v := range toCreate.Spec.HumioServiceAnnotations {
				Expect(svc.Annotations).To(HaveKeyWithValue(k, v))
			}

			suite.UsingClusterBy(key.Name, "Confirming the headless service was created using the correct annotations")
			headlessSvc, err := kubernetes.GetService(ctx, k8sClient, toCreate.Name, toCreate.Namespace)
			Expect(err).ToNot(HaveOccurred())
			for k, v := range toCreate.Spec.HumioHeadlessServiceAnnotations {
				Expect(headlessSvc.Annotations).To(HaveKeyWithValue(k, v))
			}
		})
	})

	Context("Humio Cluster With Custom Tolerations", Label("envtest", "dummy", "real"), func() {
		It("Creating cluster with custom tolerations", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-custom-tolerations",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.Tolerations = []corev1.Toleration{
				{
					Key:      "key",
					Operator: corev1.TolerationOpEqual,
					Value:    "value",
					Effect:   corev1.TaintEffectNoSchedule,
				},
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			suite.UsingClusterBy(key.Name, "Confirming the humio pods use the requested tolerations")
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				Expect(pod.Spec.Tolerations).To(ContainElement(toCreate.Spec.Tolerations[0]))
			}
		})
	})

	Context("Humio Cluster With Custom Topology Spread Constraints", Label("envtest", "dummy", "real"), func() {
		It("Creating cluster with custom Topology Spread Constraints", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-custom-tsc",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.TopologySpreadConstraints = []corev1.TopologySpreadConstraint{
				{
					MaxSkew:           2,
					TopologyKey:       "topology.kubernetes.io/zone",
					WhenUnsatisfiable: corev1.ScheduleAnyway,
				},
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			suite.UsingClusterBy(key.Name, "Confirming the humio pods use the requested topology spread constraint")
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				Expect(pod.Spec.TopologySpreadConstraints).To(ContainElement(toCreate.Spec.TopologySpreadConstraints[0]))
			}
		})
	})

	Context("Humio Cluster With Custom Priority Class Name", Label("envtest", "dummy", "real"), func() {
		It("Creating cluster with custom Priority Class Name", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-custom-pcn",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.PriorityClassName = key.Name

			ctx := context.Background()
			suite.UsingClusterBy(key.Name, "Creating a priority class")
			priorityClass := &schedulingv1.PriorityClass{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
			}
			Expect(k8sClient.Create(ctx, priorityClass)).To(Succeed())

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			suite.UsingClusterBy(key.Name, "Confirming the humio pods use the requested priority class name")
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				Expect(pod.Spec.PriorityClassName).To(Equal(toCreate.Spec.PriorityClassName))
			}

			Expect(k8sClient.Delete(context.TODO(), priorityClass)).To(Succeed())

			Eventually(func() bool {
				return k8serrors.IsNotFound(k8sClient.Get(
					context.TODO(),
					types.NamespacedName{
						Namespace: priorityClass.Namespace,
						Name:      priorityClass.Name,
					},
					priorityClass),
				)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})
	})

	Context("Humio Cluster With Service Labels", Label("envtest", "dummy", "real"), func() {
		It("Creating cluster with custom service labels", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-custom-svc-labels",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.HumioServiceLabels = map[string]string{
				"mirror.linkerd.io/exported": "true",
			}
			toCreate.Spec.HumioHeadlessServiceLabels = map[string]string{
				"custom": "label",
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			suite.UsingClusterBy(key.Name, "Confirming service was created using the correct annotations")
			svc, err := kubernetes.GetService(ctx, k8sClient, toCreate.Name, toCreate.Namespace)
			Expect(err).ToNot(HaveOccurred())
			for k, v := range toCreate.Spec.HumioServiceLabels {
				Expect(svc.Labels).To(HaveKeyWithValue(k, v))
			}

			suite.UsingClusterBy(key.Name, "Confirming the headless service was created using the correct labels")
			headlessSvc, err := kubernetes.GetService(ctx, k8sClient, fmt.Sprintf("%s-headless", toCreate.Name), toCreate.Namespace)
			Expect(err).ToNot(HaveOccurred())
			for k, v := range toCreate.Spec.HumioHeadlessServiceLabels {
				Expect(headlessSvc.Labels).To(HaveKeyWithValue(k, v))
			}
		})
	})

	Context("Humio Cluster with shared process namespace and sidecars", Label("envtest", "dummy", "real"), func() {
		It("Creating cluster without shared process namespace and sidecar", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-custom-sidecars",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.SidecarContainers = nil

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			suite.UsingClusterBy(key.Name, "Confirming the humio pods are not using shared process namespace nor additional sidecars")
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				if pod.Spec.ShareProcessNamespace != nil {
					Expect(*pod.Spec.ShareProcessNamespace).To(BeFalse())
				}
				Expect(pod.Spec.Containers).Should(HaveLen(1))
			}

			suite.UsingClusterBy(key.Name, "Enabling shared process namespace and sidecars")
			var updatedHumioCluster humiov1alpha1.HumioCluster
			Eventually(func() error {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}

				updatedHumioCluster.Spec.ShareProcessNamespace = helpers.BoolPtr(true)
				tmpVolumeName := "tmp"
				updatedHumioCluster.Spec.ExtraVolumes = []corev1.Volume{
					{
						Name:         tmpVolumeName,
						VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
					},
				}
				updatedHumioCluster.Spec.SidecarContainers = []corev1.Container{
					{
						Name:    "jmap",
						Image:   versions.DefaultHumioImageVersion(),
						Command: []string{"/bin/sh"},
						Args:    []string{"-c", "HUMIO_PID=$(ps -e | grep java | awk '{print $1'}); while :; do sleep 30 ; jmap -histo:live $HUMIO_PID | head -n203 ; done"},
						VolumeMounts: []corev1.VolumeMount{
							{
								Name:      tmpVolumeName,
								MountPath: "/tmp",
								ReadOnly:  false,
							},
						},
						SecurityContext: &corev1.SecurityContext{
							Capabilities: &corev1.Capabilities{
								Drop: []corev1.Capability{
									"ALL",
								},
							},
							Privileged:               helpers.BoolPtr(false),
							RunAsUser:                helpers.Int64Ptr(65534),
							RunAsNonRoot:             helpers.BoolPtr(true),
							ReadOnlyRootFilesystem:   helpers.BoolPtr(true),
							AllowPrivilegeEscalation: helpers.BoolPtr(false),
						},
					},
				}

				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Confirming the humio pods use shared process namespace")
			Eventually(func() bool {
				clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				for _, pod := range clusterPods {
					if pod.Spec.ShareProcessNamespace != nil {
						return *pod.Spec.ShareProcessNamespace
					}
				}
				return false
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			suite.UsingClusterBy(key.Name, "Confirming pods contain the new sidecar")
			Eventually(func() string {
				clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				for _, pod := range clusterPods {
					for _, container := range pod.Spec.Containers {
						if container.Name == controller.HumioContainerName {
							continue
						}
						return container.Name
					}
				}
				return ""
			}, testTimeout, suite.TestInterval).Should(Equal("jmap"))
		})
	})

	Context("Humio Cluster with extra init containers", Label("envtest", "dummy", "real"), func() {
		It("Should correctly add extra init containers to pods", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-extra-init",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.ExtraInitContainers = nil

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			suite.UsingClusterBy(key.Name, "Confirming pods do not have extra init containers")
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				for _, initContainer := range pod.Spec.InitContainers {
					Expect(initContainer.Name).ToNot(Equal("custom-init"))
				}
			}

			suite.UsingClusterBy(key.Name, "Adding extra init containers")
			var updatedHumioCluster humiov1alpha1.HumioCluster
			Eventually(func() error {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}

				updatedHumioCluster.Spec.ExtraInitContainers = []corev1.Container{
					{
						Name:    "custom-init",
						Image:   versions.DefaultHumioImageVersion(),
						Command: []string{"/bin/sh"},
						Args:    []string{"-c", "echo custom-init-done"},
						SecurityContext: &corev1.SecurityContext{
							Capabilities: &corev1.Capabilities{
								Drop: []corev1.Capability{
									"ALL",
								},
							},
							Privileged:               helpers.BoolPtr(false),
							RunAsUser:                helpers.Int64Ptr(65534),
							RunAsNonRoot:             helpers.BoolPtr(true),
							ReadOnlyRootFilesystem:   helpers.BoolPtr(true),
							AllowPrivilegeEscalation: helpers.BoolPtr(false),
						},
					},
				}

				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Confirming pods contain the extra init container")
			Eventually(func() string {
				clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				for _, pod := range clusterPods {
					for _, initContainer := range pod.Spec.InitContainers {
						if initContainer.Name == "custom-init" {
							return initContainer.Name
						}
					}
				}
				return ""
			}, testTimeout, suite.TestInterval).Should(Equal("custom-init"))
		})
	})

	Context("Humio Cluster with extra init containers per node pool", Label("envtest", "dummy", "real"), func() {
		It("Should correctly add extra init containers to node pool pods", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-np-extra-init",
				Namespace: testProcessNamespace,
			}
			toCreate := constructBasicMultiNodePoolHumioCluster(key, 1)
			toCreate.Spec.NodePools[0].ExtraInitContainers = []corev1.Container{
				{
					Name:    "np-custom-init",
					Image:   versions.DefaultHumioImageVersion(),
					Command: []string{"/bin/sh"},
					Args:    []string{"-c", "echo np-custom-init-done"},
					SecurityContext: &corev1.SecurityContext{
						Capabilities: &corev1.Capabilities{
							Drop: []corev1.Capability{
								"ALL",
							},
						},
						Privileged:               helpers.BoolPtr(false),
						RunAsUser:                helpers.Int64Ptr(65534),
						RunAsNonRoot:             helpers.BoolPtr(true),
						ReadOnlyRootFilesystem:   helpers.BoolPtr(true),
						AllowPrivilegeEscalation: helpers.BoolPtr(false),
					},
				},
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			createAndBootstrapMultiNodePoolCluster(ctx, k8sClient, testHumioClient, toCreate)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			suite.UsingClusterBy(key.Name, "Confirming node pool pods contain the extra init container")
			Eventually(func() string {
				clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioNodePool(toCreate, &toCreate.Spec.NodePools[0]).GetPodLabels())
				for _, pod := range clusterPods {
					for _, initContainer := range pod.Spec.InitContainers {
						if initContainer.Name == "np-custom-init" {
							return initContainer.Name
						}
					}
				}
				return ""
			}, testTimeout, suite.TestInterval).Should(Equal("np-custom-init"))

			suite.UsingClusterBy(key.Name, "Confirming main cluster pods do not contain the node pool extra init container")
			Consistently(func() bool {
				mainClusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				for _, pod := range mainClusterPods {
					for _, initContainer := range pod.Spec.InitContainers {
						if initContainer.Name == "np-custom-init" {
							return false
						}
					}
				}
				return true
			}, 10*time.Second, suite.TestInterval).Should(BeTrue())
		})
	})

	Context("Humio Cluster with container lifecycle", Label("envtest", "dummy", "real"), func() {
		It("Creating cluster without lifecycle and then adding preStop hook", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-lifecycle",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.ContainerLifecycle = nil

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			suite.UsingClusterBy(key.Name, "Confirming the humio container has no lifecycle set")
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				for _, container := range pod.Spec.Containers {
					if container.Name == controller.HumioContainerName {
						Expect(container.Lifecycle).To(BeNil())
					}
				}
			}

			suite.UsingClusterBy(key.Name, "Adding a preStop lifecycle hook")
			var updatedHumioCluster humiov1alpha1.HumioCluster
			Eventually(func() error {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}

				updatedHumioCluster.Spec.ContainerLifecycle = &corev1.Lifecycle{
					PreStop: &corev1.LifecycleHandler{
						Exec: &corev1.ExecAction{
							Command: []string{"/bin/sh", "-c", "sleep 15"},
						},
					},
				}

				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Confirming the humio container has the preStop lifecycle hook")
			Eventually(func() []string {
				clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				for _, pod := range clusterPods {
					for _, container := range pod.Spec.Containers {
						if container.Name == controller.HumioContainerName && container.Lifecycle != nil && container.Lifecycle.PreStop != nil && container.Lifecycle.PreStop.Exec != nil {
							return container.Lifecycle.PreStop.Exec.Command
						}
					}
				}
				return nil
			}, testTimeout, suite.TestInterval).Should(Equal([]string{"/bin/sh", "-c", "sleep 15"}))
		})
	})

	Context("Humio Cluster with container lifecycle per node pool", Label("envtest", "dummy", "real"), func() {
		It("Should correctly apply lifecycle to node pool pods", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-np-lifecycle",
				Namespace: testProcessNamespace,
			}
			toCreate := constructBasicMultiNodePoolHumioCluster(key, 1)
			toCreate.Spec.NodePools[0].ContainerLifecycle = &corev1.Lifecycle{
				PreStop: &corev1.LifecycleHandler{
					Exec: &corev1.ExecAction{
						Command: []string{"/bin/sh", "-c", "sleep 10"},
					},
				},
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			createAndBootstrapMultiNodePoolCluster(ctx, k8sClient, testHumioClient, toCreate)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			suite.UsingClusterBy(key.Name, "Confirming node pool pods have the preStop lifecycle hook")
			Eventually(func() []string {
				clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioNodePool(toCreate, &toCreate.Spec.NodePools[0]).GetPodLabels())
				for _, pod := range clusterPods {
					for _, container := range pod.Spec.Containers {
						if container.Name == controller.HumioContainerName && container.Lifecycle != nil && container.Lifecycle.PreStop != nil && container.Lifecycle.PreStop.Exec != nil {
							return container.Lifecycle.PreStop.Exec.Command
						}
					}
				}
				return nil
			}, testTimeout, suite.TestInterval).Should(Equal([]string{"/bin/sh", "-c", "sleep 10"}))

			suite.UsingClusterBy(key.Name, "Confirming main cluster pods do not have the lifecycle hook")
			Consistently(func() bool {
				mainClusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				for _, pod := range mainClusterPods {
					for _, container := range pod.Spec.Containers {
						if container.Name == controller.HumioContainerName && container.Lifecycle != nil {
							return false
						}
					}
				}
				return true
			}, 10*time.Second, suite.TestInterval).Should(BeTrue())
		})
	})

	Context("Humio Cluster pod termination grace period", Label("envtest", "dummy", "real"), func() {
		It("Should validate default configuration", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-grace-default",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.TerminationGracePeriodSeconds = nil

			suite.UsingClusterBy(key.Name, "Creating Humio cluster without a termination grace period set")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			suite.UsingClusterBy(key.Name, "Validating pod is created with the default grace period")
			Eventually(func() int64 {
				clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				_ = suite.MarkPodsAsRunningIfUsingEnvtest(ctx, k8sClient, clusterPods, key.Name)

				for _, pod := range clusterPods {
					if pod.Spec.TerminationGracePeriodSeconds != nil {
						return *pod.Spec.TerminationGracePeriodSeconds
					}
				}
				return 0
			}, testTimeout, suite.TestInterval).Should(BeEquivalentTo(300))

			suite.UsingClusterBy(key.Name, "Overriding termination grace period")
			var updatedHumioCluster humiov1alpha1.HumioCluster
			Eventually(func() error {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.TerminationGracePeriodSeconds = helpers.Int64Ptr(120)
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Validating pod is recreated using the explicitly defined grace period")
			Eventually(func() int64 {
				clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				for _, pod := range clusterPods {
					if pod.Spec.TerminationGracePeriodSeconds != nil {
						return *pod.Spec.TerminationGracePeriodSeconds
					}
				}
				return 0
			}, testTimeout, suite.TestInterval).Should(BeEquivalentTo(120))
		})
	})

	Context("Humio Cluster install license", Label("envtest", "dummy", "real"), func() {
		It("Should fail when no license is present", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-no-license",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, false)
			toCreate.Spec.License = humiov1alpha1.HumioClusterLicenseSpec{}
			ctx := context.Background()
			Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			Eventually(func() string {
				var cluster humiov1alpha1.HumioCluster
				err := k8sClient.Get(ctx, key, &cluster)
				if err != nil && !k8serrors.IsNotFound(err) {
					Expect(err).Should(Succeed())
				}
				return cluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo("ConfigError"))

			// TODO: set a valid license
			// TODO: confirm cluster enters running
		})
		It("Should successfully install a license", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-license",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully with a license secret")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			secretName := fmt.Sprintf("%s-license", key.Name)
			secretKey := "license"
			var updatedHumioCluster humiov1alpha1.HumioCluster

			suite.UsingClusterBy(key.Name, "Updating the HumioCluster to add broken reference to license")
			Eventually(func() error {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.License.SecretKeyRef = &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: fmt.Sprintf("%s-wrong", secretName),
					},
					Key: secretKey,
				}
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Should indicate cluster configuration error due to missing license secret")
			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioClusterStateConfigError))

			suite.UsingClusterBy(key.Name, "Updating the HumioCluster to add a valid license")
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.License.SecretKeyRef = &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: secretName,
					},
					Key: secretKey,
				}
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Should indicate cluster is no longer in a configuration error state")
			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioClusterStateRunning))

			suite.UsingClusterBy(key.Name, "Ensuring the license is updated")
			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.LicenseStatus.Type
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo("onprem"))

			suite.UsingClusterBy(key.Name, "Updating the license secret to remove the key")
			var licenseSecret corev1.Secret
			Eventually(func() error {
				return k8sClient.Get(ctx, types.NamespacedName{
					Namespace: key.Namespace,
					Name:      secretName,
				}, &licenseSecret)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Expect(k8sClient.Delete(ctx, &licenseSecret)).To(Succeed())

			licenseSecretMissingKey := corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      secretName,
					Namespace: key.Namespace,
				},
				StringData: map[string]string{},
				Type:       corev1.SecretTypeOpaque,
			}
			Expect(k8sClient.Create(ctx, &licenseSecretMissingKey)).To(Succeed())

			suite.UsingClusterBy(key.Name, "Should indicate cluster configuration error due to missing license secret key")
			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioClusterStateConfigError))
		})
	})

	Context("Humio Cluster state adjustment", Label("envtest", "dummy", "real"), func() {
		It("Should successfully set proper state", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-state",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			suite.UsingClusterBy(key.Name, "Ensuring the state is Running")
			var updatedHumioCluster humiov1alpha1.HumioCluster
			Eventually(func() string {
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioClusterStateRunning))

			suite.UsingClusterBy(key.Name, "Updating the HumioCluster to ConfigError state")
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Status.State = humiov1alpha1.HumioClusterStateConfigError
				return k8sClient.Status().Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Should indicate healthy cluster resets state to Running")
			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioClusterStateRunning))
		})
	})

	Context("Humio Cluster with envSource configmap", Label("envtest", "dummy", "real"), func() {
		It("Creating cluster with envSource configmap", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-env-source-configmap",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.UpdateStrategy = &humiov1alpha1.HumioUpdateStrategy{
				Type: humiov1alpha1.HumioClusterUpdateStrategyRollingUpdate,
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			suite.UsingClusterBy(key.Name, "Confirming the humio pods are not using env var source")
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			humioIdx, err := kubernetes.GetContainerIndexByName(clusterPods[0], controller.HumioContainerName)
			Expect(err).ToNot(HaveOccurred())
			Expect(clusterPods[0].Spec.Containers[humioIdx].EnvFrom).To(BeNil())

			suite.UsingClusterBy(key.Name, "Adding missing envVarSource to pod spec")
			var updatedHumioCluster humiov1alpha1.HumioCluster
			Eventually(func() error {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}

				updatedHumioCluster.Spec.EnvironmentVariablesSource = []corev1.EnvFromSource{
					{
						ConfigMapRef: &corev1.ConfigMapEnvSource{
							LocalObjectReference: corev1.LocalObjectReference{
								Name: "env-var-source-missing",
							},
						},
					},
				}
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Confirming the HumioCluster goes into ConfigError state since the configmap does not exist")
			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioClusterStateConfigError))

			suite.UsingClusterBy(key.Name, "Creating the envVarSource configmap")
			envVarSourceConfigMap := corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "env-var-source",
					Namespace: key.Namespace,
				},
				Data: map[string]string{"SOME_ENV_VAR": "SOME_ENV_VALUE"},
			}
			Expect(k8sClient.Create(ctx, &envVarSourceConfigMap)).To(Succeed())

			suite.WaitForReconcileToSync(ctx, key, k8sClient, nil, testTimeout)

			suite.UsingClusterBy(key.Name, "Updating envVarSource of pod spec")
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}

				updatedHumioCluster.Spec.EnvironmentVariablesSource = []corev1.EnvFromSource{
					{
						ConfigMapRef: &corev1.ConfigMapEnvSource{
							LocalObjectReference: corev1.LocalObjectReference{
								Name: "env-var-source",
							},
						},
					},
				}
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Restarting the cluster in a rolling fashion")
			ensurePodsRollingRestart(ctx, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster), 2, 1)

			suite.UsingClusterBy(key.Name, "Confirming pods contain the new env vars")
			Eventually(func() int {
				clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				var podsContainingEnvFrom int
				for _, pod := range clusterPods {
					humioIdx, err := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
					Expect(err).ToNot(HaveOccurred())
					if pod.Spec.Containers[humioIdx].EnvFrom != nil {
						if len(pod.Spec.Containers[humioIdx].EnvFrom) > 0 {
							if pod.Spec.Containers[humioIdx].EnvFrom[0].ConfigMapRef != nil {
								podsContainingEnvFrom++
							}
						}
					}
				}
				return podsContainingEnvFrom
			}, testTimeout, suite.TestInterval).Should(Equal(int(*toCreate.Spec.NodeCount)))
		})
	})

	Context("Humio Cluster with envSource secret", Label("envtest", "dummy", "real"), func() {
		It("Creating cluster with envSource secret", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-env-source-secret",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.UpdateStrategy = &humiov1alpha1.HumioUpdateStrategy{
				Type: humiov1alpha1.HumioClusterUpdateStrategyRollingUpdate,
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			suite.UsingClusterBy(key.Name, "Confirming the humio pods are not using env var source")
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			humioIdx, err := kubernetes.GetContainerIndexByName(clusterPods[0], controller.HumioContainerName)
			Expect(err).ToNot(HaveOccurred())
			Expect(clusterPods[0].Spec.Containers[humioIdx].EnvFrom).To(BeNil())

			suite.UsingClusterBy(key.Name, "Adding missing envVarSource to pod spec")
			var updatedHumioCluster humiov1alpha1.HumioCluster
			Eventually(func() error {
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}

				updatedHumioCluster.Spec.EnvironmentVariablesSource = []corev1.EnvFromSource{
					{
						SecretRef: &corev1.SecretEnvSource{
							LocalObjectReference: corev1.LocalObjectReference{
								Name: "env-var-source-missing",
							},
						},
					},
				}
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Confirming the HumioCluster goes into ConfigError state since the secret does not exist")
			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioClusterStateConfigError))

			suite.UsingClusterBy(key.Name, "Creating the envVarSource secret")
			envVarSourceSecret := corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "env-var-source",
					Namespace: key.Namespace,
				},
				StringData: map[string]string{"SOME_ENV_VAR": "SOME_ENV_VALUE"},
			}
			Expect(k8sClient.Create(ctx, &envVarSourceSecret)).To(Succeed())

			suite.WaitForReconcileToSync(ctx, key, k8sClient, nil, testTimeout)

			suite.UsingClusterBy(key.Name, "Updating envVarSource of pod spec")
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}

				updatedHumioCluster.Spec.EnvironmentVariablesSource = []corev1.EnvFromSource{
					{
						SecretRef: &corev1.SecretEnvSource{
							LocalObjectReference: corev1.LocalObjectReference{
								Name: "env-var-source",
							},
						},
					},
				}
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Restarting the cluster in a rolling fashion")
			ensurePodsRollingRestart(ctx, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster), 2, 1)

			suite.UsingClusterBy(key.Name, "Confirming pods contain the new env vars")
			Eventually(func() int {
				clusterPods, _ = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				var podsContainingEnvFrom int
				for _, pod := range clusterPods {
					humioIdx, err := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
					Expect(err).ToNot(HaveOccurred())
					if pod.Spec.Containers[humioIdx].EnvFrom != nil {
						if len(pod.Spec.Containers[humioIdx].EnvFrom) > 0 {
							if pod.Spec.Containers[humioIdx].EnvFrom[0].SecretRef != nil {
								podsContainingEnvFrom++
							}
						}
					}
				}
				return podsContainingEnvFrom
			}, testTimeout, suite.TestInterval).Should(Equal(int(*toCreate.Spec.NodeCount)))
		})
	})

	Context("Humio Cluster with resources without node pool name label", Label("envtest", "dummy", "real"), func() {
		It("Creating cluster with all node pool labels set", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-nodepool-labels",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			suite.UsingClusterBy(key.Name, "Removing the node pool label from the pod")
			var clusterPods []corev1.Pod
			Eventually(func() error {
				clusterPods, err = kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
				if err != nil {
					return err
				}
				if len(clusterPods) != 1 {
					return fmt.Errorf("length found to be %d, expected %d", len(clusterPods), 1)
				}
				labelsWithoutNodePoolName := map[string]string{}
				for k, v := range clusterPods[0].GetLabels() {
					if k == kubernetes.NodePoolLabelName {
						continue
					}
					labelsWithoutNodePoolName[k] = v
				}
				clusterPods[0].SetLabels(labelsWithoutNodePoolName)
				return k8sClient.Update(ctx, &clusterPods[0])

			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Validating the node pool name label gets added to the pod again")
			Eventually(func() map[string]string {
				var updatedPod corev1.Pod
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      clusterPods[0].Name,
					Namespace: key.Namespace,
				}, &updatedPod)
				if updatedPod.ResourceVersion == clusterPods[0].ResourceVersion {
					return map[string]string{
						"same-resource-version": updatedPod.ResourceVersion,
					}
				}
				if err != nil {
					return map[string]string{
						"got-err": err.Error(),
					}
				}
				return updatedPod.GetLabels()
			}, testTimeout, suite.TestInterval).Should(HaveKeyWithValue(kubernetes.NodePoolLabelName, key.Name))
		})
	})

	Context("test rolling update with zone awareness enabled", Serial, Label("dummy"), func() {
		It("Update should correctly replace pods maxUnavailable=1", func() {
			key := types.NamespacedName{
				Name:      "hc-update-absolute-maxunavail-zone-1",
				Namespace: testProcessNamespace,
			}
			maxUnavailable := intstr.FromInt32(1)
			zoneAwarenessEnabled := true
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.Image = versions.OldSupportedHumioVersion()
			toCreate.Spec.NodeCount = ptr.To(int32(9))
			toCreate.Spec.UpdateStrategy = &humiov1alpha1.HumioUpdateStrategy{
				Type:                humiov1alpha1.HumioClusterUpdateStrategyRollingUpdate,
				EnableZoneAwareness: &zoneAwarenessEnabled,
				MaxUnavailable:      &maxUnavailable,
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			var updatedHumioCluster humiov1alpha1.HumioCluster
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(toCreate.Spec.Image))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "1"))
			}
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(1))

			mostNumPodsSeenUnavailable := 0
			mostNumZonesWithPodsSeenUnavailable := 0
			forever := make(chan struct{})
			ctx2, cancel := context.WithCancel(context.Background())
			go monitorMaxUnavailableWithZoneAwareness(ctx2, k8sClient, *toCreate, forever, &mostNumPodsSeenUnavailable, &mostNumZonesWithPodsSeenUnavailable)

			suite.UsingClusterBy(key.Name, "Updating the cluster image successfully")
			updatedImage := versions.DefaultHumioImageVersion()
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.Image = updatedImage
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateUpgrading))

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRunning))

			suite.UsingClusterBy(key.Name, "Confirming pod revision is the same for all pods and the cluster itself")
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(2))

			updatedClusterPods, _ := kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetPodLabels())
			Expect(updatedClusterPods).To(HaveLen(int(*toCreate.Spec.NodeCount)))
			for _, pod := range updatedClusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(updatedImage))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "2"))
			}

			cancel()
			<-forever

			if helpers.TLSEnabled(&updatedHumioCluster) {
				suite.UsingClusterBy(key.Name, "Ensuring pod names are not changed")
				Expect(podNames(clusterPods)).To(Equal(podNames(updatedClusterPods)))
			}

			Expect(mostNumPodsSeenUnavailable).To(BeNumerically("==", maxUnavailable.IntValue()))
			Expect(mostNumZonesWithPodsSeenUnavailable).To(BeNumerically("==", 1))
		})

		It("Update should correctly replace pods maxUnavailable=2", func() {
			key := types.NamespacedName{
				Name:      "hc-update-absolute-maxunavail-zone-2",
				Namespace: testProcessNamespace,
			}
			maxUnavailable := intstr.FromInt32(2)
			zoneAwarenessEnabled := true
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.Image = versions.OldSupportedHumioVersion()
			toCreate.Spec.NodeCount = ptr.To(int32(9))
			toCreate.Spec.UpdateStrategy = &humiov1alpha1.HumioUpdateStrategy{
				Type:                humiov1alpha1.HumioClusterUpdateStrategyRollingUpdate,
				EnableZoneAwareness: &zoneAwarenessEnabled,
				MaxUnavailable:      &maxUnavailable,
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			var updatedHumioCluster humiov1alpha1.HumioCluster
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(toCreate.Spec.Image))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "1"))
			}
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(1))

			mostNumPodsSeenUnavailable := 0
			mostNumZonesWithPodsSeenUnavailable := 0
			forever := make(chan struct{})
			ctx2, cancel := context.WithCancel(context.Background())
			go monitorMaxUnavailableWithZoneAwareness(ctx2, k8sClient, *toCreate, forever, &mostNumPodsSeenUnavailable, &mostNumZonesWithPodsSeenUnavailable)

			suite.UsingClusterBy(key.Name, "Updating the cluster image successfully")
			updatedImage := versions.DefaultHumioImageVersion()
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.Image = updatedImage
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateUpgrading))

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRunning))

			suite.UsingClusterBy(key.Name, "Confirming pod revision is the same for all pods and the cluster itself")
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(2))

			updatedClusterPods, _ := kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetPodLabels())
			Expect(updatedClusterPods).To(HaveLen(int(*toCreate.Spec.NodeCount)))
			for _, pod := range updatedClusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(updatedImage))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "2"))
			}

			cancel()
			<-forever

			if helpers.TLSEnabled(&updatedHumioCluster) {
				suite.UsingClusterBy(key.Name, "Ensuring pod names are not changed")
				Expect(podNames(clusterPods)).To(Equal(podNames(updatedClusterPods)))
			}

			Expect(mostNumPodsSeenUnavailable).To(BeNumerically("==", maxUnavailable.IntValue()))
			Expect(mostNumZonesWithPodsSeenUnavailable).To(BeNumerically("==", 1))
		})

		It("Update should correctly replace pods maxUnavailable=4", func() {
			key := types.NamespacedName{
				Name:      "hc-update-absolute-maxunavail-zone-4",
				Namespace: testProcessNamespace,
			}
			maxUnavailable := intstr.FromInt32(4)
			zoneAwarenessEnabled := true
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.Image = versions.OldSupportedHumioVersion()
			toCreate.Spec.NodeCount = ptr.To(int32(9))
			toCreate.Spec.UpdateStrategy = &humiov1alpha1.HumioUpdateStrategy{
				Type:                humiov1alpha1.HumioClusterUpdateStrategyRollingUpdate,
				EnableZoneAwareness: &zoneAwarenessEnabled,
				MaxUnavailable:      &maxUnavailable,
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			var updatedHumioCluster humiov1alpha1.HumioCluster
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(toCreate.Spec.Image))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "1"))
			}
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(1))

			mostNumPodsSeenUnavailable := 0
			mostNumZonesWithPodsSeenUnavailable := 0
			forever := make(chan struct{})
			ctx2, cancel := context.WithCancel(context.Background())
			go monitorMaxUnavailableWithZoneAwareness(ctx2, k8sClient, *toCreate, forever, &mostNumPodsSeenUnavailable, &mostNumZonesWithPodsSeenUnavailable)

			suite.UsingClusterBy(key.Name, "Updating the cluster image successfully")
			updatedImage := versions.DefaultHumioImageVersion()
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.Image = updatedImage
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateUpgrading))

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRunning))

			suite.UsingClusterBy(key.Name, "Confirming pod revision is the same for all pods and the cluster itself")
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(2))

			updatedClusterPods, _ := kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetPodLabels())
			Expect(updatedClusterPods).To(HaveLen(int(*toCreate.Spec.NodeCount)))
			for _, pod := range updatedClusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(updatedImage))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "2"))
			}

			cancel()
			<-forever

			if helpers.TLSEnabled(&updatedHumioCluster) {
				suite.UsingClusterBy(key.Name, "Ensuring pod names are not changed")
				Expect(podNames(clusterPods)).To(Equal(podNames(updatedClusterPods)))
			}

			Expect(mostNumPodsSeenUnavailable).To(BeNumerically("==", 3)) // nodeCount 9 and 3 zones should only replace at most 3 pods at a time as we expect the 9 pods to be uniformly distributed across the 3 zones
			Expect(mostNumZonesWithPodsSeenUnavailable).To(BeNumerically("==", 1))
		})

		It("Update should correctly replace pods maxUnavailable=25%", func() {
			key := types.NamespacedName{
				Name:      "hc-update-pct-maxunavail-zone-25",
				Namespace: testProcessNamespace,
			}
			maxUnavailable := intstr.FromString("25%")
			zoneAwarenessEnabled := true
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.Image = versions.OldSupportedHumioVersion()
			toCreate.Spec.NodeCount = ptr.To(int32(9))
			toCreate.Spec.UpdateStrategy = &humiov1alpha1.HumioUpdateStrategy{
				Type:                humiov1alpha1.HumioClusterUpdateStrategyRollingUpdate,
				EnableZoneAwareness: &zoneAwarenessEnabled,
				MaxUnavailable:      &maxUnavailable,
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			var updatedHumioCluster humiov1alpha1.HumioCluster
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(toCreate.Spec.Image))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "1"))
			}
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(1))

			mostNumPodsSeenUnavailable := 0
			mostNumZonesWithPodsSeenUnavailable := 0
			forever := make(chan struct{})
			ctx2, cancel := context.WithCancel(context.Background())
			go monitorMaxUnavailableWithZoneAwareness(ctx2, k8sClient, *toCreate, forever, &mostNumPodsSeenUnavailable, &mostNumZonesWithPodsSeenUnavailable)

			suite.UsingClusterBy(key.Name, "Updating the cluster image successfully")
			updatedImage := versions.DefaultHumioImageVersion()
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.Image = updatedImage
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateUpgrading))

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRunning))

			suite.UsingClusterBy(key.Name, "Confirming pod revision is the same for all pods and the cluster itself")
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(2))

			updatedClusterPods, _ := kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetPodLabels())
			Expect(updatedClusterPods).To(HaveLen(int(*toCreate.Spec.NodeCount)))
			for _, pod := range updatedClusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(updatedImage))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "2"))
			}

			cancel()
			<-forever

			if helpers.TLSEnabled(&updatedHumioCluster) {
				suite.UsingClusterBy(key.Name, "Ensuring pod names are not changed")
				Expect(podNames(clusterPods)).To(Equal(podNames(updatedClusterPods)))
			}

			Expect(mostNumPodsSeenUnavailable).To(BeNumerically("==", 2)) // nodeCount 9 * 25 % = 2.25 pods, rounded down is 2. Assuming 9 pods is uniformly distributed across 3 zones with 3 pods per zone.
			Expect(mostNumZonesWithPodsSeenUnavailable).To(BeNumerically("==", 1))
		})

		It("Update should correctly replace pods maxUnavailable=50%", func() {
			key := types.NamespacedName{
				Name:      "hc-update-pct-maxunavail-zone-50",
				Namespace: testProcessNamespace,
			}
			maxUnavailable := intstr.FromString("50%")
			zoneAwarenessEnabled := true
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.Image = versions.OldSupportedHumioVersion()
			toCreate.Spec.NodeCount = ptr.To(int32(9))
			toCreate.Spec.UpdateStrategy = &humiov1alpha1.HumioUpdateStrategy{
				Type:                humiov1alpha1.HumioClusterUpdateStrategyRollingUpdate,
				EnableZoneAwareness: &zoneAwarenessEnabled,
				MaxUnavailable:      &maxUnavailable,
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			var updatedHumioCluster humiov1alpha1.HumioCluster
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(toCreate.Spec.Image))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "1"))
			}
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(1))

			mostNumPodsSeenUnavailable := 0
			mostNumZonesWithPodsSeenUnavailable := 0
			forever := make(chan struct{})
			ctx2, cancel := context.WithCancel(context.Background())
			go monitorMaxUnavailableWithZoneAwareness(ctx2, k8sClient, *toCreate, forever, &mostNumPodsSeenUnavailable, &mostNumZonesWithPodsSeenUnavailable)

			suite.UsingClusterBy(key.Name, "Updating the cluster image successfully")
			updatedImage := versions.DefaultHumioImageVersion()
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.Image = updatedImage
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateUpgrading))

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRunning))

			suite.UsingClusterBy(key.Name, "Confirming pod revision is the same for all pods and the cluster itself")
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(2))

			updatedClusterPods, _ := kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetPodLabels())
			Expect(updatedClusterPods).To(HaveLen(int(*toCreate.Spec.NodeCount)))
			for _, pod := range updatedClusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(updatedImage))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "2"))
			}

			cancel()
			<-forever

			if helpers.TLSEnabled(&updatedHumioCluster) {
				suite.UsingClusterBy(key.Name, "Ensuring pod names are not changed")
				Expect(podNames(clusterPods)).To(Equal(podNames(updatedClusterPods)))
			}

			Expect(mostNumPodsSeenUnavailable).To(BeNumerically("==", 3)) // nodeCount 9 * 50 % = 4.50 pods, rounded down is 4. Assuming 9 pods is uniformly distributed across 3 zones, that gives 3 pods per zone.
			Expect(mostNumZonesWithPodsSeenUnavailable).To(BeNumerically("==", 1))
		})

		It("Update should correctly replace pods maxUnavailable=100%", func() {
			key := types.NamespacedName{
				Name:      "hc-update-pct-maxunavail-zone-100",
				Namespace: testProcessNamespace,
			}
			maxUnavailable := intstr.FromString("100%")
			zoneAwarenessEnabled := true
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.Image = versions.OldSupportedHumioVersion()
			toCreate.Spec.NodeCount = ptr.To(int32(9))
			toCreate.Spec.UpdateStrategy = &humiov1alpha1.HumioUpdateStrategy{
				Type:                humiov1alpha1.HumioClusterUpdateStrategyRollingUpdate,
				EnableZoneAwareness: &zoneAwarenessEnabled,
				MaxUnavailable:      &maxUnavailable,
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			var updatedHumioCluster humiov1alpha1.HumioCluster
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(toCreate.Spec.Image))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "1"))
			}
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(1))

			mostNumPodsSeenUnavailable := 0
			mostNumZonesWithPodsSeenUnavailable := 0
			forever := make(chan struct{})
			ctx2, cancel := context.WithCancel(context.Background())
			go monitorMaxUnavailableWithZoneAwareness(ctx2, k8sClient, *toCreate, forever, &mostNumPodsSeenUnavailable, &mostNumZonesWithPodsSeenUnavailable)

			suite.UsingClusterBy(key.Name, "Updating the cluster image successfully")
			updatedImage := versions.DefaultHumioImageVersion()
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.Image = updatedImage
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateUpgrading))

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRunning))

			suite.UsingClusterBy(key.Name, "Confirming pod revision is the same for all pods and the cluster itself")
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(2))

			updatedClusterPods, _ := kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetPodLabels())
			Expect(updatedClusterPods).To(HaveLen(int(*toCreate.Spec.NodeCount)))
			for _, pod := range updatedClusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(updatedImage))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "2"))
			}

			cancel()
			<-forever

			if helpers.TLSEnabled(&updatedHumioCluster) {
				suite.UsingClusterBy(key.Name, "Ensuring pod names are not changed")
				Expect(podNames(clusterPods)).To(Equal(podNames(updatedClusterPods)))
			}

			Expect(mostNumPodsSeenUnavailable).To(BeNumerically("==", 3)) // Assuming 9 pods is uniformly distributed across 3 zones, that gives 3 pods per zone.
			Expect(mostNumZonesWithPodsSeenUnavailable).To(BeNumerically("==", 1))
		})
	})

	Context("test rolling update with zone awareness disabled", Serial, Label("envtest", "dummy"), func() {
		It("Update should correctly replace pods maxUnavailable=1", func() {
			key := types.NamespacedName{
				Name:      "hc-update-absolute-maxunavail-nozone-1",
				Namespace: testProcessNamespace,
			}
			maxUnavailable := intstr.FromInt32(1)
			zoneAwarenessDisabled := false
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.Image = versions.OldSupportedHumioVersion()
			toCreate.Spec.NodeCount = ptr.To(int32(9))
			toCreate.Spec.UpdateStrategy = &humiov1alpha1.HumioUpdateStrategy{
				Type:                humiov1alpha1.HumioClusterUpdateStrategyRollingUpdate,
				EnableZoneAwareness: &zoneAwarenessDisabled,
				MaxUnavailable:      &maxUnavailable,
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			var updatedHumioCluster humiov1alpha1.HumioCluster
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(toCreate.Spec.Image))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "1"))
			}
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(1))

			mostSeenUnavailable := 0
			forever := make(chan struct{})
			ctx2, cancel := context.WithCancel(context.Background())
			go monitorMaxUnavailableWithoutZoneAwareness(ctx2, k8sClient, *toCreate, forever, &mostSeenUnavailable)

			suite.UsingClusterBy(key.Name, "Updating the cluster image successfully")
			updatedImage := versions.DefaultHumioImageVersion()
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.Image = updatedImage
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateUpgrading))

			ensurePodsRollingRestart(ctx, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster), 2, 1)

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRunning))

			suite.UsingClusterBy(key.Name, "Confirming pod revision is the same for all pods and the cluster itself")
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(2))

			updatedClusterPods, _ := kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetPodLabels())
			Expect(updatedClusterPods).To(HaveLen(int(*toCreate.Spec.NodeCount)))
			for _, pod := range updatedClusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(updatedImage))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "2"))
			}

			cancel()
			<-forever

			if helpers.TLSEnabled(&updatedHumioCluster) {
				suite.UsingClusterBy(key.Name, "Ensuring pod names are not changed")
				Expect(podNames(clusterPods)).To(Equal(podNames(updatedClusterPods)))
			}

			Expect(mostSeenUnavailable).To(BeNumerically("==", maxUnavailable.IntValue()))
		})

		It("Update should correctly replace pods maxUnavailable=2", func() {
			key := types.NamespacedName{
				Name:      "hc-update-absolute-maxunavail-nozone-2",
				Namespace: testProcessNamespace,
			}
			maxUnavailable := intstr.FromInt32(2)
			zoneAwarenessDisabled := false
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.Image = versions.OldSupportedHumioVersion()
			toCreate.Spec.NodeCount = ptr.To(int32(9))
			toCreate.Spec.UpdateStrategy = &humiov1alpha1.HumioUpdateStrategy{
				Type:                humiov1alpha1.HumioClusterUpdateStrategyRollingUpdate,
				EnableZoneAwareness: &zoneAwarenessDisabled,
				MaxUnavailable:      &maxUnavailable,
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			var updatedHumioCluster humiov1alpha1.HumioCluster
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(toCreate.Spec.Image))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "1"))
			}
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(1))

			mostSeenUnavailable := 0
			forever := make(chan struct{})
			ctx2, cancel := context.WithCancel(context.Background())
			go monitorMaxUnavailableWithoutZoneAwareness(ctx2, k8sClient, *toCreate, forever, &mostSeenUnavailable)

			suite.UsingClusterBy(key.Name, "Updating the cluster image successfully")
			updatedImage := versions.DefaultHumioImageVersion()
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.Image = updatedImage
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateUpgrading))

			ensurePodsRollingRestart(ctx, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster), 2, maxUnavailable.IntValue())

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRunning))

			suite.UsingClusterBy(key.Name, "Confirming pod revision is the same for all pods and the cluster itself")
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(2))

			updatedClusterPods, _ := kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetPodLabels())
			Expect(updatedClusterPods).To(HaveLen(int(*toCreate.Spec.NodeCount)))
			for _, pod := range updatedClusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(updatedImage))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "2"))
			}

			cancel()
			<-forever

			if helpers.TLSEnabled(&updatedHumioCluster) {
				suite.UsingClusterBy(key.Name, "Ensuring pod names are not changed")
				Expect(podNames(clusterPods)).To(Equal(podNames(updatedClusterPods)))
			}

			Expect(mostSeenUnavailable).To(BeNumerically("==", maxUnavailable.IntValue()))
		})

		It("Update should correctly replace pods maxUnavailable=4", func() {
			key := types.NamespacedName{
				Name:      "hc-update-absolute-maxunavail-nozone-4",
				Namespace: testProcessNamespace,
			}
			maxUnavailable := intstr.FromInt32(4)
			zoneAwarenessDisabled := false
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.Image = versions.OldSupportedHumioVersion()
			toCreate.Spec.NodeCount = ptr.To(int32(9))
			toCreate.Spec.UpdateStrategy = &humiov1alpha1.HumioUpdateStrategy{
				Type:                humiov1alpha1.HumioClusterUpdateStrategyRollingUpdate,
				EnableZoneAwareness: &zoneAwarenessDisabled,
				MaxUnavailable:      &maxUnavailable,
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			var updatedHumioCluster humiov1alpha1.HumioCluster
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(toCreate.Spec.Image))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "1"))
			}
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(1))

			mostSeenUnavailable := 0
			forever := make(chan struct{})
			ctx2, cancel := context.WithCancel(context.Background())
			go monitorMaxUnavailableWithoutZoneAwareness(ctx2, k8sClient, *toCreate, forever, &mostSeenUnavailable)

			suite.UsingClusterBy(key.Name, "Updating the cluster image successfully")
			updatedImage := versions.DefaultHumioImageVersion()
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.Image = updatedImage
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateUpgrading))

			ensurePodsRollingRestart(ctx, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster), 2, maxUnavailable.IntValue())

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRunning))

			suite.UsingClusterBy(key.Name, "Confirming pod revision is the same for all pods and the cluster itself")
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(2))

			updatedClusterPods, _ := kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetPodLabels())
			Expect(updatedClusterPods).To(HaveLen(int(*toCreate.Spec.NodeCount)))
			for _, pod := range updatedClusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(updatedImage))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "2"))
			}

			cancel()
			<-forever

			if helpers.TLSEnabled(&updatedHumioCluster) {
				suite.UsingClusterBy(key.Name, "Ensuring pod names are not changed")
				Expect(podNames(clusterPods)).To(Equal(podNames(updatedClusterPods)))
			}

			Expect(mostSeenUnavailable).To(BeNumerically("==", maxUnavailable.IntValue()))
		})

		It("Update should correctly replace pods maxUnavailable=25%", func() {
			key := types.NamespacedName{
				Name:      "hc-update-pct-maxunavail-nozone-25",
				Namespace: testProcessNamespace,
			}
			maxUnavailable := intstr.FromString("25%")
			zoneAwarenessDisabled := false
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.Image = versions.OldSupportedHumioVersion()
			toCreate.Spec.NodeCount = ptr.To(int32(9))
			toCreate.Spec.UpdateStrategy = &humiov1alpha1.HumioUpdateStrategy{
				Type:                humiov1alpha1.HumioClusterUpdateStrategyRollingUpdate,
				EnableZoneAwareness: &zoneAwarenessDisabled,
				MaxUnavailable:      &maxUnavailable,
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			var updatedHumioCluster humiov1alpha1.HumioCluster
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(toCreate.Spec.Image))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "1"))
			}
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(1))

			mostSeenUnavailable := 0
			forever := make(chan struct{})
			ctx2, cancel := context.WithCancel(context.Background())
			go monitorMaxUnavailableWithoutZoneAwareness(ctx2, k8sClient, *toCreate, forever, &mostSeenUnavailable)

			suite.UsingClusterBy(key.Name, "Updating the cluster image successfully")
			updatedImage := versions.DefaultHumioImageVersion()
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.Image = updatedImage
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateUpgrading))

			ensurePodsRollingRestart(ctx, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster), 2, 2) // nodeCount 9 * 25 % = 2.25 pods, rounded down is 2

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRunning))

			suite.UsingClusterBy(key.Name, "Confirming pod revision is the same for all pods and the cluster itself")
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(2))

			updatedClusterPods, _ := kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetPodLabels())
			Expect(updatedClusterPods).To(HaveLen(int(*toCreate.Spec.NodeCount)))
			for _, pod := range updatedClusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(updatedImage))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "2"))
			}

			cancel()
			<-forever

			if helpers.TLSEnabled(&updatedHumioCluster) {
				suite.UsingClusterBy(key.Name, "Ensuring pod names are not changed")
				Expect(podNames(clusterPods)).To(Equal(podNames(updatedClusterPods)))
			}

			Expect(mostSeenUnavailable).To(BeNumerically("==", 2)) // nodeCount 9 * 25 % = 2.25 pods, rounded down is 2
		})

		It("Update should correctly replace pods maxUnavailable=50%", func() {
			key := types.NamespacedName{
				Name:      "hc-update-pct-maxunavail-nozone-50",
				Namespace: testProcessNamespace,
			}
			maxUnavailable := intstr.FromString("50%")
			zoneAwarenessDisabled := false
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.Image = versions.OldSupportedHumioVersion()
			toCreate.Spec.NodeCount = ptr.To(int32(9))
			toCreate.Spec.UpdateStrategy = &humiov1alpha1.HumioUpdateStrategy{
				Type:                humiov1alpha1.HumioClusterUpdateStrategyRollingUpdate,
				EnableZoneAwareness: &zoneAwarenessDisabled,
				MaxUnavailable:      &maxUnavailable,
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			var updatedHumioCluster humiov1alpha1.HumioCluster
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(toCreate.Spec.Image))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "1"))
			}
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(1))

			mostSeenUnavailable := 0
			forever := make(chan struct{})
			ctx2, cancel := context.WithCancel(context.Background())
			go monitorMaxUnavailableWithoutZoneAwareness(ctx2, k8sClient, *toCreate, forever, &mostSeenUnavailable)

			suite.UsingClusterBy(key.Name, "Updating the cluster image successfully")
			updatedImage := versions.DefaultHumioImageVersion()
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.Image = updatedImage
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateUpgrading))

			ensurePodsRollingRestart(ctx, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster), 2, 4) // nodeCount 9 * 50 % = 4.50 pods, rounded down is 4

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRunning))

			suite.UsingClusterBy(key.Name, "Confirming pod revision is the same for all pods and the cluster itself")
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(2))

			updatedClusterPods, _ := kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetPodLabels())
			Expect(updatedClusterPods).To(HaveLen(int(*toCreate.Spec.NodeCount)))
			for _, pod := range updatedClusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(updatedImage))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "2"))
			}

			cancel()
			<-forever

			if helpers.TLSEnabled(&updatedHumioCluster) {
				suite.UsingClusterBy(key.Name, "Ensuring pod names are not changed")
				Expect(podNames(clusterPods)).To(Equal(podNames(updatedClusterPods)))
			}

			Expect(mostSeenUnavailable).To(BeNumerically("==", 4)) // nodeCount 9 * 50 % = 4.50 pods, rounded down is 4
		})

		It("Update should correctly replace pods maxUnavailable=100%", func() {
			key := types.NamespacedName{
				Name:      "hc-update-pct-maxunavail-nozone-100",
				Namespace: testProcessNamespace,
			}
			maxUnavailable := intstr.FromString("100%")
			zoneAwarenessDisabled := false
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.Image = versions.OldSupportedHumioVersion()
			toCreate.Spec.NodeCount = ptr.To(int32(9))
			toCreate.Spec.UpdateStrategy = &humiov1alpha1.HumioUpdateStrategy{
				Type:                humiov1alpha1.HumioClusterUpdateStrategyRollingUpdate,
				EnableZoneAwareness: &zoneAwarenessDisabled,
				MaxUnavailable:      &maxUnavailable,
			}

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			var updatedHumioCluster humiov1alpha1.HumioCluster
			clusterPods, _ := kubernetes.ListPods(ctx, k8sClient, key.Namespace, controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetPodLabels())
			for _, pod := range clusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(toCreate.Spec.Image))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "1"))
			}
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(1))

			mostSeenUnavailable := 0
			forever := make(chan struct{})
			ctx2, cancel := context.WithCancel(context.Background())
			go monitorMaxUnavailableWithoutZoneAwareness(ctx2, k8sClient, *toCreate, forever, &mostSeenUnavailable)

			suite.UsingClusterBy(key.Name, "Updating the cluster image successfully")
			updatedImage := versions.DefaultHumioImageVersion()
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return err
				}
				updatedHumioCluster.Spec.Image = updatedImage
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateUpgrading))

			ensurePodsRollingRestart(ctx, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster), 2, int(*toCreate.Spec.NodeCount))

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRunning))

			suite.UsingClusterBy(key.Name, "Confirming pod revision is the same for all pods and the cluster itself")
			updatedHumioCluster = humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
			Expect(controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetDesiredPodRevision()).To(BeEquivalentTo(2))

			updatedClusterPods, _ := kubernetes.ListPods(ctx, k8sClient, updatedHumioCluster.Namespace, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster).GetPodLabels())
			Expect(updatedClusterPods).To(HaveLen(int(*toCreate.Spec.NodeCount)))
			for _, pod := range updatedClusterPods {
				humioIndex, _ := kubernetes.GetContainerIndexByName(pod, controller.HumioContainerName)
				Expect(pod.Spec.Containers[humioIndex].Image).To(BeIdenticalTo(updatedImage))
				Expect(pod.Annotations).To(HaveKeyWithValue(controller.PodRevisionAnnotation, "2"))
			}

			cancel()
			<-forever

			if helpers.TLSEnabled(&updatedHumioCluster) {
				suite.UsingClusterBy(key.Name, "Ensuring pod names are not changed")
				Expect(podNames(clusterPods)).To(Equal(podNames(updatedClusterPods)))
			}

			Expect(mostSeenUnavailable).To(BeNumerically("==", int(*toCreate.Spec.NodeCount)))
		})
	})

	Context("Node Pool PodDisruptionBudgets", Label("envtest", "dummy", "real"), func() {
		It("Should enforce PDB rules at node pool level", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-nodepool-pdb",
				Namespace: testProcessNamespace,
			}
			secretName := fmt.Sprintf("%s-license", key.Name)
			secretKey := "license"

			ctx := context.Background()

			suite.UsingClusterBy(key.Name, "Testing valid node pool configurations")

			// Base valid cluster with node pools
			validCluster := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			validCluster.Spec.NodePools = []humiov1alpha1.HumioNodePoolSpec{
				{
					Name: "valid-pool",
					HumioNodeConfig: humiov1alpha1.HumioNodeConfig{
						NodeCount: ptr.To(int32(2)),
						DataVolumeSource: corev1.VolumeSource{
							EmptyDir: &corev1.EmptyDirVolumeSource{},
						},
						PodDisruptionBudget: &humiov1alpha1.HumioPodDisruptionBudgetSpec{
							MinAvailable: &intstr.IntOrString{
								Type:   intstr.Int,
								IntVal: int32(1),
							},
							Enabled: true,
						},
					},
				},
			}
			validCluster.Spec.License.SecretKeyRef = &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{
					Name: secretName,
				},
				Key: secretKey,
			}

			suite.CreateLicenseSecretIfNeeded(ctx, key, k8sClient, validCluster, true)
			Expect(k8sClient.Create(ctx, validCluster)).To(Succeed())
			defer suite.CleanupCluster(ctx, k8sClient, validCluster)

			suite.UsingClusterBy(key.Name, "Testing invalid node pool configurations")

			// Test mutual exclusivity in node pool
			invalidNodePoolCluster := validCluster.DeepCopy()
			invalidNodePoolCluster.Name = "humiocluster-nodepool-pdb-invalid" // Add unique suffix
			invalidNodePoolCluster.ResourceVersion = ""
			invalidNodePoolCluster.UID = ""
			invalidNodePoolCluster.CreationTimestamp = metav1.Time{}
			invalidNodePoolCluster.Generation = 0
			invalidNodePoolCluster.Spec.NodePools[0].PodDisruptionBudget.MaxUnavailable =
				&intstr.IntOrString{Type: intstr.Int, IntVal: int32(1)}
			Expect(k8sClient.Create(ctx, invalidNodePoolCluster)).To(MatchError(
				ContainSubstring("At most one of minAvailable or maxUnavailable can be specified")))

			// Test required field in node pool
			suite.UsingClusterBy(key.Name, "Testing required filed in node pool")

			missingFieldsCluster := validCluster.DeepCopy()
			missingFieldsCluster.Name = "humiocluster-nodepool-pdb-missing" // Add unique suffix
			missingFieldsCluster.ResourceVersion = ""
			missingFieldsCluster.UID = ""
			missingFieldsCluster.CreationTimestamp = metav1.Time{}
			missingFieldsCluster.Generation = 0
			missingFieldsCluster.Spec.NodePools[0].PodDisruptionBudget =
				&humiov1alpha1.HumioPodDisruptionBudgetSpec{}
			Expect(k8sClient.Create(ctx, missingFieldsCluster)).To(MatchError(
				ContainSubstring("either minAvailable or maxUnavailable must be specified")))
		})
	})
	Context("PDB Freeze During Update", Label("envtest", "dummy"), func() {
		It("Should freeze the PDB during update and restore on return to Running", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-pdb-freeze",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.Image = versions.OldSupportedHumioVersion()
			toCreate.Spec.NodeCount = helpers.Int32Ptr(2)

			freeze := true
			userMin := intstr.FromInt32(1)
			toCreate.Spec.PodDisruptionBudget = &humiov1alpha1.HumioPodDisruptionBudgetSpec{
				MinAvailable:       &userMin,
				FreezeDuringUpdate: &freeze,
			}

			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			hnp := controller.NewHumioNodeManagerFromHumioCluster(toCreate)
			pdbKey := types.NamespacedName{Name: hnp.GetPodDisruptionBudgetName(), Namespace: key.Namespace}
			replicaCount := intstr.FromInt32(*toCreate.Spec.NodeCount)

			suite.UsingClusterBy(key.Name, "Verifying PDB reflects user minAvailable while Running")
			Eventually(func() *intstr.IntOrString {
				var pdb policyv1.PodDisruptionBudget
				if err := k8sClient.Get(ctx, pdbKey, &pdb); err != nil {
					return nil
				}
				return pdb.Spec.MinAvailable
			}, testTimeout, suite.TestInterval).Should(Equal(&userMin))

			suite.UsingClusterBy(key.Name, "Bumping Spec.Image to trigger an upgrade")
			var updatedHumioCluster humiov1alpha1.HumioCluster
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				if err := k8sClient.Get(ctx, key, &updatedHumioCluster); err != nil {
					return err
				}
				updatedHumioCluster.Spec.Image = versions.UpgradeJumpHumioVersion()
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Waiting for the controller to enter Upgrading")
			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateUpgrading))

			suite.UsingClusterBy(key.Name, "Verifying PDB is frozen to replica count during the upgrade window")
			Eventually(func() *intstr.IntOrString {
				var pdb policyv1.PodDisruptionBudget
				if err := k8sClient.Get(ctx, pdbKey, &pdb); err != nil {
					return nil
				}
				return pdb.Spec.MinAvailable
			}, testTimeout, suite.TestInterval).Should(Equal(&replicaCount))

			suite.UsingClusterBy(key.Name, "Verifying MaxUnavailable is nil while PDB is frozen")
			var frozenPDB policyv1.PodDisruptionBudget
			Expect(k8sClient.Get(ctx, pdbKey, &frozenPDB)).To(Succeed())
			Expect(frozenPDB.Spec.MaxUnavailable).To(BeNil())

			suite.UsingClusterBy(key.Name, "Simulating pod restart so the controller can finish the rollout")
			ensurePodsSimultaneousRestart(ctx, controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster), 2)

			suite.UsingClusterBy(key.Name, "Waiting for the controller to return to Running")
			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRunning))

			suite.UsingClusterBy(key.Name, "Verifying PDB minAvailable is restored to the user value")
			Eventually(func() *intstr.IntOrString {
				var pdb policyv1.PodDisruptionBudget
				if err := k8sClient.Get(ctx, pdbKey, &pdb); err != nil {
					return nil
				}
				return pdb.Spec.MinAvailable
			}, testTimeout, suite.TestInterval).Should(Equal(&userMin))
		})
		It("Should NOT freeze PDB during update when freezeDuringUpdate is nil", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-pdb-no-freeze",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.Image = versions.OldSupportedHumioVersion()
			toCreate.Spec.NodeCount = helpers.Int32Ptr(2)

			userMin := intstr.FromInt32(1)
			toCreate.Spec.PodDisruptionBudget = &humiov1alpha1.HumioPodDisruptionBudgetSpec{
				MinAvailable: &userMin,
			}

			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			hnp := controller.NewHumioNodeManagerFromHumioCluster(toCreate)
			pdbKey := types.NamespacedName{Name: hnp.GetPodDisruptionBudgetName(), Namespace: key.Namespace}

			suite.UsingClusterBy(key.Name, "Verifying PDB reflects user minAvailable while Running")
			Eventually(func() *intstr.IntOrString {
				var pdb policyv1.PodDisruptionBudget
				if err := k8sClient.Get(ctx, pdbKey, &pdb); err != nil {
					return nil
				}
				return pdb.Spec.MinAvailable
			}, testTimeout, suite.TestInterval).Should(Equal(&userMin))

			suite.UsingClusterBy(key.Name, "Bumping Spec.Image to trigger an upgrade")
			var updatedHumioCluster humiov1alpha1.HumioCluster
			Eventually(func() error {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				if err := k8sClient.Get(ctx, key, &updatedHumioCluster); err != nil {
					return err
				}
				updatedHumioCluster.Spec.Image = versions.UpgradeJumpHumioVersion()
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Waiting for the controller to enter Upgrading")
			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateUpgrading))

			suite.UsingClusterBy(key.Name, "Verifying PDB minAvailable stays at user value (not frozen)")
			Consistently(func() *intstr.IntOrString {
				var pdb policyv1.PodDisruptionBudget
				if err := k8sClient.Get(ctx, pdbKey, &pdb); err != nil {
					return nil
				}
				return pdb.Spec.MinAvailable
			}, 10*time.Second, suite.TestInterval).Should(Equal(&userMin))

			suite.UsingClusterBy(key.Name, "Completing the upgrade lifecycle")
			hnpUpdated := controller.NewHumioNodeManagerFromHumioCluster(&updatedHumioCluster)
			Eventually(func() map[int]int {
				markPodsWithRevisionAsReadyIfUsingEnvTest(ctx, hnpUpdated, 2, hnpUpdated.GetNodeCount())
				return podReadyCountByRevision(ctx, hnpUpdated, 2)
			}, testTimeout, suite.TestInterval).Should(HaveKeyWithValue(2, hnpUpdated.GetNodeCount()))

			Eventually(func() string {
				updatedHumioCluster = humiov1alpha1.HumioCluster{}
				Expect(k8sClient.Get(ctx, key, &updatedHumioCluster)).Should(Succeed())
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(BeIdenticalTo(humiov1alpha1.HumioClusterStateRunning))
		})
	})
	It("Should correctly manage pod disruption budgets", func() {
		key := types.NamespacedName{
			Name:      "humiocluster-pdb",
			Namespace: testProcessNamespace,
		}
		toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
		toCreate.Spec.NodeCount = ptr.To(int32(2))
		ctx := context.Background()

		suite.UsingClusterBy(key.Name, "Creating the cluster successfully without PDB spec")
		suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
		defer suite.CleanupCluster(ctx, k8sClient, toCreate)

		// Should not create a PDB by default
		suite.UsingClusterBy(key.Name, "Verifying no PDB exists when no PDB spec is provided")
		var pdb policyv1.PodDisruptionBudget
		Consistently(func() error {
			return k8sClient.Get(ctx, types.NamespacedName{
				Name:      fmt.Sprintf("%s-pdb", toCreate.Name),
				Namespace: toCreate.Namespace,
			}, &pdb)
		}, testTimeout, suite.TestInterval).Should(MatchError(k8serrors.IsNotFound, "IsNotFound"))

		suite.UsingClusterBy(key.Name, "Adding MinAvailable PDB configuration")
		var updatedHumioCluster humiov1alpha1.HumioCluster
		minAvailable := intstr.FromString("50%")
		Eventually(func() error {
			err := k8sClient.Get(ctx, key, &updatedHumioCluster)
			if err != nil {
				return err
			}
			updatedHumioCluster.Spec.PodDisruptionBudget = &humiov1alpha1.HumioPodDisruptionBudgetSpec{
				MinAvailable: &minAvailable,
			}
			return k8sClient.Update(ctx, &updatedHumioCluster)
		}, testTimeout, suite.TestInterval).Should(Succeed())

		suite.UsingClusterBy(key.Name, "Verifying PDB is created with MinAvailable")
		Eventually(func() error {
			return k8sClient.Get(ctx, types.NamespacedName{
				Name:      fmt.Sprintf("%s-pdb", toCreate.Name),
				Namespace: toCreate.Namespace,
			}, &pdb)
		}, testTimeout, suite.TestInterval).Should(Succeed())
		Expect(pdb.Spec.MinAvailable).To(Equal(&minAvailable))
		Expect(pdb.Spec.MaxUnavailable).To(BeNil())

		suite.UsingClusterBy(key.Name, "Updating to use MaxUnavailable instead")
		maxUnavailable := intstr.FromInt(1)
		Eventually(func() error {
			err := k8sClient.Get(ctx, key, &updatedHumioCluster)
			if err != nil {
				return err
			}
			updatedHumioCluster.Spec.PodDisruptionBudget = &humiov1alpha1.HumioPodDisruptionBudgetSpec{
				MaxUnavailable: &maxUnavailable,
			}
			return k8sClient.Update(ctx, &updatedHumioCluster)
		}, testTimeout, suite.TestInterval).Should(Succeed())

		suite.UsingClusterBy(key.Name, "Verifying PDB is updated with MaxUnavailable")
		Eventually(func() *intstr.IntOrString {
			err := k8sClient.Get(ctx, types.NamespacedName{
				Name:      fmt.Sprintf("%s-pdb", toCreate.Name),
				Namespace: toCreate.Namespace,
			}, &pdb)
			if err != nil {
				return nil
			}
			return pdb.Spec.MaxUnavailable
		}, testTimeout, suite.TestInterval).Should(Equal(&maxUnavailable))

		suite.UsingClusterBy(key.Name, "Setting up node pools with PDB configuration")
		Eventually(func() error {
			err := k8sClient.Get(ctx, key, &updatedHumioCluster)
			if err != nil {
				return err
			}
			updatedHumioCluster.Spec.NodePools = []humiov1alpha1.HumioNodePoolSpec{
				{
					Name: "pool1",
					HumioNodeConfig: humiov1alpha1.HumioNodeConfig{
						NodeCount: ptr.To(int32(2)),
						PodDisruptionBudget: &humiov1alpha1.HumioPodDisruptionBudgetSpec{
							MaxUnavailable: &maxUnavailable,
						},
					},
				},
				{
					Name: "pool2",
					HumioNodeConfig: humiov1alpha1.HumioNodeConfig{
						NodeCount: ptr.To(int32(3)),
						PodDisruptionBudget: &humiov1alpha1.HumioPodDisruptionBudgetSpec{
							MinAvailable: &minAvailable,
						},
					},
				},
			}
			return k8sClient.Update(ctx, &updatedHumioCluster)
		}, testTimeout, suite.TestInterval).Should(Succeed())

		suite.UsingClusterBy(key.Name, "Verifying PDBs are created for each node pool")
		for _, pool := range []string{"pool1", "pool2"} {
			Eventually(func() error {
				return k8sClient.Get(ctx, types.NamespacedName{
					Name:      fmt.Sprintf("%s-%s-pdb", toCreate.Name, pool),
					Namespace: toCreate.Namespace,
				}, &pdb)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Expect(pdb.Spec.Selector.MatchLabels).To(Equal(kubernetes.MatchingLabelsForHumioNodePool(toCreate.Name, pool)))

			if pool == "pool1" {
				Expect(pdb.Spec.MaxUnavailable).To(Equal(&maxUnavailable))
				Expect(pdb.Spec.MinAvailable).To(BeNil())
			} else {
				Expect(pdb.Spec.MinAvailable).To(Equal(&minAvailable))
				Expect(pdb.Spec.MaxUnavailable).To(BeNil())
			}
		}

		suite.UsingClusterBy(key.Name, "Removing PDB configurations")
		Eventually(func() error {
			err := k8sClient.Get(ctx, key, &updatedHumioCluster)
			if err != nil {
				return err
			}
			updatedHumioCluster.Spec.PodDisruptionBudget = nil
			for i := range updatedHumioCluster.Spec.NodePools {
				updatedHumioCluster.Spec.NodePools[i].PodDisruptionBudget = nil
			}
			return k8sClient.Update(ctx, &updatedHumioCluster)
		}, testTimeout, suite.TestInterval).Should(Succeed())

		suite.UsingClusterBy(key.Name, "Verifying PDBs are removed")
		Eventually(func() bool {
			var pdbs policyv1.PodDisruptionBudgetList
			err := k8sClient.List(ctx, &pdbs, &client.ListOptions{
				Namespace: toCreate.Namespace,
				LabelSelector: labels.SelectorFromSet(map[string]string{
					"app.kubernetes.io/managed-by": "humio-operator",
				}),
			})
			return err == nil && len(pdbs.Items) == 0
		}, testTimeout, suite.TestInterval).Should(BeTrue())

		suite.UsingClusterBy(key.Name, "Creating an orphaned PDB")
		orphanedPdb := &policyv1.PodDisruptionBudget{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("%s-orphaned-pdb", toCreate.Name),
				Namespace: toCreate.Namespace,
				Labels:    kubernetes.LabelsForHumio(toCreate.Name),
			},
			Spec: policyv1.PodDisruptionBudgetSpec{
				MinAvailable: &minAvailable,
				Selector: &metav1.LabelSelector{
					MatchLabels: kubernetes.LabelsForHumio(toCreate.Name),
				},
			},
		}
		Expect(k8sClient.Create(ctx, orphanedPdb)).Should(Succeed())

		suite.UsingClusterBy(key.Name, "Verifying orphaned PDB is cleaned up")
		Eventually(func() bool {
			err := k8sClient.Get(ctx, types.NamespacedName{
				Name:      fmt.Sprintf("%s-orphaned-pdb", toCreate.Name),
				Namespace: toCreate.Namespace,
			}, &pdb)
			return k8serrors.IsNotFound(err)
		}, testTimeout, suite.TestInterval).Should(BeTrue())

		suite.UsingClusterBy(key.Name, "Verifying PDB is created with MinAvailable and status is updated")
		Eventually(func() error {
			err := k8sClient.Get(ctx, types.NamespacedName{
				Name:      fmt.Sprintf("%s-pdb", toCreate.Name),
				Namespace: toCreate.Namespace,
			}, &pdb)
			if err != nil {
				return err
			}
			Expect(pdb.Spec.MinAvailable).To(Equal(&minAvailable))
			Expect(pdb.Spec.MaxUnavailable).To(BeNil())

			// Assert PDB status fields
			Expect(pdb.Status.DesiredHealthy).To(BeEquivalentTo(*toCreate.Spec.NodeCount))
			Expect(pdb.Status.CurrentHealthy).To(BeEquivalentTo(*toCreate.Spec.NodeCount))
			Expect(pdb.Status.DisruptionsAllowed).To(BeEquivalentTo(int(*toCreate.Spec.NodeCount) - int(pdb.Spec.MinAvailable.IntVal)))

			return nil
		}, testTimeout, suite.TestInterval).Should(Succeed())
	})
	It("Should enforce MinAvailable PDB rule during pod deletion", func() {
		key := types.NamespacedName{
			Name:      "humiocluster-pdb-enforce",
			Namespace: testProcessNamespace,
		}
		toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
		toCreate.Spec.NodeCount = ptr.To(int32(3))
		toCreate.Spec.PodDisruptionBudget = &humiov1alpha1.HumioPodDisruptionBudgetSpec{
			MinAvailable: &intstr.IntOrString{Type: intstr.Int, IntVal: 2},
		}

		suite.UsingClusterBy(key.Name, "Creating the cluster successfully with PDB spec")
		ctx := context.Background()
		suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
		defer suite.CleanupCluster(ctx, k8sClient, toCreate)

		suite.UsingClusterBy(key.Name, "Verifying PDB exists")
		var pdb policyv1.PodDisruptionBudget
		Eventually(func() error {
			return k8sClient.Get(ctx, types.NamespacedName{
				Name:      fmt.Sprintf("%s-pdb", toCreate.Name),
				Namespace: key.Namespace,
			}, &pdb)
		}, testTimeout, suite.TestInterval).Should(Succeed())

		suite.UsingClusterBy(key.Name, "Verifying initial pod count")
		var pods []corev1.Pod
		hnp := controller.NewHumioNodeManagerFromHumioCluster(toCreate)
		Eventually(func() int {
			clusterPods, err := kubernetes.ListPods(ctx, k8sClient, key.Namespace, hnp.GetPodLabels())
			if err != nil {
				return 0
			}
			pods = clusterPods
			return len(clusterPods)
		}, testTimeout, suite.TestInterval).Should(Equal(3))

		suite.UsingClusterBy(key.Name, "Marking pods as Ready")
		for _, pod := range pods {
			_ = suite.MarkPodAsRunningIfUsingEnvtest(ctx, k8sClient, pod, key.Name)
		}

		suite.UsingClusterBy(key.Name, "Attempting to delete a pod")
		podToDelete := &pods[0]
		Expect(k8sClient.Delete(ctx, podToDelete)).To(Succeed())

		suite.UsingClusterBy(key.Name, "Verifying pod count after deletion")
		Eventually(func() int {
			clusterPods, err := kubernetes.ListPods(ctx, k8sClient, key.Namespace, hnp.GetPodLabels())
			if err != nil {
				return 0
			}
			return len(clusterPods)
		}, testTimeout, suite.TestInterval).Should(Equal(2))

		suite.UsingClusterBy(key.Name, "Attempting to delete another pod")
		clusterPods, err := kubernetes.ListPods(ctx, k8sClient, key.Namespace, hnp.GetPodLabels())
		Expect(err).NotTo(HaveOccurred())

		podToDelete = &clusterPods[0]
		err = k8sClient.Delete(ctx, podToDelete)
		Expect(err).To(HaveOccurred())

		var statusErr *k8serrors.StatusError
		Expect(errors.As(err, &statusErr)).To(BeTrue())
		Expect(statusErr.ErrStatus.Reason).To(Equal(metav1.StatusReasonForbidden))
		Expect(statusErr.ErrStatus.Message).To(ContainSubstring("violates PodDisruptionBudget"))
	})

})

// TODO: Consider refactoring goroutine to a "watcher". https://book-v1.book.kubebuilder.io/beyond_basics/controller_watches
//
//	Using a for-loop executing ListPods will only see snapshots in time and we could easily miss
//	a point in time where we have too many pods that are not ready.
func monitorMaxUnavailableWithZoneAwareness(ctx context.Context, k8sClient client.Client, toCreate humiov1alpha1.HumioCluster, forever chan struct{}, mostNumPodsSeenUnavailable *int, mostNumZonesWithPodsSeenUnavailable *int) {
	hnp := controller.NewHumioNodeManagerFromHumioCluster(&toCreate)
	for {
		select {
		case <-ctx.Done(): // if cancel() execute
			forever <- struct{}{}
			return
		default:
			// Assume all is unavailable, and decrement number each time we see one that is working
			unavailableThisRound := hnp.GetNodeCount()
			zonesWithPodsSeenUnavailable := []string{}

			pods, _ := kubernetes.ListPods(ctx, k8sClient, hnp.GetNamespace(), hnp.GetPodLabels())
			for _, pod := range pods {
				if pod.Status.Phase == corev1.PodRunning {
					for _, containerStatus := range pod.Status.ContainerStatuses {
						if containerStatus.Ready {
							unavailableThisRound--
						} else {
							if pod.Spec.NodeName != "" {
								zone, _ := kubernetes.GetZoneForNodeName(ctx, k8sClient, pod.Spec.NodeName)
								if !slices.Contains(zonesWithPodsSeenUnavailable, zone) {
									zonesWithPodsSeenUnavailable = append(zonesWithPodsSeenUnavailable, zone)
								}
							}
						}
					}
				}
			}
			// Save the number of unavailable pods in this round
			*mostNumPodsSeenUnavailable = max(*mostNumPodsSeenUnavailable, unavailableThisRound)
			*mostNumZonesWithPodsSeenUnavailable = max(*mostNumZonesWithPodsSeenUnavailable, len(zonesWithPodsSeenUnavailable))
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// TODO: Consider refactoring goroutine to a "watcher". https://book-v1.book.kubebuilder.io/beyond_basics/controller_watches
//
//	Using a for-loop executing ListPods will only see snapshots in time and we could easily miss
//	a point in time where we have too many pods that are not ready.
func monitorMaxUnavailableWithoutZoneAwareness(ctx context.Context, k8sClient client.Client, toCreate humiov1alpha1.HumioCluster, forever chan struct{}, mostNumPodsSeenUnavailable *int) {
	hnp := controller.NewHumioNodeManagerFromHumioCluster(&toCreate)
	for {
		select {
		case <-ctx.Done(): // if cancel() execute
			forever <- struct{}{}
			return
		default:
			// Assume all is unavailable, and decrement number each time we see one that is working
			unavailableThisRound := hnp.GetNodeCount()

			pods, _ := kubernetes.ListPods(ctx, k8sClient, hnp.GetNamespace(), hnp.GetPodLabels())
			for _, pod := range pods {
				if pod.Status.Phase == corev1.PodRunning {
					for _, containerStatus := range pod.Status.ContainerStatuses {
						if containerStatus.Ready {
							unavailableThisRound--
						}
					}
				}
			}
			// Save the number of unavailable pods in this round
			*mostNumPodsSeenUnavailable = max(*mostNumPodsSeenUnavailable, unavailableThisRound)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// TODO: Consider refactoring goroutine to a "watcher". https://book-v1.book.kubebuilder.io/beyond_basics/controller_watches
//
//	Using a for-loop will only see snapshots in time and we could easily miss a point in time where multiple node pools have the node pool state we are filtering for
func monitorMaxNumberNodePoolsWithSpecificNodePoolStatus(ctx context.Context, k8sClient client.Client, key types.NamespacedName, forever chan struct{}, mostNumNodePoolsWithSpecificNodePoolStatus *int, nodePoolState string) {
	updatedHumioCluster := humiov1alpha1.HumioCluster{}

	for {
		select {
		case <-ctx.Done(): // if cancel() execute
			forever <- struct{}{}
			return
		default:
			numNodePoolsWithSpecificState := 0

			_ = k8sClient.Get(ctx, key, &updatedHumioCluster)
			for _, poolStatus := range updatedHumioCluster.Status.NodePoolStatus {
				if poolStatus.State == nodePoolState {
					numNodePoolsWithSpecificState++
				}
			}
			// Save the number of node pools with the node pool state this round
			*mostNumNodePoolsWithSpecificNodePoolStatus = max(*mostNumNodePoolsWithSpecificNodePoolStatus, numNodePoolsWithSpecificState)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

var _ = Describe("HumioCluster Telemetry Integration", func() {
	Context("Telemetry with Running HumioCluster", Label("envtest", "dummy", "real"), func() {
		It("Should create and manage telemetry for running cluster", func() {
			ctx := context.Background()

			clusterKey := types.NamespacedName{
				Name:      "telemetry-e2e-cluster",
				Namespace: testProcessNamespace,
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioCluster telemetry end-to-end test")

			// Create cluster with initial basic configuration
			cluster := suite.ConstructBasicSingleNodeHumioCluster(clusterKey, true)
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, cluster, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)

			// Create telemetry token secret
			telemetrySecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "e2e-telemetry-token",
					Namespace: clusterKey.Namespace,
				},
				Data: map[string][]byte{
					"token": []byte("test-telemetry-token-e2e"),
				},
			}
			Expect(k8sClient.Create(ctx, telemetrySecret)).To(Succeed())

			// Enable telemetry on the running cluster
			Eventually(func() error {
				if err := k8sClient.Get(ctx, clusterKey, cluster); err != nil {
					return err
				}

				cluster.Spec.TelemetryConfig = &humiov1alpha1.HumioTelemetryConfig{
					ClusterIdentifier: "e2e-test-cluster",
					RemoteReport: &humiov1alpha1.HumioTelemetryRemoteReportConfig{
						URL: "https://localhost",
						Token: humiov1alpha1.VarSource{
							SecretKeyRef: &corev1.SecretKeySelector{
								LocalObjectReference: corev1.LocalObjectReference{
									Name: "e2e-telemetry-token",
								},
								Key: "token",
							},
						},
					},
					Collections: []humiov1alpha1.HumioTelemetryCollectionConfig{
						{
							Interval: "1d",
							Include:  []string{"license"},
						},
						{
							Interval: "15m",
							Include:  []string{"cluster_info"},
						},
					},
				}

				return k8sClient.Update(ctx, cluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			// Verify HumioTelemetryCollection resource is created
			telemetryCollectionKey := types.NamespacedName{
				Name:      fmt.Sprintf("%s-telemetry-collection", clusterKey.Name),
				Namespace: clusterKey.Namespace,
			}

			Eventually(func() error {
				telemetryCollection := &humiov1alpha1.HumioTelemetryCollection{}
				return k8sClient.Get(ctx, telemetryCollectionKey, telemetryCollection)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			// Verify HumioTelemetryExport resource is created
			telemetryExportKey := types.NamespacedName{
				Name:      fmt.Sprintf("%s-telemetry-export", clusterKey.Name),
				Namespace: clusterKey.Namespace,
			}

			Eventually(func() error {
				telemetryExport := &humiov1alpha1.HumioTelemetryExport{}
				return k8sClient.Get(ctx, telemetryExportKey, telemetryExport)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			// Verify telemetry collection configuration
			telemetryCollection := &humiov1alpha1.HumioTelemetryCollection{}
			Expect(k8sClient.Get(ctx, telemetryCollectionKey, telemetryCollection)).To(Succeed())
			Expect(telemetryCollection.Spec.ClusterIdentifier).To(Equal("e2e-test-cluster"))
			Expect(telemetryCollection.Spec.ManagedClusterName).To(Equal(clusterKey.Name))
			Expect(telemetryCollection.Spec.Collections).To(HaveLen(2))

			// Verify cluster status reflects telemetry
			Eventually(func() *humiov1alpha1.HumioTelemetryStatus {
				if err := k8sClient.Get(ctx, clusterKey, cluster); err != nil {
					return nil
				}
				return cluster.Status.TelemetryStatus
			}, testTimeout, suite.TestInterval).ShouldNot(BeNil())

			cluster = &humiov1alpha1.HumioCluster{}
			Expect(k8sClient.Get(ctx, clusterKey, cluster)).To(Succeed())
			Expect(cluster.Status.TelemetryStatus.Collections).ToNot(BeEmpty())
			Expect(cluster.Status.TelemetryStatus.Collections[0].Name).To(Equal(telemetryCollectionKey.Name))

			// Cleanup
			suite.CleanupCluster(ctx, k8sClient, cluster)
		})
	})

	Context("Bootstrap Token Auto Creation Control", Label("envtest", "dummy", "real"), func() {
		It("Should enter ConfigError state when autoCreate is false and no bootstrap token exists", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-bootstrap-false-no-token",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.BootstrapToken = &humiov1alpha1.HumioBootstrapTokenConfig{
				AutoCreate: helpers.BoolPtr(false),
			}

			ctx := context.Background()

			// Create the required license secret and other resources but NOT the bootstrap token
			suite.CreateLicenseSecretIfNeeded(ctx, key, k8sClient, toCreate, true)

			Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			suite.UsingClusterBy(key.Name, "Confirming cluster enters ConfigError state")
			Eventually(func() string {
				var updatedHumioCluster humiov1alpha1.HumioCluster
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return ""
				}
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioClusterStateConfigError))

			suite.UsingClusterBy(key.Name, "Confirming error message contains expected text")
			Eventually(func() string {
				var updatedHumioCluster humiov1alpha1.HumioCluster
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return ""
				}
				return updatedHumioCluster.Status.Message
			}, testTimeout, suite.TestInterval).Should(ContainSubstring("spec.bootstrapToken.autoCreate is false but no bootstrap token found"))
		})

		It("Should work correctly with user-provided bootstrap token when autoCreate is false", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-bootstrap-false-with-token",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)
			toCreate.Spec.BootstrapToken = &humiov1alpha1.HumioBootstrapTokenConfig{
				AutoCreate: helpers.BoolPtr(false),
			}

			ctx := context.Background()

			// Create user-provided bootstrap token BEFORE creating cluster
			userBootstrapToken := kubernetes.ConstructHumioBootstrapToken(key.Name, key.Namespace)
			Expect(k8sClient.Create(ctx, userBootstrapToken)).Should(Succeed())

			// Use existing helper pattern to create and bootstrap cluster
			suite.UsingClusterBy(key.Name, "Creating cluster with user-provided bootstrap token")
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			suite.UsingClusterBy(key.Name, "Confirming user-provided bootstrap token is used by the cluster")
			Eventually(func() error {
				// First, wait for the user bootstrap token to be ready
				var currentUserBootstrapToken humiov1alpha1.HumioBootstrapToken
				if err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      userBootstrapToken.Name,
					Namespace: userBootstrapToken.Namespace,
				}, &currentUserBootstrapToken); err != nil {
					return fmt.Errorf("failed to get user bootstrap token: %w", err)
				}

				if currentUserBootstrapToken.Status.State != humiov1alpha1.HumioBootstrapTokenStateReady {
					return fmt.Errorf("user bootstrap token not ready yet, state: %s", currentUserBootstrapToken.Status.State)
				}

				// Validate the bootstrap token has the expected structure
				if currentUserBootstrapToken.Status.HashedTokenSecretKeyRef.SecretKeyRef == nil {
					return fmt.Errorf("userBootstrapToken.Status.HashedTokenSecretKeyRef.SecretKeyRef is nil")
				}

				// Get the current HumioCluster to check its status
				var currentHumioCluster humiov1alpha1.HumioCluster
				if err := k8sClient.Get(ctx, key, &currentHumioCluster); err != nil {
					return err
				}

				// Find the node pool status for the main cluster (same name as cluster)
				var nodePoolStatus *humiov1alpha1.HumioNodePoolStatus
				for _, status := range currentHumioCluster.Status.NodePoolStatus {
					if status.Name == key.Name {
						nodePoolStatus = &status
						break
					}
				}

				if nodePoolStatus == nil {
					return fmt.Errorf("node pool status not found for cluster %s", key.Name)
				}

				// Get the expected hash from the user-provided bootstrap token
				secretKeyRef := currentUserBootstrapToken.Status.HashedTokenSecretKeyRef.SecretKeyRef
				if secretKeyRef.Name == "" {
					return fmt.Errorf("bootstrap token secret name is empty")
				}
				if secretKeyRef.Key == "" {
					return fmt.Errorf("bootstrap token secret key is empty")
				}

				bootstrapTokenSecret := &corev1.Secret{}
				if err := k8sClient.Get(ctx, types.NamespacedName{
					Namespace: currentUserBootstrapToken.Namespace,
					Name:      secretKeyRef.Name,
				}, bootstrapTokenSecret); err != nil {
					return fmt.Errorf("failed to get bootstrap token secret: %w", err)
				}

				if bootstrapTokenSecret.Data == nil {
					return fmt.Errorf("bootstrap token secret data is nil")
				}

				secretData, exists := bootstrapTokenSecret.Data[secretKeyRef.Key]
				if !exists {
					return fmt.Errorf("bootstrap token secret key %s not found", secretKeyRef.Key)
				}
				if len(secretData) == 0 {
					return fmt.Errorf("bootstrap token secret data is empty")
				}

				expectedHash := helpers.AsSHA256(string(secretData))

				// Check that the cluster's desired bootstrap token hash matches the user-provided token
				if nodePoolStatus.DesiredBootstrapTokenHash != expectedHash {
					return fmt.Errorf("expected bootstrap token hash %s, got %s", expectedHash, nodePoolStatus.DesiredBootstrapTokenHash)
				}

				return nil
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Confirming cluster enters Running state")
			Eventually(func() string {
				var updatedHumioCluster humiov1alpha1.HumioCluster
				err := k8sClient.Get(ctx, key, &updatedHumioCluster)
				if err != nil {
					return ""
				}
				return updatedHumioCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioClusterStateRunning))
		})
	})

	Context("Humio Cluster expireAfter with Karpenter eviction protection", Label("envtest", "dummy", "real"), func() {
		It("Should create eviction-protection PDB while a pod is terminating and remove it when stable", func() {
			key := types.NamespacedName{
				Name:      "humiocluster-expire-karpenter",
				Namespace: testProcessNamespace,
			}
			toCreate := suite.ConstructBasicSingleNodeHumioCluster(key, true)

			suite.UsingClusterBy(key.Name, "Creating the cluster successfully")
			ctx := context.Background()
			suite.CreateAndBootstrapCluster(ctx, k8sClient, testHumioClient, toCreate, true, humiov1alpha1.HumioClusterStateRunning, testTimeout)
			defer suite.CleanupCluster(ctx, k8sClient, toCreate)

			suite.UsingClusterBy(key.Name, "Enabling expireAfter and eviction protection")
			var updatedHumioCluster humiov1alpha1.HumioCluster
			Eventually(func() error {
				if err := k8sClient.Get(ctx, key, &updatedHumioCluster); err != nil {
					return err
				}
				// 1h is the minimum CRD-allowed value. Test verifies PDB lifecycle via
				// manual pod deletion rather than waiting for pods to expire.
				minExpiry := metav1.Duration{Duration: 1 * time.Hour}
				updatedHumioCluster.Spec.ExpireAfter = &minExpiry
				updatedHumioCluster.Spec.OperatorFeatureFlags.EnableEvictionProtectionDuringMaintenance = true
				return k8sClient.Update(ctx, &updatedHumioCluster)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Deleting a pod to simulate expireAfter eviction and trigger PDB creation")
			pods, err := kubernetes.ListPods(ctx, k8sClient, key.Namespace,
				controller.NewHumioNodeManagerFromHumioCluster(toCreate).GetNodePoolLabels())
			Expect(err).Should(Succeed())
			Expect(pods).ShouldNot(BeEmpty())
			// envtest has no kubelet, so a plain Delete removes the pod before isClusterStable ever observes DeletionTimestamp. A finalizer holds the pod in Terminating so the operator sees the same state a real cluster's grace-period window would present.
			target := pods[0]
			target.Finalizers = append(target.Finalizers, "humio.com/test-hold")
			Expect(k8sClient.Update(ctx, &target)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, &target)).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Verifying eviction-protection PDB is created while pod is terminating")
			pdbKey := types.NamespacedName{
				Name:      fmt.Sprintf("%s-eviction-protection", key.Name),
				Namespace: key.Namespace,
			}
			Eventually(func() error {
				var pdb policyv1.PodDisruptionBudget
				return k8sClient.Get(ctx, pdbKey, &pdb)
			}, testTimeout, suite.TestInterval).Should(Succeed(), "eviction-protection PDB should exist while a pod is terminating")

			suite.UsingClusterBy(key.Name, "Verifying PDB has maxUnavailable=0 to block Karpenter node consolidation")
			var pdb policyv1.PodDisruptionBudget
			Expect(k8sClient.Get(ctx, pdbKey, &pdb)).Should(Succeed())
			Expect(pdb.Spec.MaxUnavailable).ToNot(BeNil())
			Expect(pdb.Spec.MaxUnavailable.IntValue()).To(Equal(0))

			suite.UsingClusterBy(key.Name, "Removing finalizer so the pod can complete termination and the cluster returns to stable")
			Eventually(func() error {
				var held corev1.Pod
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: target.Name, Namespace: target.Namespace}, &held); err != nil {
					return err
				}
				held.Finalizers = nil
				return k8sClient.Update(ctx, &held)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(key.Name, "Verifying PDB is removed once the cluster returns to stable (all pods ready)")
			Eventually(func() bool {
				var pdb policyv1.PodDisruptionBudget
				err := k8sClient.Get(ctx, pdbKey, &pdb)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue(), "eviction-protection PDB should be removed once all pods are ready")
		})
	})
})
