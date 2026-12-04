package controller

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr"
	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	humioapi "github.com/humio/humio-operator/internal/api"
	"github.com/humio/humio-operator/internal/api/humiographql"
	"github.com/humio/humio-operator/internal/helpers"
	"github.com/humio/humio-operator/internal/humio"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func testScheduledReportDetails() humiographql.ScheduledReportDetails {
	return humiographql.ScheduledReportDetails{
		Id:                "report-id",
		Name:              "report",
		Description:       "description",
		Enabled:           true,
		DashboardId:       "dashboard-id",
		TimeIntervalStart: helpers.StringPtr("24h"),
		Labels:            []string{"b", "a"},
		Recipients:        []string{"b@example.com", "a@example.com"},
		Schedule: humiographql.ScheduledReportDetailsSchedule{
			CronExpression: "0 8 * * 1",
			TimeZone:       "UTC",
			StartDate:      1767225600000,
		},
		Parameters: []humiographql.ScheduledReportDetailsParametersParameterValue{{Id: "b", Value: "2"}, {Id: "a", Value: "1"}},
		Layout: humiographql.ScheduledReportDetailsLayoutScheduledReportLayout{
			PaperSize:        "A4",
			PaperOrientation: "Landscape",
			PaperLayout:      "Grid",
			ShowDescription:  helpers.BoolPtr(false),
			MaxNumberOfRows:  50,
		},
	}
}

func TestScheduledReportAlreadyAsExpected(t *testing.T) {
	tests := []struct {
		name     string
		mutate   func(*humiographql.ScheduledReportDetails)
		wantDiff string
	}{
		{name: "identical", mutate: func(*humiographql.ScheduledReportDetails) {}},
		{name: "fields owned by LogScale are ignored", mutate: func(d *humiographql.ScheduledReportDetails) {
			d.Id = "other-id"
			d.Status = "Failed"
			d.IsPasswordDefined = true
			d.TimeOfNextPlannedReportExecution = helpers.Int64Ptr(1)
			d.LastExecutionErrors = []string{"error"}
		}},
		{name: "list order is ignored", mutate: func(d *humiographql.ScheduledReportDetails) {
			d.Labels = []string{"a", "b"}
			d.Recipients = []string{"a@example.com", "b@example.com"}
			d.Parameters = []humiographql.ScheduledReportDetailsParametersParameterValue{{Id: "a", Value: "1"}, {Id: "b", Value: "2"}}
		}},
		{name: "null showDescription equals false", mutate: func(d *humiographql.ScheduledReportDetails) {
			d.Layout.ShowDescription = nil
		}},
		{name: "name", mutate: func(d *humiographql.ScheduledReportDetails) { d.Name = "old" }, wantDiff: "name"},
		{name: "description", mutate: func(d *humiographql.ScheduledReportDetails) { d.Description = "old" }, wantDiff: "description"},
		{name: "enabled", mutate: func(d *humiographql.ScheduledReportDetails) { d.Enabled = false }, wantDiff: "enabled"},
		{name: "dashboard", mutate: func(d *humiographql.ScheduledReportDetails) { d.DashboardId = "old" }, wantDiff: "dashboardId"},
		{name: "time interval", mutate: func(d *humiographql.ScheduledReportDetails) { d.TimeIntervalStart = nil }, wantDiff: "timeIntervalFrom"},
		{name: "schedule end date", mutate: func(d *humiographql.ScheduledReportDetails) { d.Schedule.EndDate = helpers.Int64Ptr(1) }, wantDiff: "schedule"},
		{name: "recipients", mutate: func(d *humiographql.ScheduledReportDetails) { d.Recipients = []string{"a@example.com"} }, wantDiff: "recipients"},
		{name: "labels", mutate: func(d *humiographql.ScheduledReportDetails) { d.Labels = nil }, wantDiff: "labels"},
		{name: "parameter value", mutate: func(d *humiographql.ScheduledReportDetails) { d.Parameters[0].Value = "old" }, wantDiff: "parameters"},
		{name: "layout", mutate: func(d *humiographql.ScheduledReportDetails) { d.Layout.ShowDescription = helpers.BoolPtr(true) }, wantDiff: "layout"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			desired := testScheduledReportDetails()
			fromGraphQL := testScheduledReportDetails()
			tt.mutate(&fromGraphQL)

			equal, diff := scheduledReportAlreadyAsExpected(desired, fromGraphQL)

			if tt.wantDiff == "" {
				if !equal || len(diff) != 0 {
					t.Errorf("expected no diff, got %v", diff)
				}
				return
			}
			if equal || len(diff) != 1 {
				t.Errorf("expected only a %s diff, got %v", tt.wantDiff, diff)
			}
			if _, found := diff[tt.wantDiff]; !found {
				t.Errorf("expected a %s diff, got %v", tt.wantDiff, diff)
			}
		})
	}
}

func TestScheduledReportAlreadyAsExpected_EmptyListsEqualNil(t *testing.T) {
	desired := testScheduledReportDetails()
	desired.Labels = []string{}
	desired.Parameters = []humiographql.ScheduledReportDetailsParametersParameterValue{}
	fromGraphQL := testScheduledReportDetails()
	fromGraphQL.Labels = nil
	fromGraphQL.Parameters = nil

	if equal, diff := scheduledReportAlreadyAsExpected(desired, fromGraphQL); !equal {
		t.Errorf("expected empty and nil lists to be equal, got %v", diff)
	}
}

func TestPasswordUpdate(t *testing.T) {
	password := helpers.StringPtr("secret")
	tests := []struct {
		name              string
		password          *string
		version           string
		observedVersion   string
		isPasswordDefined bool
		want              *string
	}{
		{name: "no password configured or defined", want: nil},
		{name: "password removed from spec", isPasswordDefined: true, want: helpers.StringPtr("")},
		{name: "password not yet in LogScale", password: password, version: "v1", observedVersion: "v1", want: password},
		{name: "password secret changed", password: password, version: "v2", observedVersion: "v1", isPasswordDefined: true, want: password},
		{name: "password unchanged", password: password, version: "v1", observedVersion: "v1", isPasswordDefined: true, want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := passwordUpdate(tt.password, tt.version, tt.observedVersion, tt.isPasswordDefined)
			if (got == nil) != (tt.want == nil) || (got != nil && *got != *tt.want) {
				t.Errorf("passwordUpdate() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestTimeFromEpochMillis(t *testing.T) {
	if got := timeFromEpochMillis(nil); got != nil {
		t.Errorf("timeFromEpochMillis(nil) = %v, want nil", got)
	}
	millis := time.Date(2026, 1, 2, 3, 4, 5, 678_000_000, time.UTC).UnixMilli()
	got := timeFromEpochMillis(&millis)
	want := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if got == nil || !got.Time.Equal(want) {
		t.Errorf("timeFromEpochMillis() = %v, want %v", got, want)
	}
}

func newScheduledReportForDeletion(viewName, lastSyncedViewName string) *humiov1alpha1.HumioScheduledReport {
	now := metav1.Now()
	return &humiov1alpha1.HumioScheduledReport{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "report",
			Namespace:         "default",
			Finalizers:        []string{HumioFinalizer},
			DeletionTimestamp: &now,
		},
		Spec: humiov1alpha1.HumioScheduledReportSpec{
			ManagedClusterName: "cluster",
			Name:               "report",
			ViewName:           viewName,
			DashboardId:        "dashboard-id",
			AllowDataDeletion:  true,
		},
		Status: humiov1alpha1.HumioScheduledReportStatus{LastSyncedViewName: lastSyncedViewName},
	}
}

func newScheduledReportReconciler(t *testing.T, hsr *humiov1alpha1.HumioScheduledReport, humioClient humio.Client) *HumioScheduledReportReconciler {
	t.Helper()
	return &HumioScheduledReportReconciler{
		Client:       fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithObjects(hsr).Build(),
		CommonConfig: CommonConfig{RequeuePeriod: time.Second, EnableFinalizers: boolPtr(true)},
		BaseLogger:   logr.Discard(),
		Log:          logr.Discard(),
		HumioClient:  humioClient,
	}
}

func TestFinalize_DeletesReportFromLastSyncedViewWhenViewChanged(t *testing.T) {
	ctx := context.Background()
	humioClient := humio.NewMockClient()
	for _, view := range []string{"old-view", "new-view"} {
		if err := humioClient.AddRepository(ctx, nil, &humiov1alpha1.HumioRepository{
			Spec: humiov1alpha1.HumioRepositorySpec{ManagedClusterName: "cluster", Name: view},
		}); err != nil {
			t.Fatalf("unable to add repository: %v", err)
		}
	}

	inOldView := newScheduledReportForDeletion("old-view", "")
	created, err := humioClient.AddScheduledReport(ctx, nil, inOldView, "dashboard-id", nil)
	if err != nil {
		t.Fatalf("unable to add scheduled report: %v", err)
	}

	hsr := newScheduledReportForDeletion("new-view", "old-view")
	hsr.Status.ID = created.GetId()
	r := newScheduledReportReconciler(t, hsr, humioClient)

	if _, err := r.finalize(ctx, nil, hsr); err != nil {
		t.Fatalf("finalize returned error: %v", err)
	}

	inOldView.Status.ID = created.GetId()
	if _, err := humioClient.GetScheduledReport(ctx, nil, inOldView); !errors.As(err, &humioapi.EntityNotFound{}) {
		t.Fatalf("expected scheduled report to be deleted from old view, got err: %v", err)
	}
}

func TestReconcile_DeletionRemovesFinalizerWhenClusterNotFound(t *testing.T) {
	ctx := context.Background()
	hsr := newScheduledReportForDeletion("view", "view")
	r := newScheduledReportReconciler(t, hsr, humio.NewMockClient())

	// No HumioCluster named "cluster" exists, so the cluster config cannot be obtained
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(hsr)}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("Reconcile returned error: %v", err)
	}

	got := &humiov1alpha1.HumioScheduledReport{}
	err := r.Get(ctx, req.NamespacedName, got)
	if err == nil && helpers.ContainsElement(got.GetFinalizers(), HumioFinalizer) {
		t.Fatal("expected finalizer to be removed when the cluster config is unavailable during deletion")
	}
	if err != nil && !k8serrors.IsNotFound(err) {
		t.Fatalf("unexpected error getting scheduled report: %v", err)
	}
}

func TestReconcile_DeletionKeepsFinalizerOnTransientClusterConfigError(t *testing.T) {
	ctx := context.Background()
	hsr := newScheduledReportForDeletion("view", "view")
	r := newScheduledReportReconciler(t, hsr, humio.NewMockClient())
	r.Client = failingClusterGetClient(t, hsr)

	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(hsr)}
	if _, err := r.Reconcile(ctx, req); err == nil {
		t.Fatal("expected an error so the deletion is retried")
	}

	got := &humiov1alpha1.HumioScheduledReport{}
	if err := r.Get(ctx, req.NamespacedName, got); err != nil {
		t.Fatalf("unexpected error getting scheduled report: %v", err)
	}
	if !helpers.ContainsElement(got.GetFinalizers(), HumioFinalizer) {
		t.Fatal("expected finalizer to be kept so cleanup can be retried")
	}
}

func TestReconcile_DeletionRemovesFinalizerOnTransientErrorWhenFinalizersSkipped(t *testing.T) {
	ctx := context.Background()
	hsr := newScheduledReportForDeletion("view", "view")
	r := newScheduledReportReconciler(t, hsr, humio.NewMockClient())
	r.EnableFinalizers = boolPtr(false)
	r.Client = failingClusterGetClient(t, hsr)

	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(hsr)}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("Reconcile returned error: %v", err)
	}

	got := &humiov1alpha1.HumioScheduledReport{}
	err := r.Get(ctx, req.NamespacedName, got)
	if err == nil && helpers.ContainsElement(got.GetFinalizers(), HumioFinalizer) {
		t.Fatal("expected finalizer to be removed when finalizers are skipped")
	}
}

func failingClusterGetClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*humiov1alpha1.HumioCluster); ok {
				return fmt.Errorf("transient api server error")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}).Build()
}
