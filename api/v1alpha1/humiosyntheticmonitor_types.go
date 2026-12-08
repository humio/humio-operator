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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Condition type constants for HumioSyntheticMonitor.
const (
	// HumioSyntheticMonitorConditionTypeReady indicates whether all enabled probes are healthy.
	HumioSyntheticMonitorConditionTypeReady = "Ready"
)

// Reason constants for HumioSyntheticMonitor conditions.
const (
	// HumioSyntheticMonitorReasonReady indicates all enabled probes succeeded.
	HumioSyntheticMonitorReasonReady = "ProbesHealthy"
	// HumioSyntheticMonitorReasonProbesFailing indicates one or more probes failed.
	HumioSyntheticMonitorReasonProbesFailing = "ProbesFailing"
	// HumioSyntheticMonitorReasonConfigError indicates a configuration error.
	HumioSyntheticMonitorReasonConfigError = "ConfigError"
	// HumioSyntheticMonitorReasonIngestTimestampInvalid indicates LogScale stored an
	// @ingesttimestamp for the ingest probe event that is too far before its @timestamp to be
	// clock skew, so the ingest latency of that cycle is not counted.
	HumioSyntheticMonitorReasonIngestTimestampInvalid = "IngestTimestampInvalid"
)

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=humiosyntheticmonitors,scope=Namespaced,shortName=hsm
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].status"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// HumioSyntheticMonitor is the Schema for the humiosyntheticmonitors API.
//
// Prometheus cardinality model: each monitor emits metrics with labels
// (namespace, cluster, cluster_state, monitor, probe_type) plus up to
// maxEmittedCheckNames (50) per-check gauges for the health probe.
// Plan for namespace × cluster × monitor × 50 series per monitor instance.
type HumioSyntheticMonitor struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +kubebuilder:validation:Required
	Spec   HumioSyntheticMonitorSpec   `json:"spec"`
	Status HumioSyntheticMonitorStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// HumioSyntheticMonitorList contains a list of HumioSyntheticMonitor.
type HumioSyntheticMonitorList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []HumioSyntheticMonitor `json:"items"`
}

// +kubebuilder:validation:XValidation:rule="has(self.managedClusterName) != has(self.externalClusterName)",message="exactly one of managedClusterName or externalClusterName must be set"
// +kubebuilder:validation:XValidation:rule="!has(self.ingestProbe) || !self.ingestProbe.enabled || has(self.ingestProbe.repositoryName) || has(self.repositoryName) || (has(self.managedRepository) && self.managedRepository)",message="repositoryName or ingestProbe.repositoryName is required when ingestProbe is enabled, unless managedRepository is true"
// +kubebuilder:validation:XValidation:rule="!has(self.searchProbe) || !self.searchProbe.enabled || has(self.searchProbe.repositoryName) || has(self.repositoryName) || (has(self.managedRepository) && self.managedRepository)",message="repositoryName or searchProbe.repositoryName is required when searchProbe is enabled, unless managedRepository is true"
// +kubebuilder:validation:XValidation:rule="!has(self.logScaleExport) || !self.logScaleExport.enabled || has(self.logScaleExport.repositoryName) || has(self.repositoryName) || (has(self.managedRepository) && self.managedRepository)",message="repositoryName or logScaleExport.repositoryName is required when export is enabled, unless managedRepository is true"
// +kubebuilder:validation:XValidation:rule="!has(self.ingestProbe) || !self.ingestProbe.enabled || has(self.ingestProbe.ingestTokenSecretRef) || (has(self.managedRepository) && self.managedRepository)",message="ingestTokenSecretRef is required when ingestProbe is enabled, unless managedRepository is true"
// +kubebuilder:validation:XValidation:rule="!has(self.logScaleExport) || !self.logScaleExport.enabled || has(self.logScaleExport.ingestTokenSecretRef) || (has(self.managedRepository) && self.managedRepository)",message="logScaleExport.ingestTokenSecretRef is required when export is enabled, unless managedRepository is true"
// +kubebuilder:validation:XValidation:rule="!(has(self.managedRepository) && self.managedRepository) || !has(self.ingestProbe) || !has(self.ingestProbe.ingestTokenSecretRef) || has(self.ingestProbe.repositoryName) || has(self.repositoryName)",message="ingestProbe.ingestTokenSecretRef needs ingestProbe.repositoryName or repositoryName when managedRepository is true: a token writes only to its own repository, and the managed repository's token is the managed one"
// +kubebuilder:validation:XValidation:rule="!(has(self.managedRepository) && self.managedRepository) || !has(self.logScaleExport) || !has(self.logScaleExport.ingestTokenSecretRef) || has(self.logScaleExport.repositoryName) || has(self.repositoryName)",message="logScaleExport.ingestTokenSecretRef needs logScaleExport.repositoryName or repositoryName when managedRepository is true: a token writes only to its own repository, and the managed repository's token is the managed one"
// +kubebuilder:validation:XValidation:rule="!has(self.ingestProbe) || !self.ingestProbe.enabled || !has(self.searchProbe) || !self.searchProbe.enabled || (self.ingestProbe.intervalSeconds * 2 > self.searchProbe.maxDurationSeconds + 10)",message="ingestProbe.intervalSeconds must be large enough that 2×intervalSeconds exceeds searchProbe.maxDurationSeconds plus buffer (the ingest verify runs after search completes)"

// HumioSyntheticMonitorSpec defines the desired state of HumioSyntheticMonitor.
// Any spec change bumps metadata.generation, which resets ObservedGeneration and
// all probe state — every enabled probe restarts its cycle from scratch.
type HumioSyntheticMonitorSpec struct {
	// ManagedClusterName refers to a HumioCluster managed by the operator.
	// Exactly one of ManagedClusterName or ExternalClusterName must be set.
	// +optional
	// +kubebuilder:validation:MinLength=1
	ManagedClusterName string `json:"managedClusterName,omitempty"`

	// ExternalClusterName refers to a HumioExternalCluster.
	// Exactly one of ManagedClusterName or ExternalClusterName must be set.
	// +optional
	// +kubebuilder:validation:MinLength=1
	ExternalClusterName string `json:"externalClusterName,omitempty"`

	// RepositoryName is the default LogScale repository for the ingest probe, the search probe
	// and export. Each of them can override it with its own repositoryName. Required when an
	// enabled ingest probe, search probe or export does not set its own repositoryName, unless
	// managedRepository is true.
	// +optional
	// +kubebuilder:validation:MinLength=1
	RepositoryName string `json:"repositoryName,omitempty"`

	// ManagedRepository makes the operator create, for this monitor, a HumioRepository and a
	// HumioIngestToken named <monitor>-synthetic, with the token's Secret
	// <monitor>-synthetic-ingest-token, and use them wherever the spec names no repository or
	// ingest token of its own. The operator creates them only when they are missing, and never
	// changes or deletes them: deleting the monitor leaves the repository, its data and the token.
	// It also runs the health, ingest and search probes and the export the spec leaves out, with
	// their default settings, so a spec with only the cluster and managedRepository: true monitors
	// the cluster and exports the results to the managed repository; set a probe's or export's
	// enabled to false to turn it off.
	// +optional
	ManagedRepository bool `json:"managedRepository,omitempty"`

	// HealthProbe configures the health endpoint probe.
	// +optional
	HealthProbe *HealthProbeSpec `json:"healthProbe,omitempty"`

	// IngestProbe configures the ingest pipeline latency probe.
	// +optional
	IngestProbe *IngestProbeSpec `json:"ingestProbe,omitempty"`

	// SearchProbe configures the search availability probe.
	// +optional
	SearchProbe *SearchProbeSpec `json:"searchProbe,omitempty"`

	// LogScaleExport configures optional dual-export of probe results as LogScale events.
	// +optional
	LogScaleExport *LogScaleExportSpec `json:"logScaleExport,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="self.timeoutSeconds < self.intervalSeconds",message="timeoutSeconds must be less than intervalSeconds"

// HealthProbeSpec configures the health endpoint probe.
type HealthProbeSpec struct {
	// Enabled activates the health endpoint probe.
	// +kubebuilder:default=false
	Enabled bool `json:"enabled"`

	// IntervalSeconds is the probe execution interval.
	// +kubebuilder:default=30
	// +kubebuilder:validation:Minimum=5
	IntervalSeconds int `json:"intervalSeconds,omitempty"`

	// TimeoutSeconds is the per-probe HTTP timeout.
	// +kubebuilder:default=10
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=30
	TimeoutSeconds int `json:"timeoutSeconds,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="self.timeoutSeconds < self.intervalSeconds",message="timeoutSeconds must be less than intervalSeconds"

// IngestProbeSpec configures the ingest pipeline latency probe.
type IngestProbeSpec struct {
	// Enabled activates the ingest probe.
	// +kubebuilder:default=false
	Enabled bool `json:"enabled"`

	// IntervalSeconds is the probe execution interval.
	// +kubebuilder:default=60
	// +kubebuilder:validation:Minimum=45
	IntervalSeconds int `json:"intervalSeconds,omitempty"`

	// TimeoutSeconds is the per-probe HTTP timeout.
	// +kubebuilder:default=10
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=30
	TimeoutSeconds int `json:"timeoutSeconds,omitempty"`

	// VerifyDelaySeconds is the wait after posting the synthetic event and between verify
	// searches. At most 60, so a verify always runs before the shortest stale limit,
	// 2 × the 45 s minimum intervalSeconds.
	// +kubebuilder:default=5
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=60
	VerifyDelaySeconds int `json:"verifyDelaySeconds,omitempty"`

	// MaxVerifyRetries is the maximum number of verify attempts before declaring failure.
	// +kubebuilder:default=6
	// +kubebuilder:validation:Minimum=1
	MaxVerifyRetries int `json:"maxVerifyRetries,omitempty"`

	// RepositoryName is the repository the ingest probe posts its synthetic event to and
	// searches to verify it. Defaults to spec.repositoryName.
	// +optional
	// +kubebuilder:validation:MinLength=1
	RepositoryName string `json:"repositoryName,omitempty"`

	// IngestTokenSecretRef references a Secret, in the monitor's namespace, holding an ingest
	// token for the ingest probe's repository. Required when the probe is enabled. The ingest token posts
	// the synthetic event; the cluster admin API token is used only for the search that verifies
	// it, so the token that writes is not the one that reads.
	// +optional
	IngestTokenSecretRef *SyntheticMonitorSecretKeyRef `json:"ingestTokenSecretRef,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="self.maxDurationSeconds < self.intervalSeconds",message="maxDurationSeconds must be less than intervalSeconds"

// SearchProbeSpec configures the search availability probe. Each cycle runs `count()` over
// searchWindow in the search probe's repository, polls it until LogScale reports it done, and passes when
// that whole cycle, timed by the operator from creating the query job to the final poll,
// finishes within maxDurationSeconds without LogScale cancelling it, without query warnings,
// and without a poll error. How many events the search scans does not affect the result.
type SearchProbeSpec struct {
	// Enabled activates the search probe.
	// +kubebuilder:default=false
	Enabled bool `json:"enabled"`

	// IntervalSeconds is the time from the end of one search cycle to the start of the next.
	// The default is 900 seconds (15 minutes).
	// A shorter interval gives more samples and earlier detection, at the cost of more load.
	// +kubebuilder:default=900
	// +kubebuilder:validation:Minimum=60
	IntervalSeconds int `json:"intervalSeconds,omitempty"`

	// SearchWindow is how far back the count() searches, as a LogScale relative time.
	// +kubebuilder:default="1d"
	// +kubebuilder:validation:Pattern=`^[1-9][0-9]*(s|m|h|d)$`
	SearchWindow string `json:"searchWindow,omitempty"`

	// MaxDurationSeconds is the longest a search cycle may take, from creating the query job
	// until LogScale reports it done, for the cycle to pass. The operator stops waiting and
	// fails the cycle once this much time has passed.
	// +kubebuilder:default=60
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=300
	MaxDurationSeconds int `json:"maxDurationSeconds,omitempty"`

	// PollDelaySeconds is the delay between polls of the query job when LogScale gives no
	// pollAfter hint; otherwise the operator waits as long as LogScale asks.
	// +kubebuilder:default=2
	// +kubebuilder:validation:Minimum=1
	PollDelaySeconds int `json:"pollDelaySeconds,omitempty"`

	// RepositoryName is the repository the count() runs in. Defaults to spec.repositoryName.
	// +optional
	// +kubebuilder:validation:MinLength=1
	RepositoryName string `json:"repositoryName,omitempty"`
}

// LogScaleExportSpec configures optional dual-export of probe results.
type LogScaleExportSpec struct {
	// Enabled activates LogScale event export.
	// +kubebuilder:default=false
	Enabled bool `json:"enabled"`

	// RepositoryName is the export target repository. Defaults to spec.repositoryName.
	// +optional
	// +kubebuilder:validation:MinLength=1
	RepositoryName string `json:"repositoryName,omitempty"`

	// IngestTokenSecretRef references a Secret, in the monitor's namespace, holding an ingest
	// token for the export repository. Required when export is enabled.
	// +optional
	IngestTokenSecretRef *SyntheticMonitorSecretKeyRef `json:"ingestTokenSecretRef,omitempty"`
}

// SyntheticMonitorSecretKeyRef holds a reference to a key in a Kubernetes Secret.
type SyntheticMonitorSecretKeyRef struct {
	// Name is the name of the Secret.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Key is the key within the Secret data. Defaults to "token".
	// +kubebuilder:default="token"
	Key string `json:"key,omitempty"`
}

// HumioSyntheticMonitorStatus defines the observed state of HumioSyntheticMonitor.
type HumioSyntheticMonitorStatus struct {
	// ObservedGeneration is set to metadata.generation on each successful reconcile.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions represent the latest available observations of the resource's state.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// HealthProbe holds the health probe status.
	// +optional
	HealthProbe *HealthProbeStatus `json:"healthProbe,omitempty"`

	// IngestProbe holds the ingest probe status.
	// +optional
	IngestProbe *IngestProbeStatus `json:"ingestProbe,omitempty"`

	// SearchProbe holds the search probe status.
	// +optional
	SearchProbe *SearchProbeStatus `json:"searchProbe,omitempty"`

	// ExportStatus holds the LogScale export circuit breaker state.
	// +optional
	ExportStatus *LogScaleExportStatus `json:"exportStatus,omitempty"`

	// ManagedRepositoryCreated is the managed repository's name once LogScale has had it, for
	// spec.managedRepository. Until then the probes that use it wait instead of failing against a
	// repository that is still being created; from then on an unreachable repository is an
	// outage, and the probes fail.
	// +optional
	ManagedRepositoryCreated string `json:"managedRepositoryCreated,omitempty"`
}

// HealthProbeStatus holds the observed state of the health probe.
type HealthProbeStatus struct {
	// LastExecutedAt is the timestamp of the last probe execution.
	// +optional
	LastExecutedAt metav1.Time `json:"lastExecutedAt,omitempty"`

	// LastCheckResults maps check name to status string from the last probe.
	// +optional
	LastCheckResults map[string]string `json:"lastCheckResults,omitempty"`

	// LastSuccess indicates whether the last probe execution succeeded.
	// +optional
	LastSuccess bool `json:"lastSuccess,omitempty"`
}

// IngestProbeStatus holds the observed state of the ingest probe.
type IngestProbeStatus struct {
	// LastExecutedAt is the timestamp of the last completed probe cycle.
	// +optional
	LastExecutedAt metav1.Time `json:"lastExecutedAt,omitempty"`

	// EventID is the synthetic event the probe posted and has not verified yet. It is set only
	// while a cycle is pending.
	// +optional
	EventID string `json:"eventID,omitempty"`

	// VerifyRetries is the number of verify searches that have not found the pending event.
	// +optional
	VerifyRetries int `json:"verifyRetries,omitempty"`

	// LastLatencyMs is the last measured ingest latency in milliseconds: the time from the operator
	// sending the event to LogScale receiving it (@ingesttimestamp - @timestamp).
	// +optional
	LastLatencyMs int64 `json:"lastLatencyMs,omitempty"`

	// LastInvalidLatencyMs is set when the last verified event had an @ingesttimestamp too far
	// before its @timestamp to be clock skew, e.g. a stale ingest time LogScale assigned after a
	// restart. It holds @ingesttimestamp - @timestamp. That cycle passes ingest availability but
	// has no latency sample. Zero when the last latency was valid.
	// +optional
	LastInvalidLatencyMs int64 `json:"lastInvalidLatencyMs,omitempty"`

	// LastSuccess indicates whether the last probe cycle succeeded.
	// +optional
	LastSuccess bool `json:"lastSuccess,omitempty"`
}

// SearchProbeStatus holds the observed state of the search probe.
type SearchProbeStatus struct {
	// LastExecutedAt is the timestamp of the last completed probe cycle.
	// +optional
	LastExecutedAt metav1.Time `json:"lastExecutedAt,omitempty"`

	// LastDurationMs is how long the last search cycle took, timed by the operator from
	// creating the query job until LogScale reported it done.
	// +optional
	LastDurationMs int64 `json:"lastDurationMs,omitempty"`

	// LastProcessedEvents is the number of events the last search scanned. It is for
	// information only and does not affect the result.
	// +optional
	LastProcessedEvents int64 `json:"lastProcessedEvents,omitempty"`

	// LastFailureReason is why the last counted cycle failed; empty when it passed.
	// +optional
	LastFailureReason string `json:"lastFailureReason,omitempty"`

	// LastSuccess indicates whether the last counted probe cycle succeeded.
	// +optional
	LastSuccess bool `json:"lastSuccess"`
}

// LogScaleExportStatus holds the circuit breaker state for LogScale event export.
// After exportCircuitBreakerThreshold (5) consecutive failures, export is disabled
// until DisabledUntil, preventing reconcile slowdown when the export repo is down.
type LogScaleExportStatus struct {
	// ConsecutiveFailures counts sequential export failures since the last success.
	// +optional
	ConsecutiveFailures int `json:"consecutiveFailures,omitempty"`

	// DisabledUntil is set when the circuit breaker trips. Export is skipped until
	// this time passes, then retried (half-open). A success resets the counter and
	// clears this field.
	// +optional
	DisabledUntil metav1.Time `json:"disabledUntil,omitempty"`
}

func init() {
	SchemeBuilder.Register(&HumioSyntheticMonitor{}, &HumioSyntheticMonitorList{})
}
