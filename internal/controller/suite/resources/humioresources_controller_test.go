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
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"

	humioapi "github.com/humio/humio-operator/internal/api"
	"github.com/humio/humio-operator/internal/api/humiographql"
	"github.com/humio/humio-operator/internal/helpers"
	"github.com/humio/humio-operator/internal/kubernetes"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	"github.com/humio/humio-operator/internal/controller"
	"github.com/humio/humio-operator/internal/controller/suite"
)

const (
	emailActionExample         string = "example@example.com"
	expectedSecretValueExample string = "secret-token"
	totalCRDs                  int    = 35 // Bump this as we introduce new CRD's
	exampleIPFilter            string = "example-ipfilter"
)

var _ = Describe("Humio Resources Controllers", func() {
	BeforeEach(func() {
		// failed test runs that don't clean up leave resources behind.
		humioClient.ClearHumioClientConnections(testRepoName)
	})

	AfterEach(func() {
		// Add any teardown steps that needs to be executed after each test
		humioClient.ClearHumioClientConnections(testRepoName)
	})

	// Add Tests for OpenAPI validation (or additional CRD features) specified in
	// your API definition.
	// Avoid adding tests for vanilla CRUD operations because they would
	// test Kubernetes API server, which isn't the goal here.
	Context("Humio Ingest Token", Label("envtest", "dummy", "real"), func() {
		It("should handle ingest token with target secret correctly", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humioingesttoken-with-token-secret",
				Namespace: clusterKey.Namespace,
			}

			initialParserName := "json"
			toCreateIngestToken := &humiov1alpha1.HumioIngestToken{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioIngestTokenSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               key.Name,
					ParserName:         &initialParserName,
					RepositoryName:     testRepo.Spec.Name,
					TokenSecretName:    "target-secret-1",
					AllowDataDeletion:  true,
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken: Creating the ingest token with token secret successfully")
			Expect(k8sClient.Create(ctx, toCreateIngestToken)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateIngestToken, testTimeout) })

			fetchedIngestToken := &humiov1alpha1.HumioIngestToken{}
			suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken: Verifying Ready condition is set")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedIngestToken)
				if err != nil {
					return false
				}
				readyCondition := meta.FindStatusCondition(fetchedIngestToken.Status.Conditions,
					humiov1alpha1.IngestTokenConditionTypeReady)
				return readyCondition != nil &&
					readyCondition.Status == metav1.ConditionTrue &&
					readyCondition.Reason == humiov1alpha1.IngestTokenReasonReady
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken: Verifying backward compatible State field is maintained")
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedIngestToken)
				return fetchedIngestToken.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioIngestTokenStateExists))
			Expect(fetchedIngestToken.Status.State).Should(Equal(humiov1alpha1.HumioIngestTokenStateExists))

			ingestTokenSecret := &corev1.Secret{}
			Eventually(func() error {
				return k8sClient.Get(
					ctx,
					types.NamespacedName{
						Namespace: key.Namespace,
						Name:      toCreateIngestToken.Spec.TokenSecretName,
					},
					ingestTokenSecret)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Expect(string(ingestTokenSecret.Data["token"])).ToNot(BeEmpty())
			Expect(ingestTokenSecret.OwnerReferences).Should(HaveLen(1))

			suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken: Checking correct parser assigned to ingest token")
			var humioIngestToken *humiographql.IngestTokenDetails
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})
			Eventually(func() *humiographql.IngestTokenDetailsParser {
				humioIngestToken, _ = humioClient.GetIngestToken(ctx, humioHttpClient, fetchedIngestToken)
				if humioIngestToken != nil {
					return humioIngestToken.Parser
				}
				return nil
			}, testTimeout, suite.TestInterval).Should(BeEquivalentTo(&humiographql.IngestTokenDetailsParser{Name: initialParserName}))

			suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken: Updating parser for ingest token")
			updatedParserName := "accesslog"
			Eventually(func() error {
				if err := k8sClient.Get(ctx, key, fetchedIngestToken); err != nil {
					return err
				}
				fetchedIngestToken.Spec.ParserName = &updatedParserName
				return k8sClient.Update(ctx, fetchedIngestToken)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() *humiographql.IngestTokenDetailsParser {
				humioIngestToken, err = humioClient.GetIngestToken(ctx, humioHttpClient, fetchedIngestToken)
				if humioIngestToken != nil {
					return humioIngestToken.Parser
				}
				return nil
			}, testTimeout, suite.TestInterval).Should(BeEquivalentTo(&humiographql.IngestTokenDetailsParser{Name: updatedParserName}))

			suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken: Deleting ingest token secret successfully adds back secret")
			Expect(
				k8sClient.Delete(
					ctx,
					&corev1.Secret{
						ObjectMeta: metav1.ObjectMeta{
							Namespace: key.Namespace,
							Name:      toCreateIngestToken.Spec.TokenSecretName,
						},
					},
				),
			).Should(Succeed())

			Eventually(func() error {
				return k8sClient.Get(
					ctx,
					types.NamespacedName{
						Namespace: key.Namespace,
						Name:      toCreateIngestToken.Spec.TokenSecretName,
					},
					ingestTokenSecret)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Expect(string(ingestTokenSecret.Data["token"])).ToNot(BeEmpty())

			suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedIngestToken)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedIngestToken)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("should handle ingest without token target secret correctly", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humioingesttoken-without-token-secret",
				Namespace: clusterKey.Namespace,
			}

			toCreateIngestToken := &humiov1alpha1.HumioIngestToken{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioIngestTokenSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               key.Name,
					ParserName:         helpers.StringPtr("accesslog"),
					RepositoryName:     testRepo.Spec.Name,
					AllowDataDeletion:  true,
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken: Creating the ingest token without token secret successfully")
			Expect(k8sClient.Create(ctx, toCreateIngestToken)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateIngestToken, testTimeout) })

			fetchedIngestToken := &humiov1alpha1.HumioIngestToken{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedIngestToken)
				return fetchedIngestToken.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioIngestTokenStateExists))

			suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken: Checking we do not create a token secret")
			var allSecrets corev1.SecretList
			_ = k8sClient.List(ctx, &allSecrets, client.InNamespace(fetchedIngestToken.Namespace))
			for _, secret := range allSecrets.Items {
				for _, owner := range secret.OwnerReferences {
					Expect(owner.Name).ShouldNot(BeIdenticalTo(fetchedIngestToken.Name))
				}
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken: Enabling token secret name successfully creates secret")
			Eventually(func() error {
				if err := k8sClient.Get(ctx, key, fetchedIngestToken); err != nil {
					return err
				}
				fetchedIngestToken.Spec.TokenSecretName = "target-secret-2"
				fetchedIngestToken.Spec.TokenSecretLabels = map[string]string{
					"custom-label": "custom-value",
				}
				fetchedIngestToken.Spec.TokenSecretAnnotations = map[string]string{
					"custom-annotation": "custom-value",
				}
				return k8sClient.Update(ctx, fetchedIngestToken)
			}, testTimeout, suite.TestInterval).Should(Succeed())
			ingestTokenSecret := &corev1.Secret{}
			Eventually(func() error {
				return k8sClient.Get(
					ctx,
					types.NamespacedName{
						Namespace: fetchedIngestToken.Namespace,
						Name:      fetchedIngestToken.Spec.TokenSecretName,
					},
					ingestTokenSecret)
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(ingestTokenSecret.Labels).Should(HaveKeyWithValue("custom-label", "custom-value"))
			Expect(ingestTokenSecret.Annotations).Should(HaveKeyWithValue("custom-annotation", "custom-value"))

			Expect(string(ingestTokenSecret.Data["token"])).ToNot(BeEmpty())

			suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedIngestToken)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedIngestToken)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("should handle ingest token without parser correctly", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humioingesttoken-without-parser",
				Namespace: clusterKey.Namespace,
			}

			toCreateIngestToken := &humiov1alpha1.HumioIngestToken{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioIngestTokenSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               key.Name,
					RepositoryName:     testRepo.Spec.Name,
					AllowDataDeletion:  true,
				},
			}

			var humioIngestToken *humiographql.IngestTokenDetails
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})

			suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken: Creating the ingest token without parser successfully")
			Expect(k8sClient.Create(ctx, toCreateIngestToken)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateIngestToken, testTimeout) })

			suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken: Checking we do not have a parser assigned")
			fetchedIngestToken := &humiov1alpha1.HumioIngestToken{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedIngestToken)
				return fetchedIngestToken.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioIngestTokenStateExists))
			Expect(fetchedIngestToken.Spec.ParserName).Should(BeNil())

			suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken: Updating parser update the k8s/LS resource")
			Eventually(func() error {
				if err := k8sClient.Get(ctx, key, fetchedIngestToken); err != nil {
					return err
				}
				fetchedIngestToken.Spec.ParserName = helpers.StringPtr("accesslog")
				return k8sClient.Update(ctx, fetchedIngestToken)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedIngestToken)
				if fetchedIngestToken.Spec.ParserName != nil {
					return *fetchedIngestToken.Spec.ParserName
				}
				return ""
			}, testTimeout, suite.TestInterval).Should(Equal("accesslog"))

			Eventually(func() *humiographql.IngestTokenDetailsParser {
				humioIngestToken, err = humioClient.GetIngestToken(ctx, humioHttpClient, fetchedIngestToken)
				return humioIngestToken.Parser
			}, testTimeout, suite.TestInterval).Should(BeEquivalentTo(&humiographql.IngestTokenDetailsParser{Name: "accesslog"}))

			suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedIngestToken)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedIngestToken)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("Creating ingest token pointing to non-existent managed cluster", func() {
			ctx := context.Background()
			keyErr := types.NamespacedName{
				Name:      "humioingesttoken-non-existent-managed-cluster",
				Namespace: clusterKey.Namespace,
			}
			toCreateIngestToken := &humiov1alpha1.HumioIngestToken{
				ObjectMeta: metav1.ObjectMeta{
					Name:      keyErr.Name,
					Namespace: keyErr.Namespace,
				},
				Spec: humiov1alpha1.HumioIngestTokenSpec{
					ManagedClusterName: "non-existent-managed-cluster",
					Name:               "ingesttokenname",
					ParserName:         helpers.StringPtr("accesslog"),
					RepositoryName:     testRepo.Spec.Name,
					TokenSecretName:    "thissecretname",
				},
			}
			Expect(k8sClient.Create(ctx, toCreateIngestToken)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateIngestToken, testTimeout) })

			suite.UsingClusterBy(clusterKey.Name, fmt.Sprintf("HumioIngestToken: Validates resource enters state %s", humiov1alpha1.HumioIngestTokenStateConfigError))
			fetchedIngestToken := &humiov1alpha1.HumioIngestToken{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, keyErr, fetchedIngestToken)
				return fetchedIngestToken.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioIngestTokenStateConfigError))

			suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedIngestToken)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, keyErr, fetchedIngestToken)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken: Creating ingest token pointing to non-existent external cluster")
			keyErr = types.NamespacedName{
				Name:      "humioingesttoken-non-existent-external-cluster",
				Namespace: clusterKey.Namespace,
			}
			toCreateIngestToken = &humiov1alpha1.HumioIngestToken{
				ObjectMeta: metav1.ObjectMeta{
					Name:      keyErr.Name,
					Namespace: keyErr.Namespace,
				},
				Spec: humiov1alpha1.HumioIngestTokenSpec{
					ExternalClusterName: "non-existent-external-cluster",
					Name:                "ingesttokenname",
					ParserName:          helpers.StringPtr("accesslog"),
					RepositoryName:      testRepo.Spec.Name,
					TokenSecretName:     "thissecretname",
				},
			}
			Expect(k8sClient.Create(ctx, toCreateIngestToken)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateIngestToken, testTimeout) })

			suite.UsingClusterBy(clusterKey.Name, fmt.Sprintf("HumioIngestToken: Validates resource enters state %s", humiov1alpha1.HumioIngestTokenStateConfigError))
			fetchedIngestToken = &humiov1alpha1.HumioIngestToken{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, keyErr, fetchedIngestToken)
				return fetchedIngestToken.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioIngestTokenStateConfigError))

			suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedIngestToken)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, keyErr, fetchedIngestToken)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		Context("Rename Tests", func() {
			It("should block ingest token rename without annotation", func() {
				ctx := context.Background()
				key := types.NamespacedName{
					Name:      "ingesttoken-rename-blocked",
					Namespace: clusterKey.Namespace,
				}

				toCreate := &humiov1alpha1.HumioIngestToken{
					ObjectMeta: metav1.ObjectMeta{
						Name:      key.Name,
						Namespace: key.Namespace,
					},
					Spec: humiov1alpha1.HumioIngestTokenSpec{
						ManagedClusterName: clusterKey.Name,
						Name:               "original-ingesttoken",
						RepositoryName:     testRepo.Spec.Name,
					},
				}

				suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken: Creating ingest token")
				Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
				DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })

				fetched := &humiov1alpha1.HumioIngestToken{}
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioIngestTokenStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken: Attempting rename without annotation")
				Eventually(func() error {
					if err := k8sClient.Get(ctx, key, fetched); err != nil {
						return err
					}
					fetched.Spec.Name = "renamed-ingesttoken"
					return k8sClient.Update(ctx, fetched)
				}, testTimeout, suite.TestInterval).Should(Succeed())

				suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken: Verifying ConfigError state")
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioIngestTokenStateConfigError))

				suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken: Cleaning up")
				Expect(k8sClient.Delete(ctx, fetched)).Should(Succeed())
				Eventually(func() bool {
					err := k8sClient.Get(ctx, key, fetched)
					return k8serrors.IsNotFound(err)
				}, testTimeout, suite.TestInterval).Should(BeTrue())
			})

			It("should delete-recreate ingest token with annotation", func() {
				ctx := context.Background()
				key := types.NamespacedName{
					Name:      "ingesttoken-rename-allowed",
					Namespace: clusterKey.Namespace,
				}

				toCreate := &humiov1alpha1.HumioIngestToken{
					ObjectMeta: metav1.ObjectMeta{
						Name:      key.Name,
						Namespace: key.Namespace,
					},
					Spec: humiov1alpha1.HumioIngestTokenSpec{
						ManagedClusterName: clusterKey.Name,
						Name:               "original-ingesttoken-allowed",
						RepositoryName:     testRepo.Spec.Name,
						AllowDataDeletion:  true,
					},
				}

				suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken: Creating ingest token")
				Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
				DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })

				fetched := &humiov1alpha1.HumioIngestToken{}
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioIngestTokenStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken: Adding allow-rename annotation and renaming")
				Eventually(func() error {
					if err := k8sClient.Get(ctx, key, fetched); err != nil {
						return err
					}
					if fetched.Annotations == nil {
						fetched.Annotations = make(map[string]string)
					}
					fetched.Annotations["humio.com/allow-rename"] = controller.AllowRenameAnnotationValue
					fetched.Spec.Name = "renamed-ingesttoken-allowed"
					return k8sClient.Update(ctx, fetched)
				}, testTimeout, suite.TestInterval).Should(Succeed())

				suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken: Verifying ingest token was recreated")
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioIngestTokenStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken: Cleaning up")
				Expect(k8sClient.Delete(ctx, fetched)).Should(Succeed())
				Eventually(func() bool {
					err := k8sClient.Get(ctx, key, fetched)
					return k8serrors.IsNotFound(err)
				}, testTimeout, suite.TestInterval).Should(BeTrue())
			})
		})
	})

	Context("HumioIngestToken - AllowDataDeletion", Label("envtest", "dummy", "real"), func() {
		It("should block deletion when allowDataDeletion is false", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humioingesttoken-no-deletion",
				Namespace: clusterKey.Namespace,
			}

			toCreateIngestToken := &humiov1alpha1.HumioIngestToken{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioIngestTokenSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               "token-no-deletion",
					RepositoryName:     testRepo.Spec.Name,
					AllowDataDeletion:  false, // Block deletion
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken AllowDataDeletion: Creating token with allowDataDeletion=false")
			Expect(k8sClient.Create(ctx, toCreateIngestToken)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateIngestToken, testTimeout) })

			fetchedToken := &humiov1alpha1.HumioIngestToken{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedToken)
				return fetchedToken.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioIngestTokenStateExists))

			// Verify finalizer present
			Expect(fetchedToken.GetFinalizers()).To(ContainElement(controller.HumioFinalizer))

			// Attempt deletion
			suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken AllowDataDeletion: Attempting deletion (should block)")
			Expect(k8sClient.Delete(ctx, fetchedToken)).Should(Succeed())

			// Verify resource stuck in deletion
			suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken AllowDataDeletion: Verifying deletion is blocked")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedToken)
				return err == nil && fetchedToken.GetDeletionTimestamp() != nil
			}, testTimeout, suite.TestInterval).Should(BeTrue())
			Consistently(func() bool {
				err := k8sClient.Get(ctx, key, fetchedToken)
				return err == nil && fetchedToken.GetDeletionTimestamp() != nil
			}, suite.DeletionBlockedWindow, suite.TestInterval).Should(BeTrue())

			// Verify finalizer still present (blocked)
			Expect(fetchedToken.GetFinalizers()).To(ContainElement(controller.HumioFinalizer))

			// Cleanup: Remove the stuck resource by removing its finalizer
			// Note: In production, users would need to manually remove the finalizer or set allowDataDeletion=true before deletion
			suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken AllowDataDeletion: Cleaning up stuck resource")
			Eventually(func() error {
				_ = k8sClient.Get(ctx, key, fetchedToken)
				fetchedToken.SetFinalizers([]string{})
				return k8sClient.Update(ctx, fetchedToken)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedToken)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("should allow deletion when allowDataDeletion is true", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humioingesttoken-with-deletion",
				Namespace: clusterKey.Namespace,
			}

			toCreateIngestToken := &humiov1alpha1.HumioIngestToken{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioIngestTokenSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               "token-with-deletion",
					RepositoryName:     testRepo.Spec.Name,
					AllowDataDeletion:  true, // Allow deletion
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken AllowDataDeletion: Creating token with allowDataDeletion=true")
			Expect(k8sClient.Create(ctx, toCreateIngestToken)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateIngestToken, testTimeout) })

			fetchedToken := &humiov1alpha1.HumioIngestToken{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedToken)
				return fetchedToken.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioIngestTokenStateExists))

			// Delete and verify success
			suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken AllowDataDeletion: Deleting token (should succeed)")
			Expect(k8sClient.Delete(ctx, fetchedToken)).Should(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken AllowDataDeletion: Verifying token is deleted")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedToken)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})
	})

	Context("HumioIngestToken - Force Finalize", Label("envtest", "dummy", "real"), func() {
		It("should force-finalize when annotation present", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humioingesttoken-force-finalize",
				Namespace: clusterKey.Namespace,
			}

			toCreateIngestToken := &humiov1alpha1.HumioIngestToken{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioIngestTokenSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               "token-force-finalize",
					RepositoryName:     testRepo.Spec.Name,
					AllowDataDeletion:  false, // Block deletion
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken Force-Finalize: Creating token with allowDataDeletion=false")
			Expect(k8sClient.Create(ctx, toCreateIngestToken)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateIngestToken, testTimeout) })

			fetchedToken := &humiov1alpha1.HumioIngestToken{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedToken)
				return fetchedToken.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioIngestTokenStateExists))

			// Verify finalizer present
			Expect(fetchedToken.GetFinalizers()).To(ContainElement(controller.HumioFinalizer))

			// Attempt deletion (will be blocked by allowDataDeletion=false)
			suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken Force-Finalize: Triggering deletion (should block)")
			Expect(k8sClient.Delete(ctx, fetchedToken)).Should(Succeed())

			// Verify resource stuck in deletion
			suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken Force-Finalize: Verifying deletion is blocked")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedToken)
				return err == nil && fetchedToken.GetDeletionTimestamp() != nil
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			// Verify finalizer still present (blocked)
			Expect(fetchedToken.GetFinalizers()).To(ContainElement(controller.HumioFinalizer))

			// Add force-finalize annotation
			suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken Force-Finalize: Adding force-finalize annotation")
			Eventually(func() error {
				_ = k8sClient.Get(ctx, key, fetchedToken)
				if fetchedToken.Annotations == nil {
					fetchedToken.Annotations = make(map[string]string)
				}
				fetchedToken.Annotations[controller.ForceFinalizerAnnotation] = controller.ForceFinalizerAnnotationValue
				return k8sClient.Update(ctx, fetchedToken)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			// Verify finalizer removed and resource deleted
			suite.UsingClusterBy(clusterKey.Name, "HumioIngestToken Force-Finalize: Verifying force-finalize removes finalizer")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedToken)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue(), "Resource should be deleted after force-finalize")
		})
	})

	Context("Humio Repository and View", Label("envtest", "dummy", "real"), func() {
		It("should handle resources correctly", func() {
			ctx := context.Background()
			suite.UsingClusterBy(clusterKey.Name, "HumioRepository: Should handle repository correctly")
			key := types.NamespacedName{
				Name:      "humiorepository",
				Namespace: clusterKey.Namespace,
			}

			toCreateRepository := &humiov1alpha1.HumioRepository{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioRepositorySpec{
					ManagedClusterName: clusterKey.Name,
					Name:               "example-repository",
					Description:        helpers.StringPtr("important description"),
					Retention: humiov1alpha1.HumioRetention{
						TimeInDays:      helpers.Int32Ptr(30),
						IngestSizeInGB:  helpers.Int32Ptr(5),
						StorageSizeInGB: helpers.Int32Ptr(1),
					},
					AllowDataDeletion: true,
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioRepository: Creating the repository successfully")
			Expect(k8sClient.Create(ctx, toCreateRepository)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateRepository, testTimeout) })

			fetchedRepository := &humiov1alpha1.HumioRepository{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedRepository)
				return fetchedRepository.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioRepositoryStateExists))

			suite.UsingClusterBy(clusterKey.Name, "HumioRepository: Verifying Ready condition is set")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedRepository)
				if err != nil {
					return false
				}
				readyCondition := meta.FindStatusCondition(fetchedRepository.Status.Conditions,
					humiov1alpha1.RepositoryConditionTypeReady)
				return readyCondition != nil &&
					readyCondition.Status == metav1.ConditionTrue &&
					readyCondition.Reason == humiov1alpha1.RepositoryReasonReady
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			suite.UsingClusterBy(clusterKey.Name, "HumioRepository: Verifying backward compatible State field is maintained")
			Expect(fetchedRepository.Status.State).Should(Equal(humiov1alpha1.HumioRepositoryStateExists))

			var initialRepository *humiographql.RepositoryDetails
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})
			Eventually(func() error {
				initialRepository, err = humioClient.GetRepository(ctx, humioHttpClient, toCreateRepository)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(initialRepository).ToNot(BeNil())

			var retentionInDays, ingestRetentionSizeGB, storageRetentionSizeGB float64
			if toCreateRepository.Spec.Retention.TimeInDays != nil {
				retentionInDays = float64(*toCreateRepository.Spec.Retention.TimeInDays)
			}
			if toCreateRepository.Spec.Retention.IngestSizeInGB != nil {
				ingestRetentionSizeGB = float64(*toCreateRepository.Spec.Retention.IngestSizeInGB)
			}
			if toCreateRepository.Spec.Retention.StorageSizeInGB != nil {
				storageRetentionSizeGB = float64(*toCreateRepository.Spec.Retention.StorageSizeInGB)
			}
			expectedInitialRepository := repositoryExpectation{
				Name:                   toCreateRepository.Spec.Name,
				Description:            toCreateRepository.Spec.Description,
				RetentionDays:          &retentionInDays,
				IngestRetentionSizeGB:  &ingestRetentionSizeGB,
				StorageRetentionSizeGB: &storageRetentionSizeGB,
				AutomaticSearch:        true,
			}
			Eventually(func() repositoryExpectation {
				initialRepository, err := humioClient.GetRepository(ctx, humioHttpClient, fetchedRepository)
				if err != nil {
					return repositoryExpectation{}
				}
				return repositoryExpectation{
					Name:                   initialRepository.GetName(),
					Description:            initialRepository.GetDescription(),
					RetentionDays:          initialRepository.GetTimeBasedRetention(),
					IngestRetentionSizeGB:  initialRepository.GetIngestSizeBasedRetention(),
					StorageRetentionSizeGB: initialRepository.GetStorageSizeBasedRetention(),
					SpaceUsed:              initialRepository.GetCompressedByteSize(),
					AutomaticSearch:        initialRepository.GetAutomaticSearch(),
				}
			}, testTimeout, suite.TestInterval).Should(BeEquivalentTo(expectedInitialRepository))

			suite.UsingClusterBy(clusterKey.Name, "HumioRepository: Updating the repository successfully")
			updatedDescription := "important description - now updated"
			updatedAutomaticSearch := helpers.BoolPtr(false)
			Eventually(func() error {
				if err := k8sClient.Get(ctx, key, fetchedRepository); err != nil {
					return err
				}
				fetchedRepository.Spec.Description = helpers.StringPtr(updatedDescription)
				fetchedRepository.Spec.AutomaticSearch = updatedAutomaticSearch
				return k8sClient.Update(ctx, fetchedRepository)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			var updatedRepository *humiographql.RepositoryDetails
			Eventually(func() error {
				updatedRepository, err = humioClient.GetRepository(ctx, humioHttpClient, fetchedRepository)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(updatedRepository).ToNot(BeNil())

			var updatedRetentionInDays, updatedIngestRetentionSizeGB, updatedStorageRetentionSizeGB float64
			if toCreateRepository.Spec.Retention.TimeInDays != nil {
				updatedRetentionInDays = float64(*fetchedRepository.Spec.Retention.TimeInDays)
			}
			if toCreateRepository.Spec.Retention.IngestSizeInGB != nil {
				updatedIngestRetentionSizeGB = float64(*fetchedRepository.Spec.Retention.IngestSizeInGB)
			}
			if toCreateRepository.Spec.Retention.StorageSizeInGB != nil {
				updatedStorageRetentionSizeGB = float64(*fetchedRepository.Spec.Retention.StorageSizeInGB)
			}
			expectedUpdatedRepository := repositoryExpectation{
				Name:                   fetchedRepository.Spec.Name,
				Description:            &updatedDescription,
				RetentionDays:          &updatedRetentionInDays,
				IngestRetentionSizeGB:  &updatedIngestRetentionSizeGB,
				StorageRetentionSizeGB: &updatedStorageRetentionSizeGB,
				AutomaticSearch:        helpers.BoolTrue(fetchedRepository.Spec.AutomaticSearch),
			}
			Eventually(func() repositoryExpectation {
				updatedRepository, err := humioClient.GetRepository(ctx, humioHttpClient, fetchedRepository)
				if err != nil {
					return repositoryExpectation{}
				}

				return repositoryExpectation{
					Name:                   updatedRepository.GetName(),
					Description:            updatedRepository.GetDescription(),
					RetentionDays:          updatedRepository.GetTimeBasedRetention(),
					IngestRetentionSizeGB:  updatedRepository.GetIngestSizeBasedRetention(),
					StorageRetentionSizeGB: updatedRepository.GetStorageSizeBasedRetention(),
					SpaceUsed:              updatedRepository.GetCompressedByteSize(),
					AutomaticSearch:        updatedRepository.GetAutomaticSearch(),
				}
			}, testTimeout, suite.TestInterval).Should(Equal(expectedUpdatedRepository))

			suite.UsingClusterBy(clusterKey.Name, "HumioRepository: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedRepository)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedRepository)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			suite.UsingClusterBy(clusterKey.Name, "HumioView: Should handle view correctly")
			viewKey := types.NamespacedName{
				Name:      "humioview",
				Namespace: clusterKey.Namespace,
			}

			repositoryToCreate := &humiov1alpha1.HumioRepository{
				ObjectMeta: metav1.ObjectMeta{
					Name:      viewKey.Name,
					Namespace: viewKey.Namespace,
				},
				Spec: humiov1alpha1.HumioRepositorySpec{
					ManagedClusterName: clusterKey.Name,
					Name:               "example-repository-view",
					Description:        helpers.StringPtr("important description"),
					Retention: humiov1alpha1.HumioRetention{
						TimeInDays:      helpers.Int32Ptr(30),
						IngestSizeInGB:  helpers.Int32Ptr(5),
						StorageSizeInGB: helpers.Int32Ptr(1),
					},
					AllowDataDeletion: true,
				},
			}

			connections := make([]humiov1alpha1.HumioViewConnection, 0, 1)
			connections = append(connections, humiov1alpha1.HumioViewConnection{
				RepositoryName: "example-repository-view",
				Filter:         "*",
			})
			viewToCreate := &humiov1alpha1.HumioView{
				ObjectMeta: metav1.ObjectMeta{
					Name:      viewKey.Name,
					Namespace: viewKey.Namespace,
				},
				Spec: humiov1alpha1.HumioViewSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               "example-view",
					Description:        "important description",
					Connections:        connections,
					AllowDataDeletion:  true,
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioView: Creating the repository successfully")
			Expect(k8sClient.Create(ctx, repositoryToCreate)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, repositoryToCreate, testTimeout) })

			fetchedRepo := &humiov1alpha1.HumioRepository{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, viewKey, fetchedRepo)
				return fetchedRepo.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioRepositoryStateExists))

			suite.UsingClusterBy(clusterKey.Name, "HumioView: Creating the view successfully in k8s")
			Expect(k8sClient.Create(ctx, viewToCreate)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, viewToCreate, testTimeout) })

			fetchedView := &humiov1alpha1.HumioView{}
			suite.UsingClusterBy(clusterKey.Name, "HumioView: Verifying Ready condition is set")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, viewKey, fetchedView)
				if err != nil {
					return false
				}
				readyCondition := meta.FindStatusCondition(fetchedView.Status.Conditions,
					humiov1alpha1.ViewConditionTypeReady)
				return readyCondition != nil &&
					readyCondition.Status == metav1.ConditionTrue &&
					readyCondition.Reason == humiov1alpha1.ViewReasonReady
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			suite.UsingClusterBy(clusterKey.Name, "HumioView: Verifying backward compatible State field is maintained")
			Eventually(func() string {
				_ = k8sClient.Get(ctx, viewKey, fetchedView)
				return fetchedView.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioViewStateExists))
			Expect(fetchedView.Status.State).Should(Equal(humiov1alpha1.HumioViewStateExists))

			suite.UsingClusterBy(clusterKey.Name, "HumioView: Creating the view successfully in Humio")
			var initialView *humiographql.GetSearchDomainSearchDomainView
			Eventually(func() error {
				initialView, err = humioClient.GetView(ctx, humioHttpClient, viewToCreate, false)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(initialView).ToNot(BeNil())

			expectedInitialView := humiographql.GetSearchDomainSearchDomainView{
				Typename:        helpers.StringPtr("View"),
				Id:              "",
				Name:            viewToCreate.Spec.Name,
				Description:     &viewToCreate.Spec.Description,
				Connections:     viewToCreate.GetViewConnections(),
				AutomaticSearch: true,
			}

			Eventually(func() humiographql.GetSearchDomainSearchDomainView {
				initialView, err := humioClient.GetView(ctx, humioHttpClient, fetchedView, false)
				if err != nil {
					return humiographql.GetSearchDomainSearchDomainView{}
				}

				// Ignore the ID
				initialView.Id = ""

				return *initialView
			}, testTimeout, suite.TestInterval).Should(Equal(expectedInitialView))

			suite.UsingClusterBy(clusterKey.Name, "HumioView: Updating the view successfully in k8s")
			updatedViewDescription := "important description - now updated"
			updatedConnections := []humiov1alpha1.HumioViewConnection{
				{
					RepositoryName: testRepo.Spec.Name,
					Filter:         "*",
				},
			}
			updatedViewAutomaticSearch := helpers.BoolPtr(false)
			Eventually(func() error {
				if err := k8sClient.Get(ctx, viewKey, fetchedView); err != nil {
					return err
				}
				fetchedView.Spec.Description = updatedViewDescription
				fetchedView.Spec.Connections = updatedConnections
				fetchedView.Spec.AutomaticSearch = updatedViewAutomaticSearch
				return k8sClient.Update(ctx, fetchedView)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "HumioView: Updating the view successfully in Humio")
			var updatedView *humiographql.GetSearchDomainSearchDomainView
			Eventually(func() error {
				updatedView, err = humioClient.GetView(ctx, humioHttpClient, fetchedView, false)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(updatedView).ToNot(BeNil())

			expectedUpdatedView := humiographql.GetSearchDomainSearchDomainView{
				Typename:        helpers.StringPtr("View"),
				Id:              "",
				Name:            viewToCreate.Spec.Name,
				Description:     &fetchedView.Spec.Description,
				Connections:     fetchedView.GetViewConnections(),
				AutomaticSearch: *fetchedView.Spec.AutomaticSearch,
			}
			Eventually(func() humiographql.GetSearchDomainSearchDomainView {
				updatedView, err := humioClient.GetView(ctx, humioHttpClient, fetchedView, false)
				if err != nil {
					return humiographql.GetSearchDomainSearchDomainView{}
				}

				// Ignore the ID
				updatedView.Id = ""

				return *updatedView
			}, testTimeout, suite.TestInterval).Should(Equal(expectedUpdatedView))

			suite.UsingClusterBy(clusterKey.Name, "HumioView: Successfully deleting the view")
			Expect(k8sClient.Delete(ctx, fetchedView)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, viewKey, fetchedView)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			suite.UsingClusterBy(clusterKey.Name, "HumioView: Successfully deleting the repo")
			Expect(k8sClient.Delete(ctx, fetchedRepo)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, viewKey, fetchedRepo)
				suite.UsingClusterBy(clusterKey.Name, fmt.Sprintf("Waiting for repo to get deleted. Current status: %#+v", fetchedRepo.Status))
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})
	})

	Context("HumioView - AllowDataDeletion", Label("envtest", "dummy", "real"), func() {
		It("should block deletion when allowDataDeletion is false", func() {
			ctx := context.Background()
			viewKey := types.NamespacedName{
				Name:      "test-view-no-deletion",
				Namespace: clusterKey.Namespace,
			}

			// Create repository for the view to connect to
			repoKey := types.NamespacedName{
				Name:      "test-view-repo-no-deletion",
				Namespace: clusterKey.Namespace,
			}
			repositoryToCreate := &humiov1alpha1.HumioRepository{
				ObjectMeta: metav1.ObjectMeta{
					Name:      repoKey.Name,
					Namespace: repoKey.Namespace,
				},
				Spec: humiov1alpha1.HumioRepositorySpec{
					ManagedClusterName: clusterKey.Name,
					Name:               "repo-for-view-no-deletion",
					AllowDataDeletion:  true,
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioView AllowDataDeletion: Creating the repository")
			Expect(k8sClient.Create(ctx, repositoryToCreate)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, repositoryToCreate, testTimeout) })

			fetchedRepo := &humiov1alpha1.HumioRepository{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, repoKey, fetchedRepo)
				return fetchedRepo.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioRepositoryStateExists))

			// Create view with deletion blocked
			toCreateView := &humiov1alpha1.HumioView{
				ObjectMeta: metav1.ObjectMeta{
					Name:      viewKey.Name,
					Namespace: viewKey.Namespace,
				},
				Spec: humiov1alpha1.HumioViewSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               "test-view-no-deletion",
					AllowDataDeletion:  false, // Block deletion
					Connections: []humiov1alpha1.HumioViewConnection{
						{
							RepositoryName: repositoryToCreate.Spec.Name,
							Filter:         "*",
						},
					},
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioView AllowDataDeletion: Creating the view with allowDataDeletion=false")
			Expect(k8sClient.Create(ctx, toCreateView)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateView, testTimeout) })

			fetchedView := &humiov1alpha1.HumioView{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, viewKey, fetchedView)
				return fetchedView.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioViewStateExists))

			// Verify finalizer present
			Expect(fetchedView.GetFinalizers()).To(ContainElement(controller.HumioFinalizer))

			// Attempt deletion
			suite.UsingClusterBy(clusterKey.Name, "HumioView AllowDataDeletion: Attempting deletion (should block)")
			Expect(k8sClient.Delete(ctx, fetchedView)).Should(Succeed())

			// Verify resource stuck in deletion (has deletionTimestamp but still exists)
			suite.UsingClusterBy(clusterKey.Name, "HumioView AllowDataDeletion: Verifying deletion is blocked")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, viewKey, fetchedView)
				return err == nil && fetchedView.GetDeletionTimestamp() != nil
			}, testTimeout, suite.TestInterval).Should(BeTrue())
			Consistently(func() bool {
				err := k8sClient.Get(ctx, viewKey, fetchedView)
				return err == nil && fetchedView.GetDeletionTimestamp() != nil
			}, suite.DeletionBlockedWindow, suite.TestInterval).Should(BeTrue())

			// Verify finalizer still present (blocked)
			Expect(fetchedView.GetFinalizers()).To(ContainElement(controller.HumioFinalizer))

			// Cleanup: Remove the stuck resource by removing its finalizer
			suite.UsingClusterBy(clusterKey.Name, "HumioView AllowDataDeletion: Cleaning up stuck resource")
			Eventually(func() error {
				_ = k8sClient.Get(ctx, viewKey, fetchedView)
				fetchedView.SetFinalizers([]string{})
				return k8sClient.Update(ctx, fetchedView)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() bool {
				err := k8sClient.Get(ctx, viewKey, fetchedView)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			// Clean up repository
			suite.UsingClusterBy(clusterKey.Name, "HumioView AllowDataDeletion: Cleaning up repository")
			Expect(k8sClient.Delete(ctx, fetchedRepo)).Should(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, repoKey, fetchedRepo)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("should allow deletion when allowDataDeletion is true", func() {
			ctx := context.Background()
			viewKey := types.NamespacedName{
				Name:      "test-view-with-deletion",
				Namespace: clusterKey.Namespace,
			}

			// Create repository for the view to connect to
			repoKey := types.NamespacedName{
				Name:      "test-view-repo-with-deletion",
				Namespace: clusterKey.Namespace,
			}
			repositoryToCreate := &humiov1alpha1.HumioRepository{
				ObjectMeta: metav1.ObjectMeta{
					Name:      repoKey.Name,
					Namespace: repoKey.Namespace,
				},
				Spec: humiov1alpha1.HumioRepositorySpec{
					ManagedClusterName: clusterKey.Name,
					Name:               "repo-for-view-with-deletion",
					AllowDataDeletion:  true,
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioView AllowDataDeletion: Creating the repository")
			Expect(k8sClient.Create(ctx, repositoryToCreate)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, repositoryToCreate, testTimeout) })

			fetchedRepo := &humiov1alpha1.HumioRepository{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, repoKey, fetchedRepo)
				return fetchedRepo.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioRepositoryStateExists))

			// Create with deletion allowed
			toCreateView := &humiov1alpha1.HumioView{
				ObjectMeta: metav1.ObjectMeta{
					Name:      viewKey.Name,
					Namespace: viewKey.Namespace,
				},
				Spec: humiov1alpha1.HumioViewSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               "test-view-with-deletion",
					AllowDataDeletion:  true, // Allow deletion
					Connections: []humiov1alpha1.HumioViewConnection{
						{
							RepositoryName: repositoryToCreate.Spec.Name,
							Filter:         "*",
						},
					},
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioView AllowDataDeletion: Creating the view with allowDataDeletion=true")
			Expect(k8sClient.Create(ctx, toCreateView)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateView, testTimeout) })

			fetchedView := &humiov1alpha1.HumioView{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, viewKey, fetchedView)
				return fetchedView.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioViewStateExists))

			// Delete and verify success
			suite.UsingClusterBy(clusterKey.Name, "HumioView AllowDataDeletion: Deleting view (should succeed)")
			Expect(k8sClient.Delete(ctx, fetchedView)).Should(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "HumioView AllowDataDeletion: Verifying view is deleted")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, viewKey, fetchedView)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			// Clean up repository
			suite.UsingClusterBy(clusterKey.Name, "HumioView AllowDataDeletion: Cleaning up repository")
			Expect(k8sClient.Delete(ctx, fetchedRepo)).Should(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, repoKey, fetchedRepo)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})
	})

	Context("Humio Parser", Label("envtest", "dummy", "real"), func() {
		It("HumioParser: Should handle parser correctly", func() {
			ctx := context.Background()
			spec := humiov1alpha1.HumioParserSpec{
				ManagedClusterName: clusterKey.Name,
				Name:               "example-parser",
				RepositoryName:     testRepo.Spec.Name,
				ParserScript:       "kvParse()",
				TagFields:          []string{"@somefield"},
				TestData:           []string{"this is an example of rawstring"},
				AllowDataDeletion:  true,
			}

			key := types.NamespacedName{
				Name:      "humioparser",
				Namespace: clusterKey.Namespace,
			}

			toCreateParser := &humiov1alpha1.HumioParser{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: spec,
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioParser: Creating the parser successfully")
			Expect(k8sClient.Create(ctx, toCreateParser)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateParser, testTimeout) })

			fetchedParser := &humiov1alpha1.HumioParser{}
			suite.UsingClusterBy(clusterKey.Name, "HumioParser: Verifying Ready condition is set")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedParser)
				if err != nil {
					return false
				}
				readyCondition := meta.FindStatusCondition(fetchedParser.Status.Conditions,
					humiov1alpha1.ParserConditionTypeReady)
				return readyCondition != nil &&
					readyCondition.Status == metav1.ConditionTrue &&
					readyCondition.Reason == humiov1alpha1.ParserReasonReady
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			suite.UsingClusterBy(clusterKey.Name, "HumioParser: Verifying backward compatible State field is maintained")
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedParser)
				return fetchedParser.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioParserStateExists))
			Expect(fetchedParser.Status.State).Should(Equal(humiov1alpha1.HumioParserStateExists))

			var initialParser *humiographql.ParserDetails
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})
			Eventually(func() error {
				initialParser, err = humioClient.GetParser(ctx, humioHttpClient, toCreateParser)
				if err != nil {
					return err
				}

				// Ignore the ID when comparing parser content
				initialParser.Id = ""

				return nil
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(initialParser).ToNot(BeNil())

			expectedInitialParser := &humiographql.ParserDetails{
				Id:          "",
				Name:        toCreateParser.Spec.Name,
				Script:      toCreateParser.Spec.ParserScript,
				FieldsToTag: toCreateParser.Spec.TagFields,
				TestCases:   humioapi.TestDataToParserDetailsTestCasesParserTestCase(toCreateParser.Spec.TestData),
			}
			Expect(*initialParser).To(Equal(*expectedInitialParser))

			suite.UsingClusterBy(clusterKey.Name, "HumioParser: Updating the parser successfully")
			updatedScript := "kvParse() | updated"
			Eventually(func() error {
				if err := k8sClient.Get(ctx, key, fetchedParser); err != nil {
					return err
				}
				fetchedParser.Spec.ParserScript = updatedScript
				return k8sClient.Update(ctx, fetchedParser)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			var updatedParser *humiographql.ParserDetails
			Eventually(func() error {
				updatedParser, err = humioClient.GetParser(ctx, humioHttpClient, fetchedParser)

				// Ignore the ID when comparing parser content
				updatedParser.Id = ""

				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(updatedParser).ToNot(BeNil())

			expectedUpdatedParser := &humiographql.ParserDetails{
				Id:          "",
				Name:        fetchedParser.Spec.Name,
				Script:      fetchedParser.Spec.ParserScript,
				FieldsToTag: fetchedParser.Spec.TagFields,
				TestCases:   humioapi.TestDataToParserDetailsTestCasesParserTestCase(fetchedParser.Spec.TestData),
			}
			Eventually(func() *humiographql.ParserDetails {
				updatedParser, err := humioClient.GetParser(ctx, humioHttpClient, fetchedParser)
				if err != nil {
					return nil
				}

				// Ignore the ID when comparing parser content
				updatedParser.Id = ""

				return updatedParser
			}, testTimeout, suite.TestInterval).Should(Equal(expectedUpdatedParser))

			suite.UsingClusterBy(clusterKey.Name, "HumioParser: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedParser)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedParser)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		Context("Rename Tests", func() {
			It("should block parser rename without annotation", func() {
				ctx := context.Background()
				key := types.NamespacedName{
					Name:      "parser-rename-blocked",
					Namespace: clusterKey.Namespace,
				}

				toCreate := &humiov1alpha1.HumioParser{
					ObjectMeta: metav1.ObjectMeta{
						Name:      key.Name,
						Namespace: key.Namespace,
					},
					Spec: humiov1alpha1.HumioParserSpec{
						ManagedClusterName: clusterKey.Name,
						Name:               "original-parser",
						RepositoryName:     testRepo.Spec.Name,
						ParserScript:       "kvParse()",
					},
				}

				suite.UsingClusterBy(clusterKey.Name, "HumioParser: Creating parser")
				Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
				DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })

				fetched := &humiov1alpha1.HumioParser{}
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioParserStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioParser: Attempting rename without annotation")
				Eventually(func() error {
					if err := k8sClient.Get(ctx, key, fetched); err != nil {
						return err
					}
					fetched.Spec.Name = "renamed-parser"
					return k8sClient.Update(ctx, fetched)
				}, testTimeout, suite.TestInterval).Should(Succeed())

				suite.UsingClusterBy(clusterKey.Name, "HumioParser: Verifying ConfigError state")
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioParserStateConfigError))

				suite.UsingClusterBy(clusterKey.Name, "HumioParser: Cleaning up")
				Expect(k8sClient.Delete(ctx, fetched)).Should(Succeed())
				Eventually(func() bool {
					err := k8sClient.Get(ctx, key, fetched)
					return k8serrors.IsNotFound(err)
				}, testTimeout, suite.TestInterval).Should(BeTrue())
			})

			It("should delete-recreate parser with annotation", func() {
				ctx := context.Background()
				key := types.NamespacedName{
					Name:      "parser-rename-allowed",
					Namespace: clusterKey.Namespace,
				}

				toCreate := &humiov1alpha1.HumioParser{
					ObjectMeta: metav1.ObjectMeta{
						Name:      key.Name,
						Namespace: key.Namespace,
					},
					Spec: humiov1alpha1.HumioParserSpec{
						ManagedClusterName: clusterKey.Name,
						Name:               "original-parser-allowed",
						RepositoryName:     testRepo.Spec.Name,
						ParserScript:       "kvParse()",
						AllowDataDeletion:  true,
					},
				}

				suite.UsingClusterBy(clusterKey.Name, "HumioParser: Creating parser")
				Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
				DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })

				fetched := &humiov1alpha1.HumioParser{}
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioParserStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioParser: Adding allow-rename annotation and renaming")
				Eventually(func() error {
					if err := k8sClient.Get(ctx, key, fetched); err != nil {
						return err
					}
					if fetched.Annotations == nil {
						fetched.Annotations = make(map[string]string)
					}
					fetched.Annotations["humio.com/allow-rename"] = controller.AllowRenameAnnotationValue
					fetched.Spec.Name = "renamed-parser-allowed"
					return k8sClient.Update(ctx, fetched)
				}, testTimeout, suite.TestInterval).Should(Succeed())

				suite.UsingClusterBy(clusterKey.Name, "HumioParser: Verifying parser was recreated")
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioParserStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioParser: Cleaning up")
				Expect(k8sClient.Delete(ctx, fetched)).Should(Succeed())
				Eventually(func() bool {
					err := k8sClient.Get(ctx, key, fetched)
					return k8serrors.IsNotFound(err)
				}, testTimeout, suite.TestInterval).Should(BeTrue())
			})
		})
	})

	Context("HumioParser - AllowDataDeletion", Label("envtest", "dummy", "real"), func() {
		It("should block deletion when allowDataDeletion is false", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humioparser-no-deletion",
				Namespace: clusterKey.Namespace,
			}

			spec := humiov1alpha1.HumioParserSpec{
				ManagedClusterName: clusterKey.Name,
				Name:               "parser-no-deletion",
				RepositoryName:     testRepo.Spec.Name,
				ParserScript:       "kvParse()",
				AllowDataDeletion:  false, // Block deletion
			}

			toCreateParser := &humiov1alpha1.HumioParser{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: spec,
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioParser AllowDataDeletion: Creating parser with allowDataDeletion=false")
			Expect(k8sClient.Create(ctx, toCreateParser)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateParser, testTimeout) })

			fetchedParser := &humiov1alpha1.HumioParser{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedParser)
				return fetchedParser.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioParserStateExists))

			// Verify finalizer present
			Expect(fetchedParser.GetFinalizers()).To(ContainElement(controller.HumioFinalizer))

			// Attempt deletion
			suite.UsingClusterBy(clusterKey.Name, "HumioParser AllowDataDeletion: Attempting deletion (should block)")
			Expect(k8sClient.Delete(ctx, fetchedParser)).Should(Succeed())

			// Verify resource stuck in deletion
			suite.UsingClusterBy(clusterKey.Name, "HumioParser AllowDataDeletion: Verifying deletion is blocked")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedParser)
				return err == nil && fetchedParser.GetDeletionTimestamp() != nil
			}, testTimeout, suite.TestInterval).Should(BeTrue())
			Consistently(func() bool {
				err := k8sClient.Get(ctx, key, fetchedParser)
				return err == nil && fetchedParser.GetDeletionTimestamp() != nil
			}, suite.DeletionBlockedWindow, suite.TestInterval).Should(BeTrue())

			// Verify finalizer still present (blocked)
			Expect(fetchedParser.GetFinalizers()).To(ContainElement(controller.HumioFinalizer))

			// Cleanup: Remove the stuck resource by removing its finalizer
			suite.UsingClusterBy(clusterKey.Name, "HumioParser AllowDataDeletion: Cleaning up stuck resource")
			Eventually(func() error {
				_ = k8sClient.Get(ctx, key, fetchedParser)
				fetchedParser.SetFinalizers([]string{})
				return k8sClient.Update(ctx, fetchedParser)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedParser)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("should allow deletion when allowDataDeletion is true", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humioparser-with-deletion",
				Namespace: clusterKey.Namespace,
			}

			spec := humiov1alpha1.HumioParserSpec{
				ManagedClusterName: clusterKey.Name,
				Name:               "parser-with-deletion",
				RepositoryName:     testRepo.Spec.Name,
				ParserScript:       "kvParse()",
				AllowDataDeletion:  true, // Allow deletion
			}

			toCreateParser := &humiov1alpha1.HumioParser{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: spec,
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioParser AllowDataDeletion: Creating parser with allowDataDeletion=true")
			Expect(k8sClient.Create(ctx, toCreateParser)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateParser, testTimeout) })

			fetchedParser := &humiov1alpha1.HumioParser{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedParser)
				return fetchedParser.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioParserStateExists))

			// Delete and verify success
			suite.UsingClusterBy(clusterKey.Name, "HumioParser AllowDataDeletion: Deleting parser (should succeed)")
			Expect(k8sClient.Delete(ctx, fetchedParser)).Should(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "HumioParser AllowDataDeletion: Verifying parser is deleted")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedParser)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})
	})

	Context("HumioParser - Force Finalize", Label("envtest", "dummy", "real"), func() {
		It("should force-finalize when annotation present", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humioparser-force-finalize",
				Namespace: clusterKey.Namespace,
			}

			toCreateParser := &humiov1alpha1.HumioParser{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioParserSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               "parser-force-finalize",
					RepositoryName:     testRepo.Spec.Name,
					ParserScript:       "kvParse()",
					AllowDataDeletion:  false, // Block deletion
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioParser Force-Finalize: Creating parser with allowDataDeletion=false")
			Expect(k8sClient.Create(ctx, toCreateParser)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateParser, testTimeout) })

			fetchedParser := &humiov1alpha1.HumioParser{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedParser)
				return fetchedParser.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioParserStateExists))

			// Verify finalizer present
			Expect(fetchedParser.GetFinalizers()).To(ContainElement(controller.HumioFinalizer))

			// Attempt deletion (will be blocked by allowDataDeletion=false)
			suite.UsingClusterBy(clusterKey.Name, "HumioParser Force-Finalize: Triggering deletion (should block)")
			Expect(k8sClient.Delete(ctx, fetchedParser)).Should(Succeed())

			// Verify resource stuck in deletion
			suite.UsingClusterBy(clusterKey.Name, "HumioParser Force-Finalize: Verifying deletion is blocked")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedParser)
				return err == nil && fetchedParser.GetDeletionTimestamp() != nil
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			// Verify finalizer still present (blocked)
			Expect(k8sClient.Get(ctx, key, fetchedParser)).Should(Succeed())
			Expect(fetchedParser.GetFinalizers()).To(ContainElement(controller.HumioFinalizer))

			// Add force-finalize annotation
			suite.UsingClusterBy(clusterKey.Name, "HumioParser Force-Finalize: Adding force-finalize annotation")
			Eventually(func() error {
				fresh := &humiov1alpha1.HumioParser{}
				if err := k8sClient.Get(ctx, key, fresh); err != nil {
					return err
				}
				if fresh.Annotations == nil {
					fresh.Annotations = make(map[string]string)
				}
				fresh.Annotations[controller.ForceFinalizerAnnotation] = controller.ForceFinalizerAnnotationValue
				return k8sClient.Update(ctx, fresh)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			// Verify finalizer removed and resource deleted
			suite.UsingClusterBy(clusterKey.Name, "HumioParser Force-Finalize: Verifying force-finalize removes finalizer")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedParser)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue(), "Resource should be deleted after force-finalize")
		})
	})

	Context("Humio External Cluster", Label("envtest", "dummy", "real"), func() {
		It("should handle resources correctly", func() {
			ctx := context.Background()
			suite.UsingClusterBy(clusterKey.Name, "HumioExternalCluster: Should handle externalcluster correctly")
			key := types.NamespacedName{
				Name:      "humioexternalcluster",
				Namespace: clusterKey.Namespace,
			}
			protocol := "http"
			if !helpers.UseEnvtest() && helpers.UseCertManager() {
				protocol = "https"
			}

			toCreateExternalCluster := &humiov1alpha1.HumioExternalCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioExternalClusterSpec{
					Url:                fmt.Sprintf("%s://%s.%s:8080/", protocol, clusterKey.Name, clusterKey.Namespace),
					APITokenSecretName: fmt.Sprintf("%s-admin-token", clusterKey.Name),
				},
			}

			if protocol == "https" {
				toCreateExternalCluster.Spec.CASecretName = clusterKey.Name
			} else {
				toCreateExternalCluster.Spec.Insecure = true
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioExternalCluster: Creating the external cluster successfully")
			Expect(k8sClient.Create(ctx, toCreateExternalCluster)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateExternalCluster, testTimeout) })

			suite.UsingClusterBy(clusterKey.Name, "HumioExternalCluster: Confirming external cluster gets marked as ready")
			fetchedExternalCluster := &humiov1alpha1.HumioExternalCluster{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedExternalCluster)
				return fetchedExternalCluster.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioExternalClusterStateReady))

			suite.UsingClusterBy(clusterKey.Name, "HumioExternalCluster: Verifying Ready condition is set")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedExternalCluster)
				if err != nil {
					return false
				}
				readyCondition := meta.FindStatusCondition(fetchedExternalCluster.Status.Conditions,
					humiov1alpha1.ExternalClusterConditionTypeReady)
				return readyCondition != nil &&
					readyCondition.Status == metav1.ConditionTrue &&
					readyCondition.Reason == humiov1alpha1.ExternalClusterReasonReady
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			suite.UsingClusterBy(clusterKey.Name, "HumioExternalCluster: Verifying backward compatible State field is maintained")
			Expect(fetchedExternalCluster.Status.State).Should(Equal(humiov1alpha1.HumioExternalClusterStateReady))

			suite.UsingClusterBy(clusterKey.Name, "HumioExternalCluster: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedExternalCluster)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedExternalCluster)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})
	})

	Context("Humio resources errors", Label("envtest", "dummy", "real"), func() {
		It("HumioParser: Creating ingest token pointing to non-existent managed cluster", func() {
			ctx := context.Background()
			keyErr := types.NamespacedName{
				Name:      "humioparser-non-existent-managed-cluster",
				Namespace: clusterKey.Namespace,
			}
			toCreateParser := &humiov1alpha1.HumioParser{
				ObjectMeta: metav1.ObjectMeta{
					Name:      keyErr.Name,
					Namespace: keyErr.Namespace,
				},
				Spec: humiov1alpha1.HumioParserSpec{
					ManagedClusterName: "non-existent-managed-cluster",
					Name:               "parsername",
					ParserScript:       "kvParse()",
					RepositoryName:     testRepo.Spec.Name,
				},
			}
			Expect(k8sClient.Create(ctx, toCreateParser)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateParser, testTimeout) })

			suite.UsingClusterBy(clusterKey.Name, fmt.Sprintf("HumioParser: Validates resource enters state %s", humiov1alpha1.HumioParserStateConfigError))
			fetchedParser := &humiov1alpha1.HumioParser{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, keyErr, fetchedParser)
				return fetchedParser.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioParserStateConfigError))

			suite.UsingClusterBy(clusterKey.Name, "HumioParser: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedParser)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, keyErr, fetchedParser)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("HumioParser: Creating ingest token pointing to non-existent external cluster", func() {
			ctx := context.Background()
			keyErr := types.NamespacedName{
				Name:      "humioparser-non-existent-external-cluster",
				Namespace: clusterKey.Namespace,
			}
			toCreateParser := &humiov1alpha1.HumioParser{
				ObjectMeta: metav1.ObjectMeta{
					Name:      keyErr.Name,
					Namespace: keyErr.Namespace,
				},
				Spec: humiov1alpha1.HumioParserSpec{
					ExternalClusterName: "non-existent-external-cluster",
					Name:                "parsername",
					ParserScript:        "kvParse()",
					RepositoryName:      testRepo.Spec.Name,
				},
			}
			Expect(k8sClient.Create(ctx, toCreateParser)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateParser, testTimeout) })

			suite.UsingClusterBy(clusterKey.Name, fmt.Sprintf("HumioParser: Validates resource enters state %s", humiov1alpha1.HumioParserStateConfigError))
			fetchedParser := &humiov1alpha1.HumioParser{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, keyErr, fetchedParser)
				return fetchedParser.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioParserStateConfigError))

			suite.UsingClusterBy(clusterKey.Name, "HumioParser: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedParser)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, keyErr, fetchedParser)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("HumioRepository: Creating repository pointing to non-existent managed cluster", func() {
			ctx := context.Background()
			keyErr := types.NamespacedName{
				Name:      "humiorepository-non-existent-managed-cluster",
				Namespace: clusterKey.Namespace,
			}
			toCreateRepository := &humiov1alpha1.HumioRepository{
				ObjectMeta: metav1.ObjectMeta{
					Name:      keyErr.Name,
					Namespace: keyErr.Namespace,
				},
				Spec: humiov1alpha1.HumioRepositorySpec{
					ManagedClusterName: "non-existent-managed-cluster",
					Name:               "parsername",
					AllowDataDeletion:  true,
				},
			}
			Expect(k8sClient.Create(ctx, toCreateRepository)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateRepository, testTimeout) })

			suite.UsingClusterBy(clusterKey.Name, fmt.Sprintf("HumioRepository: Validates resource enters state %s", humiov1alpha1.HumioRepositoryStateConfigError))
			fetchedRepository := &humiov1alpha1.HumioRepository{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, keyErr, fetchedRepository)
				return fetchedRepository.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioRepositoryStateConfigError))

			suite.UsingClusterBy(clusterKey.Name, "HumioRepository: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedRepository)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, keyErr, fetchedRepository)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("HumioRepository: Creating repository pointing to non-existent external cluster", func() {
			ctx := context.Background()
			keyErr := types.NamespacedName{
				Name:      "humiorepository-non-existent-external-cluster",
				Namespace: clusterKey.Namespace,
			}
			toCreateRepository := &humiov1alpha1.HumioRepository{
				ObjectMeta: metav1.ObjectMeta{
					Name:      keyErr.Name,
					Namespace: keyErr.Namespace,
				},
				Spec: humiov1alpha1.HumioRepositorySpec{
					ExternalClusterName: "non-existent-external-cluster",
					Name:                "parsername",
					AllowDataDeletion:   true,
				},
			}
			Expect(k8sClient.Create(ctx, toCreateRepository)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateRepository, testTimeout) })

			suite.UsingClusterBy(clusterKey.Name, fmt.Sprintf("HumioRepository: Validates resource enters state %s", humiov1alpha1.HumioRepositoryStateConfigError))
			fetchedRepository := &humiov1alpha1.HumioRepository{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, keyErr, fetchedRepository)
				return fetchedRepository.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioRepositoryStateConfigError))

			suite.UsingClusterBy(clusterKey.Name, "HumioRepository: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedRepository)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, keyErr, fetchedRepository)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("HumioView: Creating repository pointing to non-existent managed cluster", func() {
			ctx := context.Background()
			keyErr := types.NamespacedName{
				Name:      "humioview-non-existent-managed-cluster",
				Namespace: clusterKey.Namespace,
			}
			toCreateView := &humiov1alpha1.HumioView{
				ObjectMeta: metav1.ObjectMeta{
					Name:      keyErr.Name,
					Namespace: keyErr.Namespace,
				},
				Spec: humiov1alpha1.HumioViewSpec{
					ManagedClusterName: "non-existent-managed-cluster",
					Name:               "thisname",
					Connections: []humiov1alpha1.HumioViewConnection{
						{
							RepositoryName: testRepo.Spec.Name,
							Filter:         "*",
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, toCreateView)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateView, testTimeout) })

			suite.UsingClusterBy(clusterKey.Name, fmt.Sprintf("HumioView: Validates resource enters state %s", humiov1alpha1.HumioViewStateConfigError))
			fetchedView := &humiov1alpha1.HumioView{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, keyErr, fetchedView)
				return fetchedView.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioViewStateConfigError))

			suite.UsingClusterBy(clusterKey.Name, "HumioView: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedView)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, keyErr, fetchedView)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("HumioView: Creating repository pointing to non-existent external cluster", func() {
			ctx := context.Background()
			keyErr := types.NamespacedName{
				Name:      "humioview-non-existent-external-cluster",
				Namespace: clusterKey.Namespace,
			}
			toCreateView := &humiov1alpha1.HumioView{
				ObjectMeta: metav1.ObjectMeta{
					Name:      keyErr.Name,
					Namespace: keyErr.Namespace,
				},
				Spec: humiov1alpha1.HumioViewSpec{
					ExternalClusterName: "non-existent-external-cluster",
					Name:                "thisname",
					Connections: []humiov1alpha1.HumioViewConnection{
						{
							RepositoryName: testRepo.Spec.Name,
							Filter:         "*",
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, toCreateView)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateView, testTimeout) })

			suite.UsingClusterBy(clusterKey.Name, fmt.Sprintf("HumioView: Validates resource enters state %s", humiov1alpha1.HumioViewStateConfigError))
			fetchedView := &humiov1alpha1.HumioView{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, keyErr, fetchedView)
				return fetchedView.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioViewStateConfigError))

			suite.UsingClusterBy(clusterKey.Name, "HumioView: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedView)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, keyErr, fetchedView)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})
	})

	Context("Humio Action", Label("envtest", "dummy", "real"), func() {
		It("should handle email action correctly", func() {
			ctx := context.Background()
			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Should handle action correctly")
			emailActionSpec := humiov1alpha1.HumioActionSpec{
				ManagedClusterName: clusterKey.Name,
				Name:               "example-action",
				ViewName:           testRepo.Spec.Name,
				AllowDataDeletion:  true,
				EmailProperties: &humiov1alpha1.HumioActionEmailProperties{
					Recipients: []string{emailActionExample},
				},
			}

			key := types.NamespacedName{
				Name:      "humioemailaction",
				Namespace: clusterKey.Namespace,
			}

			toCreateAction := &humiov1alpha1.HumioAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: emailActionSpec,
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Creating the action successfully")
			Expect(k8sClient.Create(ctx, toCreateAction)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAction, testTimeout) })

			fetchedAction := &humiov1alpha1.HumioAction{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedAction)
				return fetchedAction.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioActionStateExists))

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Verifying Ready condition is set")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAction)
				if err != nil {
					return false
				}
				readyCondition := meta.FindStatusCondition(fetchedAction.Status.Conditions,
					humiov1alpha1.ActionConditionTypeReady)
				return readyCondition != nil &&
					readyCondition.Status == metav1.ConditionTrue &&
					readyCondition.Reason == humiov1alpha1.ActionReasonReady
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Verifying backward compatible State field is maintained")
			Expect(fetchedAction.Status.State).Should(Equal(humiov1alpha1.HumioActionStateExists))

			var action humiographql.ActionDetails
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})
			Eventually(func() error {
				action, err = humioClient.GetAction(ctx, humioHttpClient, toCreateAction)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(action).ToNot(BeNil())

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Updating the action successfully")
			updatedAction := toCreateAction
			updatedAction.Spec.EmailProperties.Recipients = []string{"updated@example.com"}
			updatedAction.Spec.EmailProperties.BodyTemplate = "updated body template"
			updatedAction.Spec.EmailProperties.SubjectTemplate = "updated subject template"

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Waiting for the action to be updated")
			Eventually(func() error {
				if err := k8sClient.Get(ctx, key, fetchedAction); err != nil {
					return err
				}
				fetchedAction.Spec.EmailProperties = updatedAction.Spec.EmailProperties
				return k8sClient.Update(ctx, fetchedAction)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Verifying the action update succeeded")
			var expectedUpdatedAction, updatedAction2 humiographql.ActionDetails
			Eventually(func() error {
				expectedUpdatedAction, err = humioClient.GetAction(ctx, humioHttpClient, fetchedAction)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(err).ToNot(HaveOccurred())
			Expect(expectedUpdatedAction).ToNot(BeNil())

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Verifying the action matches the expected")
			Eventually(func() *string {
				updatedAction2, err = humioClient.GetAction(ctx, humioHttpClient, fetchedAction)
				if err != nil {
					return helpers.StringPtr(err.Error())
				}
				switch v := (updatedAction2).(type) {
				case *humiographql.ActionDetailsEmailAction:
					return v.GetEmailBodyTemplate()
				}
				return nil
			}, testTimeout, suite.TestInterval).Should(BeEquivalentTo(&updatedAction.Spec.EmailProperties.BodyTemplate))
			switch v := (updatedAction2).(type) {
			case *humiographql.ActionDetailsEmailAction:
				Expect(v.GetSubjectTemplate()).Should(BeEquivalentTo(&updatedAction.Spec.EmailProperties.SubjectTemplate))
				Expect(v.GetRecipients()).Should(BeEquivalentTo(updatedAction.Spec.EmailProperties.Recipients))
			default:
				Fail("got the wrong action type")
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedAction)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAction)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("should handle humio repo action correctly", func() {
			ctx := context.Background()
			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Should handle humio repo action correctly")
			expectedSecretValue := "some-token"
			humioRepoActionSpec := humiov1alpha1.HumioActionSpec{
				ManagedClusterName: clusterKey.Name,
				Name:               "example-humio-repo-action",
				ViewName:           testRepo.Spec.Name,
				AllowDataDeletion:  true,
				HumioRepositoryProperties: &humiov1alpha1.HumioActionRepositoryProperties{
					IngestToken: expectedSecretValue,
				},
			}

			key := types.NamespacedName{
				Name:      "humiorepoaction",
				Namespace: clusterKey.Namespace,
			}

			toCreateAction := &humiov1alpha1.HumioAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humioRepoActionSpec,
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Creating the humio repo action successfully")
			Expect(k8sClient.Create(ctx, toCreateAction)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAction, testTimeout) })

			fetchedAction := &humiov1alpha1.HumioAction{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedAction)
				return fetchedAction.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioActionStateExists))

			var action humiographql.ActionDetails
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})
			Eventually(func() error {
				action, err = humioClient.GetAction(ctx, humioHttpClient, toCreateAction)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(action).ToNot(BeNil())

			// Should not be setting the API token in this case, but the secretMap should have the value
			apiToken, found := kubernetes.GetSecretForHa(toCreateAction)
			Expect(found).To(BeTrue())
			Expect(apiToken).To(Equal(expectedSecretValue))

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Updating the humio repo action successfully")
			updatedAction := toCreateAction
			updatedAction.Spec.HumioRepositoryProperties.IngestToken = "updated-token"

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Waiting for the humio repo action to be updated")
			Eventually(func() error {
				_ = k8sClient.Get(ctx, key, fetchedAction)
				fetchedAction.Spec.HumioRepositoryProperties = updatedAction.Spec.HumioRepositoryProperties
				return k8sClient.Update(ctx, fetchedAction)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Verifying the humio repo action update succeeded")
			var expectedUpdatedAction, updatedAction2 humiographql.ActionDetails
			Eventually(func() error {
				expectedUpdatedAction, err = humioClient.GetAction(ctx, humioHttpClient, fetchedAction)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(expectedUpdatedAction).ToNot(BeNil())

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Verifying the humio repo action matches the expected")
			Eventually(func() string {
				updatedAction2, err = humioClient.GetAction(ctx, humioHttpClient, fetchedAction)
				if err != nil {
					return ""
				}
				switch v := (updatedAction2).(type) {
				case *humiographql.ActionDetailsHumioRepoAction:
					return v.GetIngestToken()
				}
				return ""
			}, testTimeout, suite.TestInterval).Should(BeEquivalentTo(updatedAction.Spec.HumioRepositoryProperties.IngestToken))

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedAction)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAction)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("should handle ops genie action correctly", func() {
			ctx := context.Background()
			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Should handle ops genie action correctly")
			expectedSecretValue := "somegeniekey"
			opsGenieActionSpec := humiov1alpha1.HumioActionSpec{
				ManagedClusterName: clusterKey.Name,
				Name:               "example-ops-genie-action",
				ViewName:           testRepo.Spec.Name,
				AllowDataDeletion:  true,
				OpsGenieProperties: &humiov1alpha1.HumioActionOpsGenieProperties{
					GenieKey: expectedSecretValue,
					ApiUrl:   fmt.Sprintf("https://%s", testService1.Name),
				},
			}

			key := types.NamespacedName{
				Name:      "humio-ops-genie-action",
				Namespace: clusterKey.Namespace,
			}

			toCreateAction := &humiov1alpha1.HumioAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: opsGenieActionSpec,
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Creating the ops genie action successfully")
			Expect(k8sClient.Create(ctx, toCreateAction)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAction, testTimeout) })

			fetchedAction := &humiov1alpha1.HumioAction{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedAction)
				return fetchedAction.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioActionStateExists))

			var action humiographql.ActionDetails
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})
			Eventually(func() error {
				action, err = humioClient.GetAction(ctx, humioHttpClient, toCreateAction)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(action).ToNot(BeNil())

			// Check the SecretMap rather than the ApiToken on the action
			apiToken, found := kubernetes.GetSecretForHa(toCreateAction)
			Expect(found).To(BeTrue())
			Expect(apiToken).To(Equal(expectedSecretValue))

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Updating the ops genie action successfully")
			updatedAction := toCreateAction
			updatedAction.Spec.OpsGenieProperties.GenieKey = "updatedgeniekey"
			updatedAction.Spec.OpsGenieProperties.ApiUrl = fmt.Sprintf("https://%s", testService2.Name)

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Waiting for the ops genie action to be updated")
			Eventually(func() error {
				_ = k8sClient.Get(ctx, key, fetchedAction)
				fetchedAction.Spec.OpsGenieProperties = updatedAction.Spec.OpsGenieProperties
				return k8sClient.Update(ctx, fetchedAction)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Verifying the ops genie action update succeeded")
			var expectedUpdatedAction, updatedAction2 humiographql.ActionDetails
			Eventually(func() error {
				expectedUpdatedAction, err = humioClient.GetAction(ctx, humioHttpClient, fetchedAction)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(expectedUpdatedAction).ToNot(BeNil())

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Verifying the ops genie action matches the expected")
			Eventually(func() string {
				updatedAction2, err = humioClient.GetAction(ctx, humioHttpClient, fetchedAction)
				if err != nil {
					return ""
				}
				switch v := (updatedAction2).(type) {
				case *humiographql.ActionDetailsOpsGenieAction:
					return v.GetGenieKey()
				}
				return ""
			}, testTimeout, suite.TestInterval).Should(BeEquivalentTo(updatedAction.Spec.OpsGenieProperties.GenieKey))
			switch v := (updatedAction2).(type) {
			case *humiographql.ActionDetailsOpsGenieAction:
				Expect(v.GetApiUrl()).Should(BeEquivalentTo(updatedAction.Spec.OpsGenieProperties.ApiUrl))
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedAction)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAction)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("should handle pagerduty action correctly", func() {
			ctx := context.Background()
			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Should handle pagerduty action correctly")
			expectedSecretValue := "someroutingkey"
			pagerDutyActionSpec := humiov1alpha1.HumioActionSpec{
				ManagedClusterName: clusterKey.Name,
				Name:               "example-pagerduty-action",
				ViewName:           testRepo.Spec.Name,
				AllowDataDeletion:  true,
				PagerDutyProperties: &humiov1alpha1.HumioActionPagerDutyProperties{
					Severity:   "critical",
					RoutingKey: expectedSecretValue,
				},
			}

			key := types.NamespacedName{
				Name:      "humio-pagerduty-action",
				Namespace: clusterKey.Namespace,
			}

			toCreateAction := &humiov1alpha1.HumioAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: pagerDutyActionSpec,
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Creating the pagerduty action successfully")
			Expect(k8sClient.Create(ctx, toCreateAction)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAction, testTimeout) })

			fetchedAction := &humiov1alpha1.HumioAction{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedAction)
				return fetchedAction.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioActionStateExists))

			var action humiographql.ActionDetails
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})
			Eventually(func() error {
				action, err = humioClient.GetAction(ctx, humioHttpClient, toCreateAction)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(action).ToNot(BeNil())

			apiToken, found := kubernetes.GetSecretForHa(toCreateAction)
			Expect(found).To(BeTrue())
			Expect(apiToken).To(Equal(expectedSecretValue))

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Updating the pagerduty action successfully")
			updatedAction := toCreateAction
			updatedAction.Spec.PagerDutyProperties.Severity = "error"
			updatedAction.Spec.PagerDutyProperties.RoutingKey = "updatedroutingkey"

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Waiting for the pagerduty action to be updated")
			Eventually(func() error {
				_ = k8sClient.Get(ctx, key, fetchedAction)
				fetchedAction.Spec.PagerDutyProperties = updatedAction.Spec.PagerDutyProperties
				return k8sClient.Update(ctx, fetchedAction)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Verifying the pagerduty action update succeeded")
			var expectedUpdatedAction, updatedAction2 humiographql.ActionDetails
			Eventually(func() error {
				expectedUpdatedAction, err = humioClient.GetAction(ctx, humioHttpClient, fetchedAction)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(expectedUpdatedAction).ToNot(BeNil())

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Verifying the pagerduty action matches the expected")
			Eventually(func() string {
				updatedAction2, err = humioClient.GetAction(ctx, humioHttpClient, fetchedAction)
				if err != nil {
					return ""
				}
				switch v := (updatedAction2).(type) {
				case *humiographql.ActionDetailsPagerDutyAction:
					return v.GetRoutingKey()
				}
				return ""
			}, testTimeout, suite.TestInterval).Should(BeEquivalentTo(updatedAction.Spec.PagerDutyProperties.RoutingKey))
			switch v := (updatedAction2).(type) {
			case *humiographql.ActionDetailsPagerDutyAction:
				Expect(v.GetSeverity()).Should(BeEquivalentTo(updatedAction.Spec.PagerDutyProperties.Severity))
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedAction)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAction)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("should handle slack post message action correctly", func() {
			ctx := context.Background()
			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Should handle slack post message action correctly")
			slackPostMessageActionSpec := humiov1alpha1.HumioActionSpec{
				ManagedClusterName: clusterKey.Name,
				Name:               "example-slack-post-message-action",
				ViewName:           testRepo.Spec.Name,
				AllowDataDeletion:  true,
				SlackPostMessageProperties: &humiov1alpha1.HumioActionSlackPostMessageProperties{
					ApiToken: "some-token",
					Channels: []string{"#some-channel"},
					Fields: map[string]string{
						"some": "key",
					},
				},
			}

			key := types.NamespacedName{
				Name:      "humio-slack-post-message-action",
				Namespace: clusterKey.Namespace,
			}

			toCreateAction := &humiov1alpha1.HumioAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: slackPostMessageActionSpec,
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Creating the slack post message action successfully")
			Expect(k8sClient.Create(ctx, toCreateAction)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAction, testTimeout) })

			fetchedAction := &humiov1alpha1.HumioAction{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedAction)
				return fetchedAction.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioActionStateExists))

			var action humiographql.ActionDetails
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})
			Eventually(func() error {
				action, err = humioClient.GetAction(ctx, humioHttpClient, toCreateAction)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(action).ToNot(BeNil())

			// Check the secretMap rather than the apiToken in the ha.
			apiToken, found := kubernetes.GetSecretForHa(toCreateAction)
			Expect(found).To(BeTrue())
			Expect(apiToken).To(Equal(toCreateAction.Spec.SlackPostMessageProperties.ApiToken))

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Updating the slack post message action successfully")
			updatedAction := toCreateAction
			updatedFieldKey := "some"
			updatedFieldValue := "updatedvalue"
			updatedAction.Spec.SlackPostMessageProperties.ApiToken = "updated-token"
			updatedAction.Spec.SlackPostMessageProperties.Channels = []string{"#some-channel", "#other-channel"}
			updatedAction.Spec.SlackPostMessageProperties.Fields = map[string]string{
				updatedFieldKey: updatedFieldValue,
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Waiting for the slack post message action to be updated")
			Eventually(func() error {
				_ = k8sClient.Get(ctx, key, fetchedAction)
				fetchedAction.Spec.SlackPostMessageProperties = updatedAction.Spec.SlackPostMessageProperties
				return k8sClient.Update(ctx, fetchedAction)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Verifying the slack post message action update succeeded")
			var expectedUpdatedAction, updatedAction2 humiographql.ActionDetails
			Eventually(func() error {
				expectedUpdatedAction, err = humioClient.GetAction(ctx, humioHttpClient, fetchedAction)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(expectedUpdatedAction).ToNot(BeNil())

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Verifying the slack post message action matches the expected")
			Eventually(func() string {
				updatedAction2, err = humioClient.GetAction(ctx, humioHttpClient, fetchedAction)
				if err != nil {
					return ""
				}
				switch v := (updatedAction2).(type) {
				case *humiographql.ActionDetailsSlackPostMessageAction:
					return v.GetApiToken()
				}
				return ""
			}, testTimeout, suite.TestInterval).Should(BeEquivalentTo(updatedAction.Spec.SlackPostMessageProperties.ApiToken))
			switch v := (updatedAction2).(type) {
			case *humiographql.ActionDetailsSlackPostMessageAction:
				Expect(v.GetChannels()).Should(BeEquivalentTo(updatedAction.Spec.SlackPostMessageProperties.Channels))
				Expect(v.GetFields()).Should(BeEquivalentTo([]humiographql.ActionDetailsFieldsSlackFieldEntry{{
					FieldName: updatedFieldKey,
					Value:     updatedFieldValue,
				}}))
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedAction)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAction)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("should handle slack action correctly", func() {
			ctx := context.Background()
			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Should handle slack action correctly")
			slackActionSpec := humiov1alpha1.HumioActionSpec{
				ManagedClusterName: clusterKey.Name,
				Name:               "example-slack-action",
				ViewName:           testRepo.Spec.Name,
				AllowDataDeletion:  true,
				SlackProperties: &humiov1alpha1.HumioActionSlackProperties{
					Url: fmt.Sprintf("https://%s/services/T00000000/B00000000/XXXXXXXXXXXXXXXXXXXXXXXX", testService1.Name),
					Fields: map[string]string{
						"some": "key",
					},
				},
			}

			key := types.NamespacedName{
				Name:      "humio-slack-action",
				Namespace: clusterKey.Namespace,
			}

			toCreateAction := &humiov1alpha1.HumioAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: slackActionSpec,
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Creating the slack action successfully")
			Expect(k8sClient.Create(ctx, toCreateAction)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAction, testTimeout) })

			fetchedAction := &humiov1alpha1.HumioAction{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedAction)
				return fetchedAction.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioActionStateExists))

			var action humiographql.ActionDetails
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})
			Eventually(func() error {
				action, err = humioClient.GetAction(ctx, humioHttpClient, toCreateAction)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(action).ToNot(BeNil())

			// Check the SecretMap rather than the ApiToken on the action
			apiToken, found := kubernetes.GetSecretForHa(toCreateAction)
			Expect(found).To(BeTrue())
			Expect(apiToken).To(Equal(toCreateAction.Spec.SlackProperties.Url))

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Updating the slack action successfully")
			updatedAction := toCreateAction
			updatedFieldKey := "some"
			updatedFieldValue := "updatedvalue"
			updatedAction.Spec.SlackProperties.Url = fmt.Sprintf("https://%s/services/T00000000/B00000000/YYYYYYYYYYYYYYYYYYYYYYYY", testService1.Name)
			updatedAction.Spec.SlackProperties.Fields = map[string]string{
				updatedFieldKey: updatedFieldValue,
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Waiting for the slack action to be updated")
			Eventually(func() error {
				_ = k8sClient.Get(ctx, key, fetchedAction)
				fetchedAction.Spec.SlackProperties = updatedAction.Spec.SlackProperties
				return k8sClient.Update(ctx, fetchedAction)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Verifying the slack action update succeeded")
			var expectedUpdatedAction, updatedAction2 humiographql.ActionDetails
			Eventually(func() error {
				expectedUpdatedAction, err = humioClient.GetAction(ctx, humioHttpClient, fetchedAction)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(expectedUpdatedAction).ToNot(BeNil())

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Verifying the slack action matches the expected")
			Eventually(func() string {
				updatedAction2, err = humioClient.GetAction(ctx, humioHttpClient, fetchedAction)
				if err != nil {
					return ""
				}
				switch v := (updatedAction2).(type) {
				case *humiographql.ActionDetailsSlackAction:
					return v.GetUrl()
				}
				return ""
			}, testTimeout, suite.TestInterval).Should(BeEquivalentTo(updatedAction.Spec.SlackProperties.Url))
			switch v := (updatedAction2).(type) {
			case *humiographql.ActionDetailsSlackAction:
				Expect(v.GetFields()).Should(BeEquivalentTo([]humiographql.ActionDetailsFieldsSlackFieldEntry{{
					FieldName: updatedFieldKey,
					Value:     updatedFieldValue,
				}}))
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedAction)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAction)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("should handle victor ops action correctly", func() {
			ctx := context.Background()
			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Should handle victor ops action correctly")
			victorOpsActionSpec := humiov1alpha1.HumioActionSpec{
				ManagedClusterName: clusterKey.Name,
				Name:               "example-victor-ops-action",
				ViewName:           testRepo.Spec.Name,
				AllowDataDeletion:  true,
				VictorOpsProperties: &humiov1alpha1.HumioActionVictorOpsProperties{
					MessageType: "critical",
					NotifyUrl:   fmt.Sprintf("https://%s/integrations/0000/alert/0000/routing_key", testService1.Name),
				},
			}

			key := types.NamespacedName{
				Name:      "humio-victor-ops-action",
				Namespace: clusterKey.Namespace,
			}

			toCreateAction := &humiov1alpha1.HumioAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: victorOpsActionSpec,
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Creating the victor ops action successfully")
			Expect(k8sClient.Create(ctx, toCreateAction)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAction, testTimeout) })

			fetchedAction := &humiov1alpha1.HumioAction{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedAction)
				return fetchedAction.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioActionStateExists))

			var action humiographql.ActionDetails
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})
			Eventually(func() error {
				action, err = humioClient.GetAction(ctx, humioHttpClient, toCreateAction)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(action).ToNot(BeNil())

			// Check the SecretMap rather than the NotifyUrl on the action
			apiToken, found := kubernetes.GetSecretForHa(toCreateAction)
			Expect(found).To(BeTrue())
			Expect(apiToken).To(Equal(toCreateAction.Spec.VictorOpsProperties.NotifyUrl))

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Updating the victor ops action successfully")
			updatedAction := toCreateAction
			updatedAction.Spec.VictorOpsProperties.MessageType = "recovery"
			updatedAction.Spec.VictorOpsProperties.NotifyUrl = fmt.Sprintf("https://%s/integrations/1111/alert/1111/routing_key", testService1.Name)

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Waiting for the victor ops action to be updated")
			Eventually(func() error {
				_ = k8sClient.Get(ctx, key, fetchedAction)
				fetchedAction.Spec.VictorOpsProperties = updatedAction.Spec.VictorOpsProperties
				return k8sClient.Update(ctx, fetchedAction)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Verifying the victor ops action update succeeded")
			var expectedUpdatedAction, updatedAction2 humiographql.ActionDetails
			Eventually(func() error {
				expectedUpdatedAction, err = humioClient.GetAction(ctx, humioHttpClient, fetchedAction)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(expectedUpdatedAction).ToNot(BeNil())

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Verifying the victor ops action matches the expected")
			Eventually(func() string {
				updatedAction2, err = humioClient.GetAction(ctx, humioHttpClient, fetchedAction)
				if err != nil {
					return ""
				}
				switch v := (updatedAction2).(type) {
				case *humiographql.ActionDetailsVictorOpsAction:
					return v.GetMessageType()
				}
				return ""
			}, testTimeout, suite.TestInterval).Should(BeEquivalentTo(updatedAction.Spec.VictorOpsProperties.MessageType))
			switch v := (updatedAction2).(type) {
			case *humiographql.ActionDetailsVictorOpsAction:
				Expect(v.GetNotifyUrl()).Should(BeEquivalentTo(updatedAction.Spec.VictorOpsProperties.NotifyUrl))
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedAction)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAction)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("should handle web hook action correctly", func() {
			ctx := context.Background()
			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Should handle web hook action with url directly")
			webHookActionSpec := humiov1alpha1.HumioActionSpec{
				ManagedClusterName: clusterKey.Name,
				Name:               "example-webhook-action",
				ViewName:           testRepo.Spec.Name,
				AllowDataDeletion:  true,
				WebhookProperties: &humiov1alpha1.HumioActionWebhookProperties{
					Headers:      map[string]string{"some": "header"},
					BodyTemplate: "body template",
					Method:       http.MethodPost,
					Url:          fmt.Sprintf("https://%s/some/api", testService1.Name),
				},
			}

			key := types.NamespacedName{
				Name:      "humio-webhook-action",
				Namespace: clusterKey.Namespace,
			}

			toCreateAction := &humiov1alpha1.HumioAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: webHookActionSpec,
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Creating the web hook action successfully")
			Expect(k8sClient.Create(ctx, toCreateAction)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAction, testTimeout) })

			fetchedAction := &humiov1alpha1.HumioAction{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedAction)
				return fetchedAction.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioActionStateExists))

			var action humiographql.ActionDetails
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})
			Eventually(func() error {
				action, err = humioClient.GetAction(ctx, humioHttpClient, toCreateAction)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(action).ToNot(BeNil())

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Updating the web hook action successfully")
			updatedHeaderKey := "updatedKey"
			updatedHeaderValue := "updatedValue"
			updatedWebhookActionProperties := &humiov1alpha1.HumioActionWebhookProperties{
				Headers:      map[string]string{updatedHeaderKey: updatedHeaderValue},
				BodyTemplate: "updated template",
				Method:       http.MethodPut,
				Url:          fmt.Sprintf("https://%s/some/updated/api", testService1.Name),
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Waiting for the web hook action to be updated")
			Eventually(func() error {
				_ = k8sClient.Get(ctx, key, fetchedAction)
				fetchedAction.Spec.WebhookProperties = updatedWebhookActionProperties
				return k8sClient.Update(ctx, fetchedAction)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Verifying the web hook action update succeeded")
			var expectedUpdatedAction, updatedAction humiographql.ActionDetails
			Eventually(func() error {
				expectedUpdatedAction, err = humioClient.GetAction(ctx, humioHttpClient, fetchedAction)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(expectedUpdatedAction).ToNot(BeNil())

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Verifying the web hook action matches the expected")
			Eventually(func() string {
				updatedAction, err = humioClient.GetAction(ctx, humioHttpClient, fetchedAction)
				if err != nil || updatedAction == nil {
					return ""
				}
				switch v := (updatedAction).(type) {
				case *humiographql.ActionDetailsWebhookAction:
					return v.GetUrl()
				}
				return ""
			}, testTimeout, suite.TestInterval).Should(BeEquivalentTo(updatedWebhookActionProperties.Url))

			switch v := (updatedAction).(type) {
			case *humiographql.ActionDetailsWebhookAction:
				Expect(v.GetHeaders()).Should(BeEquivalentTo([]humiographql.ActionDetailsHeadersHttpHeaderEntry{{
					Header: updatedHeaderKey,
					Value:  updatedHeaderValue,
				}}))
				Expect(v.GetWebhookBodyTemplate()).To(BeEquivalentTo(updatedWebhookActionProperties.BodyTemplate))
				Expect(v.GetMethod()).To(BeEquivalentTo(updatedWebhookActionProperties.Method))
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedAction)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAction)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("HumioAction: Should deny improperly configured action with missing properties", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humio-webhook-action-missing",
				Namespace: clusterKey.Namespace,
			}

			toCreateInvalidAction := &humiov1alpha1.HumioAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioActionSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               "example-invalid-action-missing",
					ViewName:           testRepo.Spec.Name,
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Confirming creation of invalid action gets rejected")
			Expect(k8sClient.Create(ctx, toCreateInvalidAction)).ShouldNot(Succeed())
		})

		It("HumioAction: Should deny improperly configured action with extra properties", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humio-webhook-action-extra",
				Namespace: clusterKey.Namespace,
			}
			toCreateInvalidAction := &humiov1alpha1.HumioAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioActionSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               "example-invalid-action-extra",
					ViewName:           testRepo.Spec.Name,
					WebhookProperties:  &humiov1alpha1.HumioActionWebhookProperties{},
					EmailProperties: &humiov1alpha1.HumioActionEmailProperties{
						Recipients: []string{""},
					},
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Attempting to create invalid action")
			Expect(k8sClient.Create(ctx, toCreateInvalidAction)).ShouldNot(Succeed())
		})

		It("HumioAction: HumioRepositoryProperties: Should support referencing secrets", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humio-repository-action-secret",
				Namespace: clusterKey.Namespace,
			}

			toCreateAction := &humiov1alpha1.HumioAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioActionSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               key.Name,
					ViewName:           testRepo.Spec.Name,
					AllowDataDeletion:  true,
					HumioRepositoryProperties: &humiov1alpha1.HumioActionRepositoryProperties{
						IngestTokenSource: humiov1alpha1.VarSource{
							SecretKeyRef: &corev1.SecretKeySelector{
								LocalObjectReference: corev1.LocalObjectReference{
									Name: "action-humio-repository-secret",
								},
								Key: "key",
							},
						},
					},
				},
			}

			expectedSecretValue := expectedSecretValueExample
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "action-humio-repository-secret",
					Namespace: clusterKey.Namespace,
				},
				Data: map[string][]byte{
					"key": []byte(expectedSecretValue),
				},
			}

			Expect(k8sClient.Create(ctx, secret)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, secret, testTimeout) })
			Expect(k8sClient.Create(ctx, toCreateAction)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAction, testTimeout) })

			fetchedAction := &humiov1alpha1.HumioAction{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedAction)
				return fetchedAction.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioActionStateExists))

			var action humiographql.ActionDetails
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})
			Eventually(func() error {
				action, err = humioClient.GetAction(ctx, humioHttpClient, toCreateAction)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(action).ToNot(BeNil())

			// Should not be setting the API token in this case, but the secretMap should have the value
			apiToken, found := kubernetes.GetSecretForHa(toCreateAction)
			Expect(found).To(BeTrue())
			Expect(apiToken).To(Equal(expectedSecretValue))

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedAction)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAction)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("HumioAction: OpsGenieProperties: Should support referencing secrets", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "genie-action-secret",
				Namespace: clusterKey.Namespace,
			}

			toCreateAction := &humiov1alpha1.HumioAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioActionSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               key.Name,
					ViewName:           testRepo.Spec.Name,
					AllowDataDeletion:  true,
					OpsGenieProperties: &humiov1alpha1.HumioActionOpsGenieProperties{
						ApiUrl: fmt.Sprintf("https://%s", testService1.Name),
						GenieKeySource: humiov1alpha1.VarSource{
							SecretKeyRef: &corev1.SecretKeySelector{
								LocalObjectReference: corev1.LocalObjectReference{
									Name: "action-genie-secret",
								},
								Key: "key",
							},
						},
					},
				},
			}

			expectedSecretValue := expectedSecretValueExample
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "action-genie-secret",
					Namespace: clusterKey.Namespace,
				},
				Data: map[string][]byte{
					"key": []byte(expectedSecretValue),
				},
			}

			Expect(k8sClient.Create(ctx, secret)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, secret, testTimeout) })
			Expect(k8sClient.Create(ctx, toCreateAction)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAction, testTimeout) })

			fetchedAction := &humiov1alpha1.HumioAction{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedAction)
				return fetchedAction.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioActionStateExists))

			var action humiographql.ActionDetails
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})
			Eventually(func() error {
				action, err = humioClient.GetAction(ctx, humioHttpClient, toCreateAction)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(action).ToNot(BeNil())

			// Check the SecretMap rather than the ApiToken on the action
			apiToken, found := kubernetes.GetSecretForHa(toCreateAction)
			Expect(found).To(BeTrue())
			Expect(apiToken).To(Equal(expectedSecretValue))

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedAction)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAction)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("HumioAction: OpsGenieProperties: Should support direct genie key", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "genie-action-direct",
				Namespace: clusterKey.Namespace,
			}

			expectedSecretValue := "direct-token"
			toCreateAction := &humiov1alpha1.HumioAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioActionSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               key.Name,
					ViewName:           testRepo.Spec.Name,
					AllowDataDeletion:  true,
					OpsGenieProperties: &humiov1alpha1.HumioActionOpsGenieProperties{
						GenieKey: expectedSecretValue,
						ApiUrl:   fmt.Sprintf("https://%s", testService1.Name),
					},
				},
			}

			Expect(k8sClient.Create(ctx, toCreateAction)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAction, testTimeout) })

			fetchedAction := &humiov1alpha1.HumioAction{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedAction)
				return fetchedAction.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioActionStateExists))

			var action humiographql.ActionDetails
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})
			Eventually(func() error {
				action, err = humioClient.GetAction(ctx, humioHttpClient, toCreateAction)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(action).ToNot(BeNil())

			// Should not be setting the API token in this case, but the secretMap should have the value
			apiToken, found := kubernetes.GetSecretForHa(toCreateAction)
			Expect(found).To(BeTrue())
			Expect(apiToken).To(Equal(expectedSecretValue))

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedAction)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAction)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("HumioAction: VictorOpsProperties: Should support referencing secrets", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "victorops-action-secret",
				Namespace: clusterKey.Namespace,
			}

			toCreateAction := &humiov1alpha1.HumioAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioActionSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               key.Name,
					ViewName:           testRepo.Spec.Name,
					AllowDataDeletion:  true,
					VictorOpsProperties: &humiov1alpha1.HumioActionVictorOpsProperties{
						MessageType: "critical",
						NotifyUrlSource: humiov1alpha1.VarSource{
							SecretKeyRef: &corev1.SecretKeySelector{
								LocalObjectReference: corev1.LocalObjectReference{
									Name: "action-victorops-secret",
								},
								Key: "key",
							},
						},
					},
				},
			}

			expectedSecretValue := fmt.Sprintf("https://%s/integrations/0000/alert/0000/routing_key", testService1.Name)
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "action-victorops-secret",
					Namespace: clusterKey.Namespace,
				},
				Data: map[string][]byte{
					"key": []byte(expectedSecretValue),
				},
			}

			Expect(k8sClient.Create(ctx, secret)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, secret, testTimeout) })
			Expect(k8sClient.Create(ctx, toCreateAction)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAction, testTimeout) })

			fetchedAction := &humiov1alpha1.HumioAction{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedAction)
				return fetchedAction.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioActionStateExists))

			var action humiographql.ActionDetails
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})
			Eventually(func() error {
				action, err = humioClient.GetAction(ctx, humioHttpClient, toCreateAction)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(action).ToNot(BeNil())

			// Check the SecretMap rather than the ApiToken on the action
			apiToken, found := kubernetes.GetSecretForHa(toCreateAction)
			Expect(found).To(BeTrue())
			Expect(apiToken).To(Equal(expectedSecretValue))

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedAction)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAction)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("HumioAction: VictorOpsProperties: Should support direct notify url", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "victorops-action-direct",
				Namespace: clusterKey.Namespace,
			}

			expectedSecretValue := fmt.Sprintf("https://%s/integrations/0000/alert/0000/routing_key", testService1.Name)
			toCreateAction := &humiov1alpha1.HumioAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioActionSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               key.Name,
					ViewName:           testRepo.Spec.Name,
					AllowDataDeletion:  true,
					VictorOpsProperties: &humiov1alpha1.HumioActionVictorOpsProperties{
						MessageType: "critical",
						NotifyUrl:   expectedSecretValue,
					},
				},
			}

			Expect(k8sClient.Create(ctx, toCreateAction)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAction, testTimeout) })

			fetchedAction := &humiov1alpha1.HumioAction{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedAction)
				return fetchedAction.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioActionStateExists))

			var action humiographql.ActionDetails
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})
			Eventually(func() error {
				action, err = humioClient.GetAction(ctx, humioHttpClient, toCreateAction)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(action).ToNot(BeNil())

			// Check the SecretMap rather than the NotifyUrl on the action
			apiToken, found := kubernetes.GetSecretForHa(toCreateAction)
			Expect(found).To(BeTrue())
			Expect(apiToken).To(Equal(expectedSecretValue))

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedAction)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAction)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("HumioAction: SlackPostMessageProperties: Should support referencing secrets", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humio-slack-post-message-action-secret",
				Namespace: clusterKey.Namespace,
			}

			toCreateAction := &humiov1alpha1.HumioAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioActionSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               key.Name,
					ViewName:           testRepo.Spec.Name,
					AllowDataDeletion:  true,
					SlackPostMessageProperties: &humiov1alpha1.HumioActionSlackPostMessageProperties{
						ApiTokenSource: humiov1alpha1.VarSource{
							SecretKeyRef: &corev1.SecretKeySelector{
								LocalObjectReference: corev1.LocalObjectReference{
									Name: "action-slack-post-secret",
								},
								Key: "key",
							},
						},
						Channels: []string{"#some-channel"},
						Fields: map[string]string{
							"some": "key",
						},
					},
				},
			}

			expectedSecretValue := expectedSecretValueExample
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "action-slack-post-secret",
					Namespace: clusterKey.Namespace,
				},
				Data: map[string][]byte{
					"key": []byte(expectedSecretValue),
				},
			}

			Expect(k8sClient.Create(ctx, secret)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, secret, testTimeout) })
			Expect(k8sClient.Create(ctx, toCreateAction)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAction, testTimeout) })

			fetchedAction := &humiov1alpha1.HumioAction{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedAction)
				return fetchedAction.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioActionStateExists))

			var action humiographql.ActionDetails
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})
			Eventually(func() error {
				action, err = humioClient.GetAction(ctx, humioHttpClient, toCreateAction)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(action).ToNot(BeNil())

			// Should not be setting the API token in this case, but the secretMap should have the value
			apiToken, found := kubernetes.GetSecretForHa(toCreateAction)
			Expect(found).To(BeTrue())
			Expect(apiToken).To(Equal(expectedSecretValue))

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedAction)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAction)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("HumioAction: SlackPostMessageProperties: Should support direct api token", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humio-slack-post-message-action-direct",
				Namespace: clusterKey.Namespace,
			}

			toCreateAction := &humiov1alpha1.HumioAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioActionSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               key.Name,
					ViewName:           testRepo.Spec.Name,
					AllowDataDeletion:  true,
					SlackPostMessageProperties: &humiov1alpha1.HumioActionSlackPostMessageProperties{
						ApiToken: "direct-token",
						Channels: []string{"#some-channel"},
						Fields: map[string]string{
							"some": "key",
						},
					},
				},
			}

			Expect(k8sClient.Create(ctx, toCreateAction)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAction, testTimeout) })

			fetchedAction := &humiov1alpha1.HumioAction{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedAction)
				return fetchedAction.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioActionStateExists))

			var action humiographql.ActionDetails
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})
			Eventually(func() error {
				action, err = humioClient.GetAction(ctx, humioHttpClient, toCreateAction)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(action).ToNot(BeNil())

			// Check the SecretMap rather than the ApiToken on the action
			apiToken, found := kubernetes.GetSecretForHa(toCreateAction)
			Expect(found).To(BeTrue())
			Expect(apiToken).To(Equal(toCreateAction.Spec.SlackPostMessageProperties.ApiToken))

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedAction)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAction)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("HumioAction: SlackProperties: Should support referencing secrets", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humio-slack-action-secret",
				Namespace: clusterKey.Namespace,
			}

			toCreateAction := &humiov1alpha1.HumioAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioActionSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               key.Name,
					ViewName:           testRepo.Spec.Name,
					AllowDataDeletion:  true,
					SlackProperties: &humiov1alpha1.HumioActionSlackProperties{
						UrlSource: humiov1alpha1.VarSource{
							SecretKeyRef: &corev1.SecretKeySelector{
								LocalObjectReference: corev1.LocalObjectReference{
									Name: "action-slack-secret-from-secret",
								},
								Key: "key",
							},
						},
						Fields: map[string]string{
							"some": "key",
						},
					},
				},
			}

			expectedSecretValue := fmt.Sprintf("https://%s/services/T00000000/B00000000/YYYYYYYYYYYYYYYYYYYYYYYY", testService1.Name)
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      toCreateAction.Spec.SlackProperties.UrlSource.SecretKeyRef.Name,
					Namespace: clusterKey.Namespace,
				},
				Data: map[string][]byte{
					toCreateAction.Spec.SlackProperties.UrlSource.SecretKeyRef.Key: []byte(expectedSecretValue),
				},
			}

			Expect(k8sClient.Create(ctx, secret)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, secret, testTimeout) })
			Expect(k8sClient.Create(ctx, toCreateAction)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAction, testTimeout) })

			fetchedAction := &humiov1alpha1.HumioAction{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedAction)
				return fetchedAction.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioActionStateExists))

			var action humiographql.ActionDetails
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})
			Eventually(func() error {
				action, err = humioClient.GetAction(ctx, humioHttpClient, toCreateAction)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(action).ToNot(BeNil())

			// Should not be setting the API token in this case, but the secretMap should have the value
			apiToken, found := kubernetes.GetSecretForHa(toCreateAction)
			Expect(found).To(BeTrue())
			Expect(apiToken).To(Equal(expectedSecretValue))

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedAction)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAction)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("HumioAction: SlackProperties: Should support direct url", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humio-slack-action-direct",
				Namespace: clusterKey.Namespace,
			}

			expectedSecretValue := fmt.Sprintf("https://%s/services/T00000000/B00000000/YYYYYYYYYYYYYYYYYYYYYYYY", testService1.Name)
			toCreateAction := &humiov1alpha1.HumioAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioActionSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               key.Name,
					ViewName:           testRepo.Spec.Name,
					AllowDataDeletion:  true,
					SlackProperties: &humiov1alpha1.HumioActionSlackProperties{
						Url: expectedSecretValue,
						Fields: map[string]string{
							"some": "key",
						},
					},
				},
			}

			Expect(k8sClient.Create(ctx, toCreateAction)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAction, testTimeout) })

			fetchedAction := &humiov1alpha1.HumioAction{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedAction)
				return fetchedAction.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioActionStateExists))

			var action humiographql.ActionDetails
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})
			Eventually(func() error {
				action, err = humioClient.GetAction(ctx, humioHttpClient, toCreateAction)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(action).ToNot(BeNil())

			// Check the SecretMap rather than the ApiToken on the action
			apiToken, found := kubernetes.GetSecretForHa(toCreateAction)
			Expect(found).To(BeTrue())
			Expect(apiToken).To(Equal(toCreateAction.Spec.SlackProperties.Url))

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedAction)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAction)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("HumioAction: PagerDutyProperties: Should support referencing secrets", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humio-pagerduty-action-secret",
				Namespace: clusterKey.Namespace,
			}

			toCreateAction := &humiov1alpha1.HumioAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioActionSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               key.Name,
					ViewName:           testRepo.Spec.Name,
					AllowDataDeletion:  true,
					PagerDutyProperties: &humiov1alpha1.HumioActionPagerDutyProperties{
						RoutingKeySource: humiov1alpha1.VarSource{
							SecretKeyRef: &corev1.SecretKeySelector{
								LocalObjectReference: corev1.LocalObjectReference{
									Name: "action-pagerduty-secret",
								},
								Key: "key",
							},
						},
						Severity: "critical",
					},
				},
			}

			expectedSecretValue := "secret-key"
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "action-pagerduty-secret",
					Namespace: clusterKey.Namespace,
				},
				Data: map[string][]byte{
					"key": []byte(expectedSecretValue),
				},
			}

			Expect(k8sClient.Create(ctx, secret)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, secret, testTimeout) })
			Expect(k8sClient.Create(ctx, toCreateAction)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAction, testTimeout) })

			fetchedAction := &humiov1alpha1.HumioAction{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedAction)
				return fetchedAction.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioActionStateExists))

			var action humiographql.ActionDetails
			Eventually(func() error {
				humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})
				action, err = humioClient.GetAction(ctx, humioHttpClient, toCreateAction)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(action).ToNot(BeNil())

			// Check the SecretMap rather than the ApiToken on the action
			apiToken, found := kubernetes.GetSecretForHa(toCreateAction)
			Expect(found).To(BeTrue())
			Expect(apiToken).To(Equal(expectedSecretValue))

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedAction)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAction)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("HumioAction: PagerDutyProperties: Should support direct api token", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humio-pagerduty-action-direct",
				Namespace: clusterKey.Namespace,
			}

			expectedSecretValue := "direct-routing-key"
			toCreateAction := &humiov1alpha1.HumioAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioActionSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               key.Name,
					ViewName:           testRepo.Spec.Name,
					AllowDataDeletion:  true,
					PagerDutyProperties: &humiov1alpha1.HumioActionPagerDutyProperties{
						RoutingKey: expectedSecretValue,
						Severity:   "critical",
					},
				},
			}

			Expect(k8sClient.Create(ctx, toCreateAction)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAction, testTimeout) })

			fetchedAction := &humiov1alpha1.HumioAction{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedAction)
				return fetchedAction.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioActionStateExists))

			var action humiographql.ActionDetails
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})
			Eventually(func() error {
				action, err = humioClient.GetAction(ctx, humioHttpClient, toCreateAction)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(action).ToNot(BeNil())

			// Check the secretMap rather than the apiToken in the ha.
			apiToken, found := kubernetes.GetSecretForHa(toCreateAction)
			Expect(found).To(BeTrue())
			Expect(apiToken).To(Equal(toCreateAction.Spec.PagerDutyProperties.RoutingKey))

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedAction)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAction)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("HumioAction: WebhookProperties: Should support direct url", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humio-webhook-action-direct",
				Namespace: clusterKey.Namespace,
			}

			expectedSecretValue := fmt.Sprintf("https://%s/integrations/0000/alert/0000/routing_key", testService1.Name)
			toCreateAction := &humiov1alpha1.HumioAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioActionSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               key.Name,
					ViewName:           testRepo.Spec.Name,
					AllowDataDeletion:  true,
					WebhookProperties: &humiov1alpha1.HumioActionWebhookProperties{
						BodyTemplate: "body template",
						Method:       http.MethodPost,
						Url:          expectedSecretValue,
					},
				},
			}

			Expect(k8sClient.Create(ctx, toCreateAction)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAction, testTimeout) })

			fetchedAction := &humiov1alpha1.HumioAction{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedAction)
				return fetchedAction.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioActionStateExists))

			var action humiographql.ActionDetails
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})
			Eventually(func() error {
				action, err = humioClient.GetAction(ctx, humioHttpClient, toCreateAction)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(action).ToNot(BeNil())

			// Check the SecretMap rather than the ApiToken on the action
			apiToken, found := kubernetes.GetSecretForHa(toCreateAction)
			Expect(found).To(BeTrue())
			Expect(apiToken).To(Equal(toCreateAction.Spec.WebhookProperties.Url))

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedAction)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAction)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("HumioAction: WebhookProperties: Should support referencing secret url", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humio-webhook-action-secret",
				Namespace: clusterKey.Namespace,
			}

			toCreateAction := &humiov1alpha1.HumioAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioActionSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               key.Name,
					ViewName:           testRepo.Spec.Name,
					AllowDataDeletion:  true,
					WebhookProperties: &humiov1alpha1.HumioActionWebhookProperties{
						BodyTemplate: "body template",
						Method:       http.MethodPost,
						UrlSource: humiov1alpha1.VarSource{
							SecretKeyRef: &corev1.SecretKeySelector{
								LocalObjectReference: corev1.LocalObjectReference{
									Name: "action-webhook-url-secret",
								},
								Key: "key",
							},
						},
					},
				},
			}

			expectedSecretValue := fmt.Sprintf("https://%s/integrations/0000/alert/0000/routing_key", testService1.Name)
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "action-webhook-url-secret",
					Namespace: clusterKey.Namespace,
				},
				Data: map[string][]byte{
					"key": []byte(expectedSecretValue),
				},
			}

			Expect(k8sClient.Create(ctx, secret)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, secret, testTimeout) })
			Expect(k8sClient.Create(ctx, toCreateAction)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAction, testTimeout) })

			fetchedAction := &humiov1alpha1.HumioAction{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedAction)
				return fetchedAction.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioActionStateExists))

			var action humiographql.ActionDetails
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})
			Eventually(func() error {
				action, err = humioClient.GetAction(ctx, humioHttpClient, toCreateAction)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(action).ToNot(BeNil())

			// Check the SecretMap rather than the ApiToken on the action
			apiToken, found := kubernetes.GetSecretForHa(toCreateAction)
			Expect(found).To(BeTrue())
			Expect(apiToken).To(Equal(expectedSecretValue))

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedAction)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAction)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("HumioAction: WebhookProperties: Should support direct url and headers", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humio-webhook-action-with-headers",
				Namespace: clusterKey.Namespace,
			}

			expectedUrl := fmt.Sprintf("https://%s/integrations/0000/alert/0000/routing_key", testService1.Name)
			nonsensitiveHeaderKey := "foo"
			nonsensitiveHeaderValue := "bar"
			toCreateAction := &humiov1alpha1.HumioAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioActionSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               key.Name,
					ViewName:           testRepo.Spec.Name,
					AllowDataDeletion:  true,
					WebhookProperties: &humiov1alpha1.HumioActionWebhookProperties{
						BodyTemplate: "body template",
						Method:       http.MethodPost,
						Url:          expectedUrl,
						Headers: map[string]string{
							nonsensitiveHeaderKey: nonsensitiveHeaderValue,
						},
					},
				},
			}

			Expect(k8sClient.Create(ctx, toCreateAction)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAction, testTimeout) })

			fetchedAction := &humiov1alpha1.HumioAction{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedAction)
				return fetchedAction.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioActionStateExists))

			var action humiographql.ActionDetails
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})
			Eventually(func() error {
				action, err = humioClient.GetAction(ctx, humioHttpClient, toCreateAction)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(action).ToNot(BeNil())
			switch v := (action).(type) {
			case *humiographql.ActionDetailsWebhookAction:
				Expect(v.GetUrl()).To(Equal(expectedUrl))
				Expect(v.GetHeaders()).Should(ContainElements([]humiographql.ActionDetailsHeadersHttpHeaderEntry{
					{
						Header: nonsensitiveHeaderKey,
						Value:  nonsensitiveHeaderValue,
					},
				}))
			}

			// Check the SecretMap rather than the ApiToken on the action
			apiToken, found := kubernetes.GetSecretForHa(toCreateAction)
			Expect(found).To(BeTrue())
			Expect(apiToken).To(Equal(toCreateAction.Spec.WebhookProperties.Url))

			allHeaders, found := kubernetes.GetFullSetOfMergedWebhookheaders(toCreateAction)
			Expect(found).To(BeTrue())
			Expect(allHeaders).To(HaveKeyWithValue(nonsensitiveHeaderKey, nonsensitiveHeaderValue))

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedAction)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAction)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})
		It("HumioAction: WebhookProperties: Should support direct url and mixed headers", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humio-webhook-action-with-mixed-headers",
				Namespace: clusterKey.Namespace,
			}

			expectedUrl := fmt.Sprintf("https://%s/integrations/0000/alert/0000/routing_key", testService1.Name)
			headerKey1 := "foo1"
			sensitiveHeaderValue1 := "bar1"
			headerKey2 := "foo2"
			nonsensitiveHeaderValue2 := "bar2"
			toCreateAction := &humiov1alpha1.HumioAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioActionSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               key.Name,
					ViewName:           testRepo.Spec.Name,
					AllowDataDeletion:  true,
					WebhookProperties: &humiov1alpha1.HumioActionWebhookProperties{
						BodyTemplate: "body template",
						Method:       http.MethodPost,
						Url:          expectedUrl,
						Headers: map[string]string{
							headerKey2: nonsensitiveHeaderValue2,
						},
						SecretHeaders: []humiov1alpha1.HeadersSource{
							{
								Name: headerKey1,
								ValueFrom: humiov1alpha1.VarSource{
									SecretKeyRef: &corev1.SecretKeySelector{
										LocalObjectReference: corev1.LocalObjectReference{
											Name: "action-webhook-header-secret-mixed",
										},
										Key: "key",
									},
								},
							},
						},
					},
				},
			}

			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "action-webhook-header-secret-mixed",
					Namespace: clusterKey.Namespace,
				},
				Data: map[string][]byte{
					"key": []byte(sensitiveHeaderValue1),
				},
			}

			Expect(k8sClient.Create(ctx, secret)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, secret, testTimeout) })
			Expect(k8sClient.Create(ctx, toCreateAction)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAction, testTimeout) })

			fetchedAction := &humiov1alpha1.HumioAction{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedAction)
				return fetchedAction.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioActionStateExists))

			var action humiographql.ActionDetails
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})
			Eventually(func() error {
				action, err = humioClient.GetAction(ctx, humioHttpClient, toCreateAction)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(action).ToNot(BeNil())
			switch v := (action).(type) {
			case *humiographql.ActionDetailsWebhookAction:
				Expect(v.GetUrl()).To(Equal(expectedUrl))
				Expect(v.GetHeaders()).Should(ContainElements([]humiographql.ActionDetailsHeadersHttpHeaderEntry{
					{
						Header: headerKey1,
						Value:  sensitiveHeaderValue1,
					},
					{
						Header: headerKey2,
						Value:  nonsensitiveHeaderValue2,
					},
				}))
			}

			// Check the SecretMap rather than the ApiToken on the action
			apiToken, found := kubernetes.GetSecretForHa(toCreateAction)
			Expect(found).To(BeTrue())
			Expect(apiToken).To(Equal(toCreateAction.Spec.WebhookProperties.Url))

			allHeaders, found := kubernetes.GetFullSetOfMergedWebhookheaders(toCreateAction)
			Expect(found).To(BeTrue())
			Expect(allHeaders).To(HaveKeyWithValue(headerKey1, sensitiveHeaderValue1))
			Expect(allHeaders).To(HaveKeyWithValue(headerKey2, nonsensitiveHeaderValue2))

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedAction)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAction)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})
		It("HumioAction: WebhookProperties: Should support direct url and secret headers", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humio-webhook-action-with-secret-headers",
				Namespace: clusterKey.Namespace,
			}

			expectedUrl := fmt.Sprintf("https://%s/integrations/0000/alert/0000/routing_key", testService1.Name)
			headerKey := "foo"
			sensitiveHeaderValue := "bar"
			toCreateAction := &humiov1alpha1.HumioAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioActionSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               key.Name,
					ViewName:           testRepo.Spec.Name,
					AllowDataDeletion:  true,
					WebhookProperties: &humiov1alpha1.HumioActionWebhookProperties{
						BodyTemplate: "body template",
						Method:       http.MethodPost,
						Url:          expectedUrl,
						SecretHeaders: []humiov1alpha1.HeadersSource{
							{
								Name: headerKey,
								ValueFrom: humiov1alpha1.VarSource{
									SecretKeyRef: &corev1.SecretKeySelector{
										LocalObjectReference: corev1.LocalObjectReference{
											Name: "action-webhook-header-secret",
										},
										Key: "key",
									},
								},
							},
						},
					},
				},
			}

			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "action-webhook-header-secret",
					Namespace: clusterKey.Namespace,
				},
				Data: map[string][]byte{
					"key": []byte(sensitiveHeaderValue),
				},
			}

			Expect(k8sClient.Create(ctx, secret)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, secret, testTimeout) })
			Expect(k8sClient.Create(ctx, toCreateAction)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAction, testTimeout) })

			fetchedAction := &humiov1alpha1.HumioAction{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedAction)
				return fetchedAction.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioActionStateExists))

			var action humiographql.ActionDetails
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})
			Eventually(func() error {
				action, err = humioClient.GetAction(ctx, humioHttpClient, toCreateAction)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(action).ToNot(BeNil())
			switch v := (action).(type) {
			case *humiographql.ActionDetailsWebhookAction:
				Expect(v.GetUrl()).To(Equal(expectedUrl))
				Expect(v.GetHeaders()).Should(ContainElements([]humiographql.ActionDetailsHeadersHttpHeaderEntry{
					{
						Header: headerKey,
						Value:  sensitiveHeaderValue,
					},
				}))
			}

			// Check the SecretMap rather than the ApiToken on the action
			apiToken, found := kubernetes.GetSecretForHa(toCreateAction)
			Expect(found).To(BeTrue())
			Expect(apiToken).To(Equal(toCreateAction.Spec.WebhookProperties.Url))

			allHeaders, found := kubernetes.GetFullSetOfMergedWebhookheaders(toCreateAction)
			Expect(found).To(BeTrue())
			Expect(allHeaders).To(HaveKeyWithValue(headerKey, sensitiveHeaderValue))

			suite.UsingClusterBy(clusterKey.Name, "HumioAction: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedAction)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAction)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		Context("Rename Tests", func() {
			It("should block action rename without annotation", func() {
				ctx := context.Background()
				key := types.NamespacedName{
					Name:      "action-rename-blocked",
					Namespace: clusterKey.Namespace,
				}

				toCreate := &humiov1alpha1.HumioAction{
					ObjectMeta: metav1.ObjectMeta{
						Name:      key.Name,
						Namespace: key.Namespace,
					},
					Spec: humiov1alpha1.HumioActionSpec{
						ManagedClusterName: clusterKey.Name,
						Name:               "original-action",
						ViewName:           testRepo.Spec.Name,
						EmailProperties: &humiov1alpha1.HumioActionEmailProperties{
							Recipients: []string{"test@example.com"},
						},
					},
				}

				suite.UsingClusterBy(clusterKey.Name, "HumioAction: Creating action")
				Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
				DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })

				fetched := &humiov1alpha1.HumioAction{}
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioActionStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioAction: Attempting rename without annotation")
				Eventually(func() error {
					if err := k8sClient.Get(ctx, key, fetched); err != nil {
						return err
					}
					fetched.Spec.Name = "renamed-action"
					return k8sClient.Update(ctx, fetched)
				}, testTimeout, suite.TestInterval).Should(Succeed())

				suite.UsingClusterBy(clusterKey.Name, "HumioAction: Verifying ConfigError state")
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioActionStateConfigError))

				suite.UsingClusterBy(clusterKey.Name, "HumioAction: Cleaning up")
				Expect(k8sClient.Delete(ctx, fetched)).Should(Succeed())
				Eventually(func() bool {
					err := k8sClient.Get(ctx, key, fetched)
					return k8serrors.IsNotFound(err)
				}, testTimeout, suite.TestInterval).Should(BeTrue())
			})

			It("should delete-recreate action with annotation", func() {
				ctx := context.Background()
				key := types.NamespacedName{
					Name:      "action-rename-allowed",
					Namespace: clusterKey.Namespace,
				}

				toCreate := &humiov1alpha1.HumioAction{
					ObjectMeta: metav1.ObjectMeta{
						Name:      key.Name,
						Namespace: key.Namespace,
					},
					Spec: humiov1alpha1.HumioActionSpec{
						ManagedClusterName: clusterKey.Name,
						Name:               "original-action-allowed",
						ViewName:           testRepo.Spec.Name,
						AllowDataDeletion:  true,
						EmailProperties: &humiov1alpha1.HumioActionEmailProperties{
							Recipients: []string{"test@example.com"},
						},
					},
				}

				suite.UsingClusterBy(clusterKey.Name, "HumioAction: Creating action")
				Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
				DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })

				fetched := &humiov1alpha1.HumioAction{}
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioActionStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioAction: Adding allow-rename annotation and renaming")
				Eventually(func() error {
					if err := k8sClient.Get(ctx, key, fetched); err != nil {
						return err
					}
					if fetched.Annotations == nil {
						fetched.Annotations = make(map[string]string)
					}
					fetched.Annotations["humio.com/allow-rename"] = controller.AllowRenameAnnotationValue
					fetched.Spec.Name = "renamed-action-allowed"
					return k8sClient.Update(ctx, fetched)
				}, testTimeout, suite.TestInterval).Should(Succeed())

				suite.UsingClusterBy(clusterKey.Name, "HumioAction: Verifying action was recreated")
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioActionStateExists))

				humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})
				Eventually(func() string {
					fresh := &humiov1alpha1.HumioAction{}
					if err := k8sClient.Get(ctx, key, fresh); err != nil {
						return ""
					}
					action, err := humioClient.GetAction(ctx, humioHttpClient, fresh)
					if err != nil {
						return ""
					}
					return action.GetName()
				}, testTimeout, suite.TestInterval).Should(Equal("renamed-action-allowed"))

				suite.UsingClusterBy(clusterKey.Name, "HumioAction: Cleaning up")
				Expect(k8sClient.Delete(ctx, fetched)).Should(Succeed())
				Eventually(func() bool {
					err := k8sClient.Get(ctx, key, fetched)
					return k8serrors.IsNotFound(err)
				}, testTimeout, suite.TestInterval).Should(BeTrue())
			})
		})
	})

	Context("HumioAction - AllowDataDeletion", Label("envtest", "dummy", "real"), func() {
		It("should block deletion when allowDataDeletion is false", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humioaction-no-deletion",
				Namespace: clusterKey.Namespace,
			}

			actionSpec := humiov1alpha1.HumioActionSpec{
				ManagedClusterName: clusterKey.Name,
				Name:               "action-no-deletion",
				ViewName:           testRepo.Spec.Name,
				EmailProperties: &humiov1alpha1.HumioActionEmailProperties{
					Recipients: []string{"example@example.com"},
				},
				AllowDataDeletion: false, // Block deletion
			}

			toCreateAction := &humiov1alpha1.HumioAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: actionSpec,
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioAction AllowDataDeletion: Creating action with allowDataDeletion=false")
			Expect(k8sClient.Create(ctx, toCreateAction)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAction, testTimeout) })

			fetchedAction := &humiov1alpha1.HumioAction{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedAction)
				return fetchedAction.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioActionStateExists))

			// Attempt deletion
			suite.UsingClusterBy(clusterKey.Name, "HumioAction AllowDataDeletion: Attempting deletion (should block)")
			Expect(k8sClient.Delete(ctx, fetchedAction)).Should(Succeed())

			// Wait for deletionTimestamp to be set
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAction)
				return err == nil && fetchedAction.GetDeletionTimestamp() != nil
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			// Verify resource stuck in deletion
			suite.UsingClusterBy(clusterKey.Name, "HumioAction AllowDataDeletion: Verifying deletion is blocked")
			Consistently(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAction)
				return err == nil && fetchedAction.GetDeletionTimestamp() != nil
			}, suite.DeletionBlockedWindow, suite.TestInterval).Should(BeTrue())

			// Cleanup: Remove the stuck resource by removing its finalizer
			suite.UsingClusterBy(clusterKey.Name, "HumioAction AllowDataDeletion: Cleaning up stuck resource")
			Eventually(func() error {
				_ = k8sClient.Get(ctx, key, fetchedAction)
				fetchedAction.SetFinalizers([]string{})
				return k8sClient.Update(ctx, fetchedAction)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAction)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("should allow deletion when allowDataDeletion is true", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humioaction-with-deletion",
				Namespace: clusterKey.Namespace,
			}

			actionSpec := humiov1alpha1.HumioActionSpec{
				ManagedClusterName: clusterKey.Name,
				Name:               "action-with-deletion",
				ViewName:           testRepo.Spec.Name,
				EmailProperties: &humiov1alpha1.HumioActionEmailProperties{
					Recipients: []string{"example@example.com"},
				},
				AllowDataDeletion: true, // Allow deletion
			}

			toCreateAction := &humiov1alpha1.HumioAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: actionSpec,
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioAction AllowDataDeletion: Creating action with allowDataDeletion=true")
			Expect(k8sClient.Create(ctx, toCreateAction)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAction, testTimeout) })

			fetchedAction := &humiov1alpha1.HumioAction{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedAction)
				return fetchedAction.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioActionStateExists))

			// Delete and verify success
			suite.UsingClusterBy(clusterKey.Name, "HumioAction AllowDataDeletion: Deleting action (should succeed)")
			Expect(k8sClient.Delete(ctx, fetchedAction)).Should(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "HumioAction AllowDataDeletion: Verifying action is deleted")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAction)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})
	})

	Context("Humio Alert", Label("envtest", "dummy", "real"), func() {
		It("should handle alert action correctly", func() {
			ctx := context.Background()
			suite.UsingClusterBy(clusterKey.Name, "HumioAlert: Should handle alert correctly")

			// Wait for test repository to be ready before creating dependent resources
			suite.UsingClusterBy(clusterKey.Name, "HumioAlert: Waiting for test repository to be ready")
			repoKey := types.NamespacedName{Name: testRepo.Name, Namespace: testRepo.Namespace}
			Eventually(func() string {
				var fetchedRepo humiov1alpha1.HumioRepository
				_ = k8sClient.Get(ctx, repoKey, &fetchedRepo)
				return fetchedRepo.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioRepositoryStateExists))

			dependentEmailActionSpec := humiov1alpha1.HumioActionSpec{
				ManagedClusterName: clusterKey.Name,
				Name:               "example-email-action",
				ViewName:           testRepo.Spec.Name,
				AllowDataDeletion:  true,
				EmailProperties: &humiov1alpha1.HumioActionEmailProperties{
					Recipients: []string{emailActionExample},
				},
			}

			actionKey := types.NamespacedName{
				Name:      "humiorepoactionforalert",
				Namespace: clusterKey.Namespace,
			}

			toCreateDependentAction := &humiov1alpha1.HumioAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:      actionKey.Name,
					Namespace: actionKey.Namespace,
				},
				Spec: dependentEmailActionSpec,
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioAlert: Creating the action required by the alert successfully")
			Expect(k8sClient.Create(ctx, toCreateDependentAction)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateDependentAction, testTimeout) })

			fetchedAction := &humiov1alpha1.HumioAction{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, actionKey, fetchedAction)
				return fetchedAction.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioActionStateExists))

			alertSpec := humiov1alpha1.HumioAlertSpec{
				ManagedClusterName: clusterKey.Name,
				Name:               "example-alert",
				ViewName:           testRepo.Spec.Name,
				Query: humiov1alpha1.HumioQuery{
					QueryString: "#repo = test | count()",
					Start:       "1d",
				},
				ThrottleTimeMillis: 60000,
				ThrottleField:      helpers.StringPtr("some field"),
				Silenced:           false,
				Description:        "humio alert",
				Actions:            []string{toCreateDependentAction.Spec.Name},
				Labels:             []string{"some-label"},
				AllowDataDeletion:  true,
			}

			// Alert with no Labels field
			alertSpecNoLabels := humiov1alpha1.HumioAlertSpec{
				ManagedClusterName: alertSpec.ManagedClusterName,
				Name:               "example-alert-no-labels",
				ViewName:           alertSpec.ViewName,
				Query:              alertSpec.Query,
				ThrottleTimeMillis: alertSpec.ThrottleTimeMillis,
				ThrottleField:      alertSpec.ThrottleField,
				Silenced:           alertSpec.Silenced,
				Description:        alertSpec.Description,
				Actions:            alertSpec.Actions,
				AllowDataDeletion:  true,
			}

			key := types.NamespacedName{
				Name:      "humio-alert",
				Namespace: clusterKey.Namespace,
			}

			keyNoLabels := types.NamespacedName{
				Name:      "humio-alert-no-labels",
				Namespace: clusterKey.Namespace,
			}

			toCreateAlert := &humiov1alpha1.HumioAlert{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: alertSpec,
			}

			toCreateAlertNoLabels := &humiov1alpha1.HumioAlert{
				ObjectMeta: metav1.ObjectMeta{
					Name:      keyNoLabels.Name,
					Namespace: keyNoLabels.Namespace,
				},
				Spec: alertSpecNoLabels,
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioAlert: Creating the alert successfully")
			Expect(k8sClient.Create(ctx, toCreateAlert)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAlert, testTimeout) })
			Expect(k8sClient.Create(ctx, toCreateAlertNoLabels)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAlertNoLabels, testTimeout) })

			fetchedAlert := &humiov1alpha1.HumioAlert{}
			fetchedAlertNoLabels := &humiov1alpha1.HumioAlert{}

			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedAlert)
				return fetchedAlert.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioAlertStateExists))
			Eventually(func() string {
				_ = k8sClient.Get(ctx, keyNoLabels, fetchedAlertNoLabels)
				return fetchedAlertNoLabels.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioAlertStateExists))

			suite.UsingClusterBy(clusterKey.Name, "HumioAlert: Verifying Ready condition is set")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAlert)
				if err != nil {
					return false
				}
				readyCondition := meta.FindStatusCondition(fetchedAlert.Status.Conditions,
					humiov1alpha1.AlertConditionTypeReady)
				return readyCondition != nil &&
					readyCondition.Status == metav1.ConditionTrue &&
					readyCondition.Reason == humiov1alpha1.AlertReasonReady
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			suite.UsingClusterBy(clusterKey.Name, "HumioAlert: Verifying backward compatible State field is maintained")
			Expect(fetchedAlert.Status.State).Should(Equal(humiov1alpha1.HumioAlertStateExists))

			var alert, alertNoLabels *humiographql.AlertDetails
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})

			Eventually(func() error {
				alert, err = humioClient.GetAlert(ctx, humioHttpClient, toCreateAlert)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(alert).ToNot(BeNil())
			Eventually(func() error {
				alertNoLabels, err = humioClient.GetAlert(ctx, humioHttpClient, toCreateAlertNoLabels)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(alertNoLabels).ToNot(BeNil())

			originalAlert := humiographql.AlertDetails{
				Id:                 "",
				Name:               toCreateAlert.Spec.Name,
				QueryString:        toCreateAlert.Spec.Query.QueryString,
				QueryStart:         toCreateAlert.Spec.Query.Start,
				ThrottleField:      toCreateAlert.Spec.ThrottleField,
				Description:        &toCreateAlert.Spec.Description,
				ThrottleTimeMillis: int64(toCreateAlert.Spec.ThrottleTimeMillis),
				Enabled:            !toCreateAlert.Spec.Silenced,
				ActionsV2:          humioapi.ActionNamesToEmailActions(toCreateAlert.Spec.Actions),
				Labels:             toCreateAlert.Spec.Labels,
				QueryOwnership: &humiographql.SharedQueryOwnershipTypeOrganizationOwnership{
					Typename: helpers.StringPtr("OrganizationOwnership"),
					QueryOwnershipOrganizationOwnership: humiographql.QueryOwnershipOrganizationOwnership{
						Typename: helpers.StringPtr("OrganizationOwnership"),
					},
				},
			}
			Expect(alert.Name).To(Equal(originalAlert.GetName()))
			Expect(alert.Description).To(Equal(originalAlert.GetDescription()))
			Expect(alert.GetActionsV2()).To(BeEquivalentTo(originalAlert.GetActionsV2()))
			Expect(alert.Labels).To(Equal(originalAlert.GetLabels()))
			Expect(alertNoLabels.Labels).To(BeEmpty())
			Expect(alert.ThrottleTimeMillis).To(Equal(originalAlert.GetThrottleTimeMillis()))
			Expect(alert.ThrottleField).To(Equal(originalAlert.GetThrottleField()))
			Expect(alert.Enabled).To(Equal(originalAlert.GetEnabled()))
			Expect(alert.QueryString).To(Equal(originalAlert.GetQueryString()))
			Expect(alert.QueryStart).To(Equal(originalAlert.GetQueryStart()))

			suite.UsingClusterBy(clusterKey.Name, "HumioAlert: Updating the alert successfully")
			updatedAlert := toCreateAlert
			updatedAlert.Spec.Query.QueryString = "#repo = test | updated=true | count()"
			updatedAlert.Spec.ThrottleTimeMillis = 70000
			updatedAlert.Spec.ThrottleField = helpers.StringPtr("some other field")
			updatedAlert.Spec.Silenced = true
			updatedAlert.Spec.Description = "updated humio alert"
			updatedAlert.Spec.Actions = []string{toCreateDependentAction.Spec.Name}

			suite.UsingClusterBy(clusterKey.Name, "HumioAlert: Waiting for the alert to be updated")
			Eventually(func() error {
				if err := k8sClient.Get(ctx, key, fetchedAlert); err != nil {
					return err
				}
				fetchedAlert.Spec.Query = updatedAlert.Spec.Query
				fetchedAlert.Spec.ThrottleTimeMillis = updatedAlert.Spec.ThrottleTimeMillis
				fetchedAlert.Spec.ThrottleField = updatedAlert.Spec.ThrottleField
				fetchedAlert.Spec.Silenced = updatedAlert.Spec.Silenced
				fetchedAlert.Spec.Description = updatedAlert.Spec.Description
				return k8sClient.Update(ctx, fetchedAlert)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "HumioAlert: Verifying the alert update succeeded")
			var expectedUpdatedAlert *humiographql.AlertDetails
			Eventually(func() error {
				expectedUpdatedAlert, err = humioClient.GetAlert(ctx, humioHttpClient, fetchedAlert)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(expectedUpdatedAlert).ToNot(BeNil())

			suite.UsingClusterBy(clusterKey.Name, "HumioAlert: Verifying the alert matches the expected")
			verifiedAlert := humiographql.AlertDetails{
				Id:                 "",
				Name:               updatedAlert.Spec.Name,
				QueryString:        updatedAlert.Spec.Query.QueryString,
				QueryStart:         updatedAlert.Spec.Query.Start,
				ThrottleField:      updatedAlert.Spec.ThrottleField,
				Description:        &updatedAlert.Spec.Description,
				ThrottleTimeMillis: int64(updatedAlert.Spec.ThrottleTimeMillis),
				Enabled:            !updatedAlert.Spec.Silenced,
				ActionsV2:          humioapi.ActionNamesToEmailActions(updatedAlert.Spec.Actions),
				Labels:             updatedAlert.Spec.Labels,
				QueryOwnership: &humiographql.SharedQueryOwnershipTypeOrganizationOwnership{
					Typename: helpers.StringPtr("OrganizationOwnership"),
					QueryOwnershipOrganizationOwnership: humiographql.QueryOwnershipOrganizationOwnership{
						Typename: helpers.StringPtr("OrganizationOwnership"),
					},
				},
			}
			Eventually(func() *humiographql.AlertDetails {
				updatedAlert, err := humioClient.GetAlert(ctx, humioHttpClient, fetchedAlert)
				if err != nil {
					return nil
				}

				// Ignore the ID
				updatedAlert.Id = ""

				return updatedAlert
			}, testTimeout, suite.TestInterval).Should(BeEquivalentTo(&verifiedAlert))

			suite.UsingClusterBy(clusterKey.Name, "HumioAlert: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedAlert)).To(Succeed())
			Expect(k8sClient.Delete(ctx, fetchedAlertNoLabels)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAlert)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			suite.UsingClusterBy(clusterKey.Name, "HumioAlert: Successfully deleting the action")
			Expect(k8sClient.Delete(ctx, fetchedAction)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, actionKey, fetchedAction)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("HumioAlert: Should deny improperly configured alert with missing required values", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humio-alert",
				Namespace: clusterKey.Namespace,
			}
			toCreateInvalidAlert := &humiov1alpha1.HumioAlert{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioAlertSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               "example-invalid-alert",
					ViewName:           testRepo.Spec.Name,
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioAlert: Creating the invalid alert")
			Expect(k8sClient.Create(ctx, toCreateInvalidAlert)).Should(Not(Succeed()))
		})

		Context("Rename Tests", func() {
			It("should block alert rename without annotation", func() {
				ctx := context.Background()
				key := types.NamespacedName{
					Name:      "alert-rename-blocked",
					Namespace: clusterKey.Namespace,
				}

				toCreate := &humiov1alpha1.HumioAlert{
					ObjectMeta: metav1.ObjectMeta{
						Name:      key.Name,
						Namespace: key.Namespace,
					},
					Spec: humiov1alpha1.HumioAlertSpec{
						ManagedClusterName: clusterKey.Name,
						Name:               "original-alert",
						ViewName:           testRepo.Spec.Name,
						Query: humiov1alpha1.HumioQuery{
							QueryString: "loglevel=ERROR",
							Start:       "5m",
						},
						ThrottleTimeMillis: 60000,
						Actions:            []string{},
					},
				}

				suite.UsingClusterBy(clusterKey.Name, "HumioAlert: Creating alert")
				Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
				DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })

				fetched := &humiov1alpha1.HumioAlert{}
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioAlertStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioAlert: Attempting rename without annotation")
				Eventually(func() error {
					if err := k8sClient.Get(ctx, key, fetched); err != nil {
						return err
					}
					fetched.Spec.Name = "renamed-alert"
					return k8sClient.Update(ctx, fetched)
				}, testTimeout, suite.TestInterval).Should(Succeed())

				suite.UsingClusterBy(clusterKey.Name, "HumioAlert: Verifying ConfigError state")
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioAlertStateConfigError))

				suite.UsingClusterBy(clusterKey.Name, "HumioAlert: Cleaning up")
				Expect(k8sClient.Delete(ctx, fetched)).Should(Succeed())
				Eventually(func() bool {
					err := k8sClient.Get(ctx, key, fetched)
					return k8serrors.IsNotFound(err)
				}, testTimeout, suite.TestInterval).Should(BeTrue())
			})

			It("should delete-recreate alert with annotation", func() {
				ctx := context.Background()
				key := types.NamespacedName{
					Name:      "alert-rename-allowed",
					Namespace: clusterKey.Namespace,
				}

				toCreate := &humiov1alpha1.HumioAlert{
					ObjectMeta: metav1.ObjectMeta{
						Name:      key.Name,
						Namespace: key.Namespace,
					},
					Spec: humiov1alpha1.HumioAlertSpec{
						ManagedClusterName: clusterKey.Name,
						Name:               "original-alert-allowed",
						ViewName:           testRepo.Spec.Name,
						Query: humiov1alpha1.HumioQuery{
							QueryString: "loglevel=ERROR",
							Start:       "5m",
						},
						ThrottleTimeMillis: 60000,
						Actions:            []string{},
						AllowDataDeletion:  true,
					},
				}

				suite.UsingClusterBy(clusterKey.Name, "HumioAlert: Creating alert")
				Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
				DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })

				fetched := &humiov1alpha1.HumioAlert{}
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioAlertStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioAlert: Adding allow-rename annotation and renaming")
				Eventually(func() error {
					if err := k8sClient.Get(ctx, key, fetched); err != nil {
						return err
					}
					if fetched.Annotations == nil {
						fetched.Annotations = make(map[string]string)
					}
					fetched.Annotations["humio.com/allow-rename"] = controller.AllowRenameAnnotationValue
					fetched.Spec.Name = "renamed-alert-allowed"
					return k8sClient.Update(ctx, fetched)
				}, testTimeout, suite.TestInterval).Should(Succeed())

				suite.UsingClusterBy(clusterKey.Name, "HumioAlert: Verifying alert was recreated")
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioAlertStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioAlert: Cleaning up")
				Expect(k8sClient.Delete(ctx, fetched)).Should(Succeed())
				Eventually(func() bool {
					err := k8sClient.Get(ctx, key, fetched)
					return k8serrors.IsNotFound(err)
				}, testTimeout, suite.TestInterval).Should(BeTrue())
			})
		})
	})

	Context("HumioAlert - AllowDataDeletion", Label("envtest", "dummy", "real"), func() {
		It("should block deletion when allowDataDeletion is false", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humioalert-no-deletion",
				Namespace: clusterKey.Namespace,
			}

			toCreateAlert := &humiov1alpha1.HumioAlert{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioAlertSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               "alert-no-deletion",
					ViewName:           testRepo.Spec.Name,
					Query: humiov1alpha1.HumioQuery{
						QueryString: `#repo = test | count()`,
						Start:       "1h",
					},
					ThrottleTimeMillis: 60000, // Minimum 1 minute
					Actions:            []string{},
					AllowDataDeletion:  false, // Block deletion
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioAlert AllowDataDeletion: Creating alert with allowDataDeletion=false")
			Expect(k8sClient.Create(ctx, toCreateAlert)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAlert, testTimeout) })

			fetchedAlert := &humiov1alpha1.HumioAlert{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedAlert)
				return fetchedAlert.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioAlertStateExists))

			// Attempt deletion
			suite.UsingClusterBy(clusterKey.Name, "HumioAlert AllowDataDeletion: Attempting deletion (should block)")
			Expect(k8sClient.Delete(ctx, fetchedAlert)).Should(Succeed())

			// Verify resource stuck in deletion
			suite.UsingClusterBy(clusterKey.Name, "HumioAlert AllowDataDeletion: Verifying deletion is blocked")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAlert)
				return err == nil && fetchedAlert.GetDeletionTimestamp() != nil
			}, testTimeout, suite.TestInterval).Should(BeTrue())
			Consistently(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAlert)
				return err == nil && fetchedAlert.GetDeletionTimestamp() != nil
			}, suite.DeletionBlockedWindow, suite.TestInterval).Should(BeTrue())

			// Cleanup: Remove the stuck resource by removing its finalizer
			suite.UsingClusterBy(clusterKey.Name, "HumioAlert AllowDataDeletion: Cleaning up stuck resource")
			Eventually(func() error {
				_ = k8sClient.Get(ctx, key, fetchedAlert)
				fetchedAlert.SetFinalizers([]string{})
				return k8sClient.Update(ctx, fetchedAlert)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAlert)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("should allow deletion when allowDataDeletion is true", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humioalert-with-deletion",
				Namespace: clusterKey.Namespace,
			}

			toCreateAlert := &humiov1alpha1.HumioAlert{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioAlertSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               "alert-with-deletion",
					ViewName:           testRepo.Spec.Name,
					Query: humiov1alpha1.HumioQuery{
						QueryString: `#repo = test | count()`,
						Start:       "1h",
					},
					ThrottleTimeMillis: 60000, // Minimum 1 minute
					Actions:            []string{},
					AllowDataDeletion:  true, // Allow deletion
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioAlert AllowDataDeletion: Creating alert with allowDataDeletion=true")
			Expect(k8sClient.Create(ctx, toCreateAlert)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAlert, testTimeout) })

			fetchedAlert := &humiov1alpha1.HumioAlert{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedAlert)
				return fetchedAlert.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioAlertStateExists))

			// Delete and verify success
			suite.UsingClusterBy(clusterKey.Name, "HumioAlert AllowDataDeletion: Deleting alert (should succeed)")
			Expect(k8sClient.Delete(ctx, fetchedAlert)).Should(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "HumioAlert AllowDataDeletion: Verifying alert is deleted")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAlert)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})
	})

	Context("Humio Filter Alert", Label("envtest", "dummy", "real"), func() {
		It("should handle filter alert action correctly", func() {
			ctx := context.Background()
			suite.UsingClusterBy(clusterKey.Name, "HumioFilterAlert: Should handle filter alert correctly")

			// Wait for test repository to be ready before creating dependent resources
			suite.UsingClusterBy(clusterKey.Name, "HumioFilterAlert: Waiting for test repository to be ready")
			repoKey := types.NamespacedName{Name: testRepo.Name, Namespace: testRepo.Namespace}
			Eventually(func() string {
				var fetchedRepo humiov1alpha1.HumioRepository
				_ = k8sClient.Get(ctx, repoKey, &fetchedRepo)
				return fetchedRepo.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioRepositoryStateExists))

			dependentEmailActionSpec := humiov1alpha1.HumioActionSpec{
				ManagedClusterName: clusterKey.Name,
				Name:               "example-email-action4",
				ViewName:           testRepo.Spec.Name,
				AllowDataDeletion:  true,
				EmailProperties: &humiov1alpha1.HumioActionEmailProperties{
					Recipients: []string{emailActionExample},
				},
			}

			actionKey := types.NamespacedName{
				Name:      "humioaction",
				Namespace: clusterKey.Namespace,
			}

			toCreateDependentAction := &humiov1alpha1.HumioAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:      actionKey.Name,
					Namespace: actionKey.Namespace,
				},
				Spec: dependentEmailActionSpec,
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioFilterAlert: Creating the action required by the filter alert successfully")
			Expect(k8sClient.Create(ctx, toCreateDependentAction)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateDependentAction, testTimeout) })

			fetchedAction := &humiov1alpha1.HumioAction{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, actionKey, fetchedAction)
				return fetchedAction.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioActionStateExists))

			filterAlertSpec := humiov1alpha1.HumioFilterAlertSpec{
				ManagedClusterName:  clusterKey.Name,
				Name:                "example-filter-alert",
				ViewName:            testRepo.Spec.Name,
				QueryString:         "#repo = humio | error = true",
				Enabled:             true,
				Description:         "humio filter alert",
				Actions:             []string{toCreateDependentAction.Spec.Name},
				Labels:              []string{"some-label"},
				ThrottleTimeSeconds: 300,
				ThrottleField:       helpers.StringPtr("somefield"),
				AllowDataDeletion:   true,
			}

			key := types.NamespacedName{
				Name:      "humio-filter-alert",
				Namespace: clusterKey.Namespace,
			}

			toCreateFilterAlert := &humiov1alpha1.HumioFilterAlert{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: filterAlertSpec,
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioFilterAlert: Creating the filter alert successfully")
			Expect(k8sClient.Create(ctx, toCreateFilterAlert)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateFilterAlert, testTimeout) })

			fetchedFilterAlert := &humiov1alpha1.HumioFilterAlert{}
			suite.UsingClusterBy(clusterKey.Name, "HumioFilterAlert: Verifying Ready condition is set")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedFilterAlert)
				if err != nil {
					return false
				}
				readyCondition := meta.FindStatusCondition(fetchedFilterAlert.Status.Conditions,
					humiov1alpha1.FilterAlertConditionTypeReady)
				return readyCondition != nil &&
					readyCondition.Status == metav1.ConditionTrue &&
					readyCondition.Reason == humiov1alpha1.FilterAlertReasonReady
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			suite.UsingClusterBy(clusterKey.Name, "HumioFilterAlert: Verifying backward compatible State field is maintained")
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedFilterAlert)
				return fetchedFilterAlert.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioFilterAlertStateExists))
			Expect(fetchedFilterAlert.Status.State).Should(Equal(humiov1alpha1.HumioFilterAlertStateExists))

			var filterAlert *humiographql.FilterAlertDetails
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})
			Eventually(func() error {
				filterAlert, err = humioClient.GetFilterAlert(ctx, humioHttpClient, toCreateFilterAlert)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(filterAlert).ToNot(BeNil())

			Eventually(func() error {
				return humioClient.ValidateActionsForFilterAlert(ctx, humioHttpClient, toCreateFilterAlert)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			originalFilterAlert := humiographql.FilterAlertDetails{
				Id:                  "",
				Name:                toCreateFilterAlert.Spec.Name,
				Description:         &toCreateFilterAlert.Spec.Description,
				QueryString:         toCreateFilterAlert.Spec.QueryString,
				ThrottleTimeSeconds: helpers.Int64Ptr(int64(toCreateFilterAlert.Spec.ThrottleTimeSeconds)),
				ThrottleField:       toCreateFilterAlert.Spec.ThrottleField,
				Labels:              toCreateFilterAlert.Spec.Labels,
				Enabled:             toCreateFilterAlert.Spec.Enabled,
				Actions:             humioapi.ActionNamesToEmailActions(toCreateFilterAlert.Spec.Actions),
				QueryOwnership: &humiographql.SharedQueryOwnershipTypeOrganizationOwnership{
					Typename: helpers.StringPtr("OrganizationOwnership"),
					QueryOwnershipOrganizationOwnership: humiographql.QueryOwnershipOrganizationOwnership{
						Typename: helpers.StringPtr("OrganizationOwnership"),
					},
				},
			}
			Expect(filterAlert.GetName()).To(Equal(originalFilterAlert.GetName()))
			Expect(filterAlert.GetDescription()).To(Equal(originalFilterAlert.GetDescription()))
			Expect(filterAlert.GetThrottleTimeSeconds()).To(Equal(originalFilterAlert.GetThrottleTimeSeconds()))
			Expect(filterAlert.GetThrottleField()).To(Equal(originalFilterAlert.GetThrottleField()))
			Expect(filterAlert.GetActions()).To(BeEquivalentTo(originalFilterAlert.GetActions()))
			Expect(filterAlert.GetLabels()).To(Equal(originalFilterAlert.GetLabels()))
			Expect(filterAlert.GetEnabled()).To(Equal(originalFilterAlert.GetEnabled()))
			Expect(filterAlert.GetQueryString()).To(Equal(originalFilterAlert.GetQueryString()))

			createdFilterAlert := toCreateFilterAlert
			var throttleTimeSeconds int
			if filterAlert.ThrottleTimeSeconds != nil {
				throttleTimeSeconds = int(*filterAlert.ThrottleTimeSeconds)
			}
			var description string
			if filterAlert.Description != nil {
				description = *filterAlert.Description
			}
			createdFilterAlert.Spec = humiov1alpha1.HumioFilterAlertSpec{
				Name:                filterAlert.Name,
				QueryString:         filterAlert.QueryString,
				Description:         description,
				ThrottleTimeSeconds: throttleTimeSeconds,
				ThrottleField:       filterAlert.ThrottleField,
				Enabled:             filterAlert.Enabled,
				Actions:             humioapi.GetActionNames(filterAlert.Actions),
				Labels:              filterAlert.Labels,
			}
			Expect(createdFilterAlert.Spec).To(Equal(toCreateFilterAlert.Spec))

			suite.UsingClusterBy(clusterKey.Name, "HumioFilterAlert: Updating the filter alert successfully")
			updatedFilterAlert := toCreateFilterAlert
			updatedFilterAlert.Spec.QueryString = "#repo = humio | updated_field = true | error = true"
			updatedFilterAlert.Spec.Enabled = false
			updatedFilterAlert.Spec.Description = "updated humio filter alert"
			updatedFilterAlert.Spec.ThrottleTimeSeconds = 3600
			updatedFilterAlert.Spec.ThrottleField = helpers.StringPtr("newfield")
			updatedFilterAlert.Spec.Actions = []string{toCreateDependentAction.Spec.Name}

			suite.UsingClusterBy(clusterKey.Name, "HumioFilterAlert: Waiting for the filter alert to be updated")
			Eventually(func() error {
				if err := k8sClient.Get(ctx, key, fetchedFilterAlert); err != nil {
					return err
				}
				fetchedFilterAlert.Spec.QueryString = updatedFilterAlert.Spec.QueryString
				fetchedFilterAlert.Spec.Enabled = updatedFilterAlert.Spec.Enabled
				fetchedFilterAlert.Spec.Description = updatedFilterAlert.Spec.Description
				fetchedFilterAlert.Spec.ThrottleTimeSeconds = updatedFilterAlert.Spec.ThrottleTimeSeconds
				fetchedFilterAlert.Spec.ThrottleField = updatedFilterAlert.Spec.ThrottleField
				return k8sClient.Update(ctx, fetchedFilterAlert)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "HumioFilterAlert: Verifying the filter alert update succeeded")
			var expectedUpdatedFilterAlert *humiographql.FilterAlertDetails
			Eventually(func() error {
				expectedUpdatedFilterAlert, err = humioClient.GetFilterAlert(ctx, humioHttpClient, fetchedFilterAlert)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(expectedUpdatedFilterAlert).ToNot(BeNil())

			suite.UsingClusterBy(clusterKey.Name, "HumioFilterAlert: Verifying the alert matches the expected")
			verifiedFilterAlert := humiographql.FilterAlertDetails{
				Id:                  "",
				Name:                updatedFilterAlert.Spec.Name,
				QueryString:         updatedFilterAlert.Spec.QueryString,
				Description:         &updatedFilterAlert.Spec.Description,
				ThrottleTimeSeconds: helpers.Int64Ptr(int64(updatedFilterAlert.Spec.ThrottleTimeSeconds)),
				ThrottleField:       updatedFilterAlert.Spec.ThrottleField,
				Enabled:             updatedFilterAlert.Spec.Enabled,
				Actions:             humioapi.ActionNamesToEmailActions(updatedFilterAlert.Spec.Actions),
				Labels:              updatedFilterAlert.Spec.Labels,
				QueryOwnership: &humiographql.SharedQueryOwnershipTypeOrganizationOwnership{
					Typename: helpers.StringPtr("OrganizationOwnership"),
					QueryOwnershipOrganizationOwnership: humiographql.QueryOwnershipOrganizationOwnership{
						Typename: helpers.StringPtr("OrganizationOwnership"),
					},
				},
			}

			Eventually(func() *humiographql.FilterAlertDetails {
				updatedFilterAlert, err := humioClient.GetFilterAlert(ctx, humioHttpClient, fetchedFilterAlert)
				if err != nil {
					return nil
				}

				// Ignore the ID
				updatedFilterAlert.Id = ""

				return updatedFilterAlert
			}, testTimeout, suite.TestInterval).Should(BeEquivalentTo(&verifiedFilterAlert))

			suite.UsingClusterBy(clusterKey.Name, "HumioFilterAlert: Successfully deleting the filter alert")
			Expect(k8sClient.Delete(ctx, fetchedFilterAlert)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedFilterAlert)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			suite.UsingClusterBy(clusterKey.Name, "HumioFilterAlert: Successfully deleting the action")
			Expect(k8sClient.Delete(ctx, fetchedAction)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, actionKey, fetchedAction)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("HumioFilterAlert: Should deny improperly configured filter alert with missing required values", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humio-filter-alert",
				Namespace: clusterKey.Namespace,
			}
			toCreateInvalidFilterAlert := &humiov1alpha1.HumioFilterAlert{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioFilterAlertSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               "example-invalid-filter-alert",
					ViewName:           testRepo.Spec.Name,
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioFilterAlert: Creating the invalid filter alert")
			Expect(k8sClient.Create(ctx, toCreateInvalidFilterAlert)).Should(Not(Succeed()))
		})

		Context("Rename Tests", func() {
			It("should block filter alert rename without annotation", func() {
				ctx := context.Background()
				key := types.NamespacedName{
					Name:      "filteralert-rename-blocked",
					Namespace: clusterKey.Namespace,
				}

				toCreate := &humiov1alpha1.HumioFilterAlert{
					ObjectMeta: metav1.ObjectMeta{
						Name:      key.Name,
						Namespace: key.Namespace,
					},
					Spec: humiov1alpha1.HumioFilterAlertSpec{
						ManagedClusterName:  clusterKey.Name,
						Name:                "original-filteralert",
						ViewName:            testRepo.Spec.Name,
						QueryString:         "#repo = humio | error = true",
						Enabled:             true,
						Actions:             []string{},
						ThrottleTimeSeconds: 300,
						ThrottleField:       helpers.StringPtr("somefield"),
					},
				}

				suite.UsingClusterBy(clusterKey.Name, "HumioFilterAlert: Creating filter alert")
				Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
				DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })

				fetched := &humiov1alpha1.HumioFilterAlert{}
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioFilterAlertStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioFilterAlert: Attempting rename without annotation")
				Eventually(func() error {
					if err := k8sClient.Get(ctx, key, fetched); err != nil {
						return err
					}
					fetched.Spec.Name = "renamed-filteralert"
					return k8sClient.Update(ctx, fetched)
				}, testTimeout, suite.TestInterval).Should(Succeed())

				suite.UsingClusterBy(clusterKey.Name, "HumioFilterAlert: Verifying ConfigError state")
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioFilterAlertStateConfigError))

				suite.UsingClusterBy(clusterKey.Name, "HumioFilterAlert: Cleaning up")
				Expect(k8sClient.Delete(ctx, fetched)).Should(Succeed())
				Eventually(func() bool {
					err := k8sClient.Get(ctx, key, fetched)
					return k8serrors.IsNotFound(err)
				}, testTimeout, suite.TestInterval).Should(BeTrue())
			})

			It("should delete-recreate filter alert with annotation", func() {
				ctx := context.Background()
				key := types.NamespacedName{
					Name:      "filteralert-rename-allowed",
					Namespace: clusterKey.Namespace,
				}

				toCreate := &humiov1alpha1.HumioFilterAlert{
					ObjectMeta: metav1.ObjectMeta{
						Name:      key.Name,
						Namespace: key.Namespace,
					},
					Spec: humiov1alpha1.HumioFilterAlertSpec{
						ManagedClusterName:  clusterKey.Name,
						Name:                "original-filteralert-allowed",
						ViewName:            testRepo.Spec.Name,
						QueryString:         "#repo = humio | error = true",
						Enabled:             true,
						Actions:             []string{},
						ThrottleTimeSeconds: 300,
						ThrottleField:       helpers.StringPtr("somefield"),
						AllowDataDeletion:   true,
					},
				}

				suite.UsingClusterBy(clusterKey.Name, "HumioFilterAlert: Creating filter alert")
				Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
				DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })

				fetched := &humiov1alpha1.HumioFilterAlert{}
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioFilterAlertStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioFilterAlert: Adding allow-rename annotation and renaming")
				Eventually(func() error {
					if err := k8sClient.Get(ctx, key, fetched); err != nil {
						return err
					}
					if fetched.Annotations == nil {
						fetched.Annotations = make(map[string]string)
					}
					fetched.Annotations["humio.com/allow-rename"] = controller.AllowRenameAnnotationValue
					fetched.Spec.Name = "renamed-filteralert-allowed"
					return k8sClient.Update(ctx, fetched)
				}, testTimeout, suite.TestInterval).Should(Succeed())

				suite.UsingClusterBy(clusterKey.Name, "HumioFilterAlert: Verifying filter alert was recreated")
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioFilterAlertStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioFilterAlert: Cleaning up")
				Expect(k8sClient.Delete(ctx, fetched)).Should(Succeed())
				Eventually(func() bool {
					err := k8sClient.Get(ctx, key, fetched)
					return k8serrors.IsNotFound(err)
				}, testTimeout, suite.TestInterval).Should(BeTrue())
			})
		})
	})

	Context("HumioFilterAlert - AllowDataDeletion", Label("envtest", "dummy", "real"), func() {
		It("should block deletion when allowDataDeletion is false", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humiofilteralert-no-deletion",
				Namespace: clusterKey.Namespace,
			}

			toCreateAlert := &humiov1alpha1.HumioFilterAlert{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioFilterAlertSpec{
					ManagedClusterName:  clusterKey.Name,
					Name:                "filteralert-no-deletion",
					ViewName:            testRepo.Spec.Name,
					QueryString:         "#repo = test",
					ThrottleTimeSeconds: 300,
					ThrottleField:       helpers.StringPtr("somefield"),
					Actions:             []string{},
					AllowDataDeletion:   false, // Block deletion
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioFilterAlert AllowDataDeletion: Creating filter alert with allowDataDeletion=false")
			Expect(k8sClient.Create(ctx, toCreateAlert)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAlert, testTimeout) })

			fetchedAlert := &humiov1alpha1.HumioFilterAlert{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedAlert)
				return fetchedAlert.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioFilterAlertStateExists))

			// Attempt deletion
			suite.UsingClusterBy(clusterKey.Name, "HumioFilterAlert AllowDataDeletion: Attempting deletion (should block)")
			Expect(k8sClient.Delete(ctx, fetchedAlert)).Should(Succeed())

			// Verify resource stuck in deletion
			suite.UsingClusterBy(clusterKey.Name, "HumioFilterAlert AllowDataDeletion: Verifying deletion is blocked")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAlert)
				return err == nil && fetchedAlert.GetDeletionTimestamp() != nil
			}, testTimeout, suite.TestInterval).Should(BeTrue())
			Consistently(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAlert)
				return err == nil && fetchedAlert.GetDeletionTimestamp() != nil
			}, suite.DeletionBlockedWindow, suite.TestInterval).Should(BeTrue())

			// Cleanup: Remove the stuck resource by removing its finalizer
			suite.UsingClusterBy(clusterKey.Name, "HumioFilterAlert AllowDataDeletion: Cleaning up stuck resource")
			Eventually(func() error {
				_ = k8sClient.Get(ctx, key, fetchedAlert)
				fetchedAlert.SetFinalizers([]string{})
				return k8sClient.Update(ctx, fetchedAlert)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAlert)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("should allow deletion when allowDataDeletion is true", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humiofilteralert-with-deletion",
				Namespace: clusterKey.Namespace,
			}

			toCreateAlert := &humiov1alpha1.HumioFilterAlert{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioFilterAlertSpec{
					ManagedClusterName:  clusterKey.Name,
					Name:                "filteralert-with-deletion",
					ViewName:            testRepo.Spec.Name,
					QueryString:         "#repo = test",
					ThrottleTimeSeconds: 300,
					ThrottleField:       helpers.StringPtr("somefield"),
					Actions:             []string{},
					AllowDataDeletion:   true, // Allow deletion
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioFilterAlert AllowDataDeletion: Creating filter alert with allowDataDeletion=true")
			Expect(k8sClient.Create(ctx, toCreateAlert)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAlert, testTimeout) })

			fetchedAlert := &humiov1alpha1.HumioFilterAlert{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedAlert)
				return fetchedAlert.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioFilterAlertStateExists))

			// Delete and verify success
			suite.UsingClusterBy(clusterKey.Name, "HumioFilterAlert AllowDataDeletion: Deleting filter alert (should succeed)")
			Expect(k8sClient.Delete(ctx, fetchedAlert)).Should(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "HumioFilterAlert AllowDataDeletion: Verifying filter alert is deleted")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAlert)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})
	})

	Context("Humio Feature Flag", Label("envtest", "dummy", "real"), func() {
		It("HumioFeatureFlag: Should enable and disable feature successfully", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "fleet-collector-metrics",
				Namespace: clusterKey.Namespace,
			}

			// ArrayFunctions is no longer a toggleable feature flag in current LogScale (it is absent
			// from the featureFlags query in 1.258), so the operator rejects it with ConfigError. Use a
			// flag that both current LogScale and the mock client list as supported.
			toSetFeatureFlag := &humiov1alpha1.HumioFeatureFlag{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioFeatureFlagSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               "FleetCollectorMetrics",
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioFeatureFlag: Enabling feature flag")
			Expect(k8sClient.Create(ctx, toSetFeatureFlag)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toSetFeatureFlag, testTimeout) })

			fetchedFeatureFlag := &humiov1alpha1.HumioFeatureFlag{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedFeatureFlag)
				return fetchedFeatureFlag.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioFeatureFlagStateExists))

			suite.UsingClusterBy(clusterKey.Name, "HumioFeatureFlag: Verifying Ready condition is set")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedFeatureFlag)
				if err != nil {
					return false
				}
				readyCondition := meta.FindStatusCondition(fetchedFeatureFlag.Status.Conditions,
					humiov1alpha1.FeatureFlagConditionTypeReady)
				return readyCondition != nil &&
					readyCondition.Status == metav1.ConditionTrue &&
					readyCondition.Reason == humiov1alpha1.FeatureFlagReasonReady
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			suite.UsingClusterBy(clusterKey.Name, "HumioFeatureFlag: Verifying backward compatible State field is maintained")
			Expect(fetchedFeatureFlag.Status.State).Should(Equal(humiov1alpha1.HumioFeatureFlagStateExists))

			var isFeatureFlagEnabled bool
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})
			Eventually(func() error {
				isFeatureFlagEnabled, err = humioClient.IsFeatureFlagEnabled(ctx, humioHttpClient, toSetFeatureFlag)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(isFeatureFlagEnabled).To(BeTrue())

			suite.UsingClusterBy(clusterKey.Name, "HumioFeatureFlag: Disabling feature flag")
			Expect(k8sClient.Delete(ctx, fetchedFeatureFlag)).To(Succeed())
			Eventually(func() bool {
				isFeatureFlagEnabled, err = humioClient.IsFeatureFlagEnabled(ctx, humioHttpClient, toSetFeatureFlag)
				objErr := k8sClient.Get(ctx, key, fetchedFeatureFlag)

				return k8serrors.IsNotFound(objErr) && !isFeatureFlagEnabled
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("HumioFeatureFlag: Should deny improperly configured feature flag with missing required values", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "example-invalid-feature-flag",
				Namespace: clusterKey.Namespace,
			}
			toCreateInvalidFeatureFlag := &humiov1alpha1.HumioFeatureFlag{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioFeatureFlagSpec{
					ManagedClusterName: clusterKey.Name,
					//Name: key.Name,
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioFeatureFlag: Trying to create an invalid feature flag")
			Expect(k8sClient.Create(ctx, toCreateInvalidFeatureFlag)).Should(Not(Succeed()))
		})

		It("HumioFeatureFlag: Should deny feature flag which is not available in LogScale", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "example-invalid-feature-flag",
				Namespace: clusterKey.Namespace,
			}
			toCreateInvalidFeatureFlag := &humiov1alpha1.HumioFeatureFlag{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioFeatureFlagSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               key.Name,
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioFeatureFlag: Trying to create a feature flag with an invalid name")
			Expect(k8sClient.Create(ctx, toCreateInvalidFeatureFlag)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateInvalidFeatureFlag, testTimeout) })
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, toCreateInvalidFeatureFlag)
				return toCreateInvalidFeatureFlag.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioFeatureFlagStateConfigError))
		})
	})

	Context("Humio Aggregate Alert", Label("envtest", "dummy", "real"), func() {
		It("should handle aggregate alert action correctly", func() {
			ctx := context.Background()
			suite.UsingClusterBy(clusterKey.Name, "HumioAggregateAlert: Should handle aggregate alert correctly")

			// Wait for test repository to be ready before creating dependent resources
			suite.UsingClusterBy(clusterKey.Name, "HumioAggregateAlert: Waiting for test repository to be ready")
			repoKey := types.NamespacedName{Name: testRepo.Name, Namespace: testRepo.Namespace}
			Eventually(func() string {
				var fetchedRepo humiov1alpha1.HumioRepository
				_ = k8sClient.Get(ctx, repoKey, &fetchedRepo)
				return fetchedRepo.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioRepositoryStateExists))

			dependentEmailActionSpec := humiov1alpha1.HumioActionSpec{
				ManagedClusterName: clusterKey.Name,
				Name:               "example-email-action3",
				ViewName:           testRepo.Spec.Name,
				AllowDataDeletion:  true,
				EmailProperties: &humiov1alpha1.HumioActionEmailProperties{
					Recipients: []string{emailActionExample},
				},
			}

			actionKey := types.NamespacedName{
				Name:      "humioaction3",
				Namespace: clusterKey.Namespace,
			}

			toCreateDependentAction := &humiov1alpha1.HumioAction{
				ObjectMeta: metav1.ObjectMeta{
					Name:      actionKey.Name,
					Namespace: actionKey.Namespace,
				},
				Spec: dependentEmailActionSpec,
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioAggregateAlert: Creating the action required by the aggregate alert successfully")
			Expect(k8sClient.Create(ctx, toCreateDependentAction)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateDependentAction, testTimeout) })

			fetchedAction := &humiov1alpha1.HumioAction{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, actionKey, fetchedAction)
				return fetchedAction.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioActionStateExists))

			aggregateAlertSpec := humiov1alpha1.HumioAggregateAlertSpec{
				ManagedClusterName:    clusterKey.Name,
				Name:                  "example-aggregate-alert",
				ViewName:              testRepo.Spec.Name,
				QueryString:           "#repo = humio | error = true | count()",
				QueryTimestampType:    "EventTimestamp",
				SearchIntervalSeconds: 60,
				ThrottleTimeSeconds:   120,
				ThrottleField:         helpers.StringPtr("@timestamp"),
				TriggerMode:           "ImmediateMode",
				Enabled:               true,
				Description:           "humio aggregate alert",
				Actions:               []string{toCreateDependentAction.Spec.Name},
				Labels:                []string{"some-label"},
				AllowDataDeletion:     true,
			}

			key := types.NamespacedName{
				Name:      "humio-aggregate-alert",
				Namespace: clusterKey.Namespace,
			}

			toCreateAggregateAlert := &humiov1alpha1.HumioAggregateAlert{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: aggregateAlertSpec,
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioAggregateAlert: Creating the aggregate alert successfully")
			Expect(k8sClient.Create(ctx, toCreateAggregateAlert)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAggregateAlert, testTimeout) })

			fetchedAggregateAlert := &humiov1alpha1.HumioAggregateAlert{}
			suite.UsingClusterBy(clusterKey.Name, "HumioAggregateAlert: Verifying Ready condition is set")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAggregateAlert)
				if err != nil {
					return false
				}
				readyCondition := meta.FindStatusCondition(fetchedAggregateAlert.Status.Conditions,
					humiov1alpha1.AggregateAlertConditionTypeReady)
				return readyCondition != nil &&
					readyCondition.Status == metav1.ConditionTrue &&
					readyCondition.Reason == humiov1alpha1.AggregateAlertReasonReady
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			suite.UsingClusterBy(clusterKey.Name, "HumioAggregateAlert: Verifying backward compatible State field is maintained")
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedAggregateAlert)
				return fetchedAggregateAlert.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioAggregateAlertStateExists))
			Expect(fetchedAggregateAlert.Status.State).Should(Equal(humiov1alpha1.HumioAggregateAlertStateExists))

			var aggregateAlert *humiographql.AggregateAlertDetails
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})
			Eventually(func() error {
				aggregateAlert, err = humioClient.GetAggregateAlert(ctx, humioHttpClient, toCreateAggregateAlert)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(aggregateAlert).ToNot(BeNil())

			Eventually(func() error {
				return humioClient.ValidateActionsForAggregateAlert(ctx, humioHttpClient, toCreateAggregateAlert)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			originalAggregateAlert := humiographql.AggregateAlertDetails{
				Id:                    "",
				Name:                  toCreateAggregateAlert.Spec.Name,
				Description:           &toCreateAggregateAlert.Spec.Description,
				QueryString:           toCreateAggregateAlert.Spec.QueryString,
				SearchIntervalSeconds: int64(toCreateAggregateAlert.Spec.SearchIntervalSeconds),
				ThrottleTimeSeconds:   int64(toCreateAggregateAlert.Spec.ThrottleTimeSeconds),
				ThrottleField:         toCreateAggregateAlert.Spec.ThrottleField,
				Labels:                toCreateAggregateAlert.Spec.Labels,
				Enabled:               toCreateAggregateAlert.Spec.Enabled,
				TriggerMode:           humiographql.TriggerMode(toCreateAggregateAlert.Spec.TriggerMode),
				QueryTimestampType:    humiographql.QueryTimestampType(toCreateAggregateAlert.Spec.QueryTimestampType),
				Actions:               humioapi.ActionNamesToEmailActions(toCreateAggregateAlert.Spec.Actions),
				QueryOwnership: &humiographql.SharedQueryOwnershipTypeOrganizationOwnership{
					Typename: helpers.StringPtr("OrganizationOwnership"),
					QueryOwnershipOrganizationOwnership: humiographql.QueryOwnershipOrganizationOwnership{
						Typename: helpers.StringPtr("OrganizationOwnership"),
					},
				},
			}
			Expect(aggregateAlert.GetName()).To(Equal(originalAggregateAlert.GetName()))
			Expect(aggregateAlert.GetDescription()).To(Equal(originalAggregateAlert.GetDescription()))
			Expect(aggregateAlert.GetThrottleTimeSeconds()).To(Equal(originalAggregateAlert.GetThrottleTimeSeconds()))
			Expect(aggregateAlert.GetThrottleField()).To(Equal(originalAggregateAlert.GetThrottleField()))
			Expect(aggregateAlert.GetLabels()).To(Equal(originalAggregateAlert.GetLabels()))
			Expect(humioapi.GetActionNames(aggregateAlert.GetActions())).To(Equal(humioapi.GetActionNames(originalAggregateAlert.GetActions())))

			createdAggregateAlert := toCreateAggregateAlert
			createdAggregateAlert.Spec = humiov1alpha1.HumioAggregateAlertSpec{
				Name:                  aggregateAlert.Name,
				QueryString:           aggregateAlert.QueryString,
				QueryTimestampType:    string(aggregateAlert.QueryTimestampType),
				Description:           *aggregateAlert.Description,
				SearchIntervalSeconds: int(aggregateAlert.SearchIntervalSeconds),
				ThrottleTimeSeconds:   int(aggregateAlert.ThrottleTimeSeconds),
				ThrottleField:         aggregateAlert.ThrottleField,
				TriggerMode:           string(aggregateAlert.TriggerMode),
				Enabled:               aggregateAlert.Enabled,
				Actions:               humioapi.GetActionNames(aggregateAlert.GetActions()),
				Labels:                aggregateAlert.Labels,
			}
			Expect(err).ToNot(HaveOccurred())
			Expect(createdAggregateAlert.Spec).To(Equal(toCreateAggregateAlert.Spec))

			suite.UsingClusterBy(clusterKey.Name, "HumioAggregateAlert: Updating the aggregate alert successfully")
			updatedAggregateAlert := toCreateAggregateAlert
			updatedAggregateAlert.Spec.QueryString = "#repo = humio | updated_field = true | error = true | count()"
			updatedAggregateAlert.Spec.Enabled = false
			updatedAggregateAlert.Spec.Description = "updated humio aggregate alert"
			updatedAggregateAlert.Spec.SearchIntervalSeconds = 120
			updatedAggregateAlert.Spec.ThrottleTimeSeconds = 3600
			updatedAggregateAlert.Spec.ThrottleField = helpers.StringPtr("newfield")
			updatedAggregateAlert.Spec.Actions = []string{toCreateDependentAction.Spec.Name}
			updatedAggregateAlert.Spec.TriggerMode = "CompleteMode"

			suite.UsingClusterBy(clusterKey.Name, "HumioAggregateAlert: Waiting for the aggregate alert to be updated")
			Eventually(func() error {
				if err := k8sClient.Get(ctx, key, fetchedAggregateAlert); err != nil {
					return err
				}
				fetchedAggregateAlert.Spec.QueryString = updatedAggregateAlert.Spec.QueryString
				fetchedAggregateAlert.Spec.Enabled = updatedAggregateAlert.Spec.Enabled
				fetchedAggregateAlert.Spec.Description = updatedAggregateAlert.Spec.Description
				fetchedAggregateAlert.Spec.SearchIntervalSeconds = updatedAggregateAlert.Spec.SearchIntervalSeconds
				fetchedAggregateAlert.Spec.ThrottleTimeSeconds = updatedAggregateAlert.Spec.ThrottleTimeSeconds
				fetchedAggregateAlert.Spec.ThrottleField = updatedAggregateAlert.Spec.ThrottleField
				fetchedAggregateAlert.Spec.Actions = updatedAggregateAlert.Spec.Actions
				fetchedAggregateAlert.Spec.TriggerMode = updatedAggregateAlert.Spec.TriggerMode

				return k8sClient.Update(ctx, fetchedAggregateAlert)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "HumioAggregateAlert: Verifying the aggregate alert update succeeded")
			var expectedUpdatedAggregateAlert *humiographql.AggregateAlertDetails
			Eventually(func() error {
				expectedUpdatedAggregateAlert, err = humioClient.GetAggregateAlert(ctx, humioHttpClient, fetchedAggregateAlert)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(expectedUpdatedAggregateAlert).ToNot(BeNil())

			suite.UsingClusterBy(clusterKey.Name, "HumioAggregateAlert: Verifying the alert matches the expected")
			verifiedAggregateAlert := humiographql.AggregateAlertDetails{
				Id:                    "",
				Name:                  updatedAggregateAlert.Spec.Name,
				Description:           &updatedAggregateAlert.Spec.Description,
				QueryString:           updatedAggregateAlert.Spec.QueryString,
				SearchIntervalSeconds: int64(updatedAggregateAlert.Spec.SearchIntervalSeconds),
				ThrottleTimeSeconds:   int64(updatedAggregateAlert.Spec.ThrottleTimeSeconds),
				ThrottleField:         updatedAggregateAlert.Spec.ThrottleField,
				Labels:                updatedAggregateAlert.Spec.Labels,
				Enabled:               updatedAggregateAlert.Spec.Enabled,
				TriggerMode:           humiographql.TriggerMode(updatedAggregateAlert.Spec.TriggerMode),
				QueryTimestampType:    humiographql.QueryTimestampType(updatedAggregateAlert.Spec.QueryTimestampType),
				Actions:               humioapi.ActionNamesToEmailActions(updatedAggregateAlert.Spec.Actions),
				QueryOwnership: &humiographql.SharedQueryOwnershipTypeOrganizationOwnership{
					Typename: helpers.StringPtr("OrganizationOwnership"),
					QueryOwnershipOrganizationOwnership: humiographql.QueryOwnershipOrganizationOwnership{
						Typename: helpers.StringPtr("OrganizationOwnership"),
					},
				},
			}

			Eventually(func() *humiographql.AggregateAlertDetails {
				updatedAggregateAlert, err := humioClient.GetAggregateAlert(ctx, humioHttpClient, fetchedAggregateAlert)
				if err != nil {
					return nil
				}

				// Ignore the ID
				updatedAggregateAlert.Id = ""

				return updatedAggregateAlert
			}, testTimeout, suite.TestInterval).Should(BeEquivalentTo(&verifiedAggregateAlert))

			suite.UsingClusterBy(clusterKey.Name, "HumioAggregateAlert: Successfully deleting the aggregate alert")
			Expect(k8sClient.Delete(ctx, fetchedAggregateAlert)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAggregateAlert)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			suite.UsingClusterBy(clusterKey.Name, "HumioAggregateAlert: Successfully deleting the action")
			Expect(k8sClient.Delete(ctx, fetchedAction)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, actionKey, fetchedAction)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})
		It("HumioAggregateAlert: Should deny improperly configured aggregate alert with missing required values", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humio-aggregate-alert",
				Namespace: clusterKey.Namespace,
			}
			toCreateInvalidAggregateAlert := &humiov1alpha1.HumioAggregateAlert{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioAggregateAlertSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               "example-invalid-aggregate-alert",
					ViewName:           testRepo.Spec.Name,
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioAggregateAlert: Creating the invalid aggregate alert")
			Expect(k8sClient.Create(ctx, toCreateInvalidAggregateAlert)).Should(Not(Succeed()))
		})

		Context("Rename Tests", func() {
			It("should block aggregate alert rename without annotation", func() {
				ctx := context.Background()
				key := types.NamespacedName{
					Name:      "aggregatealert-rename-blocked",
					Namespace: clusterKey.Namespace,
				}

				toCreate := &humiov1alpha1.HumioAggregateAlert{
					ObjectMeta: metav1.ObjectMeta{
						Name:      key.Name,
						Namespace: key.Namespace,
					},
					Spec: humiov1alpha1.HumioAggregateAlertSpec{
						ManagedClusterName:    clusterKey.Name,
						Name:                  "original-aggregatealert",
						ViewName:              testRepo.Spec.Name,
						QueryString:           "#repo = humio | error = true | count()",
						QueryTimestampType:    "EventTimestamp",
						SearchIntervalSeconds: 60,
						ThrottleTimeSeconds:   120,
						TriggerMode:           "ImmediateMode",
						Enabled:               true,
						Actions:               []string{},
					},
				}

				suite.UsingClusterBy(clusterKey.Name, "HumioAggregateAlert: Creating aggregate alert")
				Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
				DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })

				fetched := &humiov1alpha1.HumioAggregateAlert{}
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioAggregateAlertStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioAggregateAlert: Attempting rename without annotation")
				Eventually(func() error {
					if err := k8sClient.Get(ctx, key, fetched); err != nil {
						return err
					}
					fetched.Spec.Name = "renamed-aggregatealert"
					return k8sClient.Update(ctx, fetched)
				}, testTimeout, suite.TestInterval).Should(Succeed())

				suite.UsingClusterBy(clusterKey.Name, "HumioAggregateAlert: Verifying ConfigError state")
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioAggregateAlertStateConfigError))

				suite.UsingClusterBy(clusterKey.Name, "HumioAggregateAlert: Cleaning up")
				Expect(k8sClient.Delete(ctx, fetched)).Should(Succeed())
				Eventually(func() bool {
					err := k8sClient.Get(ctx, key, fetched)
					return k8serrors.IsNotFound(err)
				}, testTimeout, suite.TestInterval).Should(BeTrue())
			})

			It("should delete-recreate aggregate alert with annotation", func() {
				ctx := context.Background()
				key := types.NamespacedName{
					Name:      "aggregatealert-rename-allowed",
					Namespace: clusterKey.Namespace,
				}

				toCreate := &humiov1alpha1.HumioAggregateAlert{
					ObjectMeta: metav1.ObjectMeta{
						Name:      key.Name,
						Namespace: key.Namespace,
					},
					Spec: humiov1alpha1.HumioAggregateAlertSpec{
						ManagedClusterName:    clusterKey.Name,
						Name:                  "original-aggregatealert-allowed",
						ViewName:              testRepo.Spec.Name,
						QueryString:           "#repo = humio | error = true | count()",
						QueryTimestampType:    "EventTimestamp",
						SearchIntervalSeconds: 60,
						ThrottleTimeSeconds:   120,
						TriggerMode:           "ImmediateMode",
						Enabled:               true,
						Actions:               []string{},
						AllowDataDeletion:     true,
					},
				}

				suite.UsingClusterBy(clusterKey.Name, "HumioAggregateAlert: Creating aggregate alert")
				Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
				DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })

				fetched := &humiov1alpha1.HumioAggregateAlert{}
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioAggregateAlertStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioAggregateAlert: Adding allow-rename annotation and renaming")
				Eventually(func() error {
					if err := k8sClient.Get(ctx, key, fetched); err != nil {
						return err
					}
					if fetched.Annotations == nil {
						fetched.Annotations = make(map[string]string)
					}
					fetched.Annotations["humio.com/allow-rename"] = controller.AllowRenameAnnotationValue
					fetched.Spec.Name = "renamed-aggregatealert-allowed"
					return k8sClient.Update(ctx, fetched)
				}, testTimeout, suite.TestInterval).Should(Succeed())

				suite.UsingClusterBy(clusterKey.Name, "HumioAggregateAlert: Verifying aggregate alert was recreated")
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioAggregateAlertStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioAggregateAlert: Cleaning up")
				Expect(k8sClient.Delete(ctx, fetched)).Should(Succeed())
				Eventually(func() bool {
					err := k8sClient.Get(ctx, key, fetched)
					return k8serrors.IsNotFound(err)
				}, testTimeout, suite.TestInterval).Should(BeTrue())
			})
		})
	})

	Context("HumioAggregateAlert - AllowDataDeletion", Label("envtest", "dummy", "real"), func() {
		It("should block deletion when allowDataDeletion is false", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humioaggregatealert-no-deletion",
				Namespace: clusterKey.Namespace,
			}

			toCreateAlert := &humiov1alpha1.HumioAggregateAlert{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioAggregateAlertSpec{
					ManagedClusterName:    clusterKey.Name,
					Name:                  "aggregatealert-no-deletion",
					ViewName:              testRepo.Spec.Name,
					QueryString:           "#repo = test | count()",
					QueryTimestampType:    "EventTimestamp",
					SearchIntervalSeconds: 60,
					ThrottleTimeSeconds:   300,
					TriggerMode:           "ImmediateMode",
					Enabled:               true,
					Actions:               []string{},
					AllowDataDeletion:     false, // Block deletion
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioAggregateAlert AllowDataDeletion: Creating aggregate alert with allowDataDeletion=false")
			Expect(k8sClient.Create(ctx, toCreateAlert)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAlert, testTimeout) })

			fetchedAlert := &humiov1alpha1.HumioAggregateAlert{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedAlert)
				return fetchedAlert.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioAggregateAlertStateExists))

			// Attempt deletion
			suite.UsingClusterBy(clusterKey.Name, "HumioAggregateAlert AllowDataDeletion: Attempting deletion (should block)")
			Expect(k8sClient.Delete(ctx, fetchedAlert)).Should(Succeed())

			// Verify resource stuck in deletion
			suite.UsingClusterBy(clusterKey.Name, "HumioAggregateAlert AllowDataDeletion: Verifying deletion is blocked")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAlert)
				return err == nil && fetchedAlert.GetDeletionTimestamp() != nil
			}, testTimeout, suite.TestInterval).Should(BeTrue())
			Consistently(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAlert)
				return err == nil && fetchedAlert.GetDeletionTimestamp() != nil
			}, suite.DeletionBlockedWindow, suite.TestInterval).Should(BeTrue())

			// Cleanup: Remove the stuck resource by removing its finalizer
			suite.UsingClusterBy(clusterKey.Name, "HumioAggregateAlert AllowDataDeletion: Cleaning up stuck resource")
			Eventually(func() error {
				_ = k8sClient.Get(ctx, key, fetchedAlert)
				fetchedAlert.SetFinalizers([]string{})
				return k8sClient.Update(ctx, fetchedAlert)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAlert)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		It("should allow deletion when allowDataDeletion is true", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humioaggregatealert-with-deletion",
				Namespace: clusterKey.Namespace,
			}

			toCreateAlert := &humiov1alpha1.HumioAggregateAlert{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioAggregateAlertSpec{
					ManagedClusterName:    clusterKey.Name,
					Name:                  "aggregatealert-with-deletion",
					ViewName:              testRepo.Spec.Name,
					QueryString:           "#repo = test | count()",
					QueryTimestampType:    "EventTimestamp",
					SearchIntervalSeconds: 60,
					ThrottleTimeSeconds:   300,
					TriggerMode:           "ImmediateMode",
					Enabled:               true,
					Actions:               []string{},
					AllowDataDeletion:     true, // Allow deletion
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioAggregateAlert AllowDataDeletion: Creating aggregate alert with allowDataDeletion=true")
			Expect(k8sClient.Create(ctx, toCreateAlert)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateAlert, testTimeout) })

			fetchedAlert := &humiov1alpha1.HumioAggregateAlert{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedAlert)
				return fetchedAlert.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioAggregateAlertStateExists))

			// Delete and verify success
			suite.UsingClusterBy(clusterKey.Name, "HumioAggregateAlert AllowDataDeletion: Deleting aggregate alert (should succeed)")
			Expect(k8sClient.Delete(ctx, fetchedAlert)).Should(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "HumioAggregateAlert AllowDataDeletion: Verifying aggregate alert is deleted")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedAlert)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})
	})

	Context("HumioGroup", Label("envtest", "dummy", "real"), func() {
		It("Should successfully create, update and delete group with valid configuration", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humio-group",
				Namespace: clusterKey.Namespace,
			}
			toCreateGroup := &humiov1alpha1.HumioGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioGroupSpec{
					ManagedClusterName:  clusterKey.Name,
					Name:                "example-group",
					ExternalMappingName: nil, // default, empty value
				},
			}
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})

			suite.UsingClusterBy(clusterKey.Name, "Confirming the group does not exist in LogScale before we start")
			Eventually(func() error {
				_, err := humioClient.GetGroup(ctx, humioHttpClient, toCreateGroup)
				return err
			}, testTimeout, suite.TestInterval).ShouldNot(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Creating the group custom resource")
			Expect(k8sClient.Create(ctx, toCreateGroup)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateGroup, testTimeout) })

			suite.UsingClusterBy(clusterKey.Name, "Custom resource for group should be marked with Exists")
			var updatedHumioGroup humiov1alpha1.HumioGroup
			suite.UsingClusterBy(clusterKey.Name, "HumioGroup: Verifying Ready condition is set")
			Eventually(func() bool {
				err = k8sClient.Get(ctx, key, &updatedHumioGroup)
				if err != nil {
					return false
				}
				readyCondition := meta.FindStatusCondition(updatedHumioGroup.Status.Conditions,
					humiov1alpha1.GroupConditionTypeReady)
				return readyCondition != nil &&
					readyCondition.Status == metav1.ConditionTrue &&
					readyCondition.Reason == humiov1alpha1.GroupReasonReady
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			suite.UsingClusterBy(clusterKey.Name, "HumioGroup: Verifying backward compatible State field is maintained")
			Eventually(func() string {
				err = k8sClient.Get(ctx, key, &updatedHumioGroup)
				if err != nil {
					return err.Error()
				}
				return updatedHumioGroup.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioGroupStateExists))
			Expect(updatedHumioGroup.Status.State).Should(Equal(humiov1alpha1.HumioGroupStateExists))

			suite.UsingClusterBy(clusterKey.Name, "Confirming the group does exist in LogScale after custom resource indicates that it does")
			var fetchedGroupDetails *humiographql.GroupDetails
			Eventually(func() error {
				fetchedGroupDetails, err = humioClient.GetGroup(ctx, humioHttpClient, toCreateGroup)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(fetchedGroupDetails.LookupName).Should(Equal(toCreateGroup.Spec.ExternalMappingName))

			suite.UsingClusterBy(clusterKey.Name, "Set lookup name to custom resource using k8sClient")
			newExternalMappingName := "some-ad-group"
			Eventually(func() error {
				updatedHumioGroup := humiov1alpha1.HumioGroup{}
				err = k8sClient.Get(ctx, key, &updatedHumioGroup)
				if err != nil {
					return err
				}
				updatedHumioGroup.Spec.ExternalMappingName = &newExternalMappingName
				return k8sClient.Update(ctx, &updatedHumioGroup)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "verify it was updated according to humioClient")
			Eventually(func() (*string, error) {
				fetchedGroupDetails, err = humioClient.GetGroup(ctx, humioHttpClient, toCreateGroup)
				if err != nil {
					return nil, err
				}
				Expect(fetchedGroupDetails).ToNot(BeNil())
				return fetchedGroupDetails.LookupName, err
			}, testTimeout, suite.TestInterval).Should(BeEquivalentTo(&newExternalMappingName))

			suite.UsingClusterBy(clusterKey.Name, "Remove lookup name to custom resource using k8sClient")
			Eventually(func() error {
				updatedHumioGroup := humiov1alpha1.HumioGroup{}
				err = k8sClient.Get(ctx, key, &updatedHumioGroup)
				if err != nil {
					return err
				}
				updatedHumioGroup.Spec.ExternalMappingName = nil
				return k8sClient.Update(ctx, &updatedHumioGroup)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "verify it was updated according to humioClient")
			Eventually(func() (*string, error) {
				fetchedGroupDetails, err = humioClient.GetGroup(ctx, humioHttpClient, toCreateGroup)
				if err != nil {
					return nil, err
				}
				Expect(fetchedGroupDetails).ToNot(BeNil())
				return fetchedGroupDetails.LookupName, err
			}, testTimeout, suite.TestInterval).Should(BeNil())

			suite.UsingClusterBy(clusterKey.Name, "Delete custom resource using k8sClient")
			Expect(k8sClient.Delete(ctx, toCreateGroup)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, toCreateGroup)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			suite.UsingClusterBy(clusterKey.Name, "Verify group was removed using humioClient")
			Eventually(func() string {
				fetchedGroupDetails, err = humioClient.GetGroup(ctx, humioHttpClient, toCreateGroup)
				return err.Error()
			}, testTimeout, suite.TestInterval).Should(BeEquivalentTo(humioapi.GroupNotFound(toCreateGroup.Spec.Name).Error()))
		})

		Context("Rename Tests", func() {
			It("should block group rename without annotation", func() {
				ctx := context.Background()
				key := types.NamespacedName{
					Name:      "group-rename-blocked",
					Namespace: clusterKey.Namespace,
				}

				toCreate := &humiov1alpha1.HumioGroup{
					ObjectMeta: metav1.ObjectMeta{
						Name:      key.Name,
						Namespace: key.Namespace,
					},
					Spec: humiov1alpha1.HumioGroupSpec{
						ManagedClusterName: clusterKey.Name,
						Name:               "original-group",
					},
				}

				suite.UsingClusterBy(clusterKey.Name, "HumioGroup: Creating group")
				Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
				DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })

				fetched := &humiov1alpha1.HumioGroup{}
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioGroupStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioGroup: Attempting rename without annotation")
				Eventually(func() error {
					if err := k8sClient.Get(ctx, key, fetched); err != nil {
						return err
					}
					fetched.Spec.Name = "renamed-group"
					return k8sClient.Update(ctx, fetched)
				}, testTimeout, suite.TestInterval).Should(Succeed())

				suite.UsingClusterBy(clusterKey.Name, "HumioGroup: Verifying ConfigError state")
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioGroupStateConfigError))

				suite.UsingClusterBy(clusterKey.Name, "HumioGroup: Cleaning up")
				Expect(k8sClient.Delete(ctx, fetched)).Should(Succeed())
				Eventually(func() bool {
					err := k8sClient.Get(ctx, key, fetched)
					return k8serrors.IsNotFound(err)
				}, testTimeout, suite.TestInterval).Should(BeTrue())
			})

			It("should delete-recreate group with annotation", func() {
				ctx := context.Background()
				key := types.NamespacedName{
					Name:      "group-rename-allowed",
					Namespace: clusterKey.Namespace,
				}

				toCreate := &humiov1alpha1.HumioGroup{
					ObjectMeta: metav1.ObjectMeta{
						Name:      key.Name,
						Namespace: key.Namespace,
					},
					Spec: humiov1alpha1.HumioGroupSpec{
						ManagedClusterName: clusterKey.Name,
						Name:               "original-group-allowed",
						AllowDataDeletion:  true,
					},
				}

				suite.UsingClusterBy(clusterKey.Name, "HumioGroup: Creating group")
				Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
				DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })

				fetched := &humiov1alpha1.HumioGroup{}
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioGroupStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioGroup: Adding allow-rename annotation and renaming")
				Eventually(func() error {
					if err := k8sClient.Get(ctx, key, fetched); err != nil {
						return err
					}
					if fetched.Annotations == nil {
						fetched.Annotations = make(map[string]string)
					}
					fetched.Annotations["humio.com/allow-rename"] = controller.AllowRenameAnnotationValue
					fetched.Spec.Name = "renamed-group-allowed"
					return k8sClient.Update(ctx, fetched)
				}, testTimeout, suite.TestInterval).Should(Succeed())

				suite.UsingClusterBy(clusterKey.Name, "HumioGroup: Verifying group was recreated")
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioGroupStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioGroup: Cleaning up")
				Expect(k8sClient.Delete(ctx, fetched)).Should(Succeed())
				Eventually(func() bool {
					err := k8sClient.Get(ctx, key, fetched)
					return k8serrors.IsNotFound(err)
				}, testTimeout, suite.TestInterval).Should(BeTrue())
			})
		})
	})

	Context("Humio User", Label("envtest", "dummy", "real"), func() {
		It("HumioUser: Should handle user correctly", func() {
			ctx := context.Background()
			spec := humiov1alpha1.HumioUserSpec{
				ManagedClusterName: clusterKey.Name,
				UserName:           "example-user",
				IsRoot:             nil,
				AllowDataDeletion:  true,
			}

			key := types.NamespacedName{
				Name:      "humiouser",
				Namespace: clusterKey.Namespace,
			}

			toCreateUser := &humiov1alpha1.HumioUser{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: spec,
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioUser: Creating the user successfully with isRoot=nil")
			Expect(k8sClient.Create(ctx, toCreateUser)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateUser, testTimeout) })

			fetchedUser := &humiov1alpha1.HumioUser{}
			suite.UsingClusterBy(clusterKey.Name, "HumioUser: Verifying Ready condition is set")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedUser)
				if err != nil {
					return false
				}
				readyCondition := meta.FindStatusCondition(fetchedUser.Status.Conditions,
					humiov1alpha1.UserConditionTypeReady)
				return readyCondition != nil &&
					readyCondition.Status == metav1.ConditionTrue &&
					readyCondition.Reason == humiov1alpha1.UserReasonReady
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			suite.UsingClusterBy(clusterKey.Name, "HumioUser: Verifying backward compatible State field is maintained")
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedUser)
				return fetchedUser.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioUserStateExists))
			Expect(fetchedUser.Status.State).Should(Equal(humiov1alpha1.HumioUserStateExists))

			var initialUser *humiographql.UserDetails
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})
			Eventually(func() error {
				initialUser, err = humioClient.GetUser(ctx, humioHttpClient, toCreateUser)
				if err != nil {
					return err
				}

				// Ignore the ID when comparing content
				initialUser.Id = ""

				return nil
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(initialUser).ToNot(BeNil())

			expectedInitialUser := &humiographql.UserDetails{
				Id:       "",
				Username: toCreateUser.Spec.UserName,
				IsRoot:   false,
			}
			Expect(*initialUser).To(Equal(*expectedInitialUser))

			suite.UsingClusterBy(clusterKey.Name, "HumioUser: Updating the user successfully to set isRoot=true")
			Eventually(func() error {
				if err := k8sClient.Get(ctx, key, fetchedUser); err != nil {
					return err
				}
				fetchedUser.Spec.IsRoot = helpers.BoolPtr(true)
				return k8sClient.Update(ctx, fetchedUser)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			expectedUpdatedUser := &humiographql.UserDetails{
				Id:       "",
				Username: toCreateUser.Spec.UserName,
				IsRoot:   true,
			}
			Eventually(func() *humiographql.UserDetails {
				updatedUser, err := humioClient.GetUser(ctx, humioHttpClient, fetchedUser)
				if err != nil {
					return nil
				}

				// Ignore the ID when comparing content
				updatedUser.Id = ""

				return updatedUser
			}, testTimeout, suite.TestInterval).Should(Equal(expectedUpdatedUser))

			suite.UsingClusterBy(clusterKey.Name, "HumioUser: Updating the user successfully to set isRoot=false")
			Eventually(func() error {
				if err := k8sClient.Get(ctx, key, fetchedUser); err != nil {
					return err
				}
				fetchedUser.Spec.IsRoot = helpers.BoolPtr(false)
				return k8sClient.Update(ctx, fetchedUser)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			expectedUpdatedUser = &humiographql.UserDetails{
				Id:       "",
				Username: toCreateUser.Spec.UserName,
				IsRoot:   false,
			}
			Eventually(func() *humiographql.UserDetails {
				updatedUser, err := humioClient.GetUser(ctx, humioHttpClient, fetchedUser)
				if err != nil {
					return nil
				}

				// Ignore the ID when comparing content
				updatedUser.Id = ""

				return updatedUser
			}, testTimeout, suite.TestInterval).Should(Equal(expectedUpdatedUser))

			suite.UsingClusterBy(clusterKey.Name, "HumioUser: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedUser)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedUser)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
		})

		Context("Rename Tests", func() {
			It("should block user rename without annotation", func() {
				ctx := context.Background()
				key := types.NamespacedName{
					Name:      "user-rename-blocked",
					Namespace: clusterKey.Namespace,
				}

				toCreate := &humiov1alpha1.HumioUser{
					ObjectMeta: metav1.ObjectMeta{
						Name:      key.Name,
						Namespace: key.Namespace,
					},
					Spec: humiov1alpha1.HumioUserSpec{
						ManagedClusterName: clusterKey.Name,
						UserName:           "original-user",
					},
				}

				suite.UsingClusterBy(clusterKey.Name, "HumioUser: Creating user")
				Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
				DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })

				fetched := &humiov1alpha1.HumioUser{}
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioUserStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioUser: Attempting rename without annotation")
				Eventually(func() error {
					if err := k8sClient.Get(ctx, key, fetched); err != nil {
						return err
					}
					fetched.Spec.UserName = "renamed-user"
					return k8sClient.Update(ctx, fetched)
				}, testTimeout, suite.TestInterval).Should(Succeed())

				suite.UsingClusterBy(clusterKey.Name, "HumioUser: Verifying ConfigError state")
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioUserStateConfigError))

				suite.UsingClusterBy(clusterKey.Name, "HumioUser: Cleaning up")
				Expect(k8sClient.Delete(ctx, fetched)).Should(Succeed())
				Eventually(func() bool {
					err := k8sClient.Get(ctx, key, fetched)
					return k8serrors.IsNotFound(err)
				}, testTimeout, suite.TestInterval).Should(BeTrue())
			})

			It("should delete-recreate user with annotation", func() {
				ctx := context.Background()
				key := types.NamespacedName{
					Name:      "user-rename-allowed",
					Namespace: clusterKey.Namespace,
				}

				toCreate := &humiov1alpha1.HumioUser{
					ObjectMeta: metav1.ObjectMeta{
						Name:      key.Name,
						Namespace: key.Namespace,
					},
					Spec: humiov1alpha1.HumioUserSpec{
						ManagedClusterName: clusterKey.Name,
						UserName:           "original-user-allowed",
						AllowDataDeletion:  true,
					},
				}

				suite.UsingClusterBy(clusterKey.Name, "HumioUser: Creating user")
				Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
				DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })

				fetched := &humiov1alpha1.HumioUser{}
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioUserStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioUser: Adding allow-rename annotation and renaming")
				Eventually(func() error {
					if err := k8sClient.Get(ctx, key, fetched); err != nil {
						return err
					}
					if fetched.Annotations == nil {
						fetched.Annotations = make(map[string]string)
					}
					fetched.Annotations["humio.com/allow-rename"] = controller.AllowRenameAnnotationValue
					fetched.Spec.UserName = "renamed-user-allowed"
					return k8sClient.Update(ctx, fetched)
				}, testTimeout, suite.TestInterval).Should(Succeed())

				suite.UsingClusterBy(clusterKey.Name, "HumioUser: Verifying user was recreated")
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioUserStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioUser: Cleaning up")
				Expect(k8sClient.Delete(ctx, fetched)).Should(Succeed())
				Eventually(func() bool {
					err := k8sClient.Get(ctx, key, fetched)
					return k8serrors.IsNotFound(err)
				}, testTimeout, suite.TestInterval).Should(BeTrue())
			})
		})
	})

	Context("Required Spec Validation", Label("envtest", "dummy", "real"), func() {
		It("should reject with missing spec", func() {
			// Verify the scheme was initialized before we continue
			Expect(testScheme).ToNot(BeNil())

			// Dynamically fetch all Humio CRD types from the scheme
			var resources []runtime.Object

			// Get all types registered in the scheme
			for gvk := range testScheme.AllKnownTypes() {
				// Filter for types in the humiov1alpha1 group/version that start with "Humio"
				if gvk.Group == humiov1alpha1.GroupVersion.Group &&
					gvk.Version == humiov1alpha1.GroupVersion.Version &&
					strings.HasPrefix(gvk.Kind, "Humio") {

					// Skip any list types
					if strings.HasSuffix(gvk.Kind, "List") {
						continue
					}

					// Create a new instance of this type
					obj, err := testScheme.New(gvk)
					if err == nil {
						resources = append(resources, obj)
					}
				}
			}

			// Verify we validate this for all our CRD's
			Expect(resources).To(HaveLen(totalCRDs)) // Bump this as we introduce new CRD's

			for i := range resources {
				// Get the GVK information
				obj := resources[i].DeepCopyObject()

				// Get the type information
				objType := reflect.TypeOf(obj).Elem()
				kind := objType.Name()

				// Fetch API group and version
				apiGroup := humiov1alpha1.GroupVersion.Group
				apiVersion := humiov1alpha1.GroupVersion.Version

				// Create a raw JSON representation without spec
				rawObj := fmt.Sprintf(`{
            "apiVersion": "%s/%s",
            "kind": "%s",
            "metadata": {
                "name": "%s-sample",
                "namespace": "default"
            }
        }`, apiGroup, apiVersion, kind, strings.ToLower(kind))

				// Convert to unstructured
				unstructuredObj := &unstructured.Unstructured{}
				err := json.Unmarshal([]byte(rawObj), unstructuredObj)
				Expect(err).NotTo(HaveOccurred())

				// Verify the GVK is set correctly
				gvk := unstructuredObj.GetObjectKind().GroupVersionKind()
				Expect(gvk.Kind).To(Equal(kind))
				Expect(gvk.Group).To(Equal(apiGroup))
				Expect(gvk.Version).To(Equal(apiVersion))

				// Attempt to create the resource with no spec field
				err = k8sClient.Create(context.Background(), unstructuredObj)

				// Expect an error because spec is required
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("spec: Required value"))

			}
		})
	})

	Context("HumioSystemPermissionRole", Label("envtest", "dummy", "real"), func() {
		It("Working config: create it, verify it is there, update it, delete it, validate it is gone", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humio-system-permission-role",
				Namespace: clusterKey.Namespace,
			}
			toCreateSystemPermissionRole := &humiov1alpha1.HumioSystemPermissionRole{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioSystemPermissionRoleSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               "example-system-permission",
					Permissions: []string{
						string(humiographql.SystemPermissionReadhealthcheck),
					},
					AllowDataDeletion: true, // Allow test cleanup
				},
			}
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})

			suite.UsingClusterBy(clusterKey.Name, "Confirming the system permission role does not exist in LogScale before we start")
			Eventually(func() error {
				_, err := humioClient.GetSystemPermissionRole(ctx, humioHttpClient, toCreateSystemPermissionRole)
				return err
			}, testTimeout, suite.TestInterval).ShouldNot(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Creating the system permission role custom resource")
			Expect(k8sClient.Create(ctx, toCreateSystemPermissionRole)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateSystemPermissionRole, testTimeout) })

			suite.UsingClusterBy(clusterKey.Name, "Custom resource for system permission role should be marked with Exists")
			var updatedHumioSystemPermissionRole humiov1alpha1.HumioSystemPermissionRole
			suite.UsingClusterBy(clusterKey.Name, "HumioSystemPermissionRole: Verifying Ready condition is set")
			Eventually(func() bool {
				err = k8sClient.Get(ctx, key, &updatedHumioSystemPermissionRole)
				if err != nil {
					return false
				}
				readyCondition := meta.FindStatusCondition(updatedHumioSystemPermissionRole.Status.Conditions,
					humiov1alpha1.SystemPermissionRoleConditionTypeReady)
				return readyCondition != nil &&
					readyCondition.Status == metav1.ConditionTrue &&
					readyCondition.Reason == humiov1alpha1.SystemPermissionRoleReasonReady
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			suite.UsingClusterBy(clusterKey.Name, "HumioSystemPermissionRole: Verifying backward compatible State field is maintained")
			Eventually(func() string {
				err = k8sClient.Get(ctx, key, &updatedHumioSystemPermissionRole)
				if err != nil {
					return err.Error()
				}
				return updatedHumioSystemPermissionRole.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioSystemPermissionRoleStateExists))
			Expect(updatedHumioSystemPermissionRole.Status.State).Should(Equal(humiov1alpha1.HumioSystemPermissionRoleStateExists))

			suite.UsingClusterBy(clusterKey.Name, "Confirming the system permission role does exist in LogScale after custom resource indicates that it does")
			var fetchedRoleDetails *humiographql.RoleDetails
			Eventually(func() error {
				fetchedRoleDetails, err = humioClient.GetSystemPermissionRole(ctx, humioHttpClient, toCreateSystemPermissionRole)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(fetchedRoleDetails.SystemPermissions).Should(HaveExactElements([]humiographql.SystemPermission{
				humiographql.SystemPermissionReadhealthcheck,
			}))

			suite.UsingClusterBy(clusterKey.Name, "Add a permission to custom resource using k8sClient, ChangeUsername")
			Eventually(func() error {
				updatedHumioSystemPermissionRole := humiov1alpha1.HumioSystemPermissionRole{}
				err = k8sClient.Get(ctx, key, &updatedHumioSystemPermissionRole)
				if err != nil {
					return err
				}
				updatedHumioSystemPermissionRole.Spec.Permissions = append(updatedHumioSystemPermissionRole.Spec.Permissions, string(humiographql.SystemPermissionChangeusername))
				return k8sClient.Update(ctx, &updatedHumioSystemPermissionRole)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "verify it was added according to humioClient")
			Eventually(func() ([]humiographql.SystemPermission, error) {
				fetchedRoleDetails, err = humioClient.GetSystemPermissionRole(ctx, humioHttpClient, toCreateSystemPermissionRole)
				if err != nil {
					return nil, err
				}
				Expect(fetchedRoleDetails).ToNot(BeNil())
				return fetchedRoleDetails.SystemPermissions, err
			}, testTimeout, suite.TestInterval).Should(HaveLen(2))
			Expect(fetchedRoleDetails.SystemPermissions).Should(HaveExactElements([]humiographql.SystemPermission{
				humiographql.SystemPermissionChangeusername,
				humiographql.SystemPermissionReadhealthcheck,
			}))

			suite.UsingClusterBy(clusterKey.Name, "Remove one permission using k8sClient")
			Eventually(func() error {
				updatedHumioSystemPermissionRole := humiov1alpha1.HumioSystemPermissionRole{}
				err = k8sClient.Get(ctx, key, &updatedHumioSystemPermissionRole)
				if err != nil {
					return err
				}
				updatedHumioSystemPermissionRole.Spec.Permissions = []string{string(humiographql.SystemPermissionChangeusername)}
				return k8sClient.Update(ctx, &updatedHumioSystemPermissionRole)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Verify it was removed using humioClient")
			Eventually(func() ([]humiographql.SystemPermission, error) {
				fetchedRoleDetails, err = humioClient.GetSystemPermissionRole(ctx, humioHttpClient, toCreateSystemPermissionRole)
				if err != nil {
					return nil, err
				}
				Expect(fetchedRoleDetails).ToNot(BeNil())
				return fetchedRoleDetails.SystemPermissions, err
			}, testTimeout, suite.TestInterval).Should(HaveLen(1))
			Expect(fetchedRoleDetails.SystemPermissions).Should(HaveExactElements([]humiographql.SystemPermission{
				humiographql.SystemPermissionChangeusername,
			}))

			suite.UsingClusterBy(clusterKey.Name, "Delete custom resource using k8sClient")
			Expect(k8sClient.Delete(ctx, toCreateSystemPermissionRole)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, toCreateSystemPermissionRole)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			suite.UsingClusterBy(clusterKey.Name, "Verify role was removed using humioClient")
			Eventually(func() string {
				fetchedRoleDetails, err = humioClient.GetSystemPermissionRole(ctx, humioHttpClient, toCreateSystemPermissionRole)
				return err.Error()
			}, testTimeout, suite.TestInterval).Should(BeEquivalentTo(humioapi.SystemPermissionRoleNotFound(toCreateSystemPermissionRole.Spec.Name).Error()))
		})

		It("Should indicate improperly configured system permission role with unknown permission", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humio-system-permission-role-unknown-perm",
				Namespace: clusterKey.Namespace,
			}
			toCreateInvalidSystemPermissionRole := &humiov1alpha1.HumioSystemPermissionRole{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioSystemPermissionRoleSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               "example-unknown-system-permission",
					Permissions:        []string{"SomeUnknownPermission"},
					AllowDataDeletion:  true, // Allow test cleanup
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "Creating the system permission role with unknown permission")
			Expect(k8sClient.Create(ctx, toCreateInvalidSystemPermissionRole)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateInvalidSystemPermissionRole, testTimeout) })

			suite.UsingClusterBy(clusterKey.Name, "System permission role should be marked with NotFound")
			Eventually(func() string {
				updatedHumioSystemPermissionRole := humiov1alpha1.HumioSystemPermissionRole{}
				err = k8sClient.Get(ctx, key, &updatedHumioSystemPermissionRole)
				if err != nil {
					return err.Error()
				}
				return updatedHumioSystemPermissionRole.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioSystemPermissionRoleStateNotFound))
		})

		It("Should deny improperly configured system permission role with empty list of permissions", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humio-system-permission-role-empty-list",
				Namespace: clusterKey.Namespace,
			}
			toCreateInvalidSystemPermissionRole := &humiov1alpha1.HumioSystemPermissionRole{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioSystemPermissionRoleSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               "example-invalid-system-permission-role",
					Permissions:        nil,
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "Creating the system permission role with nil slice")
			Expect(k8sClient.Create(ctx, toCreateInvalidSystemPermissionRole)).Should(Not(Succeed()))

			toCreateInvalidSystemPermissionRole.Spec.Permissions = []string{}

			suite.UsingClusterBy(clusterKey.Name, "Creating the system permission role with empty slice")
			Expect(k8sClient.Create(ctx, toCreateInvalidSystemPermissionRole)).Should(Not(Succeed()))
		})
		It("system permission role gets assigned", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humio-system-permission-role-assignment",
				Namespace: clusterKey.Namespace,
			}
			toCreateGroup := &humiov1alpha1.HumioGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioGroupSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               key.Name,
				},
			}
			toCreateSystemPermissionRole := &humiov1alpha1.HumioSystemPermissionRole{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioSystemPermissionRoleSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               "example-system-permission-assignment",
					Permissions: []string{
						string(humiographql.SystemPermissionReadhealthcheck),
					},
					AllowDataDeletion: true, // Allow test cleanup
					RoleAssignmentGroupNames: []string{
						toCreateGroup.Spec.Name,
					},
				},
			}
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})

			suite.UsingClusterBy(clusterKey.Name, "Confirming the system permission role does not exist in LogScale before we start")
			Eventually(func() error {
				_, err := humioClient.GetSystemPermissionRole(ctx, humioHttpClient, toCreateSystemPermissionRole)
				return err
			}, testTimeout, suite.TestInterval).ShouldNot(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Creating the system permission role custom resource")
			Expect(k8sClient.Create(ctx, toCreateGroup)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateGroup, testTimeout) })
			Expect(k8sClient.Create(ctx, toCreateSystemPermissionRole)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateSystemPermissionRole, testTimeout) })

			suite.UsingClusterBy(clusterKey.Name, "Custom resource for system permission group should be marked with Exists")
			Eventually(func() string {
				updatedHumioGroup := humiov1alpha1.HumioGroup{}
				err = k8sClient.Get(ctx, key, &updatedHumioGroup)
				if err != nil {
					return err.Error()
				}
				return updatedHumioGroup.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioGroupStateExists))
			suite.UsingClusterBy(clusterKey.Name, "Custom resource for system permission role should be marked with Exists")
			Eventually(func() string {
				updatedHumioSystemPermissionRole := humiov1alpha1.HumioSystemPermissionRole{}
				err = k8sClient.Get(ctx, key, &updatedHumioSystemPermissionRole)
				if err != nil {
					return err.Error()
				}
				return updatedHumioSystemPermissionRole.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioSystemPermissionRoleStateExists))

			suite.UsingClusterBy(clusterKey.Name, "Confirming the group does exist in LogScale after custom resource indicates that it does")
			Eventually(func() error {
				_, err = humioClient.GetGroup(ctx, humioHttpClient, toCreateGroup)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Confirming the system permission role does exist in LogScale after custom resource indicates that it does")
			var fetchedRoleDetails *humiographql.RoleDetails
			Eventually(func() error {
				fetchedRoleDetails, err = humioClient.GetSystemPermissionRole(ctx, humioHttpClient, toCreateSystemPermissionRole)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(fetchedRoleDetails.SystemPermissions).Should(HaveExactElements([]humiographql.SystemPermission{
				humiographql.SystemPermissionReadhealthcheck,
			}))

			suite.UsingClusterBy(clusterKey.Name, "Confirming the system permission role is assigned to the group")
			Eventually(func() error {
				role, err := humioClient.GetSystemPermissionRole(ctx, humioHttpClient, toCreateSystemPermissionRole)
				if err != nil {
					return err
				}
				for _, role := range role.GetGroups() {
					if role.GetDisplayName() == toCreateGroup.Name {
						return nil
					}
				}
				return fmt.Errorf("could not find role assignment to group")
			}, testTimeout, suite.TestInterval).Should(Succeed())

			// Remove system permission role from group
			Eventually(func() error {
				updatedHumioSystemPermissionRole := humiov1alpha1.HumioSystemPermissionRole{}
				err = k8sClient.Get(ctx, key, &updatedHumioSystemPermissionRole)
				if err != nil {
					return err
				}
				updatedHumioSystemPermissionRole.Spec.RoleAssignmentGroupNames = []string{}
				return k8sClient.Update(ctx, &updatedHumioSystemPermissionRole)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Confirming the system permission role was unassigned from the group")
			Eventually(func() []humiographql.RoleDetailsGroupsGroup {
				role, err := humioClient.GetSystemPermissionRole(ctx, humioHttpClient, toCreateSystemPermissionRole)
				if err != nil {
					return []humiographql.RoleDetailsGroupsGroup{
						{
							DisplayName: err.Error(),
						},
					}
				}
				return role.GetGroups()
			}, testTimeout, suite.TestInterval).Should(BeEmpty())

			suite.UsingClusterBy(clusterKey.Name, "Cleaning up resources")
			Expect(k8sClient.Delete(ctx, toCreateSystemPermissionRole)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, toCreateGroup)).Should(Succeed())
		})

		Context("Rename Tests", func() {
			It("should block system permission role rename without annotation", func() {
				ctx := context.Background()
				key := types.NamespacedName{
					Name:      "syspermrole-rename-blocked",
					Namespace: clusterKey.Namespace,
				}

				toCreate := &humiov1alpha1.HumioSystemPermissionRole{
					ObjectMeta: metav1.ObjectMeta{
						Name:      key.Name,
						Namespace: key.Namespace,
					},
					Spec: humiov1alpha1.HumioSystemPermissionRoleSpec{
						ManagedClusterName: clusterKey.Name,
						Name:               "original-syspermrole",
						Permissions: []string{
							string(humiographql.SystemPermissionReadhealthcheck),
						},
						AllowDataDeletion: false, // Block deletion for rename test
					},
				}

				suite.UsingClusterBy(clusterKey.Name, "HumioSystemPermissionRole: Creating system permission role")
				Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
				DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })

				fetched := &humiov1alpha1.HumioSystemPermissionRole{}
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioSystemPermissionRoleStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioSystemPermissionRole: Attempting rename without annotation")
				Eventually(func() error {
					if err := k8sClient.Get(ctx, key, fetched); err != nil {
						return err
					}
					fetched.Spec.Name = "renamed-syspermrole"
					return k8sClient.Update(ctx, fetched)
				}, testTimeout, suite.TestInterval).Should(Succeed())

				suite.UsingClusterBy(clusterKey.Name, "HumioSystemPermissionRole: Verifying ConfigError state")
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioSystemPermissionRoleStateConfigError))

				suite.UsingClusterBy(clusterKey.Name, "HumioSystemPermissionRole: Enabling deletion for cleanup")
				Eventually(func() error {
					if err := k8sClient.Get(ctx, key, fetched); err != nil {
						return err
					}
					fetched.Spec.AllowDataDeletion = true // Enable deletion for cleanup
					return k8sClient.Update(ctx, fetched)
				}, testTimeout, suite.TestInterval).Should(Succeed())

				suite.UsingClusterBy(clusterKey.Name, "HumioSystemPermissionRole: Cleaning up")
				Expect(k8sClient.Delete(ctx, fetched)).Should(Succeed())
				Eventually(func() bool {
					err := k8sClient.Get(ctx, key, fetched)
					return k8serrors.IsNotFound(err)
				}, testTimeout, suite.TestInterval).Should(BeTrue())
			})

			It("should delete-recreate system permission role with annotation", func() {
				ctx := context.Background()
				key := types.NamespacedName{
					Name:      "syspermrole-rename-allowed",
					Namespace: clusterKey.Namespace,
				}

				toCreate := &humiov1alpha1.HumioSystemPermissionRole{
					ObjectMeta: metav1.ObjectMeta{
						Name:      key.Name,
						Namespace: key.Namespace,
					},
					Spec: humiov1alpha1.HumioSystemPermissionRoleSpec{
						ManagedClusterName: clusterKey.Name,
						Name:               "original-syspermrole-allowed",
						Permissions: []string{
							string(humiographql.SystemPermissionReadhealthcheck),
						},
						AllowDataDeletion: true,
					},
				}

				suite.UsingClusterBy(clusterKey.Name, "HumioSystemPermissionRole: Creating system permission role")
				Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
				DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })

				fetched := &humiov1alpha1.HumioSystemPermissionRole{}
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioSystemPermissionRoleStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioSystemPermissionRole: Adding allow-rename annotation and renaming")
				Eventually(func() error {
					if err := k8sClient.Get(ctx, key, fetched); err != nil {
						return err
					}
					if fetched.Annotations == nil {
						fetched.Annotations = make(map[string]string)
					}
					fetched.Annotations["humio.com/allow-rename"] = controller.AllowRenameAnnotationValue
					fetched.Spec.Name = "renamed-syspermrole-allowed"
					return k8sClient.Update(ctx, fetched)
				}, testTimeout, suite.TestInterval).Should(Succeed())

				suite.UsingClusterBy(clusterKey.Name, "HumioSystemPermissionRole: Verifying role was recreated")
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioSystemPermissionRoleStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioSystemPermissionRole: Cleaning up")
				Expect(k8sClient.Delete(ctx, fetched)).Should(Succeed())
				Eventually(func() bool {
					err := k8sClient.Get(ctx, key, fetched)
					return k8serrors.IsNotFound(err)
				}, testTimeout, suite.TestInterval).Should(BeTrue())
			})
		})
	})

	Context("HumioOrganizationPermissionRole", Label("envtest", "dummy", "real"), func() {
		It("Working config: create it, verify it is there, update it, delete it, validate it is gone", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humio-organization-permission-role",
				Namespace: clusterKey.Namespace,
			}
			toCreateOrganizationPermissionRole := &humiov1alpha1.HumioOrganizationPermissionRole{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioOrganizationPermissionRoleSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               "example-organization-permission",
					Permissions: []string{
						string(humiographql.OrganizationPermissionCreaterepository),
					},
					AllowDataDeletion: true, // Allow test cleanup
				},
			}
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})

			suite.UsingClusterBy(clusterKey.Name, "Confirming the organization permission role does not exist in LogScale before we start")
			Eventually(func() error {
				_, err := humioClient.GetOrganizationPermissionRole(ctx, humioHttpClient, toCreateOrganizationPermissionRole)
				return err
			}, testTimeout, suite.TestInterval).ShouldNot(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Creating the organization permission role custom resource")
			Expect(k8sClient.Create(ctx, toCreateOrganizationPermissionRole)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateOrganizationPermissionRole, testTimeout) })

			suite.UsingClusterBy(clusterKey.Name, "Custom resource for organization permission role should be marked with Exists")
			var updatedHumioOrganizationPermissionRole humiov1alpha1.HumioOrganizationPermissionRole
			suite.UsingClusterBy(clusterKey.Name, "HumioOrganizationPermissionRole: Verifying Ready condition is set")
			Eventually(func() bool {
				err = k8sClient.Get(ctx, key, &updatedHumioOrganizationPermissionRole)
				if err != nil {
					return false
				}
				readyCondition := meta.FindStatusCondition(updatedHumioOrganizationPermissionRole.Status.Conditions,
					humiov1alpha1.OrganizationPermissionRoleConditionTypeReady)
				return readyCondition != nil &&
					readyCondition.Status == metav1.ConditionTrue &&
					readyCondition.Reason == humiov1alpha1.OrganizationPermissionRoleReasonReady
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			suite.UsingClusterBy(clusterKey.Name, "HumioOrganizationPermissionRole: Verifying backward compatible State field is maintained")
			Eventually(func() string {
				err = k8sClient.Get(ctx, key, &updatedHumioOrganizationPermissionRole)
				if err != nil {
					return err.Error()
				}
				return updatedHumioOrganizationPermissionRole.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioOrganizationPermissionRoleStateExists))
			Expect(updatedHumioOrganizationPermissionRole.Status.State).Should(Equal(humiov1alpha1.HumioOrganizationPermissionRoleStateExists))

			suite.UsingClusterBy(clusterKey.Name, "Confirming the organization permission role does exist in LogScale after custom resource indicates that it does")
			var fetchedRoleDetails *humiographql.RoleDetails
			Eventually(func() error {
				fetchedRoleDetails, err = humioClient.GetOrganizationPermissionRole(ctx, humioHttpClient, toCreateOrganizationPermissionRole)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(fetchedRoleDetails.OrganizationPermissions).Should(HaveExactElements([]humiographql.OrganizationPermission{
				humiographql.OrganizationPermissionCreaterepository,
			}))

			suite.UsingClusterBy(clusterKey.Name, "Add a permission to custom resource using k8sClient, ViewUsage")
			Eventually(func() error {
				updatedHumioOrganizationPermissionRole := humiov1alpha1.HumioOrganizationPermissionRole{}
				err = k8sClient.Get(ctx, key, &updatedHumioOrganizationPermissionRole)
				if err != nil {
					return err
				}
				updatedHumioOrganizationPermissionRole.Spec.Permissions = append(updatedHumioOrganizationPermissionRole.Spec.Permissions, string(humiographql.OrganizationPermissionViewusage))
				return k8sClient.Update(ctx, &updatedHumioOrganizationPermissionRole)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "verify it was added according to humioClient")
			Eventually(func() ([]humiographql.OrganizationPermission, error) {
				fetchedRoleDetails, err = humioClient.GetOrganizationPermissionRole(ctx, humioHttpClient, toCreateOrganizationPermissionRole)
				if err != nil {
					return nil, err
				}
				Expect(fetchedRoleDetails).ToNot(BeNil())
				return fetchedRoleDetails.OrganizationPermissions, err
			}, testTimeout, suite.TestInterval).Should(HaveLen(2))
			Expect(fetchedRoleDetails.OrganizationPermissions).Should(HaveExactElements([]humiographql.OrganizationPermission{
				humiographql.OrganizationPermissionCreaterepository,
				humiographql.OrganizationPermissionViewusage,
			}))

			suite.UsingClusterBy(clusterKey.Name, "Remove one permission using k8sClient")
			Eventually(func() error {
				updatedHumioOrganizationPermissionRole := humiov1alpha1.HumioOrganizationPermissionRole{}
				err = k8sClient.Get(ctx, key, &updatedHumioOrganizationPermissionRole)
				if err != nil {
					return err
				}
				updatedHumioOrganizationPermissionRole.Spec.Permissions = []string{string(humiographql.OrganizationPermissionViewusage)}
				return k8sClient.Update(ctx, &updatedHumioOrganizationPermissionRole)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Verify it was removed using humioClient")
			Eventually(func() ([]humiographql.OrganizationPermission, error) {
				fetchedRoleDetails, err = humioClient.GetOrganizationPermissionRole(ctx, humioHttpClient, toCreateOrganizationPermissionRole)
				if err != nil {
					return nil, err
				}
				Expect(fetchedRoleDetails).ToNot(BeNil())
				return fetchedRoleDetails.OrganizationPermissions, err
			}, testTimeout, suite.TestInterval).Should(HaveLen(1))
			Expect(fetchedRoleDetails.OrganizationPermissions).Should(HaveExactElements([]humiographql.OrganizationPermission{
				humiographql.OrganizationPermissionViewusage,
			}))

			suite.UsingClusterBy(clusterKey.Name, "Delete custom resource using k8sClient")
			Expect(k8sClient.Delete(ctx, toCreateOrganizationPermissionRole)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, toCreateOrganizationPermissionRole)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			suite.UsingClusterBy(clusterKey.Name, "Verify role was removed using humioClient")
			Eventually(func() string {
				fetchedRoleDetails, err = humioClient.GetOrganizationPermissionRole(ctx, humioHttpClient, toCreateOrganizationPermissionRole)
				return err.Error()
			}, testTimeout, suite.TestInterval).Should(BeEquivalentTo(humioapi.OrganizationPermissionRoleNotFound(toCreateOrganizationPermissionRole.Spec.Name).Error()))
		})

		It("Should indicate improperly configured organization permission role with unknown permission", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humio-organization-permission-role-unknown-perm",
				Namespace: clusterKey.Namespace,
			}
			toCreateInvalidOrganizationPermissionRole := &humiov1alpha1.HumioOrganizationPermissionRole{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioOrganizationPermissionRoleSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               "example-unknown-organization-permission",
					Permissions:        []string{"SomeUnknownPermission"},
					AllowDataDeletion:  true, // Allow test cleanup
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "Creating the organization permission role with unknown permission")
			Expect(k8sClient.Create(ctx, toCreateInvalidOrganizationPermissionRole)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateInvalidOrganizationPermissionRole, testTimeout) })

			suite.UsingClusterBy(clusterKey.Name, "Organization permission role should be marked with NotFound")
			Eventually(func() string {
				updatedHumioOrganizationPermissionRole := humiov1alpha1.HumioOrganizationPermissionRole{}
				err = k8sClient.Get(ctx, key, &updatedHumioOrganizationPermissionRole)
				if err != nil {
					return err.Error()
				}
				return updatedHumioOrganizationPermissionRole.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioOrganizationPermissionRoleStateNotFound))
		})

		It("Should deny improperly configured organization permission role with empty list of permissions", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humio-organization-permission-role-empty-list",
				Namespace: clusterKey.Namespace,
			}
			toCreateInvalidOrganizationPermissionRole := &humiov1alpha1.HumioOrganizationPermissionRole{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioOrganizationPermissionRoleSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               "example-invalid-organization-permission-role",
					Permissions:        nil,
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "Creating the organization permission role with nil slice")
			Expect(k8sClient.Create(ctx, toCreateInvalidOrganizationPermissionRole)).Should(Not(Succeed()))

			toCreateInvalidOrganizationPermissionRole.Spec.Permissions = []string{}

			suite.UsingClusterBy(clusterKey.Name, "Creating the organization permission role with empty slice")
			Expect(k8sClient.Create(ctx, toCreateInvalidOrganizationPermissionRole)).Should(Not(Succeed()))
		})

		It("organization permission role gets assigned", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humio-organization-permission-role-assignment",
				Namespace: clusterKey.Namespace,
			}
			toCreateGroup := &humiov1alpha1.HumioGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioGroupSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               key.Name,
				},
			}
			toCreateOrganizationPermissionRole := &humiov1alpha1.HumioOrganizationPermissionRole{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioOrganizationPermissionRoleSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               "example-organization-permission-assignment",
					Permissions: []string{
						string(humiographql.OrganizationPermissionViewusage),
					},
					AllowDataDeletion: true, // Allow test cleanup
					RoleAssignmentGroupNames: []string{
						toCreateGroup.Spec.Name,
					},
				},
			}
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})

			suite.UsingClusterBy(clusterKey.Name, "Confirming the organization permission role does not exist in LogScale before we start")
			Eventually(func() error {
				_, err := humioClient.GetOrganizationPermissionRole(ctx, humioHttpClient, toCreateOrganizationPermissionRole)
				return err
			}, testTimeout, suite.TestInterval).ShouldNot(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Creating the organization permission role custom resource")
			Expect(k8sClient.Create(ctx, toCreateGroup)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateGroup, testTimeout) })
			Expect(k8sClient.Create(ctx, toCreateOrganizationPermissionRole)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateOrganizationPermissionRole, testTimeout) })

			suite.UsingClusterBy(clusterKey.Name, "Custom resource for organization permission group should be marked with Exists")
			Eventually(func() string {
				updatedHumioGroup := humiov1alpha1.HumioGroup{}
				err = k8sClient.Get(ctx, key, &updatedHumioGroup)
				if err != nil {
					return err.Error()
				}
				return updatedHumioGroup.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioGroupStateExists))
			suite.UsingClusterBy(clusterKey.Name, "Custom resource for organization permission role should be marked with Exists")
			Eventually(func() string {
				updatedHumioOrganizationPermissionRole := humiov1alpha1.HumioOrganizationPermissionRole{}
				err = k8sClient.Get(ctx, key, &updatedHumioOrganizationPermissionRole)
				if err != nil {
					return err.Error()
				}
				return updatedHumioOrganizationPermissionRole.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioOrganizationPermissionRoleStateExists))

			suite.UsingClusterBy(clusterKey.Name, "Confirming the group does exist in LogScale after custom resource indicates that it does")
			Eventually(func() error {
				_, err = humioClient.GetGroup(ctx, humioHttpClient, toCreateGroup)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Confirming the organization permission role does exist in LogScale after custom resource indicates that it does")
			var fetchedRoleDetails *humiographql.RoleDetails
			Eventually(func() error {
				fetchedRoleDetails, err = humioClient.GetOrganizationPermissionRole(ctx, humioHttpClient, toCreateOrganizationPermissionRole)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(fetchedRoleDetails.OrganizationPermissions).Should(HaveExactElements([]humiographql.OrganizationPermission{
				humiographql.OrganizationPermissionViewusage,
			}))

			suite.UsingClusterBy(clusterKey.Name, "Confirming the organization permission role is assigned to the group")
			Eventually(func() error {
				role, err := humioClient.GetOrganizationPermissionRole(ctx, humioHttpClient, toCreateOrganizationPermissionRole)
				if err != nil {
					return err
				}
				for _, role := range role.GetGroups() {
					if role.GetDisplayName() == toCreateGroup.Name {
						return nil
					}
				}
				return fmt.Errorf("could not find role assignment to group")
			}, testTimeout, suite.TestInterval).Should(Succeed())

			// Remove organization permission role from group
			Eventually(func() error {
				updatedHumioOrganizationPermissionRole := humiov1alpha1.HumioOrganizationPermissionRole{}
				err = k8sClient.Get(ctx, key, &updatedHumioOrganizationPermissionRole)
				if err != nil {
					return err
				}
				updatedHumioOrganizationPermissionRole.Spec.RoleAssignmentGroupNames = []string{}
				return k8sClient.Update(ctx, &updatedHumioOrganizationPermissionRole)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Confirming the organization permission role was unassigned from the group")
			Eventually(func() []humiographql.RoleDetailsGroupsGroup {
				role, err := humioClient.GetOrganizationPermissionRole(ctx, humioHttpClient, toCreateOrganizationPermissionRole)
				if err != nil {
					return []humiographql.RoleDetailsGroupsGroup{
						{
							DisplayName: err.Error(),
						},
					}
				}
				return role.GetGroups()
			}, testTimeout, suite.TestInterval).Should(BeEmpty())

			suite.UsingClusterBy(clusterKey.Name, "Cleaning up resources")
			Expect(k8sClient.Delete(ctx, toCreateOrganizationPermissionRole)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, toCreateGroup)).Should(Succeed())
		})

		Context("Rename Tests", func() {
			It("should block organization permission role rename without annotation", func() {
				ctx := context.Background()
				key := types.NamespacedName{
					Name:      "orgpermrole-rename-blocked",
					Namespace: clusterKey.Namespace,
				}

				toCreate := &humiov1alpha1.HumioOrganizationPermissionRole{
					ObjectMeta: metav1.ObjectMeta{
						Name:      key.Name,
						Namespace: key.Namespace,
					},
					Spec: humiov1alpha1.HumioOrganizationPermissionRoleSpec{
						ManagedClusterName: clusterKey.Name,
						Name:               "original-orgpermrole",
						Permissions: []string{
							string(humiographql.OrganizationPermissionCreaterepository),
						},
						AllowDataDeletion: false, // Block deletion for rename test
					},
				}

				suite.UsingClusterBy(clusterKey.Name, "HumioOrganizationPermissionRole: Creating organization permission role")
				Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
				DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })

				fetched := &humiov1alpha1.HumioOrganizationPermissionRole{}
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioOrganizationPermissionRoleStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioOrganizationPermissionRole: Attempting rename without annotation")
				Eventually(func() error {
					if err := k8sClient.Get(ctx, key, fetched); err != nil {
						return err
					}
					fetched.Spec.Name = "renamed-orgpermrole"
					return k8sClient.Update(ctx, fetched)
				}, testTimeout, suite.TestInterval).Should(Succeed())

				suite.UsingClusterBy(clusterKey.Name, "HumioOrganizationPermissionRole: Verifying ConfigError state")
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioOrganizationPermissionRoleStateConfigError))

				suite.UsingClusterBy(clusterKey.Name, "HumioOrganizationPermissionRole: Cleaning up")
				Expect(k8sClient.Delete(ctx, fetched)).Should(Succeed())
				Eventually(func() bool {
					err := k8sClient.Get(ctx, key, fetched)
					return k8serrors.IsNotFound(err)
				}, testTimeout, suite.TestInterval).Should(BeTrue())
			})

			It("should delete-recreate organization permission role with annotation", func() {
				ctx := context.Background()
				key := types.NamespacedName{
					Name:      "orgpermrole-rename-allowed",
					Namespace: clusterKey.Namespace,
				}

				toCreate := &humiov1alpha1.HumioOrganizationPermissionRole{
					ObjectMeta: metav1.ObjectMeta{
						Name:      key.Name,
						Namespace: key.Namespace,
					},
					Spec: humiov1alpha1.HumioOrganizationPermissionRoleSpec{
						ManagedClusterName: clusterKey.Name,
						Name:               "original-orgpermrole-allowed",
						Permissions: []string{
							string(humiographql.OrganizationPermissionCreaterepository),
						},
						AllowDataDeletion: true, // Allow test cleanup
					},
				}

				suite.UsingClusterBy(clusterKey.Name, "HumioOrganizationPermissionRole: Creating organization permission role")
				Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
				DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })

				fetched := &humiov1alpha1.HumioOrganizationPermissionRole{}
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioOrganizationPermissionRoleStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioOrganizationPermissionRole: Adding allow-rename annotation and renaming")
				Eventually(func() error {
					if err := k8sClient.Get(ctx, key, fetched); err != nil {
						return err
					}
					if fetched.Annotations == nil {
						fetched.Annotations = make(map[string]string)
					}
					fetched.Annotations["humio.com/allow-rename"] = controller.AllowRenameAnnotationValue
					fetched.Spec.Name = "renamed-orgpermrole-allowed"
					return k8sClient.Update(ctx, fetched)
				}, testTimeout, suite.TestInterval).Should(Succeed())

				suite.UsingClusterBy(clusterKey.Name, "HumioOrganizationPermissionRole: Verifying role was recreated")
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioOrganizationPermissionRoleStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioOrganizationPermissionRole: Cleaning up")
				Expect(k8sClient.Delete(ctx, fetched)).Should(Succeed())
				Eventually(func() bool {
					err := k8sClient.Get(ctx, key, fetched)
					return k8serrors.IsNotFound(err)
				}, testTimeout, suite.TestInterval).Should(BeTrue())
			})
		})
	})

	Context("HumioViewPermissionRole", Label("envtest", "dummy", "real"), func() {
		It("Working config: create it, verify it is there, update it, delete it, validate it is gone", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humio-view-permission-role",
				Namespace: clusterKey.Namespace,
			}
			toCreateViewPermissionRole := &humiov1alpha1.HumioViewPermissionRole{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioViewPermissionRoleSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               "example-view-permission",
					Permissions: []string{
						string(humiographql.PermissionReadaccess),
					},
					AllowDataDeletion: true, // Allow test cleanup
				},
			}
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})

			suite.UsingClusterBy(clusterKey.Name, "Confirming the view permission role does not exist in LogScale before we start")
			Eventually(func() error {
				_, err := humioClient.GetViewPermissionRole(ctx, humioHttpClient, toCreateViewPermissionRole)
				return err
			}, testTimeout, suite.TestInterval).ShouldNot(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Creating the view permission role custom resource")
			Expect(k8sClient.Create(ctx, toCreateViewPermissionRole)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateViewPermissionRole, testTimeout) })

			suite.UsingClusterBy(clusterKey.Name, "Custom resource for view permission role should be marked with Exists")
			var updatedHumioViewPermissionRole humiov1alpha1.HumioViewPermissionRole
			suite.UsingClusterBy(clusterKey.Name, "HumioViewPermissionRole: Verifying Ready condition is set")
			Eventually(func() bool {
				err = k8sClient.Get(ctx, key, &updatedHumioViewPermissionRole)
				if err != nil {
					return false
				}
				readyCondition := meta.FindStatusCondition(updatedHumioViewPermissionRole.Status.Conditions,
					humiov1alpha1.ViewPermissionRoleConditionTypeReady)
				return readyCondition != nil &&
					readyCondition.Status == metav1.ConditionTrue &&
					readyCondition.Reason == humiov1alpha1.ViewPermissionRoleReasonReady
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			suite.UsingClusterBy(clusterKey.Name, "HumioViewPermissionRole: Verifying backward compatible State field is maintained")
			Eventually(func() string {
				err = k8sClient.Get(ctx, key, &updatedHumioViewPermissionRole)
				if err != nil {
					return err.Error()
				}
				return updatedHumioViewPermissionRole.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioViewPermissionRoleStateExists))
			Expect(updatedHumioViewPermissionRole.Status.State).Should(Equal(humiov1alpha1.HumioViewPermissionRoleStateExists))

			suite.UsingClusterBy(clusterKey.Name, "Confirming the view permission role does exist in LogScale after custom resource indicates that it does")
			var fetchedRoleDetails *humiographql.RoleDetails
			Eventually(func() error {
				fetchedRoleDetails, err = humioClient.GetViewPermissionRole(ctx, humioHttpClient, toCreateViewPermissionRole)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(fetchedRoleDetails.ViewPermissions).Should(HaveExactElements([]humiographql.Permission{
				humiographql.PermissionReadaccess,
			}))

			suite.UsingClusterBy(clusterKey.Name, "Add a permission to custom resource using k8sClient, ViewUsage")
			Eventually(func() error {
				updatedHumioViewPermissionRole := humiov1alpha1.HumioViewPermissionRole{}
				err = k8sClient.Get(ctx, key, &updatedHumioViewPermissionRole)
				if err != nil {
					return err
				}
				updatedHumioViewPermissionRole.Spec.Permissions = append(updatedHumioViewPermissionRole.Spec.Permissions, string(humiographql.PermissionChangeretention))
				return k8sClient.Update(ctx, &updatedHumioViewPermissionRole)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "verify it was added according to humioClient")
			Eventually(func() ([]humiographql.Permission, error) {
				fetchedRoleDetails, err = humioClient.GetViewPermissionRole(ctx, humioHttpClient, toCreateViewPermissionRole)
				if err != nil {
					return nil, err
				}
				Expect(fetchedRoleDetails).ToNot(BeNil())
				return fetchedRoleDetails.ViewPermissions, err
			}, testTimeout, suite.TestInterval).Should(HaveLen(2))
			Expect(fetchedRoleDetails.ViewPermissions).Should(HaveExactElements([]humiographql.Permission{
				humiographql.PermissionChangeretention,
				humiographql.PermissionReadaccess,
			}))

			suite.UsingClusterBy(clusterKey.Name, "Remove one permission using k8sClient")
			Eventually(func() error {
				updatedHumioViewPermissionRole := humiov1alpha1.HumioViewPermissionRole{}
				err = k8sClient.Get(ctx, key, &updatedHumioViewPermissionRole)
				if err != nil {
					return err
				}
				updatedHumioViewPermissionRole.Spec.Permissions = []string{string(humiographql.PermissionChangeretention)}
				return k8sClient.Update(ctx, &updatedHumioViewPermissionRole)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Verify it was removed using humioClient")
			Eventually(func() ([]humiographql.Permission, error) {
				fetchedRoleDetails, err = humioClient.GetViewPermissionRole(ctx, humioHttpClient, toCreateViewPermissionRole)
				if err != nil {
					return nil, err
				}
				Expect(fetchedRoleDetails).ToNot(BeNil())
				return fetchedRoleDetails.ViewPermissions, err
			}, testTimeout, suite.TestInterval).Should(HaveLen(1))
			Expect(fetchedRoleDetails.ViewPermissions).Should(HaveExactElements([]humiographql.Permission{
				humiographql.PermissionChangeretention,
			}))

			suite.UsingClusterBy(clusterKey.Name, "Delete custom resource using k8sClient")
			Expect(k8sClient.Delete(ctx, toCreateViewPermissionRole)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, toCreateViewPermissionRole)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			suite.UsingClusterBy(clusterKey.Name, "Verify role was removed using humioClient")
			Eventually(func() string {
				fetchedRoleDetails, err = humioClient.GetViewPermissionRole(ctx, humioHttpClient, toCreateViewPermissionRole)
				return err.Error()
			}, testTimeout, suite.TestInterval).Should(BeEquivalentTo(humioapi.ViewPermissionRoleNotFound(toCreateViewPermissionRole.Spec.Name).Error()))
		})

		It("Should indicate improperly configured view permission role with unknown permission", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humio-view-permission-role-unknown-perm",
				Namespace: clusterKey.Namespace,
			}
			toCreateInvalidViewPermissionRole := &humiov1alpha1.HumioViewPermissionRole{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioViewPermissionRoleSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               "example-unknown-view-permission",
					Permissions:        []string{"SomeUnknownPermission"},
					AllowDataDeletion:  true, // Allow test cleanup
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "Creating the view permission role with unknown permission")
			Expect(k8sClient.Create(ctx, toCreateInvalidViewPermissionRole)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateInvalidViewPermissionRole, testTimeout) })

			suite.UsingClusterBy(clusterKey.Name, "Organization permission role should be marked with NotFound")
			Eventually(func() string {
				updatedHumioViewPermissionRole := humiov1alpha1.HumioViewPermissionRole{}
				err = k8sClient.Get(ctx, key, &updatedHumioViewPermissionRole)
				if err != nil {
					return err.Error()
				}
				return updatedHumioViewPermissionRole.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioViewPermissionRoleStateNotFound))
		})

		It("Should deny improperly configured view permission role with empty list of permissions", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humio-view-permission-role-empty-list",
				Namespace: clusterKey.Namespace,
			}
			toCreateInvalidViewPermissionRole := &humiov1alpha1.HumioViewPermissionRole{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioViewPermissionRoleSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               "example-invalid-view-permission-role",
					Permissions:        nil,
					AllowDataDeletion:  true, // Allow test cleanup
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "Creating the view permission role with nil slice")
			Expect(k8sClient.Create(ctx, toCreateInvalidViewPermissionRole)).Should(Not(Succeed()))

			toCreateInvalidViewPermissionRole.Spec.Permissions = []string{}

			suite.UsingClusterBy(clusterKey.Name, "Creating the view permission role with empty slice")
			Expect(k8sClient.Create(ctx, toCreateInvalidViewPermissionRole)).Should(Not(Succeed()))
		})
		It("view permission role gets assigned", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "test-view-permission-role-assignment",
				Namespace: clusterKey.Namespace,
			}
			toCreateRepository := &humiov1alpha1.HumioRepository{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioRepositorySpec{
					ManagedClusterName: clusterKey.Name,
					Name:               key.Name,
					AllowDataDeletion:  true,
				},
			}
			toCreateGroup := &humiov1alpha1.HumioGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioGroupSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               key.Name,
				},
			}
			toCreateViewPermissionRole := &humiov1alpha1.HumioViewPermissionRole{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioViewPermissionRoleSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               key.Name,
					Permissions: []string{
						string(humiographql.PermissionReadaccess),
					},
					RoleAssignments: []humiov1alpha1.HumioViewPermissionRoleAssignment{
						{
							RepoOrViewName: toCreateRepository.Spec.Name,
							GroupName:      toCreateGroup.Spec.Name,
						},
					},
					AllowDataDeletion: true, // Allow test cleanup
				},
			}
			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})

			suite.UsingClusterBy(clusterKey.Name, "Confirming the view permission role does not exist in LogScale before we start")
			Eventually(func() error {
				_, err := humioClient.GetViewPermissionRole(ctx, humioHttpClient, toCreateViewPermissionRole)
				return err
			}, testTimeout, suite.TestInterval).ShouldNot(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Creating the view permission role custom resource")
			Expect(k8sClient.Create(ctx, toCreateRepository)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateRepository, testTimeout) })
			Expect(k8sClient.Create(ctx, toCreateGroup)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateGroup, testTimeout) })
			Expect(k8sClient.Create(ctx, toCreateViewPermissionRole)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateViewPermissionRole, testTimeout) })

			suite.UsingClusterBy(clusterKey.Name, "Custom resource for repository should be marked with Exists")
			Eventually(func() string {
				updatedHumioRepository := humiov1alpha1.HumioRepository{}
				err = k8sClient.Get(ctx, key, &updatedHumioRepository)
				if err != nil {
					return err.Error()
				}
				return updatedHumioRepository.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioRepositoryStateExists))
			suite.UsingClusterBy(clusterKey.Name, "Custom resource for group should be marked with Exists")
			Eventually(func() string {
				updatedHumioGroup := humiov1alpha1.HumioGroup{}
				err = k8sClient.Get(ctx, key, &updatedHumioGroup)
				if err != nil {
					return err.Error()
				}
				return updatedHumioGroup.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioGroupStateExists))
			suite.UsingClusterBy(clusterKey.Name, "Custom resource for view permission role should be marked with Exists")
			Eventually(func() string {
				updatedHumioViewPermissionRole := humiov1alpha1.HumioViewPermissionRole{}
				err = k8sClient.Get(ctx, key, &updatedHumioViewPermissionRole)
				if err != nil {
					return err.Error()
				}
				return updatedHumioViewPermissionRole.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioViewPermissionRoleStateExists))

			suite.UsingClusterBy(clusterKey.Name, "Confirming the repository does exist in LogScale after custom resource indicates that it does")
			Eventually(func() error {
				_, err = humioClient.GetRepository(ctx, humioHttpClient, toCreateRepository)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			suite.UsingClusterBy(clusterKey.Name, "Confirming the group does exist in LogScale after custom resource indicates that it does")
			Eventually(func() error {
				_, err = humioClient.GetGroup(ctx, humioHttpClient, toCreateGroup)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			suite.UsingClusterBy(clusterKey.Name, "Confirming the organization permission role does exist in LogScale after custom resource indicates that it does")
			var fetchedRoleDetails *humiographql.RoleDetails
			Eventually(func() error {
				fetchedRoleDetails, err = humioClient.GetViewPermissionRole(ctx, humioHttpClient, toCreateViewPermissionRole)
				return err
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(fetchedRoleDetails.ViewPermissions).Should(HaveExactElements([]humiographql.Permission{
				humiographql.PermissionReadaccess,
			}))

			suite.UsingClusterBy(clusterKey.Name, "Confirming the view permission role is assigned to the group")
			Eventually(func() error {
				role, err := humioClient.GetViewPermissionRole(ctx, humioHttpClient, toCreateViewPermissionRole)
				if err != nil {
					return err
				}
				for _, role := range role.GetGroups() {
					if role.GetDisplayName() == toCreateGroup.Name &&
						len(role.GetRoles()) == len(toCreateViewPermissionRole.Spec.RoleAssignments) {
						return nil
					}
				}
				return fmt.Errorf("did not find expected role assignment")
			}, testTimeout, suite.TestInterval).Should(Succeed())

			// Remove view permission role from group
			Eventually(func() error {
				updatedHumioViewPermissionRole := humiov1alpha1.HumioViewPermissionRole{}
				err = k8sClient.Get(ctx, key, &updatedHumioViewPermissionRole)
				if err != nil {
					return err
				}
				updatedHumioViewPermissionRole.Spec.RoleAssignments = []humiov1alpha1.HumioViewPermissionRoleAssignment{}
				return k8sClient.Update(ctx, &updatedHumioViewPermissionRole)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "Confirming the view permission role was unassigned from the group")
			Eventually(func() []humiographql.RoleDetailsGroupsGroup {
				role, err := humioClient.GetViewPermissionRole(ctx, humioHttpClient, toCreateViewPermissionRole)
				if err != nil {
					return []humiographql.RoleDetailsGroupsGroup{
						{
							DisplayName: err.Error(),
						},
					}
				}
				return role.GetGroups()
			}, testTimeout, suite.TestInterval).Should(BeEmpty())

			suite.UsingClusterBy(clusterKey.Name, "Cleaning up resources")
			Expect(k8sClient.Delete(ctx, toCreateViewPermissionRole)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, toCreateGroup)).Should(Succeed())
			Expect(k8sClient.Delete(ctx, toCreateRepository)).Should(Succeed())
		})

		Context("Rename Tests", func() {
			It("should block view permission role rename without annotation", func() {
				ctx := context.Background()
				key := types.NamespacedName{
					Name:      "viewpermrole-rename-blocked",
					Namespace: clusterKey.Namespace,
				}

				toCreate := &humiov1alpha1.HumioViewPermissionRole{
					ObjectMeta: metav1.ObjectMeta{
						Name:      key.Name,
						Namespace: key.Namespace,
					},
					Spec: humiov1alpha1.HumioViewPermissionRoleSpec{
						ManagedClusterName: clusterKey.Name,
						Name:               "original-viewpermrole",
						Permissions: []string{
							string(humiographql.PermissionReadaccess),
						},
						AllowDataDeletion: true, // Allow test cleanup
					},
				}

				suite.UsingClusterBy(clusterKey.Name, "HumioViewPermissionRole: Creating view permission role")
				Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
				DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })

				fetched := &humiov1alpha1.HumioViewPermissionRole{}
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioViewPermissionRoleStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioViewPermissionRole: Attempting rename without annotation")
				Eventually(func() error {
					if err := k8sClient.Get(ctx, key, fetched); err != nil {
						return err
					}
					fetched.Spec.Name = "renamed-viewpermrole"
					return k8sClient.Update(ctx, fetched)
				}, testTimeout, suite.TestInterval).Should(Succeed())

				suite.UsingClusterBy(clusterKey.Name, "HumioViewPermissionRole: Verifying ConfigError state")
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioViewPermissionRoleStateConfigError))

				suite.UsingClusterBy(clusterKey.Name, "HumioViewPermissionRole: Cleaning up")
				Expect(k8sClient.Delete(ctx, fetched)).Should(Succeed())
				Eventually(func() bool {
					err := k8sClient.Get(ctx, key, fetched)
					return k8serrors.IsNotFound(err)
				}, testTimeout, suite.TestInterval).Should(BeTrue())
			})

			It("should delete-recreate view permission role with annotation", func() {
				ctx := context.Background()
				key := types.NamespacedName{
					Name:      "viewpermrole-rename-allowed",
					Namespace: clusterKey.Namespace,
				}

				toCreate := &humiov1alpha1.HumioViewPermissionRole{
					ObjectMeta: metav1.ObjectMeta{
						Name:      key.Name,
						Namespace: key.Namespace,
					},
					Spec: humiov1alpha1.HumioViewPermissionRoleSpec{
						ManagedClusterName: clusterKey.Name,
						Name:               "original-viewpermrole-allowed",
						Permissions: []string{
							string(humiographql.PermissionReadaccess),
						},
						AllowDataDeletion: true, // Allow test cleanup
					},
				}

				suite.UsingClusterBy(clusterKey.Name, "HumioViewPermissionRole: Creating view permission role")
				Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
				DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })

				fetched := &humiov1alpha1.HumioViewPermissionRole{}
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioViewPermissionRoleStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioViewPermissionRole: Adding allow-rename annotation and renaming")
				Eventually(func() error {
					if err := k8sClient.Get(ctx, key, fetched); err != nil {
						return err
					}
					if fetched.Annotations == nil {
						fetched.Annotations = make(map[string]string)
					}
					fetched.Annotations["humio.com/allow-rename"] = controller.AllowRenameAnnotationValue
					fetched.Spec.Name = "renamed-viewpermrole-allowed"
					return k8sClient.Update(ctx, fetched)
				}, testTimeout, suite.TestInterval).Should(Succeed())

				suite.UsingClusterBy(clusterKey.Name, "HumioViewPermissionRole: Verifying role was recreated")
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioViewPermissionRoleStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioViewPermissionRole: Cleaning up")
				Expect(k8sClient.Delete(ctx, fetched)).Should(Succeed())
				Eventually(func() bool {
					err := k8sClient.Get(ctx, key, fetched)
					return k8serrors.IsNotFound(err)
				}, testTimeout, suite.TestInterval).Should(BeTrue())
			})
		})
	})

	Context("Humio IPFilter", Label("envtest", "dummy", "real"), func() {
		It("HumioIPFilter: Should handle ipFilter correctly", func() {
			// some defaults
			name := exampleIPFilter
			ipRules := []humiov1alpha1.FirewallRule{
				{Action: "allow", Address: "127.0.0.1"},
				{Action: "allow", Address: "10.0.0.0/8"},
				{Action: "allow", Address: "all"},
			}

			ctx := context.Background()
			spec := humiov1alpha1.HumioIPFilterSpec{
				ManagedClusterName: clusterKey.Name,
				Name:               name,
				IPFilter:           ipRules,
				AllowDataDeletion:  true,
			}
			key := types.NamespacedName{
				Name:      name,
				Namespace: clusterKey.Namespace,
			}
			toCreateIPFilter := &humiov1alpha1.HumioIPFilter{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: spec,
			}

			humioHttpClient := humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})

			suite.UsingClusterBy(clusterKey.Name, "HumioIPFilter: Confirming the IPFilter does not exist in LogScale before we start")
			Eventually(func() error {
				_, err := humioClient.GetIPFilter(ctx, humioHttpClient, toCreateIPFilter)
				return err
			}, testTimeout, suite.TestInterval).ShouldNot(Succeed())

			suite.UsingClusterBy(clusterKey.Name, "HumioIPFilter: Creating the IPFilter successfully")
			Expect(k8sClient.Create(ctx, toCreateIPFilter)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreateIPFilter, testTimeout) })

			fetchedIPFilter := &humiov1alpha1.HumioIPFilter{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetchedIPFilter)
				return fetchedIPFilter.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioIPFilterStateExists))

			suite.UsingClusterBy(clusterKey.Name, "HumioIPFilter: Verifying Ready condition is set")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedIPFilter)
				if err != nil {
					return false
				}
				readyCondition := meta.FindStatusCondition(fetchedIPFilter.Status.Conditions,
					humiov1alpha1.IPFilterConditionTypeReady)
				return readyCondition != nil &&
					readyCondition.Status == metav1.ConditionTrue &&
					readyCondition.Reason == humiov1alpha1.IPFilterReasonReady
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			suite.UsingClusterBy(clusterKey.Name, "HumioIPFilter: Verifying backward compatible State field is maintained")
			Expect(fetchedIPFilter.Status.State).Should(Equal(humiov1alpha1.HumioIPFilterStateExists))

			var initialIPFilter *humiographql.IPFilterDetails
			Eventually(func() error {
				initialIPFilter, err = humioClient.GetIPFilter(ctx, humioHttpClient, toCreateIPFilter)
				if err != nil {
					return err
				}
				return nil
			}, testTimeout, suite.TestInterval).Should(Succeed())
			Expect(initialIPFilter).ToNot(BeNil())
			Expect(initialIPFilter.GetId()).ToNot(BeEmpty())

			// set ID to CR status ID generated from Humio
			initialIPFilter.Id = fetchedIPFilter.Status.ID
			expectedInitialIPFilter := &humiographql.IPFilterDetails{
				Id:       fetchedIPFilter.Status.ID,
				Name:     toCreateIPFilter.Spec.Name,
				IpFilter: helpers.FirewallRulesToString(toCreateIPFilter.Spec.IPFilter, "\n"),
			}
			Expect(*initialIPFilter).To(Equal(*expectedInitialIPFilter))

			suite.UsingClusterBy(clusterKey.Name, "HumioIPFilter: Updating the IPFilter successfully")
			filter := []humiov1alpha1.FirewallRule{{Action: "allow", Address: "192.168.1.0/24"}}
			Eventually(func() error {
				if err := k8sClient.Get(ctx, key, fetchedIPFilter); err != nil {
					return err
				}
				fetchedIPFilter.Spec.IPFilter = filter
				return k8sClient.Update(ctx, fetchedIPFilter)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			expectedUpdatedIPFilter := &humiographql.IPFilterDetails{
				Id:       fetchedIPFilter.Status.ID,
				Name:     fetchedIPFilter.Spec.Name,
				IpFilter: helpers.FirewallRulesToString(filter, "\n"),
			}
			Eventually(func() *humiographql.IPFilterDetails {
				updatedIPFilter, err := humioClient.GetIPFilter(ctx, humioHttpClient, fetchedIPFilter)
				if err != nil {
					return nil
				}
				return updatedIPFilter
			}, testTimeout, suite.TestInterval).Should(Equal(expectedUpdatedIPFilter))

			suite.UsingClusterBy(clusterKey.Name, "HumioIPFilter: Successfully deleting it")
			Expect(k8sClient.Delete(ctx, fetchedIPFilter)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetchedIPFilter)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue())
			Eventually(func() error {
				_, err := humioClient.GetIPFilter(ctx, humioHttpClient, fetchedIPFilter)
				return err
			}, testTimeout, suite.TestInterval).Should(MatchError(humioapi.IPFilterNotFound(fetchedIPFilter.Spec.Name)))
		})

		Context("Rename Tests", func() {
			It("should block IP filter rename without annotation", func() {
				ctx := context.Background()
				key := types.NamespacedName{
					Name:      "ipfilter-rename-blocked",
					Namespace: clusterKey.Namespace,
				}

				toCreate := &humiov1alpha1.HumioIPFilter{
					ObjectMeta: metav1.ObjectMeta{
						Name:      key.Name,
						Namespace: key.Namespace,
					},
					Spec: humiov1alpha1.HumioIPFilterSpec{
						ManagedClusterName: clusterKey.Name,
						Name:               "original-ipfilter",
						IPFilter: []humiov1alpha1.FirewallRule{
							{Action: "allow", Address: "192.168.0.0/16"},
						},
					},
				}

				suite.UsingClusterBy(clusterKey.Name, "HumioIPFilter: Creating IP filter")
				Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
				DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })

				fetched := &humiov1alpha1.HumioIPFilter{}
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioIPFilterStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioIPFilter: Attempting rename without annotation")
				Eventually(func() error {
					if err := k8sClient.Get(ctx, key, fetched); err != nil {
						return err
					}
					fetched.Spec.Name = "renamed-ipfilter"
					return k8sClient.Update(ctx, fetched)
				}, testTimeout, suite.TestInterval).Should(Succeed())

				suite.UsingClusterBy(clusterKey.Name, "HumioIPFilter: Verifying ConfigError state")
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioIPFilterStateConfigError))

				suite.UsingClusterBy(clusterKey.Name, "HumioIPFilter: Cleaning up")
				Expect(k8sClient.Delete(ctx, fetched)).Should(Succeed())
				Eventually(func() bool {
					err := k8sClient.Get(ctx, key, fetched)
					return k8serrors.IsNotFound(err)
				}, testTimeout, suite.TestInterval).Should(BeTrue())
			})

			It("should delete-recreate IP filter with annotation", func() {
				ctx := context.Background()
				key := types.NamespacedName{
					Name:      "ipfilter-rename-allowed",
					Namespace: clusterKey.Namespace,
				}

				toCreate := &humiov1alpha1.HumioIPFilter{
					ObjectMeta: metav1.ObjectMeta{
						Name:      key.Name,
						Namespace: key.Namespace,
					},
					Spec: humiov1alpha1.HumioIPFilterSpec{
						ManagedClusterName: clusterKey.Name,
						Name:               "original-ipfilter-allowed",
						IPFilter: []humiov1alpha1.FirewallRule{
							{Action: "allow", Address: "192.168.0.0/16"},
						},
						AllowDataDeletion: true,
					},
				}

				suite.UsingClusterBy(clusterKey.Name, "HumioIPFilter: Creating IP filter")
				Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
				DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })

				fetched := &humiov1alpha1.HumioIPFilter{}
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioIPFilterStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioIPFilter: Adding allow-rename annotation and renaming")
				Eventually(func() error {
					if err := k8sClient.Get(ctx, key, fetched); err != nil {
						return err
					}
					if fetched.Annotations == nil {
						fetched.Annotations = make(map[string]string)
					}
					fetched.Annotations["humio.com/allow-rename"] = controller.AllowRenameAnnotationValue
					fetched.Spec.Name = "renamed-ipfilter-allowed"
					return k8sClient.Update(ctx, fetched)
				}, testTimeout, suite.TestInterval).Should(Succeed())

				suite.UsingClusterBy(clusterKey.Name, "HumioIPFilter: Verifying IP filter was recreated")
				Eventually(func() string {
					_ = k8sClient.Get(ctx, key, fetched)
					return fetched.Status.State
				}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioIPFilterStateExists))

				suite.UsingClusterBy(clusterKey.Name, "HumioIPFilter: Cleaning up")
				Expect(k8sClient.Delete(ctx, fetched)).Should(Succeed())
				Eventually(func() bool {
					err := k8sClient.Get(ctx, key, fetched)
					return k8serrors.IsNotFound(err)
				}, testTimeout, suite.TestInterval).Should(BeTrue())
			})
		})
	})

	Context("HumioIPFilter - Force Finalize", Label("envtest", "dummy", "real"), func() {
		It("should force-finalize when annotation present", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humioipfilter-force-finalize",
				Namespace: clusterKey.Namespace,
			}

			toCreate := &humiov1alpha1.HumioIPFilter{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioIPFilterSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               "ipfilter-force-finalize",
					IPFilter: []humiov1alpha1.FirewallRule{
						{Action: "allow", Address: "10.0.0.0/8"},
						{Action: "allow", Address: "127.0.0.1"},
					},
					AllowDataDeletion: false, // Block deletion
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioIPFilter Force-Finalize: Creating IP filter with allowDataDeletion=false")
			Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })

			fetched := &humiov1alpha1.HumioIPFilter{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetched)
				return fetched.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioIPFilterStateExists))

			// Verify finalizer present
			Expect(fetched.GetFinalizers()).To(ContainElement(controller.HumioFinalizer))

			// Attempt deletion (will be blocked by allowDataDeletion=false)
			suite.UsingClusterBy(clusterKey.Name, "HumioIPFilter Force-Finalize: Triggering deletion (should block)")
			Expect(k8sClient.Delete(ctx, fetched)).Should(Succeed())

			// Verify resource stuck in deletion
			suite.UsingClusterBy(clusterKey.Name, "HumioIPFilter Force-Finalize: Verifying deletion is blocked")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetched)
				return err == nil && fetched.GetDeletionTimestamp() != nil
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			// Verify finalizer still present (blocked)
			Expect(fetched.GetFinalizers()).To(ContainElement(controller.HumioFinalizer))

			// Add force-finalize annotation
			suite.UsingClusterBy(clusterKey.Name, "HumioIPFilter Force-Finalize: Adding force-finalize annotation")
			Eventually(func() error {
				_ = k8sClient.Get(ctx, key, fetched)
				if fetched.Annotations == nil {
					fetched.Annotations = make(map[string]string)
				}
				fetched.Annotations[controller.ForceFinalizerAnnotation] = controller.ForceFinalizerAnnotationValue
				return k8sClient.Update(ctx, fetched)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			// Verify finalizer removed and resource deleted
			suite.UsingClusterBy(clusterKey.Name, "HumioIPFilter Force-Finalize: Verifying force-finalize removes finalizer")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetched)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue(), "Resource should be deleted after force-finalize")
		})
	})

	Context("HumioOrganizationPermissionRole - Force Finalize", Label("envtest", "dummy", "real"), func() {
		It("should force-finalize when annotation present", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humioorgpermrole-force-finalize",
				Namespace: clusterKey.Namespace,
			}

			toCreate := &humiov1alpha1.HumioOrganizationPermissionRole{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioOrganizationPermissionRoleSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               "orgpermrole-force-finalize",
					Permissions:        []string{"CreateRepository"},
					AllowDataDeletion:  false, // Block deletion
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioOrganizationPermissionRole Force-Finalize: Creating role with allowDataDeletion=false")
			Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })

			fetched := &humiov1alpha1.HumioOrganizationPermissionRole{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetched)
				return fetched.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioOrganizationPermissionRoleStateExists))

			// Verify finalizer present
			Expect(fetched.GetFinalizers()).To(ContainElement(controller.HumioFinalizer))

			// Attempt deletion (will be blocked by allowDataDeletion=false)
			suite.UsingClusterBy(clusterKey.Name, "HumioOrganizationPermissionRole Force-Finalize: Triggering deletion (should block)")
			Expect(k8sClient.Delete(ctx, fetched)).Should(Succeed())

			// Verify resource stuck in deletion
			suite.UsingClusterBy(clusterKey.Name, "HumioOrganizationPermissionRole Force-Finalize: Verifying deletion is blocked")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetched)
				return err == nil && fetched.GetDeletionTimestamp() != nil
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			// Verify finalizer still present (blocked)
			Expect(fetched.GetFinalizers()).To(ContainElement(controller.HumioFinalizer))

			// Add force-finalize annotation
			suite.UsingClusterBy(clusterKey.Name, "HumioOrganizationPermissionRole Force-Finalize: Adding force-finalize annotation")
			Eventually(func() error {
				_ = k8sClient.Get(ctx, key, fetched)
				if fetched.Annotations == nil {
					fetched.Annotations = make(map[string]string)
				}
				fetched.Annotations[controller.ForceFinalizerAnnotation] = controller.ForceFinalizerAnnotationValue
				return k8sClient.Update(ctx, fetched)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			// Verify finalizer removed and resource deleted
			suite.UsingClusterBy(clusterKey.Name, "HumioOrganizationPermissionRole Force-Finalize: Verifying force-finalize removes finalizer")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetched)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue(), "Resource should be deleted after force-finalize")
		})
	})

	Context("HumioPackage - Force Finalize", Label("envtest", "dummy", "real"), func() {
		It("should force-finalize when annotation present", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humiopackage-force-finalize",
				Namespace: clusterKey.Namespace,
			}

			toCreate := &humiov1alpha1.HumioPackage{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioPackageSpec{
					ManagedClusterName: clusterKey.Name,
					PackageName:        "test/package",
					PackageVersion:     "1.0.0",
					PackageChecksum:    "sha256:0000000000000000000000000000000000000000000000000000000000000000",
					RegistryRef: humiov1alpha1.RegistryReference{
						Name: "test-registry",
					},
					PackageInstallTargets: []humiov1alpha1.PackageInstallTarget{
						{
							ViewNames: []string{testRepo.Spec.Name},
						},
					},
					Gitlab: &humiov1alpha1.GitlabPackageInfo{
						Package:   "test-package",
						AssetName: "test.tar.gz",
					},
					AllowDataDeletion: false, // Block deletion
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioPackage Force-Finalize: Creating package with allowDataDeletion=false")
			Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })

			fetched := &humiov1alpha1.HumioPackage{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetched)
				return fetched.Status.State
			}, testTimeout, suite.TestInterval).Should(Or(
				Equal(humiov1alpha1.HumioPackageStateExists),
				Equal(humiov1alpha1.HumioPackageStateNotFound),    // Package may not exist in LogScale, but test still valid
				Equal(humiov1alpha1.HumioPackageStateConfigError), // Package may fail to install, but test still valid
			))

			// Verify finalizer present
			Expect(fetched.GetFinalizers()).To(ContainElement(controller.HumioFinalizer))

			// Attempt deletion (will be blocked by allowDataDeletion=false if package exists)
			suite.UsingClusterBy(clusterKey.Name, "HumioPackage Force-Finalize: Triggering deletion (may block)")
			Expect(k8sClient.Delete(ctx, fetched)).Should(Succeed())

			// Verify resource stuck in deletion or waiting for cleanup
			suite.UsingClusterBy(clusterKey.Name, "HumioPackage Force-Finalize: Verifying resource in deletion")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetched)
				return err == nil && fetched.GetDeletionTimestamp() != nil
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			// Add force-finalize annotation
			suite.UsingClusterBy(clusterKey.Name, "HumioPackage Force-Finalize: Adding force-finalize annotation")
			Eventually(func() error {
				_ = k8sClient.Get(ctx, key, fetched)
				if fetched.Annotations == nil {
					fetched.Annotations = make(map[string]string)
				}
				fetched.Annotations[controller.ForceFinalizerAnnotation] = controller.ForceFinalizerAnnotationValue
				return k8sClient.Update(ctx, fetched)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			// Verify finalizer removed and resource deleted
			suite.UsingClusterBy(clusterKey.Name, "HumioPackage Force-Finalize: Verifying force-finalize removes finalizer")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetched)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue(), "Resource should be deleted after force-finalize")
		})
	})

	Context("HumioSystemPermissionRole - Force Finalize", Label("envtest", "dummy", "real"), func() {
		It("should force-finalize when annotation present", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humiosyspermrole-force-finalize",
				Namespace: clusterKey.Namespace,
			}

			toCreate := &humiov1alpha1.HumioSystemPermissionRole{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioSystemPermissionRoleSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               "syspermrole-force-finalize",
					Permissions:        []string{"ReadHealthCheck"},
					AllowDataDeletion:  false, // Block deletion
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioSystemPermissionRole Force-Finalize: Creating role with allowDataDeletion=false")
			Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })

			fetched := &humiov1alpha1.HumioSystemPermissionRole{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetched)
				return fetched.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioSystemPermissionRoleStateExists))

			// Verify finalizer present
			Expect(fetched.GetFinalizers()).To(ContainElement(controller.HumioFinalizer))

			// Attempt deletion (will be blocked by allowDataDeletion=false)
			suite.UsingClusterBy(clusterKey.Name, "HumioSystemPermissionRole Force-Finalize: Triggering deletion (should block)")
			Expect(k8sClient.Delete(ctx, fetched)).Should(Succeed())

			// Verify resource stuck in deletion
			suite.UsingClusterBy(clusterKey.Name, "HumioSystemPermissionRole Force-Finalize: Verifying deletion is blocked")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetched)
				return err == nil && fetched.GetDeletionTimestamp() != nil
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			// Verify finalizer still present (blocked)
			Expect(fetched.GetFinalizers()).To(ContainElement(controller.HumioFinalizer))

			// Add force-finalize annotation
			suite.UsingClusterBy(clusterKey.Name, "HumioSystemPermissionRole Force-Finalize: Adding force-finalize annotation")
			Eventually(func() error {
				_ = k8sClient.Get(ctx, key, fetched)
				if fetched.Annotations == nil {
					fetched.Annotations = make(map[string]string)
				}
				fetched.Annotations[controller.ForceFinalizerAnnotation] = controller.ForceFinalizerAnnotationValue
				return k8sClient.Update(ctx, fetched)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			// Verify finalizer removed and resource deleted
			suite.UsingClusterBy(clusterKey.Name, "HumioSystemPermissionRole Force-Finalize: Verifying force-finalize removes finalizer")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetched)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue(), "Resource should be deleted after force-finalize")
		})
	})

	Context("HumioUser - Force Finalize", Label("envtest", "dummy", "real"), func() {
		It("should force-finalize when annotation present", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humiouser-force-finalize",
				Namespace: clusterKey.Namespace,
			}

			toCreate := &humiov1alpha1.HumioUser{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioUserSpec{
					ManagedClusterName: clusterKey.Name,
					UserName:           "user-force-finalize",
					IsRoot:             helpers.BoolPtr(false),
					AllowDataDeletion:  false, // Block deletion
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioUser Force-Finalize: Creating user with allowDataDeletion=false")
			Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })

			fetched := &humiov1alpha1.HumioUser{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetched)
				return fetched.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioUserStateExists))

			// Verify finalizer present
			Expect(fetched.GetFinalizers()).To(ContainElement(controller.HumioFinalizer))

			// Attempt deletion (will be blocked by allowDataDeletion=false)
			suite.UsingClusterBy(clusterKey.Name, "HumioUser Force-Finalize: Triggering deletion (should block)")
			Expect(k8sClient.Delete(ctx, fetched)).Should(Succeed())

			// Verify resource stuck in deletion
			suite.UsingClusterBy(clusterKey.Name, "HumioUser Force-Finalize: Verifying deletion is blocked")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetched)
				return err == nil && fetched.GetDeletionTimestamp() != nil
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			// Verify finalizer still present (blocked)
			Expect(fetched.GetFinalizers()).To(ContainElement(controller.HumioFinalizer))

			// Add force-finalize annotation
			suite.UsingClusterBy(clusterKey.Name, "HumioUser Force-Finalize: Adding force-finalize annotation")
			Eventually(func() error {
				_ = k8sClient.Get(ctx, key, fetched)
				if fetched.Annotations == nil {
					fetched.Annotations = make(map[string]string)
				}
				fetched.Annotations[controller.ForceFinalizerAnnotation] = controller.ForceFinalizerAnnotationValue
				return k8sClient.Update(ctx, fetched)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			// Verify finalizer removed and resource deleted
			suite.UsingClusterBy(clusterKey.Name, "HumioUser Force-Finalize: Verifying force-finalize removes finalizer")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetched)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue(), "Resource should be deleted after force-finalize")
		})
	})

	Context("HumioViewPermissionRole - Force Finalize", Label("envtest", "dummy", "real"), func() {
		It("should force-finalize when annotation present", func() {
			ctx := context.Background()
			key := types.NamespacedName{
				Name:      "humioviewpermrole-force-finalize",
				Namespace: clusterKey.Namespace,
			}

			toCreate := &humiov1alpha1.HumioViewPermissionRole{
				ObjectMeta: metav1.ObjectMeta{
					Name:      key.Name,
					Namespace: key.Namespace,
				},
				Spec: humiov1alpha1.HumioViewPermissionRoleSpec{
					ManagedClusterName: clusterKey.Name,
					Name:               "viewpermrole-force-finalize",
					Permissions:        []string{"ReadAccess"},
					AllowDataDeletion:  false, // Block deletion
				},
			}

			suite.UsingClusterBy(clusterKey.Name, "HumioViewPermissionRole Force-Finalize: Creating role with allowDataDeletion=false")
			Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
			DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })

			fetched := &humiov1alpha1.HumioViewPermissionRole{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, key, fetched)
				return fetched.Status.State
			}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioViewPermissionRoleStateExists))

			// Verify finalizer present
			Expect(fetched.GetFinalizers()).To(ContainElement(controller.HumioFinalizer))

			// Attempt deletion (will be blocked by allowDataDeletion=false)
			suite.UsingClusterBy(clusterKey.Name, "HumioViewPermissionRole Force-Finalize: Triggering deletion (should block)")
			Expect(k8sClient.Delete(ctx, fetched)).Should(Succeed())

			// Verify resource stuck in deletion
			suite.UsingClusterBy(clusterKey.Name, "HumioViewPermissionRole Force-Finalize: Verifying deletion is blocked")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetched)
				return err == nil && fetched.GetDeletionTimestamp() != nil
			}, testTimeout, suite.TestInterval).Should(BeTrue())

			// Verify finalizer still present (blocked)
			Expect(fetched.GetFinalizers()).To(ContainElement(controller.HumioFinalizer))

			// Add force-finalize annotation
			suite.UsingClusterBy(clusterKey.Name, "HumioViewPermissionRole Force-Finalize: Adding force-finalize annotation")
			Eventually(func() error {
				_ = k8sClient.Get(ctx, key, fetched)
				if fetched.Annotations == nil {
					fetched.Annotations = make(map[string]string)
				}
				fetched.Annotations[controller.ForceFinalizerAnnotation] = controller.ForceFinalizerAnnotationValue
				return k8sClient.Update(ctx, fetched)
			}, testTimeout, suite.TestInterval).Should(Succeed())

			// Verify finalizer removed and resource deleted
			suite.UsingClusterBy(clusterKey.Name, "HumioViewPermissionRole Force-Finalize: Verifying force-finalize removes finalizer")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, key, fetched)
				return k8serrors.IsNotFound(err)
			}, testTimeout, suite.TestInterval).Should(BeTrue(), "Resource should be deleted after force-finalize")
		})
	})
})

type repositoryExpectation struct {
	Name                   string
	Description            *string
	RetentionDays          *float64
	IngestRetentionSizeGB  *float64
	StorageRetentionSizeGB *float64
	SpaceUsed              int64
	AutomaticSearch        bool
}
