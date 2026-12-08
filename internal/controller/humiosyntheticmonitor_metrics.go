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
	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

var (
	// SyntheticHealthCheck tracks per-check health status (0=OK, 1=WARN, 2=DOWN).
	SyntheticHealthCheck *prometheus.GaugeVec

	// SyntheticIngestLatency tracks the time from the operator sending the synthetic event to
	// LogScale receiving it (@ingesttimestamp - @timestamp).
	SyntheticIngestLatency *prometheus.HistogramVec

	// SyntheticProbeCyclesTotal counts completed probe cycles by result ("success" or
	// "failure"). It is the availability SLI: success cycles divided by all cycles.
	SyntheticProbeCyclesTotal *prometheus.CounterVec

	// SyntheticProbeErrorsTotal counts failed probe cycles by type and reason.
	SyntheticProbeErrorsTotal *prometheus.CounterVec

	// SyntheticProbeUp indicates whether the last probe succeeded (1) or failed (0).
	SyntheticProbeUp *prometheus.GaugeVec

	// SyntheticSearchProcessedEvents is the number of events the last search scanned. It is for
	// information only and does not affect the search result.
	SyntheticSearchProcessedEvents *prometheus.GaugeVec

	// SyntheticIngestInvalidTimestampsTotal counts ingest cycles whose event LogScale stored with
	// an @ingesttimestamp too far before its @timestamp to be clock skew. Those cycles pass
	// ingest availability but have no latency sample, so the latency SLI leaves them out.
	SyntheticIngestInvalidTimestampsTotal *prometheus.CounterVec
)

func init() {
	SyntheticHealthCheck = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "humio_synthetic_health_check",
			Help: "Per-check health status (0=OK, 1=WARN, 2=DOWN)",
		},
		[]string{metricLabelNamespace, metricLabelCluster, metricLabelClusterState, metricLabelMonitor, "check"},
	)

	SyntheticIngestLatency = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name: "humio_synthetic_ingest_latency_seconds",
			Help: "Time in seconds from the operator sending the synthetic event to LogScale receiving it (@ingesttimestamp - @timestamp)",
			// Healthy delivery takes milliseconds; the 30 s bucket supports a 30 s latency target.
			Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60},
		},
		[]string{metricLabelNamespace, metricLabelCluster, metricLabelClusterState, metricLabelMonitor},
	)

	SyntheticProbeCyclesTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "humio_synthetic_probe_cycles_total",
			Help: "Completed probe cycles by result (success or failure)",
		},
		[]string{metricLabelNamespace, metricLabelCluster, metricLabelClusterState, metricLabelMonitor, metricLabelProbeType, "result"},
	)

	SyntheticProbeErrorsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "humio_synthetic_probe_errors_total",
			Help: "Failed probe cycles by type and reason",
		},
		[]string{metricLabelNamespace, metricLabelCluster, metricLabelClusterState, metricLabelMonitor, metricLabelProbeType, "reason"},
	)

	SyntheticProbeUp = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "humio_synthetic_probe_up",
			Help: "Whether the last probe succeeded (1) or failed (0)",
		},
		[]string{metricLabelNamespace, metricLabelCluster, metricLabelClusterState, metricLabelMonitor, metricLabelProbeType},
	)

	SyntheticSearchProcessedEvents = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "humio_synthetic_search_processed_events",
			Help: "Number of events the last search availability query scanned",
		},
		[]string{metricLabelNamespace, metricLabelCluster, metricLabelClusterState, metricLabelMonitor},
	)

	SyntheticIngestInvalidTimestampsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "humio_synthetic_ingest_invalid_timestamps_total",
			Help: "Ingest cycles whose event had an @ingesttimestamp too far before its @timestamp to be clock skew",
		},
		[]string{metricLabelNamespace, metricLabelCluster, metricLabelClusterState, metricLabelMonitor},
	)

	metrics.Registry.MustRegister(
		SyntheticHealthCheck,
		SyntheticIngestLatency,
		SyntheticProbeCyclesTotal,
		SyntheticProbeErrorsTotal,
		SyntheticProbeUp,
		SyntheticSearchProcessedEvents,
		SyntheticIngestInvalidTimestampsTotal,
	)
}
