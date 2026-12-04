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

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// ScheduledReportConditionTypeReady indicates whether the scheduled report exists in LogScale and matches the spec
	ScheduledReportConditionTypeReady = "Ready"

	// ScheduledReportReasonReady is used when the scheduled report is in sync with LogScale
	ScheduledReportReasonReady = "Ready"
	// ScheduledReportReasonNotFound is used when the scheduled report does not exist in LogScale
	ScheduledReportReasonNotFound = "NotFound"
	// ScheduledReportReasonConfigError is used when the scheduled report could not be reconciled due to a configuration error
	ScheduledReportReasonConfigError = "ConfigurationError"
	// ScheduledReportReasonDashboardNotFound is used when the referenced dashboard does not exist in the view
	ScheduledReportReasonDashboardNotFound = "DashboardNotFound"
	// ScheduledReportReasonFeatureNotEnabled is used when scheduled reports are not enabled on the LogScale cluster
	ScheduledReportReasonFeatureNotEnabled = "FeatureNotEnabled"
)

// HumioScheduledReportSpec defines the desired state of HumioScheduledReport.
// +kubebuilder:validation:XValidation:rule="(has(self.managedClusterName) && self.managedClusterName != \"\") != (has(self.externalClusterName) && self.externalClusterName != \"\")",message="Must specify exactly one of managedClusterName or externalClusterName"
// +kubebuilder:validation:XValidation:rule="(has(self.dashboardName) && self.dashboardName != \"\") != (has(self.dashboardId) && self.dashboardId != \"\")",message="Must specify exactly one of dashboardName or dashboardId"
type HumioScheduledReportSpec struct {
	// ManagedClusterName refers to an object of type HumioCluster that is managed by the operator where the Humio
	// resources should be created.
	// This conflicts with ExternalClusterName.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Optional
	ManagedClusterName string `json:"managedClusterName,omitempty"`
	// ExternalClusterName refers to an object of type HumioExternalCluster where the Humio resources should be created.
	// This conflicts with ManagedClusterName.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Optional
	ExternalClusterName string `json:"externalClusterName,omitempty"`
	// Name is the name of the scheduled report inside LogScale
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Required
	Name string `json:"name"`
	// ViewName is the name of the LogScale view or repository the scheduled report belongs to.
	// The dashboard used by the report must exist in this view.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Required
	ViewName string `json:"viewName"`
	// Description is the description of the scheduled report
	// +kubebuilder:validation:Optional
	Description string `json:"description,omitempty"`
	// Enabled will set the scheduled report to enabled when set to true
	// +kubebuilder:default=false
	Enabled bool `json:"enabled,omitempty"`
	// DashboardName is the name of the dashboard in the view that the report is generated from.
	// This conflicts with DashboardId.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Optional
	DashboardName string `json:"dashboardName,omitempty"`
	// DashboardId is the LogScale ID of the dashboard that the report is generated from.
	// This conflicts with DashboardName.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Optional
	DashboardId string `json:"dashboardId,omitempty"`
	// TimeIntervalFrom is the start of the relative time interval used for the dashboard, e.g. "24h" or "7d".
	// If unset, the time interval of the dashboard is used.
	// +kubebuilder:validation:Optional
	TimeIntervalFrom string `json:"timeIntervalFrom,omitempty"`
	// Schedule defines when the report is generated
	// +kubebuilder:validation:Required
	Schedule HumioScheduledReportSchedule `json:"schedule"`
	// Recipients is the list of email addresses that receive the generated report
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=100
	// +kubebuilder:validation:items:MaxLength=254
	// +kubebuilder:validation:items:Pattern=`^[^@\s]+@[^@\s]+$`
	// +kubebuilder:validation:Required
	Recipients []string `json:"recipients"`
	// Parameters overrides the values of dashboard parameters
	// +listType=map
	// +listMapKey=id
	// +kubebuilder:validation:Optional
	Parameters []HumioScheduledReportParameter `json:"parameters,omitempty"`
	// Labels are a set of labels on the scheduled report
	// +kubebuilder:validation:Optional
	Labels []string `json:"labels,omitempty"`
	// Layout defines how the generated report looks
	// +kubebuilder:default={}
	// +kubebuilder:validation:Optional
	Layout HumioScheduledReportLayout `json:"layout,omitempty"`
	// PasswordSecretRef optionally refers to a key in a secret holding the password used to protect the generated report
	// +kubebuilder:validation:Optional
	PasswordSecretRef *corev1.SecretKeySelector `json:"passwordSecretRef,omitempty"`
	// AllowDataDeletion enables deletion of the LogScale resource when this CR is deleted.
	// If false or unset, the operator will not delete the LogScale resource on CR deletion.
	// +kubebuilder:validation:Optional
	AllowDataDeletion bool `json:"allowDataDeletion,omitempty"`
}

// HumioScheduledReportSchedule defines when a scheduled report is generated.
// +kubebuilder:validation:XValidation:rule="!has(self.endDate) || !has(self.startDate) || self.endDate > self.startDate",message="endDate must be after startDate"
type HumioScheduledReportSchedule struct {
	// CronExpression is the cron expression the report is generated by
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Required
	CronExpression string `json:"cronExpression"`
	// TimeZone is the time zone the cron expression is evaluated in, e.g. "UTC" or "Europe/Copenhagen"
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:default=UTC
	TimeZone string `json:"timeZone,omitempty"`
	// StartDate is when the schedule becomes active. Defaults to the creation time of this resource.
	// +kubebuilder:validation:Optional
	StartDate *metav1.Time `json:"startDate,omitempty"`
	// EndDate is when the schedule stops being active. If unset, the schedule has no end.
	// +kubebuilder:validation:Optional
	EndDate *metav1.Time `json:"endDate,omitempty"`
}

// HumioScheduledReportParameter sets the value of a dashboard parameter.
type HumioScheduledReportParameter struct {
	// ID is the ID of the dashboard parameter
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Required
	ID string `json:"id"`
	// Value is the value of the dashboard parameter
	// +kubebuilder:validation:Required
	Value string `json:"value"`
}

// HumioScheduledReportLayout defines how a generated report looks.
type HumioScheduledReportLayout struct {
	// PaperSize is the paper size of the generated report
	// +kubebuilder:validation:Enum=A4;Letter
	// +kubebuilder:default=A4
	PaperSize string `json:"paperSize,omitempty"`
	// PaperOrientation is the paper orientation of the generated report
	// +kubebuilder:validation:Enum=Landscape;Portrait
	// +kubebuilder:default=Landscape
	PaperOrientation string `json:"paperOrientation,omitempty"`
	// PaperLayout is how widgets are laid out in the generated report
	// +kubebuilder:validation:Enum=List;Grid
	// +kubebuilder:default=Grid
	PaperLayout string `json:"paperLayout,omitempty"`
	// MaxNumberOfRows is the maximum number of rows displayed in tables
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=50
	MaxNumberOfRows int `json:"maxNumberOfRows,omitempty"`
	// ShowDescription shows the dashboard description
	// +kubebuilder:default=true
	ShowDescription *bool `json:"showDescription,omitempty"`
	// ShowTitleFrontpage shows the title on the front page
	// +kubebuilder:default=true
	ShowTitleFrontpage *bool `json:"showTitleFrontpage,omitempty"`
	// ShowTitleHeader shows the title in the page header
	// +kubebuilder:default=true
	ShowTitleHeader *bool `json:"showTitleHeader,omitempty"`
	// ShowParameters shows the dashboard parameters
	// +kubebuilder:default=true
	ShowParameters *bool `json:"showParameters,omitempty"`
	// ShowExportDate shows the date the report was generated
	// +kubebuilder:default=true
	ShowExportDate *bool `json:"showExportDate,omitempty"`
	// FooterShowPageNumbers shows page numbers in the page footer
	// +kubebuilder:default=true
	FooterShowPageNumbers *bool `json:"footerShowPageNumbers,omitempty"`
}

// HumioScheduledReportStatus defines the observed state of HumioScheduledReport.
type HumioScheduledReportStatus struct {
	// Conditions represent the latest available observations of the scheduled report's state
	// +optional
	// +patchMergeKey=type
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
	// ID is the ID of the scheduled report in LogScale. It is used to find the report when spec.name changes,
	// so that renames are applied in place.
	// +optional
	ID string `json:"id,omitempty"`
	// LastSyncedViewName tracks the view name where the scheduled report was last successfully synced.
	// When spec.viewName differs from this value, the report is deleted from the old view and created in the new one.
	// +optional
	LastSyncedViewName string `json:"lastSyncedViewName,omitempty"`
	// ObservedPasswordSecretVersion identifies the version of the password secret last sent to LogScale.
	// LogScale does not return the password, so this is used to detect password changes.
	// +optional
	ObservedPasswordSecretVersion string `json:"observedPasswordSecretVersion,omitempty"`
	// LastExecutionStatus is the status of the latest report execution, as reported by LogScale
	// +optional
	LastExecutionStatus string `json:"lastExecutionStatus,omitempty"`
	// LastExecutionTime is the time of the latest report execution attempt
	// +optional
	LastExecutionTime *metav1.Time `json:"lastExecutionTime,omitempty"`
	// NextExecutionTime is the time of the next planned report execution
	// +optional
	NextExecutionTime *metav1.Time `json:"nextExecutionTime,omitempty"`
	// LastExecutionErrors are the errors encountered during the latest report execution
	// +optional
	LastExecutionErrors []string `json:"lastExecutionErrors,omitempty"`
	// LastExecutionWarnings are the warnings encountered during the latest report execution
	// +optional
	LastExecutionWarnings []string `json:"lastExecutionWarnings,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=humioscheduledreports,scope=Namespaced,shortName=hsr,categories={humio,all}
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].status",description="Status of the scheduled report"
// +kubebuilder:printcolumn:name="View",type="string",JSONPath=".spec.viewName",description="The view containing the scheduled report"
// +kubebuilder:printcolumn:name="Enabled",type="boolean",JSONPath=".spec.enabled",description="Whether the scheduled report is enabled"
// +kubebuilder:printcolumn:name="Next Run",type="date",JSONPath=".status.nextExecutionTime",description="Time of the next planned report execution"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
// +operator-sdk:gen-csv:customresourcedefinitions.displayName="Humio Scheduled Report"

// HumioScheduledReport is the Schema for the humioscheduledreports API.
type HumioScheduledReport struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +kubebuilder:validation:Required
	Spec   HumioScheduledReportSpec   `json:"spec"`
	Status HumioScheduledReportStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// HumioScheduledReportList contains a list of HumioScheduledReport.
type HumioScheduledReportList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []HumioScheduledReport `json:"items"`
}

func init() {
	SchemeBuilder.Register(&HumioScheduledReport{}, &HumioScheduledReportList{})
}
