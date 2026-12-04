package humio

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	humioapi "github.com/humio/humio-operator/internal/api"
	"github.com/humio/humio-operator/internal/api/humiographql"
	"github.com/humio/humio-operator/internal/helpers"
)

var (
	testScheduledReportCreated = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	testScheduledReportStart   = time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	testScheduledReportEnd     = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
)

func testScheduledReport() *humiov1alpha1.HumioScheduledReport {
	return &humiov1alpha1.HumioScheduledReport{
		ObjectMeta: metav1.ObjectMeta{CreationTimestamp: metav1.NewTime(testScheduledReportCreated)},
		Spec: humiov1alpha1.HumioScheduledReportSpec{
			Name:          "report",
			ViewName:      "view",
			Description:   "description",
			Enabled:       true,
			DashboardName: "dashboard",
			Schedule:      humiov1alpha1.HumioScheduledReportSchedule{CronExpression: "0 8 * * 1"},
			Recipients:    []string{"a@example.com"},
		},
	}
}

func TestScheduledReportDetailsFromSpec(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*humiov1alpha1.HumioScheduledReport)
		want   humiographql.ScheduledReportDetails
	}{
		{
			name:   "defaults are applied when fields are unset",
			mutate: func(*humiov1alpha1.HumioScheduledReport) {},
			want: humiographql.ScheduledReportDetails{
				Name:        "report",
				Description: "description",
				Enabled:     true,
				DashboardId: "dashboard-id",
				Labels:      []string{},
				Recipients:  []string{"a@example.com"},
				Schedule: humiographql.ScheduledReportDetailsSchedule{
					CronExpression: "0 8 * * 1",
					TimeZone:       "UTC",
					StartDate:      testScheduledReportCreated.UnixMilli(),
				},
				Parameters: []humiographql.ScheduledReportDetailsParametersParameterValue{},
				Layout: humiographql.ScheduledReportDetailsLayoutScheduledReportLayout{
					PaperSize:             "A4",
					PaperOrientation:      "Landscape",
					PaperLayout:           "Grid",
					ShowDescription:       helpers.BoolPtr(true),
					ShowTitleFrontpage:    true,
					ShowParameters:        true,
					MaxNumberOfRows:       50,
					ShowTitleHeader:       true,
					ShowExportDate:        true,
					FooterShowPageNumbers: true,
				},
			},
		},
		{
			name: "all fields set",
			mutate: func(hsr *humiov1alpha1.HumioScheduledReport) {
				hsr.Spec.TimeIntervalFrom = "7d"
				hsr.Spec.Labels = []string{"label"}
				hsr.Spec.Parameters = []humiov1alpha1.HumioScheduledReportParameter{{ID: "host", Value: "*"}}
				hsr.Spec.Schedule.TimeZone = "Europe/Copenhagen"
				hsr.Spec.Schedule.StartDate = &metav1.Time{Time: testScheduledReportStart}
				hsr.Spec.Schedule.EndDate = &metav1.Time{Time: testScheduledReportEnd}
				hsr.Spec.Layout = humiov1alpha1.HumioScheduledReportLayout{
					PaperSize:             "Letter",
					PaperOrientation:      "Portrait",
					PaperLayout:           "List",
					MaxNumberOfRows:       10,
					ShowDescription:       helpers.BoolPtr(false),
					ShowTitleFrontpage:    helpers.BoolPtr(false),
					ShowTitleHeader:       helpers.BoolPtr(false),
					ShowParameters:        helpers.BoolPtr(false),
					ShowExportDate:        helpers.BoolPtr(false),
					FooterShowPageNumbers: helpers.BoolPtr(false),
				}
			},
			want: humiographql.ScheduledReportDetails{
				Name:              "report",
				Description:       "description",
				Enabled:           true,
				DashboardId:       "dashboard-id",
				TimeIntervalStart: helpers.StringPtr("7d"),
				Labels:            []string{"label"},
				Recipients:        []string{"a@example.com"},
				Schedule: humiographql.ScheduledReportDetailsSchedule{
					CronExpression: "0 8 * * 1",
					TimeZone:       "Europe/Copenhagen",
					StartDate:      testScheduledReportStart.UnixMilli(),
					EndDate:        helpers.Int64Ptr(testScheduledReportEnd.UnixMilli()),
				},
				Parameters: []humiographql.ScheduledReportDetailsParametersParameterValue{{Id: "host", Value: "*"}},
				Layout: humiographql.ScheduledReportDetailsLayoutScheduledReportLayout{
					PaperSize:        "Letter",
					PaperOrientation: "Portrait",
					PaperLayout:      "List",
					ShowDescription:  helpers.BoolPtr(false),
					MaxNumberOfRows:  10,
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hsr := testScheduledReport()
			tt.mutate(hsr)
			got := ScheduledReportDetailsFromSpec(hsr, "dashboard-id")
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("ScheduledReportDetailsFromSpec() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestScheduledReportCreateInput(t *testing.T) {
	hsr := testScheduledReport()
	hsr.Spec.Parameters = []humiov1alpha1.HumioScheduledReportParameter{{ID: "host", Value: "*"}}
	desired := ScheduledReportDetailsFromSpec(hsr, "dashboard-id")

	got := ScheduledReportCreateInput("view", desired, helpers.StringPtr("secret"))

	if got.ViewName != "view" || got.Name != "report" || got.DashboardId != "dashboard-id" {
		t.Errorf("unexpected identifying fields: %+v", got)
	}
	if got.Password == nil || *got.Password != "secret" {
		t.Errorf("Password = %v, want secret", got.Password)
	}
	if got.TimeIntervalFrom != nil {
		t.Errorf("TimeIntervalFrom = %q, want nil", *got.TimeIntervalFrom)
	}
	if got.Schedule.StartDate != testScheduledReportCreated.UnixMilli() || got.Schedule.TimeZone != "UTC" {
		t.Errorf("unexpected schedule: %+v", got.Schedule)
	}
	if diff := cmp.Diff([]humiographql.CreateScheduledReportParameterValueInput{{Id: "host", Value: "*"}}, got.Parameters); diff != "" {
		t.Errorf("Parameters mismatch (-want +got):\n%s", diff)
	}
	if !got.Layout.ShowDescription || got.Layout.MaxNumberOfRows != 50 || got.Layout.PaperSize != "A4" {
		t.Errorf("unexpected layout: %+v", got.Layout)
	}
}

func TestScheduledReportUpdateInput(t *testing.T) {
	tests := []struct {
		name                 string
		specInterval         string
		currentInterval      *string
		wantTimeIntervalFrom *string
	}{
		{"interval set", "24h", helpers.StringPtr("7d"), helpers.StringPtr("24h")},
		{"interval removed from spec is cleared", "", helpers.StringPtr("7d"), helpers.StringPtr("")},
		{"interval unset in both", "", nil, nil},
		{"interval empty in LogScale", "", helpers.StringPtr(""), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hsr := testScheduledReport()
			hsr.Spec.TimeIntervalFrom = tt.specInterval
			desired := ScheduledReportDetailsFromSpec(hsr, "dashboard-id")
			current := &humiographql.ScheduledReportDetails{Id: "report-id", TimeIntervalStart: tt.currentInterval}

			got := ScheduledReportUpdateInput("view", "report-id", desired, current, nil)

			if diff := cmp.Diff(tt.wantTimeIntervalFrom, got.TimeIntervalFrom); diff != "" {
				t.Errorf("TimeIntervalFrom mismatch (-want +got):\n%s", diff)
			}
			if got.Id != "report-id" || got.ViewName != "view" {
				t.Errorf("unexpected identifying fields: %+v", got)
			}
			if got.Password != nil {
				t.Errorf("Password = %q, want nil", *got.Password)
			}
			if got.Name == nil || *got.Name != "report" || got.Enabled == nil || !*got.Enabled {
				t.Errorf("expected name and enabled to always be sent: %+v", got)
			}
			if got.Schedule == nil || got.Layout == nil || got.Layout.MaxNumberOfRows == nil || *got.Layout.MaxNumberOfRows != 50 {
				t.Errorf("expected schedule and layout to always be sent: %+v", got)
			}
		})
	}
}

func TestFindScheduledReport(t *testing.T) {
	reports := []humiographql.ScheduledReportDetails{
		{Id: "id-1", Name: "first"},
		{Id: "id-2", Name: "second"},
		{Id: "id-3", Name: "second"},
	}
	tests := []struct {
		name   string
		id     string
		lookup string
		wantID string
	}{
		{"by id", "id-1", "renamed", "id-1"},
		{"id takes precedence over name", "id-3", "first", "id-3"},
		{"falls back to name when id is unset", "", "second", "id-2"},
		{"falls back to name when id is unknown", "deleted-id", "first", "id-1"},
		{"not found", "deleted-id", "missing", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := FindScheduledReport(reports, tt.id, tt.lookup)
			if tt.wantID == "" {
				if got != nil {
					t.Errorf("FindScheduledReport() = %+v, want nil", got)
				}
				return
			}
			if got == nil || got.Id != tt.wantID {
				t.Errorf("FindScheduledReport() = %+v, want id %s", got, tt.wantID)
			}
		})
	}
}

func TestResolveDashboardID(t *testing.T) {
	dashboards := map[string]string{
		"id-1": "unique",
		"id-2": "duplicate",
		"id-3": "duplicate",
	}
	tests := []struct {
		name          string
		dashboardName string
		dashboardID   string
		want          string
		wantNotFound  bool
		wantErr       string
	}{
		{name: "by id", dashboardID: "id-2", want: "id-2"},
		{name: "unknown id", dashboardID: "id-4", wantNotFound: true},
		{name: "by name", dashboardName: "unique", want: "id-1"},
		{name: "unknown name", dashboardName: "missing", wantNotFound: true},
		{name: "ambiguous name", dashboardName: "duplicate", wantErr: `found 2 dashboards named "duplicate" (ids: id-2, id-3), use dashboardId instead`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ResolveDashboardID(dashboards, tt.dashboardName, tt.dashboardID)
			switch {
			case tt.wantNotFound:
				if !errors.As(err, &humioapi.EntityNotFound{}) {
					t.Errorf("ResolveDashboardID() error = %v, want EntityNotFound", err)
				}
			case tt.wantErr != "":
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) || errors.As(err, &humioapi.EntityNotFound{}) {
					t.Errorf("ResolveDashboardID() error = %v, want %q", err, tt.wantErr)
				}
			default:
				if err != nil || got != tt.want {
					t.Errorf("ResolveDashboardID() = %q, %v, want %q", got, err, tt.want)
				}
			}
		})
	}
}
