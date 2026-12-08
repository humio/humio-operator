//go:build !integration
// +build !integration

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
	"testing"

	io_prometheus_client "github.com/prometheus/client_model/go"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

const (
	synTestNamespace    = "syn-test-ns"
	synTestCluster      = "syn-test-cluster"
	synTestClusterState = "Managed"
	synTestMonitor      = "syn-test-monitor"
	synTestCheck        = "ingest"
	synTestProbeType    = "health"
)

// --- registration tests ---

func TestSyntheticMonitorMetrics_Registration(t *testing.T) {
	t.Run("SyntheticHealthCheck is non-nil and registered as GAUGE", func(t *testing.T) {
		if SyntheticHealthCheck == nil {
			t.Fatal("SyntheticHealthCheck is nil after init()")
		}
		SyntheticHealthCheck.WithLabelValues(synTestNamespace, synTestCluster, synTestClusterState, synTestMonitor, synTestCheck).Set(0)
		assertMetricRegistered(t, "humio_synthetic_health_check", io_prometheus_client.MetricType_GAUGE)
	})

	t.Run("SyntheticIngestLatency is non-nil and registered as HISTOGRAM", func(t *testing.T) {
		if SyntheticIngestLatency == nil {
			t.Fatal("SyntheticIngestLatency is nil after init()")
		}
		SyntheticIngestLatency.WithLabelValues(synTestNamespace, synTestCluster, synTestClusterState, synTestMonitor).Observe(0.1)
		assertMetricRegistered(t, "humio_synthetic_ingest_latency_seconds", io_prometheus_client.MetricType_HISTOGRAM)
	})

	t.Run("SyntheticProbeCyclesTotal is non-nil and registered as COUNTER", func(t *testing.T) {
		if SyntheticProbeCyclesTotal == nil {
			t.Fatal("SyntheticProbeCyclesTotal is nil after init()")
		}
		SyntheticProbeCyclesTotal.WithLabelValues(synTestNamespace, synTestCluster, synTestClusterState, synTestMonitor, synTestProbeType, "success").Inc()
		assertMetricRegistered(t, "humio_synthetic_probe_cycles_total", io_prometheus_client.MetricType_COUNTER)
	})

	t.Run("SyntheticSearchProcessedEvents is non-nil and registered as GAUGE", func(t *testing.T) {
		if SyntheticSearchProcessedEvents == nil {
			t.Fatal("SyntheticSearchProcessedEvents is nil after init()")
		}
		SyntheticSearchProcessedEvents.WithLabelValues(synTestNamespace, synTestCluster, synTestClusterState, synTestMonitor).Set(344)
		assertMetricRegistered(t, "humio_synthetic_search_processed_events", io_prometheus_client.MetricType_GAUGE)
	})

	t.Run("SyntheticProbeErrorsTotal is non-nil and registered as COUNTER", func(t *testing.T) {
		if SyntheticProbeErrorsTotal == nil {
			t.Fatal("SyntheticProbeErrorsTotal is nil after init()")
		}
		SyntheticProbeErrorsTotal.WithLabelValues(synTestNamespace, synTestCluster, synTestClusterState, synTestMonitor, synTestProbeType, "error").Inc()
		assertMetricRegistered(t, "humio_synthetic_probe_errors_total", io_prometheus_client.MetricType_COUNTER)
	})

	t.Run("SyntheticProbeUp is non-nil and registered as GAUGE", func(t *testing.T) {
		if SyntheticProbeUp == nil {
			t.Fatal("SyntheticProbeUp is nil after init()")
		}
		SyntheticProbeUp.WithLabelValues(synTestNamespace, synTestCluster, synTestClusterState, synTestMonitor, synTestProbeType).Set(1)
		assertMetricRegistered(t, "humio_synthetic_probe_up", io_prometheus_client.MetricType_GAUGE)
	})
}

// --- label set tests ---

func TestSyntheticMonitorMetrics_Labels(t *testing.T) {
	requireMetricsRegistered(t)
	t.Run("SyntheticHealthCheck has 5 labels: namespace,cluster,cluster_state,monitor,check", func(t *testing.T) {
		SyntheticHealthCheck.WithLabelValues(synTestNamespace, synTestCluster, synTestClusterState, synTestMonitor, "label-test-check").Set(1)
		assertLabelNames(t, "humio_synthetic_health_check",
			[]string{"check", "cluster", "cluster_state", "monitor", "namespace"}, // alphabetical in proto
		)
	})

	t.Run("SyntheticIngestLatency has 4 labels: namespace,cluster,cluster_state,monitor", func(t *testing.T) {
		SyntheticIngestLatency.WithLabelValues(synTestNamespace, synTestCluster, synTestClusterState, "label-test-mon").Observe(0.5)
		assertLabelNames(t, "humio_synthetic_ingest_latency_seconds",
			[]string{"cluster", "cluster_state", "monitor", "namespace"},
		)
	})

	t.Run("SyntheticProbeCyclesTotal has 6 labels: namespace,cluster,cluster_state,monitor,probe_type,result", func(t *testing.T) {
		SyntheticProbeCyclesTotal.WithLabelValues(synTestNamespace, synTestCluster, synTestClusterState, "label-test-mon", "search", "failure").Inc()
		assertLabelNames(t, "humio_synthetic_probe_cycles_total",
			[]string{"cluster", "cluster_state", "monitor", "namespace", "probe_type", "result"},
		)
	})

	t.Run("SyntheticProbeErrorsTotal has 6 labels: namespace,cluster,cluster_state,monitor,probe_type,reason", func(t *testing.T) {
		SyntheticProbeErrorsTotal.WithLabelValues(synTestNamespace, synTestCluster, synTestClusterState, "label-test-mon", "ingest", "error").Inc()
		assertLabelNames(t, "humio_synthetic_probe_errors_total",
			[]string{"cluster", "cluster_state", "monitor", "namespace", "probe_type", "reason"},
		)
	})

	t.Run("SyntheticProbeUp has 5 labels: namespace,cluster,cluster_state,monitor,probe_type", func(t *testing.T) {
		SyntheticProbeUp.WithLabelValues(synTestNamespace, synTestCluster, synTestClusterState, "label-test-mon", "search").Set(1)
		assertLabelNames(t, "humio_synthetic_probe_up",
			[]string{"cluster", "cluster_state", "monitor", "namespace", "probe_type"},
		)
	})
}

// --- set/observe value tests ---

func TestSyntheticMonitorMetrics_SetValues(t *testing.T) {
	requireMetricsRegistered(t)
	t.Run("SyntheticHealthCheck gauge can be set and read back", func(t *testing.T) {
		SyntheticHealthCheck.WithLabelValues(synTestNamespace, synTestCluster, synTestClusterState, "set-mon", "ingest").Set(2)
		got := getSyntheticGaugeValue(t, "humio_synthetic_health_check", map[string]string{
			"namespace": synTestNamespace, "cluster": synTestCluster, "cluster_state": synTestClusterState,
			"monitor": "set-mon", "check": "ingest",
		})
		if got != 2.0 {
			t.Errorf("expected gauge 2.0, got %f", got)
		}
	})

	t.Run("SyntheticIngestLatency histogram count increases on observe", func(t *testing.T) {
		labels := map[string]string{
			"namespace": synTestNamespace, "cluster": synTestCluster, "cluster_state": synTestClusterState,
			"monitor": "hist-mon",
		}
		before := getIngestLatencyCount(t, labels)
		SyntheticIngestLatency.WithLabelValues(synTestNamespace, synTestCluster, synTestClusterState, "hist-mon").Observe(1.5)
		after := getIngestLatencyCount(t, labels)
		if after != before+1 {
			t.Errorf("expected histogram count +1, got before=%d after=%d", before, after)
		}
	})

	t.Run("SyntheticProbeErrorsTotal counter increments", func(t *testing.T) {
		labels := map[string]string{
			"namespace": synTestNamespace, "cluster": synTestCluster, "cluster_state": synTestClusterState,
			"monitor": "err-mon", "probe_type": "health", "reason": "error",
		}
		before := getSyntheticCounterValue(t, "humio_synthetic_probe_errors_total", labels)
		SyntheticProbeErrorsTotal.WithLabelValues(synTestNamespace, synTestCluster, synTestClusterState, "err-mon", "health", "error").Inc()
		after := getSyntheticCounterValue(t, "humio_synthetic_probe_errors_total", labels)
		if after != before+1 {
			t.Errorf("expected counter +1, got before=%f after=%f", before, after)
		}
	})

	t.Run("SyntheticProbeUp gauge can be set to 1 and 0", func(t *testing.T) {
		labels := map[string]string{
			"namespace": synTestNamespace, "cluster": synTestCluster, "cluster_state": synTestClusterState,
			"monitor": "up-mon", "probe_type": "health",
		}
		SyntheticProbeUp.WithLabelValues(synTestNamespace, synTestCluster, synTestClusterState, "up-mon", "health").Set(1)
		got := getSyntheticGaugeValue(t, "humio_synthetic_probe_up", labels)
		if got != 1.0 {
			t.Errorf("expected gauge 1.0, got %f", got)
		}

		SyntheticProbeUp.WithLabelValues(synTestNamespace, synTestCluster, synTestClusterState, "up-mon", "health").Set(0)
		got = getSyntheticGaugeValue(t, "humio_synthetic_probe_up", labels)
		if got != 0.0 {
			t.Errorf("expected gauge 0.0, got %f", got)
		}
	})
}

// --- delete label values tests ---

func TestSyntheticMonitorMetrics_DeleteLabelValues(t *testing.T) {
	requireMetricsRegistered(t)
	t.Run("SyntheticHealthCheck DeleteLabelValues returns true for existing series", func(t *testing.T) {
		SyntheticHealthCheck.WithLabelValues(synTestNamespace, synTestCluster, synTestClusterState, "del-mon", "ingest").Set(1)
		ok := SyntheticHealthCheck.DeleteLabelValues(synTestNamespace, synTestCluster, synTestClusterState, "del-mon", "ingest")
		if !ok {
			t.Error("expected DeleteLabelValues to return true for existing series")
		}
	})

	t.Run("SyntheticProbeUp DeleteLabelValues returns false for non-existent series", func(t *testing.T) {
		ok := SyntheticProbeUp.DeleteLabelValues(synTestNamespace, synTestCluster, synTestClusterState, "nonexistent-mon", "nonexistent-probe")
		if ok {
			t.Error("expected DeleteLabelValues to return false for non-existent series")
		}
	})

	t.Run("SyntheticIngestLatency DeleteLabelValues removes series", func(t *testing.T) {
		SyntheticIngestLatency.WithLabelValues(synTestNamespace, synTestCluster, synTestClusterState, "del-hist-mon").Observe(1.0)
		ok := SyntheticIngestLatency.DeleteLabelValues(synTestNamespace, synTestCluster, synTestClusterState, "del-hist-mon")
		if !ok {
			t.Error("expected DeleteLabelValues to return true for existing histogram series")
		}
	})

	t.Run("SyntheticProbeErrorsTotal DeleteLabelValues removes series", func(t *testing.T) {
		SyntheticProbeErrorsTotal.WithLabelValues(synTestNamespace, synTestCluster, synTestClusterState, "del-err-mon", "ingest", "error").Inc()
		ok := SyntheticProbeErrorsTotal.DeleteLabelValues(synTestNamespace, synTestCluster, synTestClusterState, "del-err-mon", "ingest", "error")
		if !ok {
			t.Error("expected DeleteLabelValues to return true for existing counter series")
		}
	})
}

// --- helpers ---

// requireMetricsRegistered fatals if any metric var is nil, preventing panics in dependent tests.
func requireMetricsRegistered(t *testing.T) {
	t.Helper()
	if SyntheticHealthCheck == nil || SyntheticIngestLatency == nil || SyntheticProbeCyclesTotal == nil ||
		SyntheticProbeErrorsTotal == nil || SyntheticProbeUp == nil || SyntheticSearchProcessedEvents == nil {
		t.Fatal("metric vars are nil — init() has not registered them")
	}
}

// assertMetricRegistered checks that a metric with the given name and type exists in the registry.
func assertMetricRegistered(t *testing.T, name string, expectedType io_prometheus_client.MetricType) {
	t.Helper()
	metricFamilies, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatalf("failed to gather metrics: %v", err)
	}
	for _, mf := range metricFamilies {
		if mf.GetName() == name {
			if mf.GetType() != expectedType {
				t.Errorf("metric %s: expected type %v, got %v", name, expectedType, mf.GetType())
			}
			return
		}
	}
	t.Errorf("metric %s not found in registry", name)
}

// assertLabelNames verifies the label names (sorted) on the first metric in a family.
func assertLabelNames(t *testing.T, metricName string, wantLabels []string) {
	t.Helper()
	metricFamilies, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatalf("failed to gather metrics: %v", err)
	}
	for _, mf := range metricFamilies {
		if mf.GetName() != metricName {
			continue
		}
		ms := mf.GetMetric()
		if len(ms) == 0 {
			t.Fatalf("metric %s has no samples", metricName)
		}
		gotLabels := make([]string, 0, len(ms[0].GetLabel()))
		for _, lp := range ms[0].GetLabel() {
			gotLabels = append(gotLabels, lp.GetName())
		}
		if len(gotLabels) != len(wantLabels) {
			t.Fatalf("metric %s: expected %d labels %v, got %d labels %v", metricName, len(wantLabels), wantLabels, len(gotLabels), gotLabels)
		}
		for i := range wantLabels {
			if gotLabels[i] != wantLabels[i] {
				t.Errorf("metric %s label[%d]: expected %q, got %q", metricName, i, wantLabels[i], gotLabels[i])
			}
		}
		return
	}
	t.Errorf("metric %s not found in registry", metricName)
}

// labelsMatch checks whether a metric's label pairs match the given map.
func labelsMatch(labelPairs []*io_prometheus_client.LabelPair, want map[string]string) bool {
	if len(labelPairs) != len(want) {
		return false
	}
	for _, lp := range labelPairs {
		v, ok := want[lp.GetName()]
		if !ok || v != lp.GetValue() {
			return false
		}
	}
	return true
}

// getSyntheticGaugeValue reads a gauge value from the registry matching the given name and labels.
func getSyntheticGaugeValue(t *testing.T, name string, labels map[string]string) float64 {
	t.Helper()
	metricFamilies, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatalf("failed to gather metrics: %v", err)
	}
	for _, mf := range metricFamilies {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			if labelsMatch(m.GetLabel(), labels) {
				if g := m.GetGauge(); g != nil {
					return g.GetValue()
				}
			}
		}
	}
	t.Fatalf("gauge %s with labels %v not found", name, labels)
	return 0
}

// getIngestLatencyCount reads the sample count of the ingest latency histogram from the registry.
func getIngestLatencyCount(t *testing.T, labels map[string]string) uint64 {
	const name = "humio_synthetic_ingest_latency_seconds"
	t.Helper()
	metricFamilies, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatalf("failed to gather metrics: %v", err)
	}
	for _, mf := range metricFamilies {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			if labelsMatch(m.GetLabel(), labels) {
				if h := m.GetHistogram(); h != nil {
					return h.GetSampleCount()
				}
			}
		}
	}
	return 0
}

// getSyntheticCounterValue sums the counter series of name whose labels include labels, so a
// caller that leaves out a label (e.g. reason) gets the total over all of its values.
func getSyntheticCounterValue(t *testing.T, name string, labels map[string]string) float64 {
	t.Helper()
	metricFamilies, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatalf("failed to gather metrics: %v", err)
	}
	var total float64
	for _, mf := range metricFamilies {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			if labelsInclude(m.GetLabel(), labels) {
				if c := m.GetCounter(); c != nil {
					total += c.GetValue()
				}
			}
		}
	}
	return total
}

// labelsInclude reports whether labelPairs has every label in want, with the same value.
func labelsInclude(labelPairs []*io_prometheus_client.LabelPair, want map[string]string) bool {
	found := 0
	for _, lp := range labelPairs {
		if v, ok := want[lp.GetName()]; ok {
			if v != lp.GetValue() {
				return false
			}
			found++
		}
	}
	return found == len(want)
}
