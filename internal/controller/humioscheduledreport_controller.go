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
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	humioapi "github.com/humio/humio-operator/internal/api"
	"github.com/humio/humio-operator/internal/api/humiographql"
	"github.com/humio/humio-operator/internal/helpers"
	"github.com/humio/humio-operator/internal/humio"
	"github.com/humio/humio-operator/internal/kubernetes"
	"k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// HumioScheduledReportReconciler reconciles a HumioScheduledReport object
type HumioScheduledReportReconciler struct {
	client.Client
	CommonConfig
	BaseLogger  logr.Logger
	Log         logr.Logger
	HumioClient humio.Client
	Namespace   string
}

// scheduledReportCondition is the Ready condition to set at the end of a reconcile
type scheduledReportCondition struct {
	status  metav1.ConditionStatus
	reason  string
	message string
}

// +kubebuilder:rbac:groups=core.humio.com,resources=humioscheduledreports,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=core.humio.com,resources=humioscheduledreports/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=core.humio.com,resources=humioscheduledreports/finalizers,verbs=update

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *HumioScheduledReportReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if r.Namespace != "" {
		if r.Namespace != req.Namespace {
			return reconcile.Result{}, nil
		}
	}

	r.Log = r.BaseLogger.WithValues("Request.Namespace", req.Namespace, "Request.Name", req.Name, "Request.Type", helpers.GetTypeName(r), "Reconcile.ID", kubernetes.RandomString())
	r.Log.Info("Reconciling HumioScheduledReport")

	hsr := &humiov1alpha1.HumioScheduledReport{}
	err := r.Get(ctx, req.NamespacedName, hsr)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			// Request object not found, could have been deleted after reconcile request.
			// Owned objects are automatically garbage collected. For additional cleanup logic use finalizers.
			// Return and don't requeue
			return reconcile.Result{}, nil
		}
		// Error reading the object - requeue the request.
		return reconcile.Result{}, err
	}

	r.Log = r.Log.WithValues("Request.UID", hsr.UID)

	cluster, err := helpers.NewCluster(ctx, r, hsr.Spec.ManagedClusterName, hsr.Spec.ExternalClusterName, hsr.Namespace, helpers.UseCertManager(), true, false)
	if hsr.GetDeletionTimestamp() != nil {
		// Checked before failing on the cluster config, so a missing cluster cannot block deletion
		if err != nil || cluster == nil || cluster.Config() == nil {
			if !helpers.ContainsElement(hsr.GetFinalizers(), HumioFinalizer) {
				return reconcile.Result{}, nil
			}
			// Only give up on cleanup when the cluster (or its secrets) is gone or finalizers are skipped.
			// Other errors can be transient, so retry instead of orphaning the report in LogScale.
			if ShouldSkipFinalizer(r.CommonConfig, hsr) || (err != nil && k8serrors.IsNotFound(err)) {
				r.Log.Info("Unable to obtain cluster config during deletion, removing finalizer without cleanup", "error", err)
				return r.removeFinalizer(ctx, hsr)
			}
			return reconcile.Result{RequeueAfter: 5 * time.Second}, r.logErrorAndReturn(err, "unable to obtain humio client config during deletion")
		}
		return r.finalize(ctx, r.HumioClient.GetHumioHttpClient(cluster.Config(), req), hsr)
	}
	if err != nil || cluster == nil || cluster.Config() == nil {
		setStatusErr := r.updateStatus(ctx, hsr, scheduledReportCondition{metav1.ConditionFalse, humiov1alpha1.ScheduledReportReasonConfigError, fmt.Sprintf("unable to obtain humio client config: %s", err)})
		if setStatusErr != nil {
			return reconcile.Result{}, r.logErrorAndReturn(setStatusErr, "unable to set scheduled report status")
		}
		return reconcile.Result{RequeueAfter: 5 * time.Second}, r.logErrorAndReturn(err, "unable to obtain humio client config")
	}
	humioHttpClient := r.HumioClient.GetHumioHttpClient(cluster.Config(), req)

	r.Log.Info("Checking if scheduled report requires finalizer")
	if !ShouldSkipFinalizer(r.CommonConfig, hsr) && !helpers.ContainsElement(hsr.GetFinalizers(), HumioFinalizer) {
		r.Log.Info("Finalizer not present, adding finalizer to scheduled report")
		hsr.SetFinalizers(append(hsr.GetFinalizers(), HumioFinalizer))
		if err := r.Update(ctx, hsr); err != nil {
			return reconcile.Result{}, err
		}
		return reconcile.Result{Requeue: true}, nil //nolint:staticcheck // SA1019: Requeue is deprecated; migration to RequeueAfter tracked as follow-up
	}

	result, condition, err := r.reconcileHumioScheduledReport(ctx, humioHttpClient, hsr)
	if setStatusErr := r.updateStatus(ctx, hsr, condition); setStatusErr != nil {
		if err == nil {
			return reconcile.Result{}, r.logErrorAndReturn(setStatusErr, "unable to set scheduled report status")
		}
		r.Log.Error(setStatusErr, "unable to set scheduled report status")
	}
	return result, err
}

// reconcileHumioScheduledReport makes the scheduled report in LogScale match the spec. It updates the ID, view,
// password version and execution information in hsr.Status in memory and returns the Ready condition; the caller
// persists both.
func (r *HumioScheduledReportReconciler) reconcileHumioScheduledReport(ctx context.Context, client *humioapi.Client, hsr *humiov1alpha1.HumioScheduledReport) (reconcile.Result, scheduledReportCondition, error) {
	enabled, err := r.HumioClient.IsScheduledReportEnabled(ctx, client)
	if err != nil {
		// isScheduledReportEnabled is a short-term field and may not exist in every LogScale version.
		// Carry on, as the create or update calls report a clear error if the feature is unavailable.
		r.Log.Error(err, "unable to check if scheduled reports are enabled, continuing")
	} else if !enabled {
		r.Log.Info("scheduled reports are not enabled on the LogScale cluster")
		return reconcile.Result{RequeueAfter: r.RequeuePeriod},
			scheduledReportCondition{metav1.ConditionFalse, humiov1alpha1.ScheduledReportReasonFeatureNotEnabled, "Scheduled reports are not enabled on the LogScale cluster. This requires ENABLE_SCHEDULED_REPORT and a PDF render service"},
			nil
	}

	if hsr.Status.LastSyncedViewName != "" && hsr.Status.LastSyncedViewName != hsr.Spec.ViewName {
		r.Log.Info("view name changed, deleting scheduled report from the previous view",
			"previousViewName", hsr.Status.LastSyncedViewName, "viewName", hsr.Spec.ViewName)
		previous := hsr.DeepCopy()
		previous.Spec.ViewName = hsr.Status.LastSyncedViewName
		if err := r.HumioClient.DeleteScheduledReport(ctx, client, previous); err != nil && !errors.As(err, &humioapi.EntityNotFound{}) {
			return reconcile.Result{}, configErrorCondition("unable to delete scheduled report from previous view", err),
				r.logErrorAndReturn(err, "unable to delete scheduled report from previous view")
		}
		hsr.Status.ID = ""
		hsr.Status.LastSyncedViewName = ""
		hsr.Status.ObservedPasswordSecretVersion = ""
	}

	dashboardID, err := r.HumioClient.GetDashboardID(ctx, client, hsr)
	if err != nil {
		if errors.As(err, &humioapi.EntityNotFound{}) {
			r.Log.Info("dashboard not found", "dashboardName", hsr.Spec.DashboardName, "dashboardId", hsr.Spec.DashboardId)
			return reconcile.Result{RequeueAfter: r.RequeuePeriod},
				scheduledReportCondition{metav1.ConditionFalse, humiov1alpha1.ScheduledReportReasonDashboardNotFound, err.Error()},
				nil
		}
		return reconcile.Result{}, configErrorCondition("unable to resolve dashboard", err),
			r.logErrorAndReturn(err, "unable to resolve dashboard")
	}

	password, passwordVersion, err := r.getPassword(ctx, hsr)
	if err != nil {
		return reconcile.Result{}, configErrorCondition("unable to get password", err),
			r.logErrorAndReturn(err, "unable to get password")
	}

	r.Log.Info("Checking if scheduled report needs to be created")
	curScheduledReport, err := r.HumioClient.GetScheduledReport(ctx, client, hsr)
	if err != nil {
		if !errors.As(err, &humioapi.EntityNotFound{}) {
			return reconcile.Result{}, scheduledReportCondition{metav1.ConditionUnknown, humiov1alpha1.ScheduledReportReasonConfigError, fmt.Sprintf("unable to get scheduled report: %s", err)},
				r.logErrorAndReturn(err, "could not check if scheduled report exists")
		}
		r.Log.Info("ScheduledReport doesn't exist. Now adding scheduled report")
		created, addErr := r.HumioClient.AddScheduledReport(ctx, client, hsr, dashboardID, password)
		if addErr != nil {
			return reconcile.Result{}, configErrorCondition("could not create scheduled report", addErr),
				r.logErrorAndReturn(addErr, "could not create scheduled report")
		}
		r.Log.Info("Created scheduled report", "ScheduledReport", hsr.Spec.Name, "ID", created.GetId())
		hsr.Status.ObservedPasswordSecretVersion = passwordVersion
		setScheduledReportStatusFromDetails(hsr, created)
		return reconcile.Result{RequeueAfter: r.RequeuePeriod},
			scheduledReportCondition{metav1.ConditionTrue, humiov1alpha1.ScheduledReportReasonReady, "Scheduled report is ready"},
			nil
	}

	r.Log.Info("Checking if scheduled report needs to be updated")
	desired := humio.ScheduledReportDetailsFromSpec(hsr, dashboardID)
	asExpected, diffKeysAndValues := scheduledReportAlreadyAsExpected(desired, *curScheduledReport)
	passwordToSend := passwordUpdate(password, passwordVersion, hsr.Status.ObservedPasswordSecretVersion, curScheduledReport.GetIsPasswordDefined())
	if passwordToSend != nil {
		// Never log the password itself
		diffKeysAndValues["password"] = "changed"
	}
	if !asExpected || passwordToSend != nil {
		r.Log.Info("information differs, triggering update", "diff", diffKeysAndValues)
		updated, updateErr := r.HumioClient.UpdateScheduledReport(ctx, client, hsr, curScheduledReport, dashboardID, passwordToSend)
		if updateErr != nil {
			return reconcile.Result{}, configErrorCondition("could not update scheduled report", updateErr),
				r.logErrorAndReturn(updateErr, "could not update scheduled report")
		}
		r.Log.Info("Updated scheduled report", "ScheduledReport", hsr.Spec.Name)
		curScheduledReport = updated
	}
	if passwordToSend != nil || password == nil {
		hsr.Status.ObservedPasswordSecretVersion = passwordVersion
	}
	setScheduledReportStatusFromDetails(hsr, curScheduledReport)

	r.Log.Info("done reconciling, will requeue", "requeuePeriod", r.RequeuePeriod.String())
	return reconcile.Result{RequeueAfter: r.RequeuePeriod},
		scheduledReportCondition{metav1.ConditionTrue, humiov1alpha1.ScheduledReportReasonReady, "Scheduled report is ready"},
		nil
}

func (r *HumioScheduledReportReconciler) finalize(ctx context.Context, client *humioapi.Client, hsr *humiov1alpha1.HumioScheduledReport) (reconcile.Result, error) {
	r.Log.Info("ScheduledReport marked to be deleted")
	if !helpers.ContainsElement(hsr.GetFinalizers(), HumioFinalizer) {
		return reconcile.Result{}, nil
	}

	if ShouldSkipFinalizer(r.CommonConfig, hsr) {
		r.Log.Info("Finalizer skip triggered, removing finalizer without cleanup")
		return r.removeFinalizer(ctx, hsr)
	}

	// The view may have been changed in the spec before the move was reconciled, so the report can still be in the
	// last synced view
	target := hsr
	if hsr.Status.LastSyncedViewName != "" && hsr.Status.LastSyncedViewName != hsr.Spec.ViewName {
		target = hsr.DeepCopy()
		target.Spec.ViewName = hsr.Status.LastSyncedViewName
	}

	_, err := r.HumioClient.GetScheduledReport(ctx, client, target)
	if errors.As(err, &humioapi.EntityNotFound{}) {
		return r.removeFinalizer(ctx, hsr)
	}
	if err != nil {
		return reconcile.Result{}, r.logErrorAndReturn(err, "could not check if scheduled report exists")
	}

	// Run finalization logic for humioFinalizer. If the
	// finalization logic fails, don't remove the finalizer so
	// that we can retry during the next reconciliation.
	if !hsr.Spec.AllowDataDeletion {
		err := fmt.Errorf("scheduled report deletion not enabled. Set spec.allowDataDeletion to true to allow deletion")
		return reconcile.Result{}, r.logErrorAndReturn(err, "Delete scheduled report blocked")
	}

	r.Log.Info("Proceeding with scheduled report deletion",
		"allowDataDeletion", hsr.Spec.AllowDataDeletion,
		"reportName", hsr.Spec.Name,
		"viewName", target.Spec.ViewName,
		"namespace", hsr.Namespace,
		"deletionTimestamp", hsr.GetDeletionTimestamp(),
	)
	if err := r.HumioClient.DeleteScheduledReport(ctx, client, target); err != nil {
		return reconcile.Result{}, r.logErrorAndReturn(err, "Delete scheduled report returned error")
	}

	r.Log.Info("Successfully deleted scheduled report", "reportName", hsr.Spec.Name)
	// If no error was detected, we need to requeue so that we can remove the finalizer
	return reconcile.Result{Requeue: true}, nil //nolint:staticcheck // SA1019: Requeue is deprecated; migration to RequeueAfter tracked as follow-up
}

func (r *HumioScheduledReportReconciler) removeFinalizer(ctx context.Context, hsr *humiov1alpha1.HumioScheduledReport) (reconcile.Result, error) {
	hsr.SetFinalizers(helpers.RemoveElement(hsr.GetFinalizers(), HumioFinalizer))
	if err := r.Update(ctx, hsr); err != nil {
		return reconcile.Result{}, err
	}
	r.Log.Info("Finalizer removed successfully")
	return reconcile.Result{Requeue: true}, nil //nolint:staticcheck // SA1019: Requeue is deprecated; migration to RequeueAfter tracked as follow-up
}

// getPassword returns the password referenced by spec.passwordSecretRef, and a version identifying the secret
// contents. LogScale never returns the password, so the version is how a rotated secret is detected.
// Both are empty when no password is configured.
func (r *HumioScheduledReportReconciler) getPassword(ctx context.Context, hsr *humiov1alpha1.HumioScheduledReport) (*string, string, error) {
	ref := hsr.Spec.PasswordSecretRef
	if ref == nil {
		return nil, "", nil
	}
	secret, err := kubernetes.GetSecret(ctx, r, ref.Name, hsr.Namespace)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil, "", fmt.Errorf("password secret %s not found", ref.Name)
		}
		return nil, "", fmt.Errorf("unable to get password secret %s: %w", ref.Name, err)
	}
	value, found := secret.Data[ref.Key]
	if !found {
		return nil, "", fmt.Errorf("key %s not found in password secret %s", ref.Key, ref.Name)
	}
	if len(value) == 0 {
		return nil, "", fmt.Errorf("key %s in password secret %s is empty", ref.Key, ref.Name)
	}
	return helpers.StringPtr(string(value)), fmt.Sprintf("%s/%s/%s", secret.UID, secret.ResourceVersion, ref.Key), nil
}

// passwordUpdate returns the password to send in an update, or nil to leave the password in LogScale unchanged.
// An empty string removes the password.
func passwordUpdate(password *string, version, observedVersion string, isPasswordDefined bool) *string {
	if password == nil {
		if isPasswordDefined {
			return helpers.StringPtr("")
		}
		return nil
	}
	if !isPasswordDefined || version != observedVersion {
		return password
	}
	return nil
}

// setScheduledReportStatusFromDetails records the LogScale state of the scheduled report in hsr.Status
func setScheduledReportStatusFromDetails(hsr *humiov1alpha1.HumioScheduledReport, details *humiographql.ScheduledReportDetails) {
	hsr.Status.ID = details.GetId()
	hsr.Status.LastSyncedViewName = hsr.Spec.ViewName
	hsr.Status.LastExecutionStatus = details.GetStatus()
	hsr.Status.LastExecutionTime = timeFromEpochMillis(details.GetTimeOfLastReportExecution())
	hsr.Status.NextExecutionTime = timeFromEpochMillis(details.GetTimeOfNextPlannedReportExecution())
	hsr.Status.LastExecutionErrors = details.GetLastExecutionErrors()
	hsr.Status.LastExecutionWarnings = details.GetLastExecutionWarnings()
}

// timeFromEpochMillis converts a LogScale timestamp. It is truncated to seconds, the precision metav1.Time is
// stored with, so unchanged values compare equal to what is already in the status.
func timeFromEpochMillis(millis *int64) *metav1.Time {
	if millis == nil {
		return nil
	}
	t := metav1.NewTime(time.UnixMilli(*millis).Truncate(time.Second))
	return &t
}

func configErrorCondition(msg string, err error) scheduledReportCondition {
	return scheduledReportCondition{metav1.ConditionFalse, humiov1alpha1.ScheduledReportReasonConfigError, fmt.Sprintf("%s: %s", msg, err)}
}

// updateStatus writes the status fields set on hsr during reconcile together with the Ready condition. The status is
// only written when it changed, to avoid an update on every requeue.
func (r *HumioScheduledReportReconciler) updateStatus(ctx context.Context, hsr *humiov1alpha1.HumioScheduledReport, condition scheduledReportCondition) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest := &humiov1alpha1.HumioScheduledReport{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(hsr), latest); err != nil {
			return err
		}
		before := latest.Status.DeepCopy()

		conditions := latest.Status.Conditions
		latest.Status = *hsr.Status.DeepCopy()
		latest.Status.Conditions = conditions
		meta.SetStatusCondition(&latest.Status.Conditions, metav1.Condition{
			Type:               humiov1alpha1.ScheduledReportConditionTypeReady,
			Status:             condition.status,
			ObservedGeneration: latest.Generation,
			LastTransitionTime: metav1.Now(),
			Reason:             condition.reason,
			Message:            condition.message,
		})

		if equality.Semantic.DeepEqual(before, &latest.Status) {
			return nil
		}
		return r.Status().Update(ctx, latest)
	})
}

// SetupWithManager sets up the controller with the Manager.
func (r *HumioScheduledReportReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&humiov1alpha1.HumioScheduledReport{}).
		Named("humioscheduledreport").
		Complete(r)
}

func (r *HumioScheduledReportReconciler) logErrorAndReturn(err error, msg string) error {
	r.Log.Error(err, msg)
	return fmt.Errorf("%s: %w", msg, err)
}

// scheduledReportAlreadyAsExpected compares the desired scheduled report with the one from GraphQL. It returns a
// boolean indicating if the details from GraphQL already match the desired state of the custom resource.
// If they do not match, a map is returned with details on what the diff is. The password is not compared, as
// LogScale does not return it.
func scheduledReportAlreadyAsExpected(desired, fromGraphQL humiographql.ScheduledReportDetails) (bool, map[string]string) {
	keyValues := map[string]string{}

	if diff := cmp.Diff(fromGraphQL.GetName(), desired.GetName()); diff != "" {
		keyValues["name"] = diff
	}
	if diff := cmp.Diff(fromGraphQL.GetDescription(), desired.GetDescription()); diff != "" {
		keyValues["description"] = diff
	}
	if diff := cmp.Diff(fromGraphQL.GetEnabled(), desired.GetEnabled()); diff != "" {
		keyValues["enabled"] = diff
	}
	if diff := cmp.Diff(fromGraphQL.GetDashboardId(), desired.GetDashboardId()); diff != "" {
		keyValues["dashboardId"] = diff
	}
	if diff := cmp.Diff(stringValue(fromGraphQL.GetTimeIntervalStart()), stringValue(desired.GetTimeIntervalStart())); diff != "" {
		keyValues["timeIntervalFrom"] = diff
	}
	if diff := cmp.Diff(fromGraphQL.GetSchedule(), desired.GetSchedule()); diff != "" {
		keyValues["schedule"] = diff
	}
	if diff := cmp.Diff(sortedStrings(fromGraphQL.GetRecipients()), sortedStrings(desired.GetRecipients()), cmpopts.EquateEmpty()); diff != "" {
		keyValues["recipients"] = diff
	}
	if diff := cmp.Diff(sortedStrings(fromGraphQL.GetLabels()), sortedStrings(desired.GetLabels()), cmpopts.EquateEmpty()); diff != "" {
		keyValues["labels"] = diff
	}
	if diff := cmp.Diff(sortedParameters(fromGraphQL.GetParameters()), sortedParameters(desired.GetParameters()), cmpopts.EquateEmpty()); diff != "" {
		keyValues["parameters"] = diff
	}
	if diff := cmp.Diff(normalizedLayout(fromGraphQL.GetLayout()), normalizedLayout(desired.GetLayout())); diff != "" {
		keyValues["layout"] = diff
	}

	return len(keyValues) == 0, keyValues
}

func stringValue(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func sortedStrings(values []string) []string {
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	return sorted
}

func sortedParameters(parameters []humiographql.ScheduledReportDetailsParametersParameterValue) []humiographql.ScheduledReportDetailsParametersParameterValue {
	sorted := slices.Clone(parameters)
	slices.SortFunc(sorted, func(a, b humiographql.ScheduledReportDetailsParametersParameterValue) int {
		return strings.Compare(a.Id, b.Id)
	})
	return sorted
}

// normalizedLayout treats an unset showDescription as false, as LogScale may return null for it
func normalizedLayout(layout humiographql.ScheduledReportDetailsLayoutScheduledReportLayout) humiographql.ScheduledReportDetailsLayoutScheduledReportLayout {
	layout.ShowDescription = helpers.BoolPtr(layout.ShowDescription != nil && *layout.ShowDescription)
	return layout
}
