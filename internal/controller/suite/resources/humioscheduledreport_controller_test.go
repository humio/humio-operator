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
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	humioapi "github.com/humio/humio-operator/internal/api"
	"github.com/humio/humio-operator/internal/api/humiographql"
	"github.com/humio/humio-operator/internal/controller/suite"
	"github.com/humio/humio-operator/internal/helpers"
	"github.com/humio/humio-operator/internal/humio"
)

const (
	scheduledReportDashboardID   = "dashboard-id-1"
	scheduledReportDashboardName = "Scheduled report dashboard"
)

// Scheduled reports need dashboards and a PDF render service, which the real LogScale test clusters do not have,
// so these tests only run against the mock client.
var _ = Describe("HumioScheduledReport Controller", Label("envtest", "dummy"), func() {
	var mockClient *humio.MockClientConfig

	BeforeEach(func() {
		humioClient.ClearHumioClientConnections(testRepoName)
		var ok bool
		mockClient, ok = humioClient.(*humio.MockClientConfig)
		if !ok {
			Skip("HumioScheduledReport tests require the mock client")
		}
		mockClient.AddDashboard(clusterKey.Name, testRepo.Spec.Name, scheduledReportDashboardID, scheduledReportDashboardName)
	})

	AfterEach(func() {
		humioClient.ClearHumioClientConnections(testRepoName)
	})

	It("should create, update, rename and delete a scheduled report", func() {
		ctx := context.Background()
		key := types.NamespacedName{Name: "hsr-crud", Namespace: clusterKey.Namespace}
		toCreate := newTestScheduledReport(key, "hsr-crud")

		suite.UsingClusterBy(clusterKey.Name, "HumioScheduledReport: Creating the scheduled report")
		Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
		DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })

		suite.UsingClusterBy(clusterKey.Name, "HumioScheduledReport: Verifying defaults are applied by the API server")
		Expect(toCreate.Spec.Schedule.TimeZone).To(Equal("UTC"))
		Expect(toCreate.Spec.Layout.PaperSize).To(Equal("A4"))
		Expect(toCreate.Spec.Layout.PaperOrientation).To(Equal("Landscape"))
		Expect(toCreate.Spec.Layout.PaperLayout).To(Equal("Grid"))
		Expect(toCreate.Spec.Layout.MaxNumberOfRows).To(Equal(50))
		Expect(toCreate.Spec.Layout.ShowDescription).To(Equal(helpers.BoolPtr(true)))

		fetched := waitForScheduledReportCondition(ctx, key, metav1.ConditionTrue, humiov1alpha1.ScheduledReportReasonReady)
		Expect(fetched.Status.ID).ToNot(BeEmpty())
		Expect(fetched.Status.LastSyncedViewName).To(Equal(testRepo.Spec.Name))
		Expect(fetched.GetFinalizers()).To(ContainElement("core.humio.com/finalizer"))
		createdID := fetched.Status.ID

		suite.UsingClusterBy(clusterKey.Name, "HumioScheduledReport: Verifying the scheduled report in LogScale")
		report := getScheduledReportFromLogScale(ctx, fetched)
		Expect(report.GetName()).To(Equal("hsr-crud"))
		Expect(report.GetDashboardId()).To(Equal(scheduledReportDashboardID))
		Expect(report.GetEnabled()).To(BeTrue())
		Expect(report.GetRecipients()).To(ConsistOf("reports@example.com"))
		Expect(report.GetIsPasswordDefined()).To(BeFalse())
		Expect(report.GetSchedule().StartDate).To(Equal(fetched.CreationTimestamp.UnixMilli()))
		Expect(report.GetLayout().PaperSize).To(Equal("A4"))

		suite.UsingClusterBy(clusterKey.Name, "HumioScheduledReport: Updating the scheduled report")
		updateTestScheduledReport(ctx, key, func(hsr *humiov1alpha1.HumioScheduledReport) {
			hsr.Spec.Description = "updated description"
			hsr.Spec.Enabled = false
			hsr.Spec.Recipients = []string{"a@example.com", "b@example.com"}
			hsr.Spec.Parameters = []humiov1alpha1.HumioScheduledReportParameter{{ID: "host", Value: "*"}}
			hsr.Spec.Layout.PaperSize = "Letter"
			hsr.Spec.Layout.ShowDescription = helpers.BoolPtr(false)
		})
		Eventually(func() *humiographql.ScheduledReportDetails {
			return getScheduledReportFromLogScale(ctx, getTestScheduledReport(ctx, key))
		}, testTimeout, suite.TestInterval).Should(SatisfyAll(
			HaveField("Description", "updated description"),
			HaveField("Enabled", false),
			HaveField("Recipients", ConsistOf("a@example.com", "b@example.com")),
			HaveField("Parameters", ConsistOf(humiographql.ScheduledReportDetailsParametersParameterValue{Id: "host", Value: "*"})),
			HaveField("Layout.PaperSize", "Letter"),
			HaveField("Layout.ShowDescription", Equal(helpers.BoolPtr(false))),
		))

		suite.UsingClusterBy(clusterKey.Name, "HumioScheduledReport: Renaming the scheduled report in place")
		updateTestScheduledReport(ctx, key, func(hsr *humiov1alpha1.HumioScheduledReport) {
			hsr.Spec.Name = "hsr-crud-renamed"
		})
		Eventually(func() string {
			return getScheduledReportFromLogScale(ctx, getTestScheduledReport(ctx, key)).GetName()
		}, testTimeout, suite.TestInterval).Should(Equal("hsr-crud-renamed"))
		fetched = getTestScheduledReport(ctx, key)
		Expect(fetched.Status.ID).To(Equal(createdID))
		Expect(getScheduledReportFromLogScale(ctx, fetched).GetId()).To(Equal(createdID))

		suite.UsingClusterBy(clusterKey.Name, "HumioScheduledReport: Deleting the scheduled report")
		Expect(k8sClient.Delete(ctx, fetched)).Should(Succeed())
		Eventually(func() bool {
			return k8serrors.IsNotFound(k8sClient.Get(ctx, key, &humiov1alpha1.HumioScheduledReport{}))
		}, testTimeout, suite.TestInterval).Should(BeTrue())
		_, err := humioClient.GetScheduledReport(ctx, testHumioHttpClient(), fetched)
		Expect(errors.As(err, &humioapi.EntityNotFound{})).To(BeTrue())
	})

	It("should reference a dashboard by id", func() {
		ctx := context.Background()
		key := types.NamespacedName{Name: "hsr-dashboard-id", Namespace: clusterKey.Namespace}
		toCreate := newTestScheduledReport(key, "hsr-dashboard-id")
		toCreate.Spec.DashboardName = ""
		toCreate.Spec.DashboardId = scheduledReportDashboardID

		Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
		DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })

		fetched := waitForScheduledReportCondition(ctx, key, metav1.ConditionTrue, humiov1alpha1.ScheduledReportReasonReady)
		Expect(getScheduledReportFromLogScale(ctx, fetched).GetDashboardId()).To(Equal(scheduledReportDashboardID))
	})

	It("should report a missing dashboard and recover once it exists", func() {
		ctx := context.Background()
		key := types.NamespacedName{Name: "hsr-missing-dashboard", Namespace: clusterKey.Namespace}
		toCreate := newTestScheduledReport(key, "hsr-missing-dashboard")
		toCreate.Spec.DashboardName = "Dashboard created later"

		suite.UsingClusterBy(clusterKey.Name, "HumioScheduledReport: Creating a scheduled report for a dashboard that does not exist")
		Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
		DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })
		fetched := waitForScheduledReportCondition(ctx, key, metav1.ConditionFalse, humiov1alpha1.ScheduledReportReasonDashboardNotFound)
		_, err := humioClient.GetScheduledReport(ctx, testHumioHttpClient(), fetched)
		Expect(errors.As(err, &humioapi.EntityNotFound{})).To(BeTrue())

		suite.UsingClusterBy(clusterKey.Name, "HumioScheduledReport: Creating the dashboard")
		mockClient.AddDashboard(clusterKey.Name, testRepo.Spec.Name, "dashboard-id-later", "Dashboard created later")
		fetched = waitForScheduledReportCondition(ctx, key, metav1.ConditionTrue, humiov1alpha1.ScheduledReportReasonReady)
		Expect(getScheduledReportFromLogScale(ctx, fetched).GetDashboardId()).To(Equal("dashboard-id-later"))
	})

	It("should reject an ambiguous dashboard name", func() {
		ctx := context.Background()
		mockClient.AddDashboard(clusterKey.Name, testRepo.Spec.Name, "dashboard-id-dup-1", "Duplicate dashboard")
		mockClient.AddDashboard(clusterKey.Name, testRepo.Spec.Name, "dashboard-id-dup-2", "Duplicate dashboard")
		key := types.NamespacedName{Name: "hsr-ambiguous-dashboard", Namespace: clusterKey.Namespace}
		toCreate := newTestScheduledReport(key, "hsr-ambiguous-dashboard")
		toCreate.Spec.DashboardName = "Duplicate dashboard"

		Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
		DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })
		fetched := waitForScheduledReportCondition(ctx, key, metav1.ConditionFalse, humiov1alpha1.ScheduledReportReasonConfigError)
		Expect(meta.FindStatusCondition(fetched.Status.Conditions, humiov1alpha1.ScheduledReportConditionTypeReady).Message).To(ContainSubstring("use dashboardId instead"))
	})

	It("should set, rotate and remove the password", func() {
		ctx := context.Background()
		key := types.NamespacedName{Name: "hsr-password", Namespace: clusterKey.Namespace}
		toCreate := newTestScheduledReport(key, "hsr-password")
		toCreate.Spec.PasswordSecretRef = &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: "hsr-password-secret"},
			Key:                  "password",
		}

		suite.UsingClusterBy(clusterKey.Name, "HumioScheduledReport: Creating the scheduled report before its password secret exists")
		Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
		DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })
		fetched := waitForScheduledReportCondition(ctx, key, metav1.ConditionFalse, humiov1alpha1.ScheduledReportReasonConfigError)
		Expect(meta.FindStatusCondition(fetched.Status.Conditions, humiov1alpha1.ScheduledReportConditionTypeReady).Message).To(ContainSubstring("password secret hsr-password-secret not found"))

		suite.UsingClusterBy(clusterKey.Name, "HumioScheduledReport: Creating the password secret")
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "hsr-password-secret", Namespace: key.Namespace},
			Data:       map[string][]byte{"password": []byte("first-password")},
		}
		Expect(k8sClient.Create(ctx, secret)).Should(Succeed())
		DeferCleanup(func() { cleanupK8sResource(k8sClient, secret, testTimeout) })
		fetched = waitForScheduledReportCondition(ctx, key, metav1.ConditionTrue, humiov1alpha1.ScheduledReportReasonReady)
		Expect(getScheduledReportFromLogScale(ctx, fetched).GetIsPasswordDefined()).To(BeTrue())
		firstVersion := fetched.Status.ObservedPasswordSecretVersion
		Expect(firstVersion).ToNot(BeEmpty())

		suite.UsingClusterBy(clusterKey.Name, "HumioScheduledReport: Rotating the password")
		Eventually(func() error {
			latest := &corev1.Secret{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(secret), latest); err != nil {
				return err
			}
			latest.Data["password"] = []byte("second-password")
			return k8sClient.Update(ctx, latest)
		}, testTimeout, suite.TestInterval).Should(Succeed())
		Eventually(func() string {
			return getTestScheduledReport(ctx, key).Status.ObservedPasswordSecretVersion
		}, testTimeout, suite.TestInterval).ShouldNot(Or(Equal(firstVersion), BeEmpty()))

		suite.UsingClusterBy(clusterKey.Name, "HumioScheduledReport: Removing the password")
		updateTestScheduledReport(ctx, key, func(hsr *humiov1alpha1.HumioScheduledReport) {
			hsr.Spec.PasswordSecretRef = nil
		})
		Eventually(func() bool {
			return getScheduledReportFromLogScale(ctx, getTestScheduledReport(ctx, key)).GetIsPasswordDefined()
		}, testTimeout, suite.TestInterval).Should(BeFalse())
		Eventually(func() string {
			return getTestScheduledReport(ctx, key).Status.ObservedPasswordSecretVersion
		}, testTimeout, suite.TestInterval).Should(BeEmpty())
	})

	It("should move the scheduled report when the view changes", func() {
		ctx := context.Background()
		otherRepo := &humiov1alpha1.HumioRepository{
			ObjectMeta: metav1.ObjectMeta{Name: "hsr-other-repo", Namespace: clusterKey.Namespace},
			Spec: humiov1alpha1.HumioRepositorySpec{
				ManagedClusterName: clusterKey.Name,
				Name:               "hsr-other-repo",
				AllowDataDeletion:  true,
			},
		}
		Expect(k8sClient.Create(ctx, otherRepo)).Should(Succeed())
		DeferCleanup(func() { cleanupK8sResource(k8sClient, otherRepo, testTimeout) })
		Eventually(func() string {
			fetchedRepo := &humiov1alpha1.HumioRepository{}
			_ = k8sClient.Get(ctx, client.ObjectKeyFromObject(otherRepo), fetchedRepo)
			return fetchedRepo.Status.State
		}, testTimeout, suite.TestInterval).Should(Equal(humiov1alpha1.HumioRepositoryStateExists))
		mockClient.AddDashboard(clusterKey.Name, otherRepo.Spec.Name, "dashboard-id-other-repo", scheduledReportDashboardName)

		key := types.NamespacedName{Name: "hsr-move", Namespace: clusterKey.Namespace}
		toCreate := newTestScheduledReport(key, "hsr-move")
		Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
		DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })
		original := waitForScheduledReportCondition(ctx, key, metav1.ConditionTrue, humiov1alpha1.ScheduledReportReasonReady)

		suite.UsingClusterBy(clusterKey.Name, "HumioScheduledReport: Changing the view")
		updateTestScheduledReport(ctx, key, func(hsr *humiov1alpha1.HumioScheduledReport) {
			hsr.Spec.ViewName = otherRepo.Spec.Name
		})
		Eventually(func() string {
			return getTestScheduledReport(ctx, key).Status.LastSyncedViewName
		}, testTimeout, suite.TestInterval).Should(Equal(otherRepo.Spec.Name))

		moved := getTestScheduledReport(ctx, key)
		Expect(moved.Status.ID).ToNot(Equal(original.Status.ID))
		Expect(getScheduledReportFromLogScale(ctx, moved).GetDashboardId()).To(Equal("dashboard-id-other-repo"))
		_, err := humioClient.GetScheduledReport(ctx, testHumioHttpClient(), original)
		Expect(errors.As(err, &humioapi.EntityNotFound{})).To(BeTrue())
	})

	It("should only delete the scheduled report from LogScale when allowDataDeletion is set", func() {
		ctx := context.Background()
		key := types.NamespacedName{Name: "hsr-no-deletion", Namespace: clusterKey.Namespace}
		toCreate := newTestScheduledReport(key, "hsr-no-deletion")
		toCreate.Spec.AllowDataDeletion = false

		Expect(k8sClient.Create(ctx, toCreate)).Should(Succeed())
		DeferCleanup(func() { cleanupK8sResource(k8sClient, toCreate, testTimeout) })
		fetched := waitForScheduledReportCondition(ctx, key, metav1.ConditionTrue, humiov1alpha1.ScheduledReportReasonReady)

		suite.UsingClusterBy(clusterKey.Name, "HumioScheduledReport: Deleting with allowDataDeletion=false is blocked")
		Expect(k8sClient.Delete(ctx, fetched)).Should(Succeed())
		Consistently(func() error {
			return k8sClient.Get(ctx, key, &humiov1alpha1.HumioScheduledReport{})
		}, suite.TestInterval*5, suite.TestInterval).Should(Succeed())
		getScheduledReportFromLogScale(ctx, fetched)

		suite.UsingClusterBy(clusterKey.Name, "HumioScheduledReport: Setting allowDataDeletion=true lets the deletion finish")
		updateTestScheduledReport(ctx, key, func(hsr *humiov1alpha1.HumioScheduledReport) {
			hsr.Spec.AllowDataDeletion = true
		})
		Eventually(func() bool {
			return k8serrors.IsNotFound(k8sClient.Get(ctx, key, &humiov1alpha1.HumioScheduledReport{}))
		}, testTimeout, suite.TestInterval).Should(BeTrue())
		_, err := humioClient.GetScheduledReport(ctx, testHumioHttpClient(), fetched)
		Expect(errors.As(err, &humioapi.EntityNotFound{})).To(BeTrue())
	})
})

func newTestScheduledReport(key types.NamespacedName, name string) *humiov1alpha1.HumioScheduledReport {
	return &humiov1alpha1.HumioScheduledReport{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
		Spec: humiov1alpha1.HumioScheduledReportSpec{
			ManagedClusterName: clusterKey.Name,
			Name:               name,
			ViewName:           testRepo.Spec.Name,
			Description:        "test report",
			Enabled:            true,
			DashboardName:      scheduledReportDashboardName,
			TimeIntervalFrom:   "24h",
			Schedule:           humiov1alpha1.HumioScheduledReportSchedule{CronExpression: "0 8 * * 1"},
			Recipients:         []string{"reports@example.com"},
			Labels:             []string{"test"},
			AllowDataDeletion:  true,
		},
	}
}

func getTestScheduledReport(ctx context.Context, key types.NamespacedName) *humiov1alpha1.HumioScheduledReport {
	hsr := &humiov1alpha1.HumioScheduledReport{}
	Expect(k8sClient.Get(ctx, key, hsr)).To(Succeed())
	return hsr
}

func updateTestScheduledReport(ctx context.Context, key types.NamespacedName, mutate func(*humiov1alpha1.HumioScheduledReport)) {
	Eventually(func() error {
		hsr := &humiov1alpha1.HumioScheduledReport{}
		if err := k8sClient.Get(ctx, key, hsr); err != nil {
			return err
		}
		mutate(hsr)
		return k8sClient.Update(ctx, hsr)
	}, testTimeout, suite.TestInterval).Should(Succeed())
}

func waitForScheduledReportCondition(ctx context.Context, key types.NamespacedName, status metav1.ConditionStatus, reason string) *humiov1alpha1.HumioScheduledReport {
	hsr := &humiov1alpha1.HumioScheduledReport{}
	Eventually(func() *metav1.Condition {
		if err := k8sClient.Get(ctx, key, hsr); err != nil {
			return nil
		}
		return meta.FindStatusCondition(hsr.Status.Conditions, humiov1alpha1.ScheduledReportConditionTypeReady)
	}, testTimeout, suite.TestInterval).Should(And(
		Not(BeNil()),
		HaveField("Status", status),
		HaveField("Reason", reason),
	))
	return hsr
}

func getScheduledReportFromLogScale(ctx context.Context, hsr *humiov1alpha1.HumioScheduledReport) *humiographql.ScheduledReportDetails {
	report, err := humioClient.GetScheduledReport(ctx, testHumioHttpClient(), hsr)
	Expect(err).ToNot(HaveOccurred())
	return report
}

func testHumioHttpClient() *humioapi.Client {
	return humioClient.GetHumioHttpClient(sharedCluster.Config(), reconcile.Request{NamespacedName: clusterKey})
}
