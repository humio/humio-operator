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

package humio

import (
	"fmt"
	"sort"
	"strings"

	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	humioapi "github.com/humio/humio-operator/internal/api"
	"github.com/humio/humio-operator/internal/api/humiographql"
	"github.com/humio/humio-operator/internal/helpers"
)

const (
	scheduledReportDefaultTimeZone         = "UTC"
	scheduledReportDefaultPaperSize        = "A4"
	scheduledReportDefaultPaperOrientation = "Landscape"
	scheduledReportDefaultPaperLayout      = "Grid"
	scheduledReportDefaultMaxNumberOfRows  = 50
)

// ScheduledReportDetailsFromSpec returns the scheduled report that LogScale is expected to hold for the given
// custom resource. Fields that LogScale owns (id, status, password and execution information) are left empty.
// Defaults are applied here as well as in the CRD, so the result does not depend on API server defaulting.
func ScheduledReportDetailsFromSpec(hsr *humiov1alpha1.HumioScheduledReport, dashboardID string) humiographql.ScheduledReportDetails {
	var timeIntervalStart *string
	if hsr.Spec.TimeIntervalFrom != "" {
		timeIntervalStart = helpers.StringPtr(hsr.Spec.TimeIntervalFrom)
	}

	timeZone := hsr.Spec.Schedule.TimeZone
	if timeZone == "" {
		timeZone = scheduledReportDefaultTimeZone
	}
	var endDate *int64
	if hsr.Spec.Schedule.EndDate != nil {
		endDate = helpers.Int64Ptr(hsr.Spec.Schedule.EndDate.UnixMilli())
	}

	parameters := make([]humiographql.ScheduledReportDetailsParametersParameterValue, 0, len(hsr.Spec.Parameters))
	for _, p := range hsr.Spec.Parameters {
		parameters = append(parameters, humiographql.ScheduledReportDetailsParametersParameterValue{
			Id:    p.ID,
			Value: p.Value,
		})
	}

	layout := hsr.Spec.Layout
	return humiographql.ScheduledReportDetails{
		Name:              hsr.Spec.Name,
		Description:       hsr.Spec.Description,
		Enabled:           hsr.Spec.Enabled,
		DashboardId:       dashboardID,
		TimeIntervalStart: timeIntervalStart,
		Labels:            helpers.EmptySliceIfNil(hsr.Spec.Labels),
		Recipients:        helpers.EmptySliceIfNil(hsr.Spec.Recipients),
		Schedule: humiographql.ScheduledReportDetailsSchedule{
			CronExpression: hsr.Spec.Schedule.CronExpression,
			TimeZone:       timeZone,
			StartDate:      ScheduledReportStartDate(hsr),
			EndDate:        endDate,
		},
		Parameters: parameters,
		Layout: humiographql.ScheduledReportDetailsLayoutScheduledReportLayout{
			PaperSize:             stringOrDefault(layout.PaperSize, scheduledReportDefaultPaperSize),
			PaperOrientation:      stringOrDefault(layout.PaperOrientation, scheduledReportDefaultPaperOrientation),
			PaperLayout:           stringOrDefault(layout.PaperLayout, scheduledReportDefaultPaperLayout),
			ShowDescription:       helpers.BoolPtr(helpers.BoolTrue(layout.ShowDescription)),
			ShowTitleFrontpage:    helpers.BoolTrue(layout.ShowTitleFrontpage),
			ShowParameters:        helpers.BoolTrue(layout.ShowParameters),
			MaxNumberOfRows:       intOrDefault(layout.MaxNumberOfRows, scheduledReportDefaultMaxNumberOfRows),
			ShowTitleHeader:       helpers.BoolTrue(layout.ShowTitleHeader),
			ShowExportDate:        helpers.BoolTrue(layout.ShowExportDate),
			FooterShowPageNumbers: helpers.BoolTrue(layout.FooterShowPageNumbers),
		},
	}
}

// ScheduledReportStartDate returns the schedule start date in epoch milliseconds. When spec.schedule.startDate is
// unset, the creation time of the custom resource is used so the value stays stable across reconciles.
func ScheduledReportStartDate(hsr *humiov1alpha1.HumioScheduledReport) int64 {
	if hsr.Spec.Schedule.StartDate != nil {
		return hsr.Spec.Schedule.StartDate.UnixMilli()
	}
	return hsr.CreationTimestamp.UnixMilli()
}

// ScheduledReportCreateInput converts the desired scheduled report into the input for createScheduledReport.
// A nil password creates the report without a password.
func ScheduledReportCreateInput(viewName string, desired humiographql.ScheduledReportDetails, password *string) humiographql.CreateScheduledReportInput {
	parameters := make([]humiographql.CreateScheduledReportParameterValueInput, 0, len(desired.Parameters))
	for _, p := range desired.Parameters {
		parameters = append(parameters, humiographql.CreateScheduledReportParameterValueInput(p))
	}
	return humiographql.CreateScheduledReportInput{
		ViewName:         viewName,
		Name:             desired.Name,
		Password:         password,
		Enabled:          desired.Enabled,
		Description:      desired.Description,
		DashboardId:      desired.DashboardId,
		TimeIntervalFrom: desired.TimeIntervalStart,
		Schedule: humiographql.CreateScheduledReportScheduleInput{
			CronExpression: desired.Schedule.CronExpression,
			TimeZone:       desired.Schedule.TimeZone,
			StartDate:      desired.Schedule.StartDate,
			EndDate:        desired.Schedule.EndDate,
		},
		Labels:     desired.Labels,
		Parameters: parameters,
		Recipients: desired.Recipients,
		Layout: humiographql.CreateScheduledReportLayoutInput{
			PaperSize:             desired.Layout.PaperSize,
			PaperOrientation:      desired.Layout.PaperOrientation,
			PaperLayout:           desired.Layout.PaperLayout,
			ShowDescription:       helpers.BoolTrue(desired.Layout.ShowDescription),
			ShowTitleFrontpage:    desired.Layout.ShowTitleFrontpage,
			ShowParameters:        desired.Layout.ShowParameters,
			MaxNumberOfRows:       desired.Layout.MaxNumberOfRows,
			ShowTitleHeader:       desired.Layout.ShowTitleHeader,
			ShowExportDate:        desired.Layout.ShowExportDate,
			FooterShowPageNumbers: desired.Layout.FooterShowPageNumbers,
		},
	}
}

// ScheduledReportUpdateInput converts the desired scheduled report into the input for updateScheduledReport.
// updateScheduledReport only changes the fields that are set, so every field is sent to make LogScale match the
// desired state. A nil password leaves the existing password unchanged, and an empty password removes it.
func ScheduledReportUpdateInput(viewName, id string, desired humiographql.ScheduledReportDetails, current *humiographql.ScheduledReportDetails, password *string) humiographql.UpdateScheduledReportInput {
	timeIntervalFrom := desired.TimeIntervalStart
	if timeIntervalFrom == nil && current != nil && current.TimeIntervalStart != nil && *current.TimeIntervalStart != "" {
		// Leaving the field out would keep the current interval, so explicitly clear it.
		timeIntervalFrom = helpers.StringPtr("")
	}
	parameters := make([]humiographql.UpdateScheduledReportParameterValueInput, 0, len(desired.Parameters))
	for _, p := range desired.Parameters {
		parameters = append(parameters, humiographql.UpdateScheduledReportParameterValueInput(p))
	}
	return humiographql.UpdateScheduledReportInput{
		ViewName:         viewName,
		Id:               id,
		Name:             helpers.StringPtr(desired.Name),
		Password:         password,
		Enabled:          helpers.BoolPtr(desired.Enabled),
		Description:      helpers.StringPtr(desired.Description),
		DashboardId:      helpers.StringPtr(desired.DashboardId),
		TimeIntervalFrom: timeIntervalFrom,
		Schedule: &humiographql.UpdateScheduledReportScheduleInput{
			CronExpression: desired.Schedule.CronExpression,
			TimeZone:       desired.Schedule.TimeZone,
			StartDate:      desired.Schedule.StartDate,
			EndDate:        desired.Schedule.EndDate,
		},
		Labels:     desired.Labels,
		Parameters: parameters,
		Recipients: desired.Recipients,
		Layout: &humiographql.UpdateScheduledReportLayoutInput{
			PaperSize:             helpers.StringPtr(desired.Layout.PaperSize),
			PaperOrientation:      helpers.StringPtr(desired.Layout.PaperOrientation),
			PaperLayout:           helpers.StringPtr(desired.Layout.PaperLayout),
			ShowDescription:       helpers.BoolPtr(helpers.BoolTrue(desired.Layout.ShowDescription)),
			ShowTitleFrontpage:    helpers.BoolPtr(desired.Layout.ShowTitleFrontpage),
			ShowParameters:        helpers.BoolPtr(desired.Layout.ShowParameters),
			MaxNumberOfRows:       helpers.IntPtr(desired.Layout.MaxNumberOfRows),
			ShowTitleHeader:       helpers.BoolPtr(desired.Layout.ShowTitleHeader),
			ShowExportDate:        helpers.BoolPtr(desired.Layout.ShowExportDate),
			FooterShowPageNumbers: helpers.BoolPtr(desired.Layout.FooterShowPageNumbers),
		},
	}
}

// FindScheduledReport returns the report with the given ID, or, if there is none, the first report with the given name.
// Looking up by ID first means a changed spec.name renames the existing report instead of creating a new one.
func FindScheduledReport(reports []humiographql.ScheduledReportDetails, id, name string) *humiographql.ScheduledReportDetails {
	if id != "" {
		for i := range reports {
			if reports[i].GetId() == id {
				return &reports[i]
			}
		}
	}
	for i := range reports {
		if reports[i].GetName() == name {
			return &reports[i]
		}
	}
	return nil
}

// ResolveDashboardID returns the ID of the dashboard referenced by either dashboardName or dashboardID, given the
// dashboards of a view as a map from ID to name. Dashboard names are not unique, so an ambiguous name is an error.
func ResolveDashboardID(dashboards map[string]string, dashboardName, dashboardID string) (string, error) {
	if dashboardID != "" {
		if _, found := dashboards[dashboardID]; !found {
			return "", humioapi.DashboardNotFound(dashboardID)
		}
		return dashboardID, nil
	}
	var matches []string
	for id, name := range dashboards {
		if name == dashboardName {
			matches = append(matches, id)
		}
	}
	switch len(matches) {
	case 0:
		return "", humioapi.DashboardNotFound(dashboardName)
	case 1:
		return matches[0], nil
	default:
		sort.Strings(matches)
		return "", fmt.Errorf("found %d dashboards named %q (ids: %s), use dashboardId instead", len(matches), dashboardName, strings.Join(matches, ", "))
	}
}

func stringOrDefault(value, defaultValue string) string {
	if value == "" {
		return defaultValue
	}
	return value
}

func intOrDefault(value, defaultValue int) int {
	if value == 0 {
		return defaultValue
	}
	return value
}
