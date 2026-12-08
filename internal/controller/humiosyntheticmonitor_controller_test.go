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
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	humioapi "github.com/humio/humio-operator/internal/api"
	"github.com/humio/humio-operator/internal/humio"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

const (
	hsmTestNamespace      = "default"
	hsmTestClusterName    = "test-cluster"
	hsmTestRepoName       = "test-repo"
	hsmTestMonitorName    = "test-monitor"
	hsmTestExportRepoName = "export-repo"
)

// ingestCall records arguments from an IngestSyntheticEvent call.
type ingestCall struct {
	Repository string
	EventID    string
	TraceID    string
}

// --- test helpers ---

func hsmTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	utilruntime.Must(humiov1alpha1.AddToScheme(s))
	return s
}

func hsmTestExternalCluster() *humiov1alpha1.HumioExternalCluster {
	return &humiov1alpha1.HumioExternalCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      hsmTestClusterName,
			Namespace: hsmTestNamespace,
		},
		Spec: humiov1alpha1.HumioExternalClusterSpec{ //nolint:gosec // G101: secret name reference in test fixture, not a credential literal
			Url:                "http://humio.example.com",
			APITokenSecretName: "humio-api-token",
			Insecure:           true,
		},
	}
}

func hsmTestAPITokenSecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "humio-api-token",
			Namespace: hsmTestNamespace,
		},
		Data: map[string][]byte{
			"token": []byte("test-token"),
		},
	}
}

func hsmTestMonitor() *humiov1alpha1.HumioSyntheticMonitor {
	return &humiov1alpha1.HumioSyntheticMonitor{
		ObjectMeta: metav1.ObjectMeta{
			Name:       hsmTestMonitorName,
			Namespace:  hsmTestNamespace,
			Generation: 1,
		},
		Spec: humiov1alpha1.HumioSyntheticMonitorSpec{
			ExternalClusterName: hsmTestClusterName,
			RepositoryName:      hsmTestRepoName,
			HealthProbe: &humiov1alpha1.HealthProbeSpec{
				Enabled:         true,
				IntervalSeconds: 30,
				TimeoutSeconds:  10,
			},
		},
	}
}

func hsmTestReconciler(t *testing.T, k8sClient client.Client) *HumioSyntheticMonitorReconciler {
	t.Helper()
	enableFinalizers := true
	return &HumioSyntheticMonitorReconciler{
		Client:    k8sClient,
		APIReader: k8sClient,
		CommonConfig: CommonConfig{
			RequeuePeriod:              30 * time.Second,
			CriticalErrorRequeuePeriod: 5 * time.Second,
			EnableFinalizers:           &enableFinalizers,
		},
		BaseLogger:          logr.Discard(),
		Log:                 logr.Discard(),
		HumioClient:         humio.NewMockClient(),
		Namespace:           "",
		EmittedHealthChecks: &EmittedHealthChecks{},
	}
}

func hsmTestRequest() ctrl.Request {
	return ctrl.Request{
		NamespacedName: types.NamespacedName{
			Namespace: hsmTestNamespace,
			Name:      hsmTestMonitorName,
		},
	}
}

// hsmReconcileFixture returns a reconciler backed by mock and a fake client that holds hsm
// (with the finalizer added and its spec already observed, so Reconcile goes straight to
// probing), the test cluster, its API token Secret, and objs.
func hsmReconcileFixture(t *testing.T, mock *testSyntheticMock, hsm *humiov1alpha1.HumioSyntheticMonitor, objs ...client.Object) *HumioSyntheticMonitorReconciler {
	t.Helper()
	hsm.Finalizers = []string{HumioFinalizer}
	hsm.Status.ObservedGeneration = hsm.Generation
	k8sClient := fake.NewClientBuilder().
		WithScheme(hsmTestScheme(t)).
		WithObjects(append([]client.Object{hsm, hsmTestExternalCluster(), hsmTestAPITokenSecret()}, objs...)...).
		WithStatusSubresource(&humiov1alpha1.HumioSyntheticMonitor{}, &humiov1alpha1.HumioRepository{}).
		Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock
	return r
}

// hsmReconcile reconciles hsm once, requires it to succeed, and returns the result and the
// stored object.
func hsmReconcile(t *testing.T, r *HumioSyntheticMonitorReconciler, hsm *humiov1alpha1.HumioSyntheticMonitor) (ctrl.Result, *humiov1alpha1.HumioSyntheticMonitor) {
	t.Helper()
	result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(hsm)})
	require.NoError(t, err)
	stored := &humiov1alpha1.HumioSyntheticMonitor{}
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(hsm), stored))
	return result, stored
}

// hsmReadyCondition returns the Ready condition of hsm and fails the test if it is not set.
func hsmReadyCondition(t *testing.T, hsm *humiov1alpha1.HumioSyntheticMonitor) *metav1.Condition {
	t.Helper()
	readyCond := meta.FindStatusCondition(hsm.Status.Conditions, humiov1alpha1.HumioSyntheticMonitorConditionTypeReady)
	require.NotNil(t, readyCond, "Ready condition must be set")
	return readyCond
}

// --- tests ---

// TestHumioSyntheticMonitorReconcile_MissingCR verifies that reconciling a
// non-existent CR returns no error and no requeue.
func TestHumioSyntheticMonitorReconcile_MissingCR(t *testing.T) {
	scheme := hsmTestScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := hsmTestReconciler(t, k8sClient)

	result, err := r.Reconcile(context.Background(), hsmTestRequest())

	require.NoError(t, err, "reconciling a deleted/missing CR must not return an error")
	assert.Equal(t, ctrl.Result{}, result, "must return empty result (no requeue)")
}

// TestHumioSyntheticMonitorReconcile_FinalizerAdded verifies that the first
// reconcile of a new CR adds the finalizer and requeues.
func TestHumioSyntheticMonitorReconcile_FinalizerAdded(t *testing.T) {
	scheme := hsmTestScheme(t)
	hsm := hsmTestMonitor()

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(hsm, hsmTestExternalCluster(), hsmTestAPITokenSecret()).
		WithStatusSubresource(&humiov1alpha1.HumioSyntheticMonitor{}).
		Build()
	r := hsmTestReconciler(t, k8sClient)

	result, err := r.Reconcile(context.Background(), hsmTestRequest())
	require.NoError(t, err)
	assert.NotEqual(t, ctrl.Result{}, result, "expected a requeue after adding finalizer")

	// Verify finalizer was persisted on the CR.
	updated := &humiov1alpha1.HumioSyntheticMonitor{}
	require.NoError(t, k8sClient.Get(context.Background(), hsmTestRequest().NamespacedName, updated))
	assert.Contains(t, updated.GetFinalizers(), HumioFinalizer,
		"finalizer %q must be present after first reconcile", HumioFinalizer)
}

// TestHumioSyntheticMonitorReconcile_ClusterNotFound verifies that when the
// referenced cluster cannot be resolved, the controller sets Ready=False with
// ConfigError and requeues with CriticalErrorRequeuePeriod. The error is reported
// on the condition, not returned: controller-runtime ignores RequeueAfter when
// Reconcile returns an error.
func TestHumioSyntheticMonitorReconcile_ClusterNotFound(t *testing.T) {
	scheme := hsmTestScheme(t)
	hsm := hsmTestMonitor()
	hsm.Finalizers = []string{HumioFinalizer}
	// Intentionally omit the HumioExternalCluster so cluster resolution fails.
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(hsm).
		WithStatusSubresource(&humiov1alpha1.HumioSyntheticMonitor{}).
		Build()
	r := hsmTestReconciler(t, k8sClient)

	result, err := r.Reconcile(context.Background(), hsmTestRequest())

	require.NoError(t, err, "an error would make controller-runtime discard RequeueAfter")
	assert.Equal(t, 5*time.Second, result.RequeueAfter,
		"must requeue with CriticalErrorRequeuePeriod")

	// Verify the Ready condition was set.
	updated := &humiov1alpha1.HumioSyntheticMonitor{}
	require.NoError(t, k8sClient.Get(context.Background(), hsmTestRequest().NamespacedName, updated))

	readyCond := meta.FindStatusCondition(updated.Status.Conditions, humiov1alpha1.HumioSyntheticMonitorConditionTypeReady)
	require.NotNil(t, readyCond, "Ready condition must be set")
	assert.Equal(t, metav1.ConditionFalse, readyCond.Status)
	assert.Equal(t, humiov1alpha1.HumioSyntheticMonitorReasonConfigError, readyCond.Reason)
}

// TestHumioSyntheticMonitorReconcile_Deletion verifies that when a CR has a
// deletion timestamp and the finalizer is present, the controller removes the
// finalizer and requeues.
func TestHumioSyntheticMonitorReconcile_Deletion(t *testing.T) {
	scheme := hsmTestScheme(t)
	hsm := hsmTestMonitor()
	hsm.Finalizers = []string{HumioFinalizer}
	now := metav1.Now()
	hsm.DeletionTimestamp = &now

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(hsm).
		WithStatusSubresource(&humiov1alpha1.HumioSyntheticMonitor{}).
		Build()
	r := hsmTestReconciler(t, k8sClient)

	result, err := r.Reconcile(context.Background(), hsmTestRequest())
	require.NoError(t, err)
	assert.NotEqual(t, ctrl.Result{}, result, "expected a requeue after removing finalizer")

	// After single-phase deletion the fake client GCs the object once the last
	// finalizer is removed (DeletionTimestamp + empty finalizers), matching real
	// Kubernetes GC behavior. Verify HumioFinalizer is gone: object is either
	// absent (GC'd) or present without the finalizer.
	updated := &humiov1alpha1.HumioSyntheticMonitor{}
	getErr := k8sClient.Get(context.Background(), hsmTestRequest().NamespacedName, updated)
	if getErr == nil {
		assert.NotContains(t, updated.GetFinalizers(), HumioFinalizer,
			"finalizer must be removed after deletion reconcile")
	} else {
		require.True(t, k8serrors.IsNotFound(getErr),
			"only acceptable post-deletion error is NotFound — object GC'd after last finalizer removed")
	}
}

// TestHumioSyntheticMonitorReconcile_DeletionSkipsFinalizerCleanup verifies that deleting a monitor
// whose finalizer is skipped (finalizers disabled for the operator, or the force-finalize
// annotation set) removes the finalizer without cleanup, leaving the monitor's metric series in
// place, and never adds the finalizer to a live monitor while finalizers are disabled.
func TestHumioSyntheticMonitorReconcile_DeletionSkipsFinalizerCleanup(t *testing.T) {
	disabled := false
	tests := []struct {
		name             string
		enableFinalizers *bool
		annotations      map[string]string
	}{
		{name: "finalizers disabled", enableFinalizers: &disabled},
		{name: "force-finalize annotation", annotations: map[string]string{ForceFinalizerAnnotation: ForceFinalizerAnnotationValue}},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			monitor := fmt.Sprintf("hsm-skip-finalizer-%d", i)
			labels := []string{hsmTestNamespace, hsmTestClusterName, "Managed", monitor, probeTypeHealth}
			hsmCleanupMetrics(t, monitor)
			SyntheticProbeUp.WithLabelValues(labels...).Set(1)

			hsm := hsmTestMonitor()
			hsm.Name = monitor
			hsm.Annotations = tt.annotations
			hsm.Finalizers = []string{HumioFinalizer}
			now := metav1.Now()
			hsm.DeletionTimestamp = &now
			k8sClient := fake.NewClientBuilder().WithScheme(hsmTestScheme(t)).WithObjects(hsm).Build()
			r := hsmTestReconciler(t, k8sClient)
			if tt.enableFinalizers != nil {
				r.EnableFinalizers = tt.enableFinalizers
			}
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(hsm)}

			result, err := r.Reconcile(context.Background(), req)
			require.NoError(t, err)
			assert.NotEqual(t, ctrl.Result{}, result, "expected a requeue after removing the finalizer")
			stored := &humiov1alpha1.HumioSyntheticMonitor{}
			getErr := k8sClient.Get(context.Background(), req.NamespacedName, stored)
			if getErr == nil {
				assert.NotContains(t, stored.GetFinalizers(), HumioFinalizer)
			} else {
				require.True(t, k8serrors.IsNotFound(getErr), "the only acceptable error is NotFound, once the last finalizer is gone")
			}
			assert.Equal(t, 1.0, getSyntheticGaugeValue(t, "humio_synthetic_probe_up", map[string]string{
				"namespace": hsmTestNamespace, "cluster": hsmTestClusterName,
				"cluster_state": "Managed", "monitor": monitor, "probe_type": probeTypeHealth,
			}), "a skipped finalizer does no cleanup, so the series stay")
		})
	}

	t.Run("a live monitor gets no finalizer while finalizers are disabled", func(t *testing.T) {
		mock := newTestSyntheticMock()
		mock.healthResp = &humio.HealthResponse{Status: "OK"}
		hsm := hsmTestMonitor()
		hsm.Name = "hsm-no-finalizer"
		hsmCleanupMetrics(t, hsm.Name)
		hsm.Status.ObservedGeneration = hsm.Generation
		k8sClient := fake.NewClientBuilder().
			WithScheme(hsmTestScheme(t)).
			WithObjects(hsm, hsmTestExternalCluster(), hsmTestAPITokenSecret()).
			WithStatusSubresource(&humiov1alpha1.HumioSyntheticMonitor{}).
			Build()
		r := hsmTestReconciler(t, k8sClient)
		r.HumioClient = mock
		r.EnableFinalizers = &disabled

		_, stored := hsmReconcile(t, r, hsm)

		assert.Empty(t, stored.GetFinalizers())
		require.NotNil(t, stored.Status.HealthProbe, "the probes still run")
		assert.True(t, stored.Status.HealthProbe.LastSuccess)
	})
}

// TestHumioSyntheticMonitor_SetReadyCondition verifies that setReadyCondition sets
// the Ready condition in memory with ObservedGeneration matching the CR's generation,
// and leaves persisting it to the caller's next status update.
func TestHumioSyntheticMonitor_SetReadyCondition(t *testing.T) {
	scheme := hsmTestScheme(t)
	hsm := hsmTestMonitor()
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(hsm).
		WithStatusSubresource(&humiov1alpha1.HumioSyntheticMonitor{}).
		Build()
	r := hsmTestReconciler(t, k8sClient)

	r.setReadyCondition(hsm, metav1.ConditionTrue, humiov1alpha1.HumioSyntheticMonitorReasonReady, "all probes healthy")

	readyCond := meta.FindStatusCondition(hsm.Status.Conditions, humiov1alpha1.HumioSyntheticMonitorConditionTypeReady)
	require.NotNil(t, readyCond, "Ready condition must exist after setReadyCondition")
	assert.Equal(t, metav1.ConditionTrue, readyCond.Status)
	assert.Equal(t, humiov1alpha1.HumioSyntheticMonitorReasonReady, readyCond.Reason)
	assert.Equal(t, hsm.Generation, readyCond.ObservedGeneration,
		"ObservedGeneration must match CR generation")

	// Nothing is written until the caller updates the status.
	stored := &humiov1alpha1.HumioSyntheticMonitor{}
	require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKeyFromObject(hsm), stored))
	assert.Empty(t, stored.Status.Conditions, "setReadyCondition must not write to the API server")
}

// TestHumioSyntheticMonitor_UpdateReadyCondition verifies how the Ready condition is derived
// from the last result of each enabled probe and from the ingest client resolution.
func TestHumioSyntheticMonitor_UpdateReadyCondition(t *testing.T) {
	executedAt := metav1.Now()
	healthResult := func(success bool) *humiov1alpha1.HealthProbeStatus {
		return &humiov1alpha1.HealthProbeStatus{LastExecutedAt: executedAt, LastSuccess: success}
	}
	ingestResult := func(success bool) *humiov1alpha1.IngestProbeStatus {
		return &humiov1alpha1.IngestProbeStatus{LastExecutedAt: executedAt, LastSuccess: success}
	}
	searchResult := func(success bool) *humiov1alpha1.SearchProbeStatus {
		return &humiov1alpha1.SearchProbeStatus{LastExecutedAt: executedAt, LastSuccess: success}
	}

	tests := []struct {
		name        string
		mutate      func(hsm *humiov1alpha1.HumioSyntheticMonitor)
		configErr   error
		wantStatus  metav1.ConditionStatus
		wantReason  string
		wantMessage string
	}{
		{
			name: "all enabled probes healthy",
			mutate: func(hsm *humiov1alpha1.HumioSyntheticMonitor) {
				hsm.Spec.IngestProbe = hsmIngestSpec()
				hsm.Status.HealthProbe = healthResult(true)
				hsm.Status.IngestProbe = ingestResult(true)
			},
			wantStatus:  metav1.ConditionTrue,
			wantReason:  humiov1alpha1.HumioSyntheticMonitorReasonReady,
			wantMessage: "all enabled probes are healthy",
		},
		{
			name: "failing probes are named",
			mutate: func(hsm *humiov1alpha1.HumioSyntheticMonitor) {
				hsm.Spec.IngestProbe = hsmIngestSpec()
				hsm.Spec.SearchProbe = hsmSearchSpec()
				hsm.Status.HealthProbe = healthResult(false)
				hsm.Status.IngestProbe = ingestResult(true)
				hsm.Status.SearchProbe = searchResult(false)
			},
			wantStatus:  metav1.ConditionFalse,
			wantReason:  humiov1alpha1.HumioSyntheticMonitorReasonProbesFailing,
			wantMessage: "failing probes: health, search",
		},
		{
			name: "a failing probe outweighs a probe without a result",
			mutate: func(hsm *humiov1alpha1.HumioSyntheticMonitor) {
				hsm.Spec.IngestProbe = hsmIngestSpec()
				hsm.Status.HealthProbe = healthResult(false)
			},
			wantStatus:  metav1.ConditionFalse,
			wantReason:  humiov1alpha1.HumioSyntheticMonitorReasonProbesFailing,
			wantMessage: "failing probes: health",
		},
		{
			name: "a failing probe outweighs an invalid ingest timestamp",
			mutate: func(hsm *humiov1alpha1.HumioSyntheticMonitor) {
				hsm.Spec.IngestProbe = hsmIngestSpec()
				hsm.Status.HealthProbe = healthResult(false)
				hsm.Status.IngestProbe = ingestResult(true)
				hsm.Status.IngestProbe.LastInvalidLatencyMs = (-16 * time.Hour).Milliseconds()
			},
			wantStatus:  metav1.ConditionFalse,
			wantReason:  humiov1alpha1.HumioSyntheticMonitorReasonProbesFailing,
			wantMessage: "failing probes: health",
		},
		{
			name: "an invalid ingest timestamp is reported while no probe fails",
			mutate: func(hsm *humiov1alpha1.HumioSyntheticMonitor) {
				hsm.Spec.IngestProbe = hsmIngestSpec()
				hsm.Status.HealthProbe = healthResult(true)
				hsm.Status.IngestProbe = ingestResult(true)
				hsm.Status.IngestProbe.LastInvalidLatencyMs = (-16 * time.Hour).Milliseconds()
			},
			wantStatus:  metav1.ConditionFalse,
			wantReason:  humiov1alpha1.HumioSyntheticMonitorReasonIngestTimestampInvalid,
			wantMessage: "LogScale stored the ingest probe event with @ingesttimestamp 16h0m0s before its @timestamp; its latency was not counted",
		},
		{
			name: "unchanged while a probe has no result",
			mutate: func(hsm *humiov1alpha1.HumioSyntheticMonitor) {
				meta.SetStatusCondition(&hsm.Status.Conditions, metav1.Condition{
					Type:    humiov1alpha1.HumioSyntheticMonitorConditionTypeReady,
					Status:  metav1.ConditionFalse,
					Reason:  humiov1alpha1.HumioSyntheticMonitorReasonConfigError,
					Message: "repository not found: " + hsmTestRepoName,
				})
				hsm.Spec.IngestProbe = hsmIngestSpec()
				hsm.Status.HealthProbe = healthResult(true)
				// The ingest probe has posted its first event but not verified it yet.
				hsm.Status.IngestProbe = &humiov1alpha1.IngestProbeStatus{EventID: "evt-1"}
			},
			wantStatus:  metav1.ConditionFalse,
			wantReason:  humiov1alpha1.HumioSyntheticMonitorReasonConfigError,
			wantMessage: "repository not found: " + hsmTestRepoName,
		},
		{
			name: "disabled probes are ignored",
			mutate: func(hsm *humiov1alpha1.HumioSyntheticMonitor) {
				hsm.Spec.IngestProbe = hsmIngestSpec()
				hsm.Spec.IngestProbe.Enabled = false
				hsm.Status.HealthProbe = healthResult(true)
				hsm.Status.IngestProbe = ingestResult(false)
			},
			wantStatus:  metav1.ConditionTrue,
			wantReason:  humiov1alpha1.HumioSyntheticMonitorReasonReady,
			wantMessage: "all enabled probes are healthy",
		},
		{
			name: "no probes enabled",
			mutate: func(hsm *humiov1alpha1.HumioSyntheticMonitor) {
				hsm.Spec.HealthProbe = nil
			},
			wantStatus:  metav1.ConditionTrue,
			wantReason:  humiov1alpha1.HumioSyntheticMonitorReasonReady,
			wantMessage: "no probes enabled",
		},
		{
			name: "ingest client resolution failed",
			mutate: func(hsm *humiov1alpha1.HumioSyntheticMonitor) {
				hsm.Status.HealthProbe = healthResult(true)
			},
			configErr:   fmt.Errorf(`key "token" not found in secret ingest-secret`),
			wantStatus:  metav1.ConditionFalse,
			wantReason:  humiov1alpha1.HumioSyntheticMonitorReasonConfigError,
			wantMessage: `ingest client resolution failed: key "token" not found in secret ingest-secret`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := hsmTestReconciler(t, nil)
			hsm := hsmTestMonitor()
			tt.mutate(hsm)

			r.updateReadyCondition(hsm, tt.configErr)

			readyCond := hsmReadyCondition(t, hsm)
			assert.Equal(t, tt.wantStatus, readyCond.Status)
			assert.Equal(t, tt.wantReason, readyCond.Reason)
			assert.Equal(t, tt.wantMessage, readyCond.Message)
		})
	}
}

// TestHumioSyntheticMonitorReconcile_SpecChangeDetection verifies that when
// generation != observedGeneration the controller deletes the gauge series emitted under the
// old spec and discards all probe state.
func TestHumioSyntheticMonitorReconcile_SpecChangeDetection(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.healthResp = &humio.HealthResponse{Status: "OK"}

	scheme := hsmTestScheme(t)
	hsm := hsmTestMonitor()
	hsm.Finalizers = []string{HumioFinalizer}
	hsm.Generation = 2
	hsm.Status = humiov1alpha1.HumioSyntheticMonitorStatus{
		ObservedGeneration: 1,
		IngestProbe: &humiov1alpha1.IngestProbeStatus{
			EventID: "evt-123",
		},
		SearchProbe: &humiov1alpha1.SearchProbeStatus{
			LastExecutedAt: metav1.Now(),
			LastSuccess:    true,
		},
	}
	// A series emitted under the old spec, for a probe the new spec no longer enables.
	SyntheticProbeUp.WithLabelValues(hsmTestNamespace, hsmTestClusterName, "External", hsmTestMonitorName, "search").Set(1)

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(hsm, hsmTestExternalCluster(), hsmTestAPITokenSecret()).
		WithStatusSubresource(&humiov1alpha1.HumioSyntheticMonitor{}).
		Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock

	_, err := r.Reconcile(context.Background(), hsmTestRequest())
	require.NoError(t, err)

	updated := &humiov1alpha1.HumioSyntheticMonitor{}
	require.NoError(t, k8sClient.Get(context.Background(), hsmTestRequest().NamespacedName, updated))

	assert.Zero(t, mock.deleteJobCalls, "no search query job outlives a reconcile, so there is none to delete")
	// Ingest and search are disabled in the new spec, so nothing recreates their state.
	assert.Nil(t, updated.Status.IngestProbe, "ingest probe state must be discarded on spec change")
	assert.Nil(t, updated.Status.SearchProbe, "search probe state must be discarded on spec change")
	assert.False(t,
		SyntheticProbeUp.DeleteLabelValues(hsmTestNamespace, hsmTestClusterName, "External", hsmTestMonitorName, "search"),
		"metric series emitted under the old spec must be deleted on spec change")

	// ObservedGeneration must match the new generation.
	assert.Equal(t, int64(2), updated.Status.ObservedGeneration,
		"observedGeneration must be updated to current generation")
}

// --- Health Probe Tests ---

// testSyntheticMock wraps MockClientConfig to control probe responses in tests.
type testSyntheticMock struct {
	*humio.MockClientConfig
	healthResp      *humio.HealthResponse
	healthErr       error
	healthBlocks    bool // HealthJSON blocks until its ctx is done, like an unresponsive cluster
	healthPanics    bool // HealthJSON panics, like a bug in a probe
	ingestErr       error
	ingestCalls     []ingestCall          // tracks all IngestSyntheticEvent calls
	exportIngestErr error                 // error returned only for export repo calls
	searchEvent     *humio.SyntheticEvent // nil: the verify search doesn't find the event
	searchErr       error
	verifyRepos     []string // repository of each SearchSyntheticEvent call
	queryJobRepos   []string // repository of each CreateSearchQueryJob, PollSearchQueryJob and DeleteSearchQueryJob call, in order
	createJobErr    error
	createJobCalls  int
	createJobQuery  string // queryString and window of the last CreateSearchQueryJob call
	createJobWindow string
	pollSequence    []pollEntry
	pollResult      *humio.QueryJobResult // nil: the poll reports a finished search; see hsmDoneResult
	pollDelay       time.Duration         // each poll takes this long, or until its ctx is done
	deleteJobCalls  int
	deleteDeadline  time.Time // ctx deadline of the last DeleteSearchQueryJob call; zero if none
	pollCallCount   int
	httpClientCalls []httpClientCall // tracks all GetHumioHttpClient calls
}

// pollEntry is one PollSearchQueryJob return value in a sequence.
type pollEntry struct {
	Result *humio.QueryJobResult
	Err    error
}

// hsmDoneResult returns a finished, clean search that scanned processed events.
func hsmDoneResult(processed uint64) *humio.QueryJobResult {
	return &humio.QueryJobResult{Done: true, Metadata: humio.QueryJobMetadata{ProcessedEvents: processed}}
}

// httpClientCall records arguments from a GetHumioHttpClient call.
type httpClientCall struct {
	Config  humioapi.Config
	Request ctrl.Request
}

func newTestSyntheticMock() *testSyntheticMock {
	return &testSyntheticMock{
		MockClientConfig: humio.NewMockClient(),
	}
}

// GetHumioHttpClient builds the client from the given config, unlike the base mock, so
// tests can check which config and cache key the controller used.
func (m *testSyntheticMock) GetHumioHttpClient(config *humioapi.Config, req ctrl.Request) *humioapi.Client {
	m.httpClientCalls = append(m.httpClientCalls, httpClientCall{Config: *config, Request: req})
	return humioapi.NewClient(*config)
}

func (m *testSyntheticMock) HealthJSON(ctx context.Context, _ *humioapi.Client) (*humio.HealthResponse, error) {
	if m.healthPanics {
		panic("health probe bug")
	}
	if m.healthBlocks {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return m.healthResp, m.healthErr
}

func (m *testSyntheticMock) IngestSyntheticEvent(_ context.Context, _ *humioapi.Client, repo string, eventID string, traceID string) error {
	m.ingestCalls = append(m.ingestCalls, ingestCall{Repository: repo, EventID: eventID, TraceID: traceID})
	if m.exportIngestErr != nil && repo == hsmTestExportRepoName {
		return m.exportIngestErr
	}
	return m.ingestErr
}

func (m *testSyntheticMock) SearchSyntheticEvent(_ context.Context, _ *humioapi.Client, repo string, _ string) (*humio.SyntheticEvent, error) {
	m.verifyRepos = append(m.verifyRepos, repo)
	return m.searchEvent, m.searchErr
}

// hsmFoundEvent returns a synthetic event that LogScale received ingestLatency after its @timestamp.
func hsmFoundEvent(ingestLatency time.Duration) *humio.SyntheticEvent {
	timestamp := time.UnixMilli(1794400153005)
	return &humio.SyntheticEvent{Timestamp: timestamp, IngestTimestamp: timestamp.Add(ingestLatency)}
}

func (m *testSyntheticMock) CreateSearchQueryJob(_ context.Context, _ *humioapi.Client, repo string, queryString string, window string) (string, error) {
	m.createJobCalls++
	m.queryJobRepos = append(m.queryJobRepos, repo)
	m.createJobQuery, m.createJobWindow = queryString, window
	return "", m.createJobErr
}

func (m *testSyntheticMock) PollSearchQueryJob(ctx context.Context, _ *humioapi.Client, repo string, _ string) (*humio.QueryJobResult, error) {
	idx := m.pollCallCount
	m.pollCallCount++
	m.queryJobRepos = append(m.queryJobRepos, repo)
	if m.pollDelay > 0 {
		select {
		case <-time.After(m.pollDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if len(m.pollSequence) > 0 {
		if idx >= len(m.pollSequence) {
			idx = len(m.pollSequence) - 1
		}
		e := m.pollSequence[idx]
		return e.Result, e.Err
	}
	if m.pollResult == nil {
		return hsmDoneResult(300), nil
	}
	return m.pollResult, nil
}

func (m *testSyntheticMock) DeleteSearchQueryJob(ctx context.Context, _ *humioapi.Client, repo string, _ string) error {
	m.deleteJobCalls++
	m.queryJobRepos = append(m.queryJobRepos, repo)
	m.deleteDeadline, _ = ctx.Deadline()
	return nil
}

// TestHumioSyntheticMonitor_HealthProbeSuccess verifies that a WARN response still
// counts as healthy: per-check gauges are set (OK=0, WARN=1), ProbeUp=1, and the
// results of all checks are recorded in status.
func TestHumioSyntheticMonitor_HealthProbeSuccess(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.healthResp = &humio.HealthResponse{
		Status:   "WARN",
		Oks:      []humio.HealthCheck{{Name: "ingest", Status: "OK"}},
		Warnings: []humio.HealthCheck{{Name: "storage", Status: "WARN"}},
	}

	scheme := hsmTestScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock

	hsm := hsmTestMonitor()
	hsm.Name = "hp-success"

	r.reconcileHealthProbe(context.Background(), nil, hsm, "Managed", time.Now())

	require.NotNil(t, hsm.Status.HealthProbe, "HealthProbe status must be initialized")
	assert.True(t, hsm.Status.HealthProbe.LastSuccess)
	assert.Equal(t, "OK", hsm.Status.HealthProbe.LastCheckResults["ingest"])
	assert.Equal(t, "WARN", hsm.Status.HealthProbe.LastCheckResults["storage"])

	// Verify emitted checks are tracked in-memory
	monitorKey := fmt.Sprintf("%s/%s", hsmTestNamespace, "hp-success")
	emittedChecks := r.EmittedHealthChecks.get(monitorKey)
	assert.Contains(t, emittedChecks, "ingest")
	assert.Contains(t, emittedChecks, "storage")

	// ProbeUp must be 1.
	assert.Equal(t, 1.0, getSyntheticGaugeValue(t, "humio_synthetic_probe_up", map[string]string{
		"namespace": hsmTestNamespace, "cluster": hsmTestClusterName,
		"cluster_state": "Managed", "monitor": "hp-success", "probe_type": "health",
	}))
	// ingest check = 0 (OK).
	assert.Equal(t, 0.0, getSyntheticGaugeValue(t, "humio_synthetic_health_check", map[string]string{
		"namespace": hsmTestNamespace, "cluster": hsmTestClusterName,
		"cluster_state": "Managed", "monitor": "hp-success", "check": "ingest",
	}))
	// storage check = 1 (WARN).
	assert.Equal(t, 1.0, getSyntheticGaugeValue(t, "humio_synthetic_health_check", map[string]string{
		"namespace": hsmTestNamespace, "cluster": hsmTestClusterName,
		"cluster_state": "Managed", "monitor": "hp-success", "check": "storage",
	}))
}

// TestHumioSyntheticMonitor_HealthProbeDown verifies that an overall DOWN status
// fails the probe (ProbeUp=0, error counter incremented) while the per-check gauges
// still show which checks are down (DOWN=2, OK=0).
func TestHumioSyntheticMonitor_HealthProbeDown(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.healthResp = &humio.HealthResponse{
		Status: "DOWN",
		Oks:    []humio.HealthCheck{{Name: "zk", Status: "OK"}},
		Downs:  []humio.HealthCheck{{Name: "kafka", Status: "DOWN"}},
	}

	scheme := hsmTestScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock

	hsm := hsmTestMonitor()
	hsm.Name = "hp-down"

	probeLabels := map[string]string{
		"namespace": hsmTestNamespace, "cluster": hsmTestClusterName,
		"cluster_state": "External", "monitor": "hp-down", "probe_type": "health",
	}
	errBefore := getSyntheticCounterValue(t, "humio_synthetic_probe_errors_total", probeLabels)

	r.reconcileHealthProbe(context.Background(), nil, hsm, "External", time.Now())

	require.NotNil(t, hsm.Status.HealthProbe)
	assert.False(t, hsm.Status.HealthProbe.LastSuccess,
		"an overall DOWN status must fail the probe")
	assert.Equal(t, "DOWN", hsm.Status.HealthProbe.LastCheckResults["kafka"])
	assert.Equal(t, 0.0, getSyntheticGaugeValue(t, "humio_synthetic_probe_up", probeLabels))
	errAfter := getSyntheticCounterValue(t, "humio_synthetic_probe_errors_total", probeLabels)
	assert.Equal(t, errBefore+1, errAfter, "error counter must increment by 1")

	// kafka = 2 (DOWN).
	assert.Equal(t, 2.0, getSyntheticGaugeValue(t, "humio_synthetic_health_check", map[string]string{
		"namespace": hsmTestNamespace, "cluster": hsmTestClusterName,
		"cluster_state": "External", "monitor": "hp-down", "check": "kafka",
	}))
	// zk = 0 (OK).
	assert.Equal(t, 0.0, getSyntheticGaugeValue(t, "humio_synthetic_health_check", map[string]string{
		"namespace": hsmTestNamespace, "cluster": hsmTestClusterName,
		"cluster_state": "External", "monitor": "hp-down", "check": "zk",
	}))
}

// TestHumioSyntheticMonitor_HealthProbeError verifies that when HealthJSON returns
// an error, ProbeUp=0 and the error counter is incremented.
func TestHumioSyntheticMonitor_HealthProbeError(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.healthErr = fmt.Errorf("connection refused")

	scheme := hsmTestScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock

	hsm := hsmTestMonitor()
	hsm.Name = "hp-error"

	errLabels := map[string]string{
		"namespace": hsmTestNamespace, "cluster": hsmTestClusterName,
		"cluster_state": "Managed", "monitor": "hp-error", "probe_type": "health",
	}
	errBefore := getSyntheticCounterValue(t, "humio_synthetic_probe_errors_total", errLabels)

	r.reconcileHealthProbe(context.Background(), nil, hsm, "Managed", time.Now())

	require.NotNil(t, hsm.Status.HealthProbe)
	assert.False(t, hsm.Status.HealthProbe.LastSuccess)

	// ProbeUp must be 0.
	assert.Equal(t, 0.0, getSyntheticGaugeValue(t, "humio_synthetic_probe_up", errLabels))

	// Error counter must increment by 1.
	errAfter := getSyntheticCounterValue(t, "humio_synthetic_probe_errors_total", errLabels)
	assert.Equal(t, errBefore+1, errAfter, "error counter must increment by 1")
}

// TestHumioSyntheticMonitor_HealthProbeErrorMarksChecksDown verifies that when the health
// endpoint cannot be read, every check gauge emitted before reports DOWN instead of keeping
// its last value.
func TestHumioSyntheticMonitor_HealthProbeErrorMarksChecksDown(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.healthResp = &humio.HealthResponse{
		Status:   "WARN",
		Oks:      []humio.HealthCheck{{Name: "ok-check", Status: "OK"}},
		Warnings: []humio.HealthCheck{{Name: "warn-check", Status: "WARN"}},
	}
	r := hsmTestReconciler(t, fake.NewClientBuilder().WithScheme(hsmTestScheme(t)).Build())
	r.HumioClient = mock

	const monitor = "hp-error-down"
	hsm := hsmTestMonitor()
	hsm.Name = monitor

	now := time.Now()
	r.reconcileHealthProbe(context.Background(), nil, hsm, "Managed", now)
	mock.healthResp, mock.healthErr = nil, fmt.Errorf("connection refused")
	r.reconcileHealthProbe(context.Background(), nil, hsm, "Managed", now.Add(31*time.Second))

	for _, check := range []string{"ok-check", "warn-check"} {
		assert.Equal(t, 2.0, getSyntheticGaugeValue(t, "humio_synthetic_health_check", map[string]string{
			"namespace": hsmTestNamespace, "cluster": hsmTestClusterName,
			"cluster_state": "Managed", "monitor": monitor, "check": check,
		}), "check %s must report DOWN", check)
	}

	// Verify emitted checks are still tracked in-memory for cleanup
	monitorKey := fmt.Sprintf("%s/%s", hsmTestNamespace, monitor)
	emittedChecks := r.EmittedHealthChecks.get(monitorKey)
	assert.ElementsMatch(t, []string{"ok-check", "warn-check"}, emittedChecks,
		"the series are still tracked for cleanup")
}

// TestHumioSyntheticMonitor_HealthProbeTimeout verifies that a context deadline
// exceeded error is handled gracefully with ProbeUp=0 and error counter incremented.
func TestHumioSyntheticMonitor_HealthProbeTimeout(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.healthErr = context.DeadlineExceeded

	scheme := hsmTestScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock

	hsm := hsmTestMonitor()
	hsm.Name = "hp-timeout"

	errLabels := map[string]string{
		"namespace": hsmTestNamespace, "cluster": hsmTestClusterName,
		"cluster_state": "Managed", "monitor": "hp-timeout", "probe_type": "health",
	}
	errBefore := getSyntheticCounterValue(t, "humio_synthetic_probe_errors_total", errLabels)

	r.reconcileHealthProbe(context.Background(), nil, hsm, "Managed", time.Now())

	require.NotNil(t, hsm.Status.HealthProbe)
	assert.False(t, hsm.Status.HealthProbe.LastSuccess)
	assert.Equal(t, 0.0, getSyntheticGaugeValue(t, "humio_synthetic_probe_up", errLabels))

	errAfter := getSyntheticCounterValue(t, "humio_synthetic_probe_errors_total", errLabels)
	assert.Equal(t, errBefore+1, errAfter, "timeout error must increment counter")
}

// TestHumioSyntheticMonitor_HealthProbeIntervalSkip verifies that the probe is
// skipped when the interval has not elapsed since the last execution.
func TestHumioSyntheticMonitor_HealthProbeIntervalSkip(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.healthResp = &humio.HealthResponse{
		Status: "OK",
		Oks:    []humio.HealthCheck{{Name: "c1", Status: "OK"}},
	}

	scheme := hsmTestScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock

	hsm := hsmTestMonitor()
	hsm.Name = "hp-skip"
	hsm.Spec.HealthProbe.IntervalSeconds = 60

	now := time.Now()

	// First call executes the probe.
	r.reconcileHealthProbe(context.Background(), nil, hsm, "Managed", now)
	require.NotNil(t, hsm.Status.HealthProbe)
	assert.True(t, hsm.Status.HealthProbe.LastSuccess)

	// Switch mock to return an error to detect if the second call runs.
	mock.healthErr = fmt.Errorf("should not be called")
	mock.healthResp = nil

	// Second call at now+10s: interval=60s not elapsed, probe must skip.
	r.reconcileHealthProbe(context.Background(), nil, hsm, "Managed", now.Add(10*time.Second))

	// LastSuccess must still be true (probe was skipped, not failed).
	assert.True(t, hsm.Status.HealthProbe.LastSuccess,
		"probe should be skipped when interval has not elapsed")
}

// TestHumioSyntheticMonitor_HealthProbeEmptyResponse verifies that a nil response
// without an error fails the probe instead of panicking or reporting success.
func TestHumioSyntheticMonitor_HealthProbeEmptyResponse(t *testing.T) {
	mock := newTestSyntheticMock()

	scheme := hsmTestScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock

	hsm := hsmTestMonitor()
	hsm.Name = "hp-empty"

	errLabels := map[string]string{
		"namespace": hsmTestNamespace, "cluster": hsmTestClusterName,
		"cluster_state": "Managed", "monitor": "hp-empty", "probe_type": "health",
	}
	errBefore := getSyntheticCounterValue(t, "humio_synthetic_probe_errors_total", errLabels)

	now := time.Now()
	nextDue := r.reconcileHealthProbe(context.Background(), nil, hsm, "Managed", now).nextDue

	require.NotNil(t, hsm.Status.HealthProbe)
	assert.False(t, hsm.Status.HealthProbe.LastSuccess)
	assert.Equal(t, 0.0, getSyntheticGaugeValue(t, "humio_synthetic_probe_up", errLabels))
	errAfter := getSyntheticCounterValue(t, "humio_synthetic_probe_errors_total", errLabels)
	assert.Equal(t, errBefore+1, errAfter, "error counter must increment by 1")
	assert.WithinDuration(t, now.Add(30*time.Second), nextDue, time.Second)
}

// TestHumioSyntheticMonitor_HealthProbePrunesMissingChecks verifies that when LogScale
// stops reporting a check, its gauge series and status entries are removed instead of
// lingering at their last value.
func TestHumioSyntheticMonitor_HealthProbePrunesMissingChecks(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.healthResp = &humio.HealthResponse{
		Status:   "WARN",
		Oks:      []humio.HealthCheck{{Name: "kept", Status: "OK"}},
		Warnings: []humio.HealthCheck{{Name: "removed", Status: "WARN"}},
	}

	scheme := hsmTestScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock

	hsm := hsmTestMonitor()
	hsm.Name = "hp-prune"

	now := time.Now()
	r.reconcileHealthProbe(context.Background(), nil, hsm, "Managed", now)

	monitorKey := fmt.Sprintf("%s/%s", hsmTestNamespace, "hp-prune")
	emittedChecks := r.EmittedHealthChecks.get(monitorKey)
	require.ElementsMatch(t, []string{"kept", "removed"}, emittedChecks)

	// The next cycle no longer reports "removed".
	mock.healthResp = &humio.HealthResponse{
		Status: "OK",
		Oks:    []humio.HealthCheck{{Name: "kept", Status: "OK"}},
	}
	r.reconcileHealthProbe(context.Background(), nil, hsm, "Managed", now.Add(31*time.Second))

	emittedChecks = r.EmittedHealthChecks.get(monitorKey)
	assert.Equal(t, []string{"kept"}, emittedChecks)
	assert.NotContains(t, hsm.Status.HealthProbe.LastCheckResults, "removed")
	assert.Equal(t, 0.0, getSyntheticGaugeValue(t, "humio_synthetic_health_check", map[string]string{
		"namespace": hsmTestNamespace, "cluster": hsmTestClusterName,
		"cluster_state": "Managed", "monitor": "hp-prune", "check": "kept",
	}))
	assert.False(t,
		SyntheticHealthCheck.DeleteLabelValues(hsmTestNamespace, hsmTestClusterName, "Managed", "hp-prune", "removed"),
		"the series of a check LogScale no longer reports must be deleted")
}

// TestHumioSyntheticMonitor_HealthProbeCapsCheckSeries verifies that the health probe emits a
// gauge for at most maxEmittedCheckNames check names, so a LogScale that reports ever more checks
// can't grow the metric's label cardinality without bound. Checks already emitted keep updating
// at the cap, and the probe result and status still cover every check.
func TestHumioSyntheticMonitor_HealthProbeCapsCheckSeries(t *testing.T) {
	checks := func(prefix string, n int) []humio.HealthCheck {
		out := make([]humio.HealthCheck, n)
		for i := range out {
			out[i] = humio.HealthCheck{Name: fmt.Sprintf("%s-%02d", prefix, i), Status: "OK"}
		}
		return out
	}
	gaugeExists := func(t *testing.T, check string) bool {
		t.Helper()
		return hsmCounterExists(t, "humio_synthetic_health_check", map[string]string{"monitor": "hp-cap", "check": check})
	}
	mock := newTestSyntheticMock()
	mock.healthResp = &humio.HealthResponse{Status: "OK", Oks: checks("first", maxEmittedCheckNames)}
	r := hsmTestReconciler(t, fake.NewClientBuilder().WithScheme(hsmTestScheme(t)).Build())
	r.HumioClient = mock
	hsm := hsmTestMonitor()
	hsm.Name = "hp-cap"
	hsmCleanupMetrics(t, hsm.Name)
	now := time.Now()
	r.reconcileHealthProbe(context.Background(), nil, hsm, "Managed", now)
	require.Len(t, r.EmittedHealthChecks.get(hsmTestNamespace+"/hp-cap"), maxEmittedCheckNames)

	// The next cycle reports every earlier check as DOWN plus one new check, past the cap.
	down := checks("first", maxEmittedCheckNames)
	for i := range down {
		down[i].Status = "DOWN"
	}
	mock.healthResp = &humio.HealthResponse{Status: "DOWN", Downs: append(down, humio.HealthCheck{Name: "over-cap", Status: "DOWN"})}
	r.reconcileHealthProbe(context.Background(), nil, hsm, "Managed", now.Add(31*time.Second))

	emitted := r.EmittedHealthChecks.get(hsmTestNamespace + "/hp-cap")
	assert.Len(t, emitted, maxEmittedCheckNames)
	assert.NotContains(t, emitted, "over-cap")
	assert.False(t, gaugeExists(t, "over-cap"), "a check past the cap must not get a series")
	assert.Equal(t, 2.0, getSyntheticGaugeValue(t, "humio_synthetic_health_check", map[string]string{
		"namespace": hsmTestNamespace, "cluster": hsmTestClusterName,
		"cluster_state": "Managed", "monitor": "hp-cap", "check": "first-00",
	}), "checks already emitted keep updating at the cap")
	assert.Equal(t, "DOWN", hsm.Status.HealthProbe.LastCheckResults["over-cap"], "status still records every check")
	assert.False(t, hsm.Status.HealthProbe.LastSuccess)
}

// TestReconcile_ProbePanicFailsOnlyThatProbe verifies that a probe that panics fails its own
// cycle, with reason error, instead of crashing the operator or losing the other probes' work.
// The ingest probe's posted event is saved, so the next reconcile verifies it rather than
// posting another, and the panicked probe waits its interval before it runs again.
func TestReconcile_ProbePanicFailsOnlyThatProbe(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.healthPanics = true
	hsm := hsmIngestMonitor("probe-panic")
	hsm.Spec.IngestProbe.IngestTokenSecretRef = &humiov1alpha1.SyntheticMonitorSecretKeyRef{Name: "ingest-secret", Key: "token"}
	r := hsmReconcileFixture(t, mock, hsm, hsmTestIngestTokenSecret())
	logs := hsmCaptureLogs(t, r)
	healthErrors := map[string]string{
		"namespace": hsmTestNamespace, "monitor": "probe-panic", "probe_type": probeTypeHealth, "reason": probeFailureError,
	}

	_, stored := hsmReconcile(t, r, hsm)

	require.NotNil(t, stored.Status.HealthProbe)
	assert.False(t, stored.Status.HealthProbe.LastSuccess)
	assert.False(t, stored.Status.HealthProbe.LastExecutedAt.IsZero(), "the panicked cycle must end, so health waits a full interval")
	assert.Equal(t, 1.0, getSyntheticCounterValue(t, "humio_synthetic_probe_errors_total", healthErrors))
	require.NotNil(t, stored.Status.IngestProbe)
	assert.NotEmpty(t, stored.Status.IngestProbe.EventID, "the ingest probe's posted event must be saved")
	ready := hsmReadyCondition(t, stored)
	assert.Equal(t, metav1.ConditionFalse, ready.Status)
	assert.Equal(t, humiov1alpha1.HumioSyntheticMonitorReasonProbesFailing, ready.Reason)
	assert.Contains(t, ready.Message, probeTypeHealth)

	var logged bool
	for _, entry := range logs() {
		if entry["msg"] == "probe panicked" {
			logged = true
			assert.Equal(t, probeTypeHealth, entry["probe"])
			assert.Contains(t, entry["stack"], "reconcileHealthProbe", "the log must carry the stack of the probe goroutine")
		}
	}
	assert.True(t, logged, "the panic must be logged with the probe's stack")

	// A retry straight away verifies the saved event and leaves health alone.
	hsmReconcile(t, r, hsm)
	assert.Len(t, mock.ingestCalls, 1, "the ingest probe must not post a second event")
	assert.Equal(t, 1.0, getSyntheticCounterValue(t, "humio_synthetic_probe_errors_total", healthErrors),
		"the failed health cycle must be counted once")
}

// TestRecoverProbe_FailsThePanickedProbe verifies that each probe's panic ends that probe's
// cycle as failed, schedules it a full interval later and exports the failure. A panicked
// ingest cycle drops its event, which may not have been posted, and a panicked search cycle
// reports reason error.
func TestRecoverProbe_FailsThePanickedProbe(t *testing.T) {
	for _, probeType := range []string{probeTypeHealth, probeTypeIngest, probeTypeSearch} {
		t.Run(probeType, func(t *testing.T) {
			r := hsmTestReconciler(t, fake.NewClientBuilder().WithScheme(hsmTestScheme(t)).Build())
			hsm := hsmIngestMonitor("recover-" + probeType)
			hsm.Spec.SearchProbe = hsmSearchSpec()
			hsm.Status.IngestProbe = &humiov1alpha1.IngestProbeStatus{EventID: "posted-event", VerifyRetries: 2, LastSuccess: true}
			hsm.Status.SearchProbe = &humiov1alpha1.SearchProbeStatus{LastFailureReason: probeFailureConfigError}
			now := time.Now()

			var result probeResult
			func() {
				defer r.recoverProbe(hsm, probeType, "Managed", now, &result)
				panic("probe bug")
			}()

			require.NotNil(t, result.export, "the failed cycle must be exported")
			assert.Equal(t, probeType, result.export.probeType)
			assert.False(t, result.export.success)
			var interval int
			var lastSuccess bool
			var lastExecutedAt metav1.Time
			switch probeType {
			case probeTypeHealth:
				interval = hsm.Spec.HealthProbe.IntervalSeconds
				lastSuccess, lastExecutedAt = hsm.Status.HealthProbe.LastSuccess, hsm.Status.HealthProbe.LastExecutedAt
			case probeTypeIngest:
				interval = hsm.Spec.IngestProbe.IntervalSeconds
				lastSuccess, lastExecutedAt = hsm.Status.IngestProbe.LastSuccess, hsm.Status.IngestProbe.LastExecutedAt
				assert.Empty(t, hsm.Status.IngestProbe.EventID, "the next ingest cycle must start afresh")
				assert.Zero(t, hsm.Status.IngestProbe.VerifyRetries)
			case probeTypeSearch:
				interval = hsm.Spec.SearchProbe.IntervalSeconds
				lastSuccess, lastExecutedAt = hsm.Status.SearchProbe.LastSuccess, hsm.Status.SearchProbe.LastExecutedAt
				assert.Equal(t, probeFailureError, hsm.Status.SearchProbe.LastFailureReason)
			}
			assert.Equal(t, now.Add(time.Duration(interval)*time.Second), result.nextDue)
			assert.False(t, lastSuccess)
			assert.False(t, lastExecutedAt.IsZero())
			assert.Equal(t, 1.0, getSyntheticCounterValue(t, "humio_synthetic_probe_errors_total", map[string]string{
				"namespace": hsmTestNamespace, "monitor": hsm.Name, "probe_type": probeType, "reason": probeFailureError,
			}))
		})
	}
}

// --- Ingest Probe Tests ---

// hsmIngestSpec returns a standard IngestProbeSpec for tests.
func hsmIngestSpec() *humiov1alpha1.IngestProbeSpec {
	return &humiov1alpha1.IngestProbeSpec{
		Enabled:            true,
		IntervalSeconds:    60,
		TimeoutSeconds:     10,
		VerifyDelaySeconds: 5,
		MaxVerifyRetries:   6,
	}
}

// hsmIngestMonitor returns a monitor named name whose ingest probe is due.
func hsmIngestMonitor(name string) *humiov1alpha1.HumioSyntheticMonitor {
	hsm := hsmTestMonitor()
	hsm.Name = name
	hsm.Spec.IngestProbe = hsmIngestSpec()
	return hsm
}

// TestSyntheticEventPostedAt verifies that the post time syntheticEventID puts in an event ID is
// read back whatever dashes the monitor name holds, and that an ID without one is rejected.
func TestSyntheticEventPostedAt(t *testing.T) {
	postedAt := time.Unix(0, 1794400153005123456)
	for _, monitor := range []string{"m", "example-humiosyntheticmonitor-managed", "monitor.v2-1"} {
		got, ok := syntheticEventPostedAt(syntheticEventID(monitor, postedAt))
		assert.True(t, ok, "monitor %q", monitor)
		assert.True(t, postedAt.Equal(got), "monitor %q: post time %v, want %v", monitor, got, postedAt)
	}
	for _, eventID := range []string{"", "evt", "evt-abc", "synthetic-monitor-m-", "synthetic-monitor-m-99999999999999999999"} {
		_, ok := syntheticEventPostedAt(eventID)
		assert.False(t, ok, "event ID %q", eventID)
	}
}

// TestHumioSyntheticMonitor_IngestProbe_PostsEvent verifies that when no event is pending and the
// interval has elapsed, the probe posts an event and waits for it under an ID that carries its
// post time.
func TestHumioSyntheticMonitor_IngestProbe_PostsEvent(t *testing.T) {
	mock := newTestSyntheticMock()

	scheme := hsmTestScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock

	hsm := hsmIngestMonitor("ip-posts-event")

	now := time.Now()
	nextDue := r.reconcileIngestProbe(context.Background(), nil, nil, nil, hsm, "Managed", now, "test-reconcile-id").nextDue

	require.NotNil(t, hsm.Status.IngestProbe)
	status := hsm.Status.IngestProbe
	assert.Equal(t, []ingestCall{{Repository: hsmTestRepoName, EventID: status.EventID, TraceID: "test-reconcile-id"}}, mock.ingestCalls,
		"the pending event must be the one posted")
	postedAt, ok := syntheticEventPostedAt(status.EventID)
	require.True(t, ok, "the event ID must carry its post time")
	assert.True(t, now.Equal(postedAt), "post time %v, want %v", postedAt, now)
	assert.Equal(t, 0, status.VerifyRetries)
	assert.WithinDuration(t, now.Add(5*time.Second), nextDue, time.Second,
		"next due must be now + verifyDelaySeconds")
}

// TestHumioSyntheticMonitor_IngestProbe_Repository verifies that the ingest probe posts its event
// to, and verifies it in, ingestProbe.repositoryName when it is set, and spec.repositoryName
// otherwise. The post and the verify must use the same repository, or the event is never found.
func TestHumioSyntheticMonitor_IngestProbe_Repository(t *testing.T) {
	tests := []struct {
		name     string
		override string
		wantRepo string
	}{
		{name: "defaults to spec.repositoryName", wantRepo: hsmTestRepoName},
		{name: "ingestProbe.repositoryName overrides it", override: "ingest-only-repo", wantRepo: "ingest-only-repo"},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := newTestSyntheticMock()
			mock.searchEvent = hsmFoundEvent(20 * time.Millisecond)
			r := hsmTestReconciler(t, fake.NewClientBuilder().WithScheme(hsmTestScheme(t)).Build())
			r.HumioClient = mock

			hsm := hsmIngestMonitor(fmt.Sprintf("ip-repository-%d", i))
			hsm.Spec.IngestProbe.RepositoryName = tt.override

			now := time.Now()
			r.reconcileIngestProbe(context.Background(), nil, nil, nil, hsm, "Managed", now, "test-reconcile-id")
			require.NotEmpty(t, hsm.Status.IngestProbe.EventID, "the post must leave a pending event")
			r.reconcileIngestProbe(context.Background(), nil, nil, nil, hsm, "Managed", now.Add(5*time.Second), "test-reconcile-id")

			require.Len(t, mock.ingestCalls, 1)
			assert.Equal(t, tt.wantRepo, mock.ingestCalls[0].Repository, "post repository")
			assert.Equal(t, []string{tt.wantRepo}, mock.verifyRepos, "verify repository")
			assert.True(t, hsm.Status.IngestProbe.LastSuccess)
		})
	}
}

// TestHumioSyntheticMonitor_IngestProbe_VerifyFound verifies that when the verify search finds the
// pending event, the ingest latency @ingesttimestamp - @timestamp is recorded, ProbeUp=1, and the
// cycle ends. The latency comes from LogScale's timestamps alone, so when verify runs and how many
// retries it took don't affect it.
func TestHumioSyntheticMonitor_IngestProbe_VerifyFound(t *testing.T) {
	tests := []struct {
		name          string
		ingestLatency time.Duration
		postedAgo     time.Duration
		verifyRetries int
		wantLatencyMs int64
	}{
		{name: "found on first verify", ingestLatency: 20 * time.Millisecond, postedAgo: 5 * time.Second, wantLatencyMs: 20},
		{name: "found before verify delay elapsed", ingestLatency: 20 * time.Millisecond, postedAgo: 2 * time.Second, wantLatencyMs: 20},
		{name: "found after retries", ingestLatency: 1500 * time.Millisecond, postedAgo: 30 * time.Second, verifyRetries: 3, wantLatencyMs: 1500},
		// The operator's clock can be ahead of the LogScale node's.
		{name: "clock skew clamps to zero", ingestLatency: -15 * time.Millisecond, postedAgo: 5 * time.Second, wantLatencyMs: 0},
		{name: "skew at the tolerance still clamps to zero", ingestLatency: -maxIngestClockSkew, postedAgo: 5 * time.Second, wantLatencyMs: 0},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := newTestSyntheticMock()
			mock.searchEvent = hsmFoundEvent(tt.ingestLatency)

			scheme := hsmTestScheme(t)
			k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
			r := hsmTestReconciler(t, k8sClient)
			r.HumioClient = mock

			monitor := fmt.Sprintf("ip-verify-found-%d", i)
			hsm := hsmIngestMonitor(monitor)
			hsm.Status.IngestProbe = &humiov1alpha1.IngestProbeStatus{
				EventID:       syntheticEventID(monitor, time.Now().Add(-tt.postedAgo)),
				VerifyRetries: tt.verifyRetries,
			}

			now := time.Now()
			labels := map[string]string{
				"namespace": hsmTestNamespace, "cluster": hsmTestClusterName,
				"cluster_state": "Managed", "monitor": monitor,
			}

			result := r.reconcileIngestProbe(context.Background(), nil, nil, nil, hsm, "Managed", now, "test-reconcile-id")

			assert.Empty(t, hsm.Status.IngestProbe.EventID, "a completed cycle has no pending event")
			assert.Zero(t, hsm.Status.IngestProbe.VerifyRetries)
			assert.True(t, hsm.Status.IngestProbe.LastSuccess)
			assert.Equal(t, tt.wantLatencyMs, hsm.Status.IngestProbe.LastLatencyMs)
			require.NotNil(t, result.export)
			require.NotNil(t, result.export.latencyMs)
			assert.Equal(t, tt.wantLatencyMs, *result.export.latencyMs)
			assert.Equal(t, uint64(1), getIngestLatencyCount(t, labels))
			labels["probe_type"] = "ingest"
			assert.Equal(t, 1.0, getSyntheticGaugeValue(t, "humio_synthetic_probe_up", labels))
			assert.WithinDuration(t, now.Add(60*time.Second), result.nextDue, time.Second)
		})
	}
}

// TestHumioSyntheticMonitor_IngestProbe_InvalidIngestTimestamp verifies that an @ingesttimestamp
// too far before @timestamp to be clock skew, as LogScale stored in Kind for 15 minutes after a
// restart, passes ingest availability but records no latency sample, counts the invalid timestamp,
// marks the export, and reports IngestTimestampInvalid on the Ready condition. Clamping it to zero
// would report a perfect latency.
func TestHumioSyntheticMonitor_IngestProbe_InvalidIngestTimestamp(t *testing.T) {
	const stale = -16 * time.Hour // the value seen in Kind: 1794504407215 against ~1794562000000
	mock := newTestSyntheticMock()
	mock.searchEvent = hsmFoundEvent(stale)
	r := hsmTestReconciler(t, fake.NewClientBuilder().WithScheme(hsmTestScheme(t)).Build())
	r.HumioClient = mock

	const monitor = "ip-invalid-ingest-ts"
	hsm := hsmTestMonitor()
	hsm.Name = monitor
	hsm.Spec.HealthProbe = nil
	hsm.Spec.IngestProbe = hsmIngestSpec()
	hsm.Status.IngestProbe = &humiov1alpha1.IngestProbeStatus{
		EventID:       syntheticEventID(monitor, time.Now().Add(-5*time.Second)),
		LastLatencyMs: 20, // the previous, valid cycle
	}
	labels := map[string]string{
		"namespace": hsmTestNamespace, "cluster": hsmTestClusterName, "cluster_state": "Managed", "monitor": monitor,
	}

	result := r.reconcileIngestProbe(context.Background(), nil, nil, nil, hsm, "Managed", time.Now(), "test-reconcile-id")

	status := hsm.Status.IngestProbe
	assert.Empty(t, status.EventID, "the cycle has ended")
	assert.True(t, status.LastSuccess, "the event is searchable, so availability passes")
	assert.Zero(t, status.LastLatencyMs, "no latency was measured")
	assert.Equal(t, stale.Milliseconds(), status.LastInvalidLatencyMs)
	assert.Zero(t, getIngestLatencyCount(t, labels),
		"an invalid latency must not be recorded as a sample")
	assert.Equal(t, 1.0, getSyntheticCounterValue(t, "humio_synthetic_ingest_invalid_timestamps_total", labels))
	cycleLabels := map[string]string{"monitor": monitor, "probe_type": "ingest", "result": probeResultSuccess}
	assert.Equal(t, 1.0, getSyntheticCounterValue(t, "humio_synthetic_probe_cycles_total", cycleLabels),
		"the cycle counts as an available ingest")
	require.NotNil(t, result.export)
	assert.True(t, result.export.success)
	assert.Nil(t, result.export.latencyMs, "invalid timestamp omits latency_ms (unmeasurable)")

	r.updateReadyCondition(hsm, nil)
	readyCond := hsmReadyCondition(t, hsm)
	assert.Equal(t, metav1.ConditionFalse, readyCond.Status)
	assert.Equal(t, humiov1alpha1.HumioSyntheticMonitorReasonIngestTimestampInvalid, readyCond.Reason)
	assert.Contains(t, readyCond.Message, "16h0m0s before its @timestamp")

	// The next cycle with a valid timestamp clears it.
	mock.searchEvent = hsmFoundEvent(30 * time.Millisecond)
	status.EventID = syntheticEventID(monitor, time.Now().Add(-5*time.Second))
	r.reconcileIngestProbe(context.Background(), nil, nil, nil, hsm, "Managed", time.Now(), "test-reconcile-id")
	assert.Zero(t, status.LastInvalidLatencyMs)
	assert.Equal(t, int64(30), status.LastLatencyMs)
	r.updateReadyCondition(hsm, nil)
	assert.Equal(t, humiov1alpha1.HumioSyntheticMonitorReasonReady, hsmReadyCondition(t, hsm).Reason)
}

// TestEmitLogScaleEvent_EncodesEventAsJSON verifies that the export event is valid JSON that
// carries the names unchanged, whatever characters they hold.
func TestEmitLogScaleEvent_EncodesEventAsJSON(t *testing.T) {
	const clusterName = "cluster\x7f\"name"
	mock := newTestSyntheticMock()
	r := hsmTestReconciler(t, fake.NewClientBuilder().WithScheme(hsmTestScheme(t)).WithObjects(hsmTestExportTokenSecret()).Build())
	r.HumioClient = mock
	hsm := hsmTestMonitorWithExport()
	hsm.Spec.ExternalClusterName = clusterName

	r.emitLogScaleEvent(context.Background(), hsmDummyClient(), hsm, probeExport{probeType: "health", success: true}, "test-reconcile-id")

	calls := hsmExportCalls(mock.ingestCalls)
	require.Len(t, calls, 1)
	var event map[string]any
	require.NoError(t, json.Unmarshal([]byte(calls[0].EventID), &event), "the export must be valid JSON")
	assert.Equal(t, clusterName, event["cluster"])
	assert.Equal(t, "test-reconcile-id", event["trace_id"], "export must include trace_id")
}

// TestEmitLogScaleEvent_Repository verifies that export sends its events to
// logScaleExport.repositoryName when it is set, and spec.repositoryName otherwise.
func TestEmitLogScaleEvent_Repository(t *testing.T) {
	tests := []struct {
		name     string
		override string
		wantRepo string
	}{
		{name: "defaults to spec.repositoryName", wantRepo: hsmTestRepoName},
		{name: "logScaleExport.repositoryName overrides it", override: hsmTestExportRepoName, wantRepo: hsmTestExportRepoName},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := newTestSyntheticMock()
			r := hsmTestReconciler(t, fake.NewClientBuilder().WithScheme(hsmTestScheme(t)).WithObjects(hsmTestExportTokenSecret()).Build())
			r.HumioClient = mock
			hsm := hsmTestMonitorWithExport()
			hsm.Spec.LogScaleExport.RepositoryName = tt.override

			r.emitLogScaleEvent(context.Background(), hsmDummyClient(), hsm, probeExport{probeType: "health", success: true}, "test-reconcile-id")

			require.Len(t, mock.ingestCalls, 1)
			assert.Equal(t, tt.wantRepo, mock.ingestCalls[0].Repository)
		})
	}
}

// TestHumioSyntheticMonitor_IngestProbe_VerifyNotFoundRetry verifies that when the event is not
// found and retries remain, the cycle keeps waiting for the event with incremented retries.
func TestHumioSyntheticMonitor_IngestProbe_VerifyNotFoundRetry(t *testing.T) {
	mock := newTestSyntheticMock()

	scheme := hsmTestScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock

	hsm := hsmIngestMonitor("ip-verify-retry")
	eventID := syntheticEventID(hsm.Name, time.Now().Add(-10*time.Second))
	hsm.Status.IngestProbe = &humiov1alpha1.IngestProbeStatus{
		EventID:       eventID,
		VerifyRetries: 2,
	}

	now := time.Now()
	nextDue := r.reconcileIngestProbe(context.Background(), nil, nil, nil, hsm, "Managed", now, "test-reconcile-id").nextDue

	assert.Equal(t, eventID, hsm.Status.IngestProbe.EventID,
		"the cycle must keep waiting for its event while retries remain")
	assert.Equal(t, 3, hsm.Status.IngestProbe.VerifyRetries,
		"retries must increment by 1")
	assert.WithinDuration(t, now.Add(5*time.Second), nextDue, time.Second,
		"next due must be now + verifyDelaySeconds")
}

// TestHumioSyntheticMonitor_IngestProbe_VerifyRetriesExhausted verifies that when
// retries are exhausted, ProbeUp=0, the error counter increments, and the cycle ends.
func TestHumioSyntheticMonitor_IngestProbe_VerifyRetriesExhausted(t *testing.T) {
	mock := newTestSyntheticMock()

	scheme := hsmTestScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock

	hsm := hsmIngestMonitor("ip-verify-exhaust")
	hsm.Status.IngestProbe = &humiov1alpha1.IngestProbeStatus{
		EventID:       syntheticEventID(hsm.Name, time.Now().Add(-40*time.Second)),
		VerifyRetries: 6, // == MaxVerifyRetries
	}

	now := time.Now()
	labels := map[string]string{
		"namespace": hsmTestNamespace, "cluster": hsmTestClusterName,
		"cluster_state": "Managed", "monitor": "ip-verify-exhaust", "probe_type": "ingest",
	}
	errBefore := getSyntheticCounterValue(t, "humio_synthetic_probe_errors_total", labels)

	nextDue := r.reconcileIngestProbe(context.Background(), nil, nil, nil, hsm, "Managed", now, "test-reconcile-id").nextDue

	assert.Empty(t, hsm.Status.IngestProbe.EventID, "an exhausted cycle must give up on its event")
	assert.Zero(t, hsm.Status.IngestProbe.VerifyRetries)
	assert.False(t, hsm.Status.IngestProbe.LastSuccess)
	assert.Equal(t, 0.0, getSyntheticGaugeValue(t, "humio_synthetic_probe_up", labels))
	errAfter := getSyntheticCounterValue(t, "humio_synthetic_probe_errors_total", labels)
	assert.Equal(t, errBefore+1, errAfter, "error counter must increment by 1")
	assert.WithinDuration(t, now.Add(60*time.Second), nextDue, time.Second)
}

// TestHumioSyntheticMonitor_IngestProbe_VerifySearchError verifies that a failed verify search
// counts as a verify attempt: it is retried while retries remain, and fails the cycle with reason
// error once they are used up.
func TestHumioSyntheticMonitor_IngestProbe_VerifySearchError(t *testing.T) {
	tests := []struct {
		name          string
		verifyRetries int
		wantRetries   int
		wantFailure   bool
	}{
		{name: "retries remain", verifyRetries: 2, wantRetries: 3},
		{name: "retries used up", verifyRetries: 6, wantRetries: 0, wantFailure: true},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := newTestSyntheticMock()
			mock.searchErr = fmt.Errorf("searching for synthetic event: query job poll returned HTTP 503")
			r := hsmTestReconciler(t, fake.NewClientBuilder().WithScheme(hsmTestScheme(t)).Build())
			r.HumioClient = mock

			monitor := fmt.Sprintf("ip-verify-search-err-%d", i)
			hsm := hsmIngestMonitor(monitor)
			eventID := syntheticEventID(monitor, time.Now().Add(-10*time.Second))
			hsm.Status.IngestProbe = &humiov1alpha1.IngestProbeStatus{
				EventID:       eventID,
				VerifyRetries: tt.verifyRetries,
			}
			errorLabels := map[string]string{"monitor": monitor, "probe_type": "ingest", "reason": probeFailureError}

			now := time.Now()
			result := r.reconcileIngestProbe(context.Background(), nil, nil, nil, hsm, "Managed", now, "test-reconcile-id")

			status := hsm.Status.IngestProbe
			assert.Equal(t, tt.wantRetries, status.VerifyRetries)
			if !tt.wantFailure {
				assert.Equal(t, eventID, status.EventID, "a retried verify keeps waiting for the event")
				assert.Nil(t, result.export, "a retried verify completes no cycle")
				assert.Zero(t, getSyntheticCounterValue(t, "humio_synthetic_probe_errors_total", errorLabels))
				assert.WithinDuration(t, now.Add(5*time.Second), result.nextDue, time.Second)
				return
			}
			assert.Empty(t, status.EventID, "a failed cycle must give up on its event")
			assert.False(t, status.LastSuccess)
			require.NotNil(t, result.export)
			assert.False(t, result.export.success)
			assert.Equal(t, 1.0, getSyntheticCounterValue(t, "humio_synthetic_probe_errors_total", errorLabels))
			assert.WithinDuration(t, now.Add(60*time.Second), result.nextDue, time.Second)
		})
	}
}

// TestHumioSyntheticMonitor_IngestProbe_FailureClearsInvalidLatency verifies that every way an
// ingest cycle can fail clears the invalid latency of the cycle before it: a failed cycle
// measured no latency, valid or not.
func TestHumioSyntheticMonitor_IngestProbe_FailureClearsInvalidLatency(t *testing.T) {
	invalidMs := (-16 * time.Hour).Milliseconds()
	idle := func() *humiov1alpha1.IngestProbeStatus {
		return &humiov1alpha1.IngestProbeStatus{
			LastExecutedAt:       metav1.NewTime(time.Now().Add(-2 * time.Minute)),
			LastSuccess:          true,
			LastInvalidLatencyMs: invalidMs,
		}
	}
	verifying := func(postedAgo time.Duration, retries int) *humiov1alpha1.IngestProbeStatus {
		status := idle()
		status.EventID = syntheticEventID("ip-fail-clears-invalid", time.Now().Add(-postedAgo))
		status.VerifyRetries = retries
		return status
	}
	tests := []struct {
		name         string
		status       *humiov1alpha1.IngestProbeStatus
		configErr    error
		ingestErr    error
		searchErr    error
		wantReason   string
		wantExported bool // config errors are skipped (not exported)
	}{
		{name: "ingest client not resolved", status: idle(), configErr: fmt.Errorf("secret not found"), wantReason: probeFailureConfigError, wantExported: false},
		{name: "ingest POST failed", status: idle(), ingestErr: fmt.Errorf("connection refused"), wantReason: probeFailureError, wantExported: true},
		{name: "verify went stale", status: verifying(200*time.Second, 1), wantReason: probeFailureTimeout, wantExported: true},
		{name: "verify search failed", status: verifying(10*time.Second, 6), searchErr: fmt.Errorf("query job poll returned HTTP 503"), wantReason: probeFailureError, wantExported: true},
		{name: "event not found", status: verifying(10*time.Second, 6), wantReason: probeFailureNotFound, wantExported: true},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := newTestSyntheticMock()
			mock.ingestErr, mock.searchErr = tt.ingestErr, tt.searchErr
			r := hsmTestReconciler(t, fake.NewClientBuilder().WithScheme(hsmTestScheme(t)).Build())
			r.HumioClient = mock

			monitor := fmt.Sprintf("ip-fail-clears-invalid-%d", i)
			hsm := hsmIngestMonitor(monitor)
			hsm.Status.IngestProbe = tt.status

			result := r.reconcileIngestProbe(context.Background(), nil, nil, tt.configErr, hsm, "Managed", time.Now(), "test-reconcile-id")

			status := hsm.Status.IngestProbe
			assert.Empty(t, status.EventID, "a failed cycle leaves no event pending")
			assert.Zero(t, status.VerifyRetries)
			assert.False(t, status.LastSuccess)
			assert.Zero(t, status.LastInvalidLatencyMs)
			if tt.wantExported {
				require.NotNil(t, result.export, "counted failures must be exported")
				assert.False(t, result.export.success)
			} else {
				assert.Nil(t, result.export, "config errors are skipped (not counted, not exported)")
			}
			assert.Equal(t, 1.0, getSyntheticCounterValue(t, "humio_synthetic_probe_errors_total",
				map[string]string{"monitor": monitor, "probe_type": "ingest", "reason": tt.wantReason}))
		})
	}
}

// hsmCleanupMetrics deletes every metric series of monitor when the test ends. The metrics are
// package globals, so without it a rerun (go test -count=N) starts from the previous run's counts.
func hsmCleanupMetrics(t *testing.T, monitor string) {
	t.Helper()
	t.Cleanup(func() {
		hsm := hsmTestMonitor()
		hsm.Name = monitor
		(&HumioSyntheticMonitorReconciler{}).cleanupMetrics(hsm)
	})
}

// TestHumioSyntheticMonitor_IngestProbe_RejectedPostIsConfigError verifies that LogScale
// rejecting the ingest POST (bad token or missing repository) skips the cycle as config_error:
// it is not counted against ingest availability or exported, the up gauge is removed so a stale
// pass doesn't keep the probe up, and the next cycle waits a full interval.
func TestHumioSyntheticMonitor_IngestProbe_RejectedPostIsConfigError(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.ingestErr = &humio.IngestRejectedError{StatusCode: http.StatusForbidden}
	r := hsmTestReconciler(t, fake.NewClientBuilder().WithScheme(hsmTestScheme(t)).Build())
	r.HumioClient = mock
	hsm := hsmIngestMonitor("ip-post-rejected")
	hsmCleanupMetrics(t, hsm.Name)
	hsm.Status.IngestProbe = &humiov1alpha1.IngestProbeStatus{LastSuccess: true}
	labels := map[string]string{"monitor": "ip-post-rejected", "probe_type": probeTypeIngest}
	SyntheticProbeUp.WithLabelValues(hsmTestNamespace, hsmTestClusterName, "Managed", "ip-post-rejected", probeTypeIngest).Set(1)
	now := time.Now()

	result := r.reconcileIngestProbe(context.Background(), nil, nil, nil, hsm, "Managed", now, "test-reconcile-id")

	require.Len(t, mock.ingestCalls, 1, "the POST was attempted")
	status := hsm.Status.IngestProbe
	assert.False(t, status.LastSuccess, "a stale pass must not keep the probe up")
	assert.Empty(t, status.EventID, "a rejected POST leaves no event to verify")
	assert.False(t, status.LastExecutedAt.IsZero())
	assert.Nil(t, result.export, "config errors are not exported")
	assert.WithinDuration(t, now.Add(time.Duration(hsm.Spec.IngestProbe.IntervalSeconds)*time.Second), result.nextDue, time.Second)
	assert.Zero(t, getSyntheticCounterValue(t, "humio_synthetic_probe_cycles_total", labels), "config errors are not counted")
	assert.Equal(t, 1.0, getSyntheticCounterValue(t, "humio_synthetic_probe_errors_total",
		map[string]string{"monitor": "ip-post-rejected", "probe_type": probeTypeIngest, "reason": probeFailureConfigError}))
	assert.False(t, SyntheticProbeUp.DeleteLabelValues(hsmTestNamespace, hsmTestClusterName, "Managed", "ip-post-rejected", probeTypeIngest),
		"the up gauge must be removed")
}

// TestHumioSyntheticMonitor_IngestProbe_IngestError verifies that when ingest
// POST fails, ProbeUp=0, error counter increments, and no event is pending.
func TestHumioSyntheticMonitor_IngestProbe_IngestError(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.ingestErr = fmt.Errorf("connection refused")

	scheme := hsmTestScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock

	hsm := hsmIngestMonitor("ip-ingest-err")

	now := time.Now()
	labels := map[string]string{
		"namespace": hsmTestNamespace, "cluster": hsmTestClusterName,
		"cluster_state": "Managed", "monitor": "ip-ingest-err", "probe_type": "ingest",
	}
	errBefore := getSyntheticCounterValue(t, "humio_synthetic_probe_errors_total", labels)

	nextDue := r.reconcileIngestProbe(context.Background(), nil, nil, nil, hsm, "Managed", now, "test-reconcile-id").nextDue

	require.NotNil(t, hsm.Status.IngestProbe)
	assert.Empty(t, hsm.Status.IngestProbe.EventID, "an event that was not posted cannot be verified")
	assert.False(t, hsm.Status.IngestProbe.LastSuccess)
	assert.Equal(t, 0.0, getSyntheticGaugeValue(t, "humio_synthetic_probe_up", labels))
	errAfter := getSyntheticCounterValue(t, "humio_synthetic_probe_errors_total", labels)
	assert.Equal(t, errBefore+1, errAfter, "error counter must increment by 1")
	assert.WithinDuration(t, now.Add(60*time.Second), nextDue, time.Second)
}

// TestHumioSyntheticMonitor_IngestProbe_Staleness verifies that a pending event posted over two
// intervals ago, or one whose ID carries no post time, fails the cycle with reason timeout,
// without a verify search and without recording latency.
func TestHumioSyntheticMonitor_IngestProbe_Staleness(t *testing.T) {
	tests := []struct {
		name    string
		eventID string
	}{
		{name: "posted over two intervals ago", eventID: syntheticEventID("ip-stale", time.Now().Add(-200*time.Second))},
		{name: "no post time in the event ID", eventID: "evt-stale"},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := newTestSyntheticMock()
			mock.searchEvent = hsmFoundEvent(20 * time.Millisecond) // a verify search would pass the cycle
			r := hsmTestReconciler(t, fake.NewClientBuilder().WithScheme(hsmTestScheme(t)).Build())
			r.HumioClient = mock

			monitor := fmt.Sprintf("ip-stale-%d", i)
			hsm := hsmIngestMonitor(monitor)
			hsm.Status.IngestProbe = &humiov1alpha1.IngestProbeStatus{EventID: tt.eventID, VerifyRetries: 1}
			labels := map[string]string{
				"namespace": hsmTestNamespace, "cluster": hsmTestClusterName,
				"cluster_state": "Managed", "monitor": monitor,
			}

			now := time.Now()
			nextDue := r.reconcileIngestProbe(context.Background(), nil, nil, nil, hsm, "Managed", now, "test-reconcile-id").nextDue

			status := hsm.Status.IngestProbe
			assert.Empty(t, status.EventID, "a stale cycle must give up on its event")
			assert.Zero(t, status.VerifyRetries)
			assert.False(t, status.LastSuccess)
			assert.Zero(t, getIngestLatencyCount(t, labels), "a stale cycle has no latency sample")
			labels["probe_type"] = "ingest"
			assert.Equal(t, 0.0, getSyntheticGaugeValue(t, "humio_synthetic_probe_up", labels))
			labels["reason"] = probeFailureTimeout
			assert.Equal(t, 1.0, getSyntheticCounterValue(t, "humio_synthetic_probe_errors_total", labels))
			assert.WithinDuration(t, now.Add(60*time.Second), nextDue, time.Second)
		})
	}
}

// TestHumioSyntheticMonitor_IngestProbe_IntervalSkip verifies that the probe
// is skipped when the interval has not elapsed since the last execution.
func TestHumioSyntheticMonitor_IngestProbe_IntervalSkip(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.ingestErr = fmt.Errorf("should not be called")

	scheme := hsmTestScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock

	hsm := hsmIngestMonitor("ip-skip")
	hsm.Status.IngestProbe = &humiov1alpha1.IngestProbeStatus{
		LastExecutedAt: metav1.NewTime(time.Now().Add(-10 * time.Second)),
		LastSuccess:    true,
	}

	now := time.Now()
	nextDue := r.reconcileIngestProbe(context.Background(), nil, nil, nil, hsm, "Managed", now, "test-reconcile-id").nextDue

	assert.True(t, hsm.Status.IngestProbe.LastSuccess,
		"probe should be skipped when interval has not elapsed")
	assert.WithinDuration(t,
		hsm.Status.IngestProbe.LastExecutedAt.Add(60*time.Second),
		nextDue, time.Second,
		"next due must be lastExecutedAt + intervalSeconds")
}

// hsmTestAdminClient returns an admin API client with every connection setting populated,
// so tests can check which settings the ingest client inherits.
func hsmTestAdminClient(t *testing.T) *humioapi.Client {
	t.Helper()
	address, err := url.Parse("https://humio.example.com/")
	require.NoError(t, err)
	return humioapi.NewClient(humioapi.Config{
		Address:          address,
		Token:            "admin-token",
		CACertificatePEM: "test-ca",
		Insecure:         true,
		UseBasicAuth:     true,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, fmt.Errorf("tests must not dial")
		},
	})
}

// TestHumioSyntheticMonitor_ResolveIngestClient_SecretNotFound verifies that a missing
// ingest token Secret is reported as an error that names the Secret.
func TestHumioSyntheticMonitor_ResolveIngestClient_SecretNotFound(t *testing.T) {
	scheme := hsmTestScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = newTestSyntheticMock()

	hsm := hsmTestMonitor()
	hsm.Spec.IngestProbe = hsmIngestSpec()
	hsm.Spec.IngestProbe.IngestTokenSecretRef = &humiov1alpha1.SyntheticMonitorSecretKeyRef{
		Name: "missing-secret",
		Key:  "token",
	}

	_, err := r.resolveIngestClient(context.Background(), hsm, hsmTestAdminClient(t))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "reading ingest token secret missing-secret")
}

// TestHumioSyntheticMonitor_ResolveIngestClient_SecretKeyMissing verifies that when the
// Secret exists but the expected key is absent, the error names the key and the Secret.
func TestHumioSyntheticMonitor_ResolveIngestClient_SecretKeyMissing(t *testing.T) {
	scheme := hsmTestScheme(t)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ingest-secret",
			Namespace: hsmTestNamespace,
		},
		Data: map[string][]byte{
			"wrong-key": []byte("some-value"),
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = newTestSyntheticMock()

	hsm := hsmTestMonitor()
	hsm.Spec.IngestProbe = hsmIngestSpec()
	hsm.Spec.IngestProbe.IngestTokenSecretRef = &humiov1alpha1.SyntheticMonitorSecretKeyRef{
		Name: "ingest-secret",
		Key:  "token",
	}

	_, err := r.resolveIngestClient(context.Background(), hsm, hsmTestAdminClient(t))

	require.Error(t, err)
	assert.Contains(t, err.Error(), `key "token" not found in secret ingest-secret`)
}

// TestHumioSyntheticMonitor_ResolveIngestClient_WithoutSecretRef verifies that
// resolveIngestClient returns an error when ingestProbe is enabled but
// ingestTokenSecretRef is nil — admin token fallback is not allowed.
func TestHumioSyntheticMonitor_ResolveIngestClient_WithoutSecretRef(t *testing.T) {
	mock := newTestSyntheticMock()

	scheme := hsmTestScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock

	hsm := hsmTestMonitor()
	hsm.Spec.IngestProbe = hsmIngestSpec()
	adminClient := hsmTestAdminClient(t)

	_, err := r.resolveIngestClient(context.Background(), hsm, adminClient)

	require.Error(t, err, "must return error when ingestTokenSecretRef is nil but probe is enabled")
	assert.Contains(t, err.Error(), "ingestTokenSecretRef")
	assert.Empty(t, mock.httpClientCalls, "no separate ingest client must be created")
}

// TestHumioSyntheticMonitor_ResolveIngestClient_UsesIngestToken verifies that the ingest
// client keeps every connection setting of the admin client, sends the ingest token
// (read from the default "token" key) as a bearer token, and is cached under its own key.
func TestHumioSyntheticMonitor_ResolveIngestClient_UsesIngestToken(t *testing.T) {
	mock := newTestSyntheticMock()

	scheme := hsmTestScheme(t)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ingest-secret",
			Namespace: hsmTestNamespace,
		},
		Data: map[string][]byte{
			"token": []byte("ingest-token"),
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock

	hsm := hsmTestMonitor()
	hsm.Spec.IngestProbe = hsmIngestSpec()
	hsm.Spec.IngestProbe.IngestTokenSecretRef = &humiov1alpha1.SyntheticMonitorSecretKeyRef{
		Name: "ingest-secret",
	}
	adminClient := hsmTestAdminClient(t)

	ingestClient, err := r.resolveIngestClient(context.Background(), hsm, adminClient)

	require.NoError(t, err)
	require.Len(t, mock.httpClientCalls, 1)
	call := mock.httpClientCalls[0]
	assert.Equal(t, types.NamespacedName{Namespace: hsmTestNamespace, Name: hsmTestMonitorName + "/ingest"}, call.Request.NamespacedName,
		"the ingest client must not share the admin client's cache key")
	assert.Equal(t, "ingest-token", call.Config.Token)
	assert.False(t, call.Config.UseBasicAuth, "the ingest token must be sent as a bearer token")
	assert.Equal(t, adminClient.Address().String(), call.Config.Address.String())
	assert.True(t, call.Config.Insecure)
	assert.Equal(t, "test-ca", call.Config.CACertificatePEM)
	assert.NotNil(t, call.Config.DialContext, "the admin client's dialer must carry over")
	assert.Equal(t, "ingest-token", ingestClient.Token())
	assert.Equal(t, "admin-token", adminClient.Token(), "the admin client must not be modified")
}

// TestHumioSyntheticMonitor_IngestProbe_ConfigError verifies that when the ingest client
// could not be resolved, a due ingest probe fails without posting an event.
func TestHumioSyntheticMonitor_IngestProbe_ConfigError(t *testing.T) {
	mock := newTestSyntheticMock()

	scheme := hsmTestScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock

	hsm := hsmIngestMonitor("ip-config-err")

	now := time.Now()
	labels := map[string]string{
		"namespace": hsmTestNamespace, "cluster": hsmTestClusterName,
		"cluster_state": "Managed", "monitor": "ip-config-err", "probe_type": "ingest",
	}
	errBefore := getSyntheticCounterValue(t, "humio_synthetic_probe_errors_total", labels)

	configErr := fmt.Errorf("reading ingest token secret missing-secret: not found")
	nextDue := r.reconcileIngestProbe(context.Background(), nil, nil, configErr, hsm, "Managed", now, "test-reconcile-id").nextDue

	require.NotNil(t, hsm.Status.IngestProbe)
	assert.Empty(t, hsm.Status.IngestProbe.EventID, "no event may be pending without an ingest client")
	assert.False(t, hsm.Status.IngestProbe.LastSuccess)
	// Config errors are not counted, so cycles_total should be zero
	successLabels := map[string]string{"monitor": "ip-config-err", "probe_type": "ingest", "result": probeResultSuccess}
	failureLabels := map[string]string{"monitor": "ip-config-err", "probe_type": "ingest", "result": probeResultFailure}
	assert.Zero(t, getSyntheticCounterValue(t, "humio_synthetic_probe_cycles_total", successLabels))
	assert.Zero(t, getSyntheticCounterValue(t, "humio_synthetic_probe_cycles_total", failureLabels))
	errAfter := getSyntheticCounterValue(t, "humio_synthetic_probe_errors_total", labels)
	assert.Equal(t, errBefore+1, errAfter, "error counter must increment by 1")
	assert.Empty(t, mock.ingestCalls, "no event may be posted without an ingest client")
	assert.WithinDuration(t, now.Add(60*time.Second), nextDue, time.Second)
}

// TestHumioSyntheticMonitorReconcile_IngestSecretMissing verifies that a missing ingest
// token Secret sets Ready=False with ConfigError and fails the ingest probe in the same
// reconcile, without a status update conflict, while the other probes keep running.
func TestHumioSyntheticMonitorReconcile_IngestSecretMissing(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.healthResp = &humio.HealthResponse{Status: "OK"}

	hsm := hsmIngestMonitor("reconcile-secret-missing")
	hsm.Spec.IngestProbe.IngestTokenSecretRef = &humiov1alpha1.SyntheticMonitorSecretKeyRef{
		Name: "missing-secret",
		Key:  "token",
	}
	r := hsmReconcileFixture(t, mock, hsm)

	_, stored := hsmReconcile(t, r, hsm)

	readyCond := hsmReadyCondition(t, stored)
	assert.Equal(t, metav1.ConditionFalse, readyCond.Status)
	assert.Equal(t, humiov1alpha1.HumioSyntheticMonitorReasonConfigError, readyCond.Reason)
	assert.Contains(t, readyCond.Message, "ingest client resolution failed: reading ingest token secret missing-secret")
	require.NotNil(t, stored.Status.IngestProbe)
	assert.False(t, stored.Status.IngestProbe.LastSuccess)
	assert.Empty(t, mock.ingestCalls, "no event may be posted without an ingest client")
	require.NotNil(t, stored.Status.HealthProbe)
	assert.True(t, stored.Status.HealthProbe.LastSuccess, "the health probe must keep running")
}

// --- Search Probe Tests ---

// hsmSearchSpec returns a standard SearchProbeSpec for tests, with the CRD defaults.
func hsmSearchSpec() *humiov1alpha1.SearchProbeSpec {
	return &humiov1alpha1.SearchProbeSpec{
		Enabled:            true,
		IntervalSeconds:    900,
		SearchWindow:       "1d",
		MaxDurationSeconds: 60,
		PollDelaySeconds:   2,
	}
}

// hsmSearchLabels returns the metric labels of the search probe of monitor.
func hsmSearchLabels(monitor string) map[string]string {
	return map[string]string{
		"namespace": hsmTestNamespace, "cluster": hsmTestClusterName,
		"cluster_state": "Managed", "monitor": monitor, "probe_type": "search",
	}
}

// hsmSearchCycles returns the search cycles counted for monitor with result.
func hsmSearchCycles(t *testing.T, monitor, result string) float64 {
	t.Helper()
	labels := hsmSearchLabels(monitor)
	labels["result"] = result
	return getSyntheticCounterValue(t, "humio_synthetic_probe_cycles_total", labels)
}

// hsmSearchErrors returns the search failures counted for monitor with reason.
func hsmSearchErrors(t *testing.T, monitor, reason string) float64 {
	t.Helper()
	labels := hsmSearchLabels(monitor)
	labels["reason"] = reason
	return getSyntheticCounterValue(t, "humio_synthetic_probe_errors_total", labels)
}

// hsmSearchMonitor returns a monitor named name whose search probe is due.
func hsmSearchMonitor(name string) *humiov1alpha1.HumioSyntheticMonitor {
	hsm := hsmTestMonitor()
	hsm.Name = name
	hsm.Spec.SearchProbe = hsmSearchSpec()
	return hsm
}

// hsmSearchProbeReconciler returns a reconciler backed by mock for direct probe calls.
func hsmSearchProbeReconciler(t *testing.T, mock *testSyntheticMock) *HumioSyntheticMonitorReconciler {
	t.Helper()
	r := hsmTestReconciler(t, fake.NewClientBuilder().WithScheme(hsmTestScheme(t)).Build())
	r.HumioClient = mock
	return r
}

// notDone is a poll result for a search LogScale is still running; pollAfter is LogScale's
// hint, in milliseconds, for when to poll again.
func notDone(pollAfter int) pollEntry {
	return pollEntry{Result: &humio.QueryJobResult{Metadata: humio.QueryJobMetadata{PollAfter: pollAfter}}}
}

// TestHumioSyntheticMonitor_SearchProbe_Outcomes verifies how each outcome of a search cycle is
// counted. Every counted cycle adds one to humio_synthetic_probe_cycles_total, so the
// availability SLI is success cycles over all cycles. Each cycle runs to completion in one
// call: the query job is created, polled until done, and deleted.
func TestHumioSyntheticMonitor_SearchProbe_Outcomes(t *testing.T) {
	warned := hsmDoneResult(344)
	warned.Warnings = []humio.QueryWarning{{Code: "SegmentsUnavailable"}}

	tests := []struct {
		name       string
		polls      []pollEntry
		wantResult string // "" when the cycle is not counted
		wantReason string
		wantPolls  int
	}{
		{
			name:       "done on the first poll",
			polls:      []pollEntry{{Result: hsmDoneResult(344)}},
			wantResult: probeResultSuccess, wantPolls: 1,
		},
		{
			name:       "polled until done, honouring LogScale's pollAfter",
			polls:      []pollEntry{notDone(5), notDone(5), {Result: hsmDoneResult(344)}},
			wantResult: probeResultSuccess, wantPolls: 3,
		},
		{
			name:       "cancelled by LogScale",
			polls:      []pollEntry{{Result: &humio.QueryJobResult{Done: true, Cancelled: true}}},
			wantResult: probeResultFailure, wantReason: probeFailureCancelled, wantPolls: 1,
		},
		{
			name:       "query warnings fail the search",
			polls:      []pollEntry{{Result: warned}},
			wantResult: probeResultFailure, wantReason: probeFailureQueryWarning, wantPolls: 1,
		},
		{
			name:       "a poll error fails the search: no retries",
			polls:      []pollEntry{notDone(5), {Err: fmt.Errorf("query job poll returned HTTP 503")}},
			wantResult: probeResultFailure, wantReason: probeFailurePollError, wantPolls: 2,
		},
		{
			name:       "LogScale losing the job is a poll error",
			polls:      []pollEntry{{Err: fmt.Errorf("query job poll returned HTTP 404")}},
			wantResult: probeResultFailure, wantReason: probeFailurePollError, wantPolls: 1,
		},
		{
			name:       "a search that scans many events is counted like any other",
			polls:      []pollEntry{{Result: hsmDoneResult(246209)}},
			wantResult: probeResultSuccess, wantPolls: 1,
		},
		{
			name: "a search that scans many events and returns warnings fails",
			polls: []pollEntry{{Result: &humio.QueryJobResult{Done: true, Metadata: humio.QueryJobMetadata{ProcessedEvents: 246209},
				Warnings: []humio.QueryWarning{{Code: "SegmentsUnavailable"}}}}},
			wantResult: probeResultFailure, wantReason: probeFailureQueryWarning, wantPolls: 1,
		},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := newTestSyntheticMock()
			mock.pollSequence = tt.polls
			r := hsmSearchProbeReconciler(t, mock)

			monitor := fmt.Sprintf("sp-outcome-%d", i)
			hsm := hsmSearchMonitor(monitor)
			// A pass leaves the up gauge at 1; start from 1 so a skipped cycle visibly removes it.
			SyntheticProbeUp.With(hsmSearchLabels(monitor)).Set(1)
			now := time.Now()

			res := r.reconcileSearchProbe(context.Background(), nil, hsm, "Managed", now)

			status := hsm.Status.SearchProbe
			assert.Equal(t, 1, mock.createJobCalls)
			assert.Equal(t, tt.wantPolls, mock.pollCallCount)
			assert.Equal(t, 1, mock.deleteJobCalls, "the query job is deleted at the end of every cycle")
			assert.WithinDuration(t, now.Add(900*time.Second), res.nextDue, 0)

			successes := hsmSearchCycles(t, monitor, probeResultSuccess)
			failures := hsmSearchCycles(t, monitor, probeResultFailure)
			switch tt.wantResult {
			case probeResultSuccess:
				assert.Equal(t, 1.0, successes)
				assert.Equal(t, 0.0, failures)
				assert.True(t, status.LastSuccess)
				assert.Empty(t, status.LastFailureReason)
				assert.Equal(t, 1.0, getSyntheticGaugeValue(t, "humio_synthetic_probe_up", hsmSearchLabels(monitor)))
				require.NotNil(t, res.export)
				assert.True(t, res.export.success)
				require.NotNil(t, res.export.latencyMs)
				assert.Equal(t, status.LastDurationMs, *res.export.latencyMs, "the export carries the measured duration")
			case probeResultFailure:
				assert.Equal(t, 0.0, successes)
				assert.Equal(t, 1.0, failures)
				assert.Equal(t, 1.0, hsmSearchErrors(t, monitor, tt.wantReason))
				assert.False(t, status.LastSuccess)
				assert.Equal(t, tt.wantReason, status.LastFailureReason)
				assert.Equal(t, 0.0, getSyntheticGaugeValue(t, "humio_synthetic_probe_up", hsmSearchLabels(monitor)))
			default:
				assert.Zero(t, successes+failures, "an uncounted cycle must not move availability")
				assert.False(t, status.LastSuccess, "a stale pass must not survive an uncounted cycle")
				assert.False(t, SyntheticProbeUp.Delete(hsmSearchLabels(monitor)), "the up gauge must be removed")
			}
		})
	}
}

// TestHumioSyntheticMonitor_SearchProbe_TimesTheWholeCycle verifies that the recorded duration is
// the operator's wall-clock time from creating the query job until LogScale reports it done,
// polls included.
func TestHumioSyntheticMonitor_SearchProbe_TimesTheWholeCycle(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.pollDelay = 40 * time.Millisecond // each poll round-trip takes this long
	mock.pollSequence = []pollEntry{notDone(20), {Result: hsmDoneResult(344)}}
	r := hsmSearchProbeReconciler(t, mock)
	hsm := hsmSearchMonitor("sp-wall-clock")

	start := time.Now()
	res := r.reconcileSearchProbe(context.Background(), nil, hsm, "Managed", start)
	elapsed := time.Since(start)

	status := hsm.Status.SearchProbe
	assert.True(t, status.LastSuccess)
	// Two 40ms polls and a 20ms pollAfter wait: about 100ms, and never more than the call took.
	assert.GreaterOrEqual(t, status.LastDurationMs, int64(100), "both polls and the wait between them count")
	assert.LessOrEqual(t, status.LastDurationMs, elapsed.Milliseconds())
	assert.Equal(t, int64(344), status.LastProcessedEvents)
	require.NotNil(t, res.export)
	require.NotNil(t, res.export.latencyMs)
	assert.Equal(t, status.LastDurationMs, *res.export.latencyMs)
}

// TestHumioSyntheticMonitor_SearchProbe_SlowSearchTimesOut verifies that a search still running
// at maxDurationSeconds fails with reason timeout at that point, even though LogScale would
// eventually finish it, and that its query job is still deleted.
func TestHumioSyntheticMonitor_SearchProbe_SlowSearchTimesOut(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.pollSequence = []pollEntry{notDone(50)} // never done
	r := hsmSearchProbeReconciler(t, mock)
	hsm := hsmSearchMonitor("sp-slow")
	hsm.Spec.SearchProbe.MaxDurationSeconds = 1

	start := time.Now()
	r.reconcileSearchProbe(context.Background(), nil, hsm, "Managed", start)
	elapsed := time.Since(start)

	status := hsm.Status.SearchProbe
	assert.False(t, status.LastSuccess)
	assert.Equal(t, probeFailureTimeout, status.LastFailureReason)
	assert.Equal(t, 1.0, hsmSearchErrors(t, "sp-slow", probeFailureTimeout))
	assert.InDelta(t, time.Second.Milliseconds(), elapsed.Milliseconds(), 300, "the cycle stops at maxDurationSeconds")
	assert.Equal(t, 1, mock.deleteJobCalls, "a timed-out query job is still deleted")
	assert.Greater(t, mock.pollCallCount, 1, "the search was polled while it ran")
}

// TestHumioSyntheticMonitor_SearchProbe_StopsOnShutdown verifies that cancelling the probe's ctx
// (the operator shutting down) stops a running search without waiting for maxDurationSeconds.
func TestHumioSyntheticMonitor_SearchProbe_StopsOnShutdown(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.pollSequence = []pollEntry{notDone(50)}
	r := hsmSearchProbeReconciler(t, mock)
	hsm := hsmSearchMonitor("sp-shutdown")

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	r.reconcileSearchProbe(ctx, nil, hsm, "Managed", start)

	assert.Less(t, time.Since(start), 2*time.Second, "shutdown must not wait for the 60s limit")
	assert.Equal(t, 1, mock.deleteJobCalls, "the query job is still deleted on shutdown")
}

// TestHumioSyntheticMonitor_SearchProbe_IdleToDone verifies that a due search probe runs the
// fixed count() query over the configured window, the default one day.
func TestHumioSyntheticMonitor_SearchProbe_IdleToDone(t *testing.T) {
	mock := newTestSyntheticMock()
	r := hsmSearchProbeReconciler(t, mock)
	hsm := hsmSearchMonitor("sp-idle-done")

	r.reconcileSearchProbe(context.Background(), nil, hsm, "Managed", time.Now())

	assert.Equal(t, "count()", mock.createJobQuery, "the query is fixed")
	assert.Equal(t, "1d", mock.createJobWindow, "the window comes from searchWindow")
	assert.True(t, hsm.Status.SearchProbe.LastSuccess)
}

// TestHumioSyntheticMonitor_SearchProbe_CreateErrors verifies that an outage creating the query
// job fails the cycle, while a request LogScale rejects (4xx) is a configuration error that is
// not counted.
func TestHumioSyntheticMonitor_SearchProbe_CreateErrors(t *testing.T) {
	t.Run("an outage fails the cycle", func(t *testing.T) {
		mock := newTestSyntheticMock()
		mock.createJobErr = fmt.Errorf("query job creation returned HTTP 503")
		r := hsmSearchProbeReconciler(t, mock)
		hsm := hsmSearchMonitor("sp-create-outage")

		r.reconcileSearchProbe(context.Background(), nil, hsm, "Managed", time.Now())

		assert.Equal(t, 1.0, hsmSearchCycles(t, hsm.Name, probeResultFailure))
		assert.Equal(t, 1.0, hsmSearchErrors(t, hsm.Name, probeFailureCreateError))
		assert.Equal(t, probeFailureCreateError, hsm.Status.SearchProbe.LastFailureReason)
		assert.Zero(t, mock.pollCallCount)
		assert.Zero(t, mock.deleteJobCalls, "no job was created, so none is deleted")
	})

	t.Run("a rejected request is a config error and is not counted", func(t *testing.T) {
		mock := newTestSyntheticMock()
		mock.createJobErr = &humio.QueryJobRejectedError{StatusCode: 400}
		r := hsmSearchProbeReconciler(t, mock)
		hsm := hsmSearchMonitor("sp-create-rejected")

		r.reconcileSearchProbe(context.Background(), nil, hsm, "Managed", time.Now())

		assert.Zero(t, hsmSearchCycles(t, hsm.Name, probeResultSuccess)+hsmSearchCycles(t, hsm.Name, probeResultFailure))
		assert.Equal(t, probeFailureConfigError, hsm.Status.SearchProbe.LastFailureReason)
		assert.False(t, hsm.Status.SearchProbe.LastSuccess)

		r.updateReadyCondition(hsm, nil)
		readyCond := hsmReadyCondition(t, hsm)
		assert.Equal(t, metav1.ConditionFalse, readyCond.Status)
		assert.Equal(t, humiov1alpha1.HumioSyntheticMonitorReasonConfigError, readyCond.Reason)
	})

	t.Run("a job not created by the deadline times out the cycle", func(t *testing.T) {
		mock := newTestSyntheticMock()
		r := hsmSearchProbeReconciler(t, mock)
		r.HumioClient = &hsmSlowCreateMock{testSyntheticMock: mock}
		hsm := hsmSearchMonitor("sp-create-timeout")
		hsmCleanupMetrics(t, hsm.Name)
		hsm.Spec.SearchProbe.MaxDurationSeconds = 1

		start := time.Now()
		result := r.reconcileSearchProbe(context.Background(), nil, hsm, "Managed", start)

		assert.Less(t, time.Since(start), 2*time.Second, "the cycle stops at maxDurationSeconds")
		assert.Equal(t, probeFailureTimeout, hsm.Status.SearchProbe.LastFailureReason)
		assert.Equal(t, 1.0, hsmSearchCycles(t, hsm.Name, probeResultFailure), "a timeout is counted")
		assert.Equal(t, 1.0, hsmSearchErrors(t, hsm.Name, probeFailureTimeout))
		assert.Zero(t, hsmSearchErrors(t, hsm.Name, probeFailureCreateError), "running out of time is not a create error")
		require.NotNil(t, result.export, "a counted failure is exported")
		assert.Zero(t, mock.pollCallCount)
		assert.Zero(t, mock.deleteJobCalls, "no job was created, so none is deleted")
	})
}

// TestHumioSyntheticMonitor_SearchProbe_Repository verifies that the search probe creates, polls
// and deletes its query job in searchProbe.repositoryName when it is set, and spec.repositoryName
// otherwise, and that a rejected job's ConfigError names the repository it was created in.
func TestHumioSyntheticMonitor_SearchProbe_Repository(t *testing.T) {
	tests := []struct {
		name     string
		override string
		wantRepo string
	}{
		{name: "defaults to spec.repositoryName", wantRepo: hsmTestRepoName},
		{name: "searchProbe.repositoryName overrides it", override: "search-only-repo", wantRepo: "search-only-repo"},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := newTestSyntheticMock()
			r := hsmSearchProbeReconciler(t, mock)
			hsm := hsmSearchMonitor(fmt.Sprintf("sp-repository-%d", i))
			hsm.Spec.SearchProbe.RepositoryName = tt.override

			r.reconcileSearchProbe(context.Background(), nil, hsm, "Managed", time.Now())

			assert.True(t, hsm.Status.SearchProbe.LastSuccess)
			assert.Equal(t, []string{tt.wantRepo, tt.wantRepo, tt.wantRepo}, mock.queryJobRepos, "create, poll and delete repositories")
		})

		t.Run(tt.name+", rejected job", func(t *testing.T) {
			mock := newTestSyntheticMock()
			mock.createJobErr = &humio.QueryJobRejectedError{StatusCode: 404}
			r := hsmSearchProbeReconciler(t, mock)
			hsm := hsmSearchMonitor(fmt.Sprintf("sp-repository-rejected-%d", i))
			hsm.Spec.SearchProbe.RepositoryName = tt.override

			r.reconcileSearchProbe(context.Background(), nil, hsm, "Managed", time.Now())
			r.updateReadyCondition(hsm, nil)

			readyCond := hsmReadyCondition(t, hsm)
			assert.Equal(t, humiov1alpha1.HumioSyntheticMonitorReasonConfigError, readyCond.Reason)
			assert.Equal(t, "LogScale rejected the search query job for repository "+tt.wantRepo, readyCond.Message)
		})
	}
}

// hsmSlowCreateMock holds CreateSearchQueryJob until its ctx is done and then fails it, like a
// LogScale that accepts the connection but answers only after the cycle's deadline.
type hsmSlowCreateMock struct {
	*testSyntheticMock
}

func (m *hsmSlowCreateMock) CreateSearchQueryJob(ctx context.Context, _ *humioapi.Client, _ string, _ string, _ string) (string, error) {
	m.createJobCalls++
	<-ctx.Done()
	return "", fmt.Errorf("query job creation failed: %w", ctx.Err())
}

// hsmSlowPollMock answers PollSearchQueryJob with a finished search only after delay, ignoring
// its ctx, like a poll request already on the wire when the cycle's deadline passes.
type hsmSlowPollMock struct {
	*testSyntheticMock
	delay time.Duration
}

func (m *hsmSlowPollMock) PollSearchQueryJob(_ context.Context, _ *humioapi.Client, _ string, _ string) (*humio.QueryJobResult, error) {
	m.pollCallCount++
	time.Sleep(m.delay)
	return hsmDoneResult(300), nil
}

// TestHumioSyntheticMonitor_SearchProbe_LateResultTimesOut verifies that a search whose result
// arrives after maxDurationSeconds fails the cycle as timeout even though LogScale finished it
// cleanly: availability needs a result within maxDurationSeconds, not a result at all.
func TestHumioSyntheticMonitor_SearchProbe_LateResultTimesOut(t *testing.T) {
	mock := newTestSyntheticMock()
	r := hsmSearchProbeReconciler(t, mock)
	r.HumioClient = &hsmSlowPollMock{testSyntheticMock: mock, delay: 1200 * time.Millisecond}
	hsm := hsmSearchMonitor("sp-late-result")
	hsmCleanupMetrics(t, hsm.Name)
	hsm.Spec.SearchProbe.MaxDurationSeconds = 1

	result := r.reconcileSearchProbe(context.Background(), nil, hsm, "Managed", time.Now())

	status := hsm.Status.SearchProbe
	assert.False(t, status.LastSuccess)
	assert.Equal(t, probeFailureTimeout, status.LastFailureReason)
	assert.Greater(t, status.LastDurationMs, int64(1000), "the recorded duration is the real one")
	assert.Equal(t, 1.0, hsmSearchCycles(t, hsm.Name, probeResultFailure))
	assert.Zero(t, hsmSearchCycles(t, hsm.Name, probeResultSuccess))
	assert.Equal(t, 1.0, hsmSearchErrors(t, hsm.Name, probeFailureTimeout))
	require.NotNil(t, result.export)
	assert.False(t, result.export.success)
	assert.Equal(t, 1, mock.pollCallCount, "the finished result came from the one poll")
	assert.Equal(t, 1, mock.deleteJobCalls, "the job is still deleted")
}

// TestHumioSyntheticMonitor_SearchProbe_LargeScanStaysReady verifies that how many events a
// search scans never changes its result: a search that passes is Ready however much it scanned,
// and the count is still recorded for information.
func TestHumioSyntheticMonitor_SearchProbe_LargeScanStaysReady(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.pollResult = hsmDoneResult(246209)
	mock.healthResp = &humio.HealthResponse{Status: "OK"}
	r := hsmSearchProbeReconciler(t, mock)
	hsm := hsmSearchMonitor("sp-large-scan")
	hsmCleanupMetrics(t, hsm.Name)

	// hsmSearchMonitor also enables the health probe, and Ready waits for every enabled probe.
	r.reconcileHealthProbe(context.Background(), nil, hsm, "Managed", time.Now())
	r.reconcileSearchProbe(context.Background(), nil, hsm, "Managed", time.Now())
	r.updateReadyCondition(hsm, nil)

	assert.True(t, hsm.Status.SearchProbe.LastSuccess)
	assert.Equal(t, int64(246209), hsm.Status.SearchProbe.LastProcessedEvents)
	assert.Equal(t, 246209.0, getSyntheticGaugeValue(t, "humio_synthetic_search_processed_events", map[string]string{
		"namespace": hsmTestNamespace, "cluster": hsmTestClusterName, "cluster_state": "Managed", "monitor": "sp-large-scan",
	}))
	readyCond := hsmReadyCondition(t, hsm)
	assert.Equal(t, metav1.ConditionTrue, readyCond.Status)
	assert.Equal(t, humiov1alpha1.HumioSyntheticMonitorReasonReady, readyCond.Reason)
}

// TestHumioSyntheticMonitor_SearchProbe_IntervalSkip verifies that the probe is
// skipped when the interval has not elapsed since the last execution.
func TestHumioSyntheticMonitor_SearchProbe_IntervalSkip(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.createJobErr = fmt.Errorf("should not be called")
	r := hsmSearchProbeReconciler(t, mock)

	hsm := hsmSearchMonitor("sp-skip")
	hsm.Status.SearchProbe = &humiov1alpha1.SearchProbeStatus{
		LastExecutedAt: metav1.NewTime(time.Now().Add(-10 * time.Second)),
		LastSuccess:    true,
	}

	now := time.Now()
	nextDue := r.reconcileSearchProbe(context.Background(), nil, hsm, "Managed", now).nextDue

	assert.Zero(t, mock.createJobCalls)
	assert.True(t, hsm.Status.SearchProbe.LastSuccess)
	assert.WithinDuration(t,
		hsm.Status.SearchProbe.LastExecutedAt.Add(900*time.Second),
		nextDue, time.Second,
		"next due must be lastExecutedAt + intervalSeconds")
}

// --- Dual-Export Tests ---

// hsmExportCalls filters ingestCalls for calls targeting the export repository.
func hsmExportCalls(calls []ingestCall) []ingestCall {
	var result []ingestCall
	for _, c := range calls {
		if c.Repository == hsmTestExportRepoName {
			result = append(result, c)
		}
	}
	return result
}

// hsmTestExportTokenSecret returns a Secret holding the export ingest token.
func hsmTestExportTokenSecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "export-ingest-token",
			Namespace: hsmTestNamespace,
		},
		Data: map[string][]byte{
			"token": []byte("export-test-token"),
		},
	}
}

// hsmTestIngestTokenSecret returns a Secret holding the ingest probe token.
func hsmTestIngestTokenSecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ingest-secret",
			Namespace: hsmTestNamespace,
		},
		Data: map[string][]byte{
			"token": []byte("ingest-test-token"),
		},
	}
}

// hsmDummyClient returns a minimal non-nil *humioapi.Client for tests where the
// admin client is only needed as a config template (e.g. export token derivation).
func hsmDummyClient() *humioapi.Client {
	return humioapi.NewClient(humioapi.Config{
		Address: &url.URL{Scheme: "http", Host: "localhost"},
	})
}

// hsmTestMonitorWithExport returns a monitor with LogScaleExport enabled and an ingestTokenSecretRef.
func hsmTestMonitorWithExport() *humiov1alpha1.HumioSyntheticMonitor {
	hsm := hsmTestMonitor()
	hsm.Spec.LogScaleExport = &humiov1alpha1.LogScaleExportSpec{
		Enabled:        true,
		RepositoryName: hsmTestExportRepoName,
		IngestTokenSecretRef: &humiov1alpha1.SyntheticMonitorSecretKeyRef{
			Name: "export-ingest-token",
			Key:  "token",
		},
	}
	return hsm
}

// TestHumioSyntheticMonitor_ExportAfterHealthProbe verifies that a successful health probe
// returns a health export event with success=true and no latency, and leaves sending it to
// Reconcile.
func TestHumioSyntheticMonitor_ExportAfterHealthProbe(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.healthResp = &humio.HealthResponse{
		Status: "OK",
		Oks:    []humio.HealthCheck{{Name: "ingest", Status: "OK"}},
	}

	scheme := hsmTestScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hsmTestExportTokenSecret()).Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock

	hsm := hsmTestMonitorWithExport()
	hsm.Name = "export-health"

	result := r.reconcileHealthProbe(context.Background(), hsmDummyClient(), hsm, "Managed", time.Now())

	require.NotNil(t, hsm.Status.HealthProbe)
	assert.True(t, hsm.Status.HealthProbe.LastSuccess)
	assert.Equal(t, &probeExport{probeType: "health", success: true,
		checks: []exportedHealthCheck{{Name: "ingest", Status: "OK"}}}, result.export)
	assert.Empty(t, hsmExportCalls(mock.ingestCalls), "probes must not send exports themselves")
}

// TestHumioSyntheticMonitor_ExportAfterIngestProbe verifies that a successful ingest verify
// returns an ingest export event that carries the measured latency.
func TestHumioSyntheticMonitor_ExportAfterIngestProbe(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.searchEvent = hsmFoundEvent(20 * time.Millisecond)

	scheme := hsmTestScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hsmTestExportTokenSecret()).Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock

	hsm := hsmTestMonitorWithExport()
	hsm.Name = "export-ingest"
	hsm.Spec.IngestProbe = hsmIngestSpec()
	hsm.Status.IngestProbe = &humiov1alpha1.IngestProbeStatus{
		EventID:       syntheticEventID(hsm.Name, time.Now().Add(-6*time.Second)),
		VerifyRetries: 0,
	}

	result := r.reconcileIngestProbe(context.Background(), hsmDummyClient(), nil, nil, hsm, "Managed", time.Now(), "test-reconcile-id")

	assert.True(t, hsm.Status.IngestProbe.LastSuccess)
	require.NotNil(t, result.export, "a completed cycle must be exported")
	assert.Equal(t, "ingest", result.export.probeType)
	assert.True(t, result.export.success)
	require.NotNil(t, result.export.latencyMs, "the ingest export must carry a latency")
	assert.Positive(t, *result.export.latencyMs, "latency must be positive for the ingest probe")
	assert.Equal(t, hsm.Status.IngestProbe.LastLatencyMs, *result.export.latencyMs,
		"the export must carry the measured latency")
	assert.Empty(t, hsmExportCalls(mock.ingestCalls), "probes must not send exports themselves")
}

// TestHumioSyntheticMonitor_ExportAfterSearchProbe verifies that a successful search poll
// returns a search export event that carries LogScale's reported duration.
func TestHumioSyntheticMonitor_ExportAfterSearchProbe(t *testing.T) {
	mock := newTestSyntheticMock()

	scheme := hsmTestScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hsmTestExportTokenSecret()).Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock

	hsm := hsmTestMonitorWithExport()
	hsm.Name = "export-search"
	hsm.Spec.SearchProbe = hsmSearchSpec()

	result := r.reconcileSearchProbe(context.Background(), hsmDummyClient(), hsm, "Managed", time.Now())

	assert.True(t, hsm.Status.SearchProbe.LastSuccess)
	require.NotNil(t, result.export, "a completed cycle must be exported")
	assert.Equal(t, "search", result.export.probeType)
	assert.True(t, result.export.success)
	require.NotNil(t, result.export.latencyMs, "the search duration is recorded")
	assert.GreaterOrEqual(t, *result.export.latencyMs, int64(0))
	assert.Equal(t, hsm.Status.SearchProbe.LastDurationMs, *result.export.latencyMs,
		"the export must carry the measured duration")
	assert.Empty(t, hsmExportCalls(mock.ingestCalls), "probes must not send exports themselves")
}

// TestHumioSyntheticMonitor_ExportDisabled verifies that when logScaleExport.enabled is
// false, emitLogScaleEvent makes no export call even though the export is fully configured.
func TestHumioSyntheticMonitor_ExportDisabled(t *testing.T) {
	mock := newTestSyntheticMock()

	scheme := hsmTestScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hsmTestExportTokenSecret()).Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock

	hsm := hsmTestMonitorWithExport()
	hsm.Name = "export-off"
	hsm.Spec.LogScaleExport.Enabled = false

	r.emitLogScaleEvent(context.Background(), hsmDummyClient(), hsm, probeExport{probeType: "health", success: true}, "test-reconcile-id")

	assert.Empty(t, mock.ingestCalls, "no export call when logScaleExport.enabled is false")
}

// TestHumioSyntheticMonitor_ExportError verifies fire-and-forget semantics: when the export
// of a health cycle fails, the probe still succeeds, ProbeUp stays 1, and the probe error
// counter is not incremented.
func TestHumioSyntheticMonitor_ExportError(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.healthResp = &humio.HealthResponse{
		Status: "OK",
		Oks:    []humio.HealthCheck{{Name: "ingest", Status: "OK"}},
	}
	mock.exportIngestErr = fmt.Errorf("export repo unavailable")

	hsm := hsmTestMonitorWithExport()
	hsm.Name = "export-err"
	r := hsmReconcileFixture(t, mock, hsm, hsmTestExportTokenSecret())

	labels := map[string]string{
		"namespace": hsmTestNamespace, "cluster": hsmTestClusterName,
		"cluster_state": "External", "monitor": "export-err", "probe_type": "health",
	}
	errBefore := getSyntheticCounterValue(t, "humio_synthetic_probe_errors_total", labels)

	_, stored := hsmReconcile(t, r, hsm)

	// Probe must still succeed despite export error.
	require.NotNil(t, stored.Status.HealthProbe)
	assert.True(t, stored.Status.HealthProbe.LastSuccess,
		"probe must succeed even when export fails (fire-and-forget)")
	assert.Equal(t, 1.0, getSyntheticGaugeValue(t, "humio_synthetic_probe_up", labels),
		"ProbeUp must be 1 even when export fails")

	// Error counter must NOT be incremented by export failure.
	errAfter := getSyntheticCounterValue(t, "humio_synthetic_probe_errors_total", labels)
	assert.Equal(t, errBefore, errAfter,
		"export failure must NOT increment probe error counter")

	// Export was attempted, and its failure was counted by the circuit breaker.
	assert.Len(t, hsmExportCalls(mock.ingestCalls), 1, "export call should have been attempted")
	require.NotNil(t, stored.Status.ExportStatus)
	assert.Equal(t, 1, stored.Status.ExportStatus.ConsecutiveFailures)
}

// TestHumioSyntheticMonitor_ExportAfterFailedProbe verifies that failed probe cycles are
// exported too, with success=false and no latency, so outages show up in the export.
func TestHumioSyntheticMonitor_ExportAfterFailedProbe(t *testing.T) {
	tests := []struct {
		probeType string
		fail      func(mock *testSyntheticMock, hsm *humiov1alpha1.HumioSyntheticMonitor)
		run       func(r *HumioSyntheticMonitorReconciler, hsm *humiov1alpha1.HumioSyntheticMonitor) probeResult
	}{
		{
			probeType: "health",
			fail: func(mock *testSyntheticMock, _ *humiov1alpha1.HumioSyntheticMonitor) {
				mock.healthErr = fmt.Errorf("connection refused")
			},
			run: func(r *HumioSyntheticMonitorReconciler, hsm *humiov1alpha1.HumioSyntheticMonitor) probeResult {
				return r.reconcileHealthProbe(context.Background(), hsmDummyClient(), hsm, "Managed", time.Now())
			},
		},
		{
			probeType: "ingest",
			fail: func(mock *testSyntheticMock, hsm *humiov1alpha1.HumioSyntheticMonitor) {
				hsm.Spec.IngestProbe = hsmIngestSpec()
				mock.ingestErr = fmt.Errorf("ingest returned HTTP 503")
			},
			run: func(r *HumioSyntheticMonitorReconciler, hsm *humiov1alpha1.HumioSyntheticMonitor) probeResult {
				return r.reconcileIngestProbe(context.Background(), hsmDummyClient(), nil, nil, hsm, "Managed", time.Now(), "test-reconcile-id")
			},
		},
		{
			probeType: "search",
			fail: func(mock *testSyntheticMock, hsm *humiov1alpha1.HumioSyntheticMonitor) {
				hsm.Spec.SearchProbe = hsmSearchSpec()
				mock.createJobErr = fmt.Errorf("query job creation returned HTTP 503")
			},
			run: func(r *HumioSyntheticMonitorReconciler, hsm *humiov1alpha1.HumioSyntheticMonitor) probeResult {
				return r.reconcileSearchProbe(context.Background(), hsmDummyClient(), hsm, "Managed", time.Now())
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.probeType, func(t *testing.T) {
			mock := newTestSyntheticMock()
			scheme := hsmTestScheme(t)
			k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hsmTestExportTokenSecret()).Build()
			r := hsmTestReconciler(t, k8sClient)
			r.HumioClient = mock

			hsm := hsmTestMonitorWithExport()
			hsm.Name = "export-failed-" + tt.probeType
			tt.fail(mock, hsm)

			result := tt.run(r, hsm)

			assert.Equal(t, &probeExport{probeType: tt.probeType}, result.export,
				"a failed cycle must be exported with success=false and no latency")
			assert.Empty(t, hsmExportCalls(mock.ingestCalls), "probes must not send exports themselves")
		})
	}
}

// --- Fix-task tests ---

// TestHumioSyntheticMonitor_ReconcileStatusPersisted verifies that after
// probe execution in Reconcile, probe status is persisted via Status().Update().
func TestHumioSyntheticMonitor_ReconcileStatusPersisted(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.healthResp = &humio.HealthResponse{
		Status: "OK",
		Oks:    []humio.HealthCheck{{Name: "ingest", Status: "OK"}},
	}

	scheme := hsmTestScheme(t)
	hsm := hsmTestMonitor()
	hsm.Name = "ft001-persist"
	hsm.Finalizers = []string{HumioFinalizer}
	hsm.Status.ObservedGeneration = 1 // matches Generation=1, no spec-change reset

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(hsm, hsmTestExternalCluster(), hsmTestAPITokenSecret()).
		WithStatusSubresource(&humiov1alpha1.HumioSyntheticMonitor{}).
		Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: hsmTestNamespace, Name: "ft001-persist"}}
	_, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	// Status must be persisted in k8s, not just modified in-memory.
	updated := &humiov1alpha1.HumioSyntheticMonitor{}
	require.NoError(t, k8sClient.Get(context.Background(), req.NamespacedName, updated))
	require.NotNil(t, updated.Status.HealthProbe,
		"HealthProbe status must be persisted via Status().Update() after probe execution")
	assert.True(t, updated.Status.HealthProbe.LastSuccess)
}

// TestHumioSyntheticMonitor_ReconcileClusterState verifies that Reconcile
// derives clusterState from spec, not repoName, so metrics carry the correct label.
func TestHumioSyntheticMonitor_ReconcileClusterState(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.healthResp = &humio.HealthResponse{
		Status: "OK",
		Oks:    []humio.HealthCheck{{Name: "ingest", Status: "OK"}},
	}

	scheme := hsmTestScheme(t)
	hsm := hsmTestMonitor()
	hsm.Name = "ft002-cluster-state"
	hsm.Finalizers = []string{HumioFinalizer}
	hsm.Status.ObservedGeneration = 1

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(hsm, hsmTestExternalCluster(), hsmTestAPITokenSecret()).
		WithStatusSubresource(&humiov1alpha1.HumioSyntheticMonitor{}).
		Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: hsmTestNamespace, Name: "ft002-cluster-state"}}
	_, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	// ManagedClusterName="" → clusterState must be "External", not the repo name.
	assert.Equal(t, 1.0, getSyntheticGaugeValue(t, "humio_synthetic_probe_up", map[string]string{
		"namespace":     hsmTestNamespace,
		"cluster":       hsmTestClusterName,
		"cluster_state": "External",
		"monitor":       "ft002-cluster-state",
		"probe_type":    "health",
	}), "cluster_state label must be 'External' for external cluster, not the repo name")
}

// TestHumioSyntheticMonitor_ReconcileUsesMinRequeue verifies that Reconcile
// returns the earliest probe next-due time as RequeueAfter when it is shorter
// than RequeuePeriod.
func TestHumioSyntheticMonitor_ReconcileUsesMinRequeue(t *testing.T) {
	mock := newTestSyntheticMock()
	// The health probe runs now and is next due in 30s (its interval).
	mock.healthResp = &humio.HealthResponse{Status: "OK"}

	scheme := hsmTestScheme(t)
	hsm := hsmTestMonitor()
	hsm.Name = "ft003-min-requeue"
	hsm.Finalizers = []string{HumioFinalizer}
	hsm.Status.ObservedGeneration = 1
	// Ingest probe with LastExecutedAt 50s ago (interval=60s) → next due in ~10s.
	hsm.Spec.IngestProbe = &humiov1alpha1.IngestProbeSpec{
		Enabled:            true,
		IntervalSeconds:    60,
		TimeoutSeconds:     10,
		VerifyDelaySeconds: 5,
		MaxVerifyRetries:   3,
	}
	hsm.Status.IngestProbe = &humiov1alpha1.IngestProbeStatus{
		LastExecutedAt: metav1.NewTime(time.Now().Add(-50 * time.Second)),
		LastSuccess:    true,
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(hsm, hsmTestExternalCluster(), hsmTestAPITokenSecret()).
		WithStatusSubresource(&humiov1alpha1.HumioSyntheticMonitor{}).
		Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: hsmTestNamespace, Name: "ft003-min-requeue"}}
	result, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	// Ingest is next due in ~10s, before health (30s) and RequeuePeriod (30s). The stored
	// LastExecutedAt has second precision, so the due time can be up to 1s earlier.
	assert.InDelta(t, float64(10*time.Second), float64(result.RequeueAfter), float64(2*time.Second),
		"RequeueAfter must be the earliest probe due time (~10s), not RequeuePeriod (30s)")
}

// TestHumioSyntheticMonitorReconcile_RequeueIncludesHealthDue verifies that the health probe's
// next due time counts towards RequeueAfter, so the probe runs on its interval rather than
// up to a full RequeuePeriod late.
func TestHumioSyntheticMonitorReconcile_RequeueIncludesHealthDue(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.healthResp = &humio.HealthResponse{Status: "OK"}

	hsm := hsmTestMonitor()
	hsm.Name = "requeue-health-due"
	// Interval 30s, last run 25s ago: next due in ~5s.
	hsm.Status.HealthProbe = &humiov1alpha1.HealthProbeStatus{
		LastExecutedAt: metav1.NewTime(time.Now().Add(-25 * time.Second)),
		LastSuccess:    true,
	}
	r := hsmReconcileFixture(t, mock, hsm)

	result, _ := hsmReconcile(t, r, hsm)

	// The stored LastExecutedAt has second precision, so the due time can be up to 1s earlier.
	assert.InDelta(t, float64(5*time.Second), float64(result.RequeueAfter), float64(2*time.Second),
		"RequeueAfter must be the health probe's next due time (~5s), not RequeuePeriod (30s)")
}

// TestHumioSyntheticMonitor_RequeueAfter verifies that the requeue delay is the time until the
// earliest probe due time, at least minProbeRequeue and at most RequeuePeriod.
func TestHumioSyntheticMonitor_RequeueAfter(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name          string
		requeuePeriod time.Duration
		dues          []time.Time
		want          time.Duration
	}{
		{
			name:          "no probe enabled",
			requeuePeriod: 30 * time.Second,
			dues:          []time.Time{{}, {}, {}},
			want:          30 * time.Second,
		},
		{
			name:          "earliest due time",
			requeuePeriod: 30 * time.Second,
			dues:          []time.Time{now.Add(20 * time.Second), {}, now.Add(5 * time.Second)},
			want:          5 * time.Second,
		},
		{
			name:          "probe already due",
			requeuePeriod: 30 * time.Second,
			dues:          []time.Time{now.Add(-10 * time.Second), now.Add(20 * time.Second)},
			want:          minProbeRequeue,
		},
		{
			name:          "capped at RequeuePeriod",
			requeuePeriod: 30 * time.Second,
			dues:          []time.Time{now.Add(10 * time.Minute)},
			want:          30 * time.Second,
		},
		{
			name:          "no RequeuePeriod",
			requeuePeriod: 0,
			dues:          []time.Time{now.Add(20 * time.Minute), now.Add(10 * time.Minute)},
			want:          10 * time.Minute,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := hsmTestReconciler(t, nil)
			r.RequeuePeriod = tt.requeuePeriod

			got := r.requeueAfter(tt.dues...)

			assert.InDelta(t, float64(tt.want), float64(got), float64(100*time.Millisecond))
		})
	}
}

// TestHumioSyntheticMonitor_ExportNilConfig verifies that when spec.logScaleExport is nil,
// emitLogScaleEvent returns without calling IngestSyntheticEvent.
func TestHumioSyntheticMonitor_ExportNilConfig(t *testing.T) {
	mock := newTestSyntheticMock()

	scheme := hsmTestScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock

	hsm := hsmTestMonitor()
	hsm.Name = "export-nil"
	hsm.Spec.LogScaleExport = nil

	r.emitLogScaleEvent(context.Background(), hsmDummyClient(), hsm, probeExport{probeType: "health", success: true}, "test-reconcile-id")

	assert.Empty(t, mock.ingestCalls, "no export call when logScaleExport is nil")
}

// --- Ingest Token Client ---

// TestGetIngestTokenClient_TokenRotationKeepsCacheKey verifies that the ingest client is
// cached under one stable key per monitor and purpose, and that the call after a token
// rotation carries the new token. GetHumioHttpClient rebuilds the client when the token
// changes, so the key needs no Secret resourceVersion.
func TestGetIngestTokenClient_TokenRotationKeepsCacheKey(t *testing.T) {
	mock := newTestSyntheticMock()
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-ingest-token",
			Namespace: hsmTestNamespace,
		},
		Data: map[string][]byte{
			"token": []byte("my-ingest-token"),
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(hsmTestScheme(t)).WithObjects(secret).Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock
	hsm := hsmTestMonitor()
	ref := &humiov1alpha1.SyntheticMonitorSecretKeyRef{Name: "test-ingest-token", Key: "token"}
	adminClient := hsmTestAdminClient(t)

	_, err := r.getIngestTokenClient(context.Background(), hsm, ref, adminClient, "ingest")
	require.NoError(t, err)

	// Rotate the token; this bumps the Secret's resourceVersion.
	require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKeyFromObject(secret), secret))
	secret.Data["token"] = []byte("rotated-token")
	require.NoError(t, k8sClient.Update(context.Background(), secret))

	_, err = r.getIngestTokenClient(context.Background(), hsm, ref, adminClient, "ingest")
	require.NoError(t, err)

	require.Len(t, mock.httpClientCalls, 2)
	wantKey := types.NamespacedName{Namespace: hsmTestNamespace, Name: hsmTestMonitorName + "/ingest"}
	assert.Equal(t, wantKey, mock.httpClientCalls[0].Request.NamespacedName)
	assert.Equal(t, wantKey, mock.httpClientCalls[1].Request.NamespacedName,
		"a token rotation must not create a new cache entry")
	assert.Equal(t, "my-ingest-token", mock.httpClientCalls[0].Config.Token)
	assert.Equal(t, "rotated-token", mock.httpClientCalls[1].Config.Token,
		"the call after the rotation must carry the new token")
}

// TestGetIngestTokenClient_SecretNotFound verifies that a missing secret produces
// an error containing "reading ingest token secret".
func TestGetIngestTokenClient_SecretNotFound(t *testing.T) {
	mock := newTestSyntheticMock()
	k8sClient := fake.NewClientBuilder().WithScheme(hsmTestScheme(t)).Build()
	r := &HumioSyntheticMonitorReconciler{
		Client:      k8sClient,
		HumioClient: mock,
		BaseLogger:  logr.Discard(),
		Log:         logr.Discard(),
	}

	ref := &humiov1alpha1.SyntheticMonitorSecretKeyRef{Name: "nonexistent", Key: "token"}
	clusterURL, _ := url.Parse("http://humio.example.com/")
	adminClient := humioapi.NewClient(humioapi.Config{Address: clusterURL, Token: "admin-token"})

	_, err := r.getIngestTokenClient(context.Background(), hsmTestMonitor(), ref, adminClient, "ingest")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reading ingest token secret")
}

// TestGetIngestTokenClient_EmptyToken verifies that a whitespace-only token produces
// an error containing "is empty".
func TestGetIngestTokenClient_EmptyToken(t *testing.T) {
	mock := newTestSyntheticMock()
	k8sClient := fake.NewClientBuilder().WithScheme(hsmTestScheme(t)).Build()
	r := &HumioSyntheticMonitorReconciler{
		Client:      k8sClient,
		HumioClient: mock,
		BaseLogger:  logr.Discard(),
		Log:         logr.Discard(),
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "empty-token",
			Namespace: hsmTestNamespace,
		},
		Data: map[string][]byte{
			"token": []byte("   "),
		},
	}
	require.NoError(t, k8sClient.Create(context.Background(), secret))

	ref := &humiov1alpha1.SyntheticMonitorSecretKeyRef{Name: "empty-token", Key: "token"}
	clusterURL, _ := url.Parse("http://humio.example.com/")
	adminClient := humioapi.NewClient(humioapi.Config{Address: clusterURL, Token: "admin-token"})

	_, err := r.getIngestTokenClient(context.Background(), hsmTestMonitor(), ref, adminClient, "ingest")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is empty")
}

// --- Probe Results ---

// TestReconcileHealthProbe_ReturnsProbeResult verifies that reconcileHealthProbe reports a next due time.
func TestReconcileHealthProbe_ReturnsProbeResult(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.healthResp = &humio.HealthResponse{
		Status: "OK",
		Oks:    []humio.HealthCheck{{Name: "storage", Status: "OK"}},
	}

	scheme := hsmTestScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock

	hsm := hsmTestMonitor()
	hsm.Name = "rp-health"
	now := time.Now()

	result := r.reconcileHealthProbe(context.Background(), nil, hsm, "Managed", now)

	assert.False(t, result.nextDue.IsZero(), "nextDue must be set for an enabled probe")
}

// TestReconcileHealthProbe_DisabledReturnsZeroDue verifies that a disabled health probe returns a zero result.
func TestReconcileHealthProbe_DisabledReturnsZeroDue(t *testing.T) {
	mock := newTestSyntheticMock()
	k8sClient := fake.NewClientBuilder().WithScheme(hsmTestScheme(t)).Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock

	hsm := hsmTestMonitor()
	hsm.Spec.HealthProbe.Enabled = false

	result := r.reconcileHealthProbe(context.Background(), nil, hsm, "Managed", time.Now())

	assert.Equal(t, probeResult{}, result, "a disabled probe must return a zero result")
}

// TestReconcileIngestProbe_ReturnsProbeResult verifies that reconcileIngestProbe reports a next due time,
// and no export event while its cycle is still in progress.
func TestReconcileIngestProbe_ReturnsProbeResult(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.searchEvent = hsmFoundEvent(20 * time.Millisecond)

	scheme := hsmTestScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock

	hsm := hsmIngestMonitor("rp-ingest")
	now := time.Now()

	result := r.reconcileIngestProbe(context.Background(), nil, nil, nil, hsm, "Managed", now, "test-reconcile-id")

	assert.False(t, result.nextDue.IsZero(), "nextDue must be set for an enabled probe")
	assert.Nil(t, result.export, "a cycle still in progress has nothing to export")
}

// TestReconcileSearchProbe_ReturnsProbeResult verifies that reconcileSearchProbe reports a next due
// time and, since every cycle runs to completion within the call, the event to export.
func TestReconcileSearchProbe_ReturnsProbeResult(t *testing.T) {
	mock := newTestSyntheticMock()

	scheme := hsmTestScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock

	hsm := hsmTestMonitor()
	hsm.Name = "rp-search"
	hsm.Spec.SearchProbe = hsmSearchSpec()
	now := time.Now()

	result := r.reconcileSearchProbe(context.Background(), nil, hsm, "Managed", now)

	assert.WithinDuration(t, now.Add(900*time.Second), result.nextDue, 0, "the next cycle is due an interval later")
	require.NotNil(t, result.export, "a completed cycle is exported")
	assert.Equal(t, "search", result.export.probeType)
}

// --- Task 3: Concurrent Probe Execution ---

// concurrentSyntheticMock extends testSyntheticMock with atomic concurrency tracking.
type concurrentSyntheticMock struct {
	*testSyntheticMock
	active  atomic.Int32
	maxSeen atomic.Int32
	delay   time.Duration
}

func (m *concurrentSyntheticMock) enter() {
	cur := m.active.Add(1)
	for {
		old := m.maxSeen.Load()
		if cur <= old || m.maxSeen.CompareAndSwap(old, cur) {
			break
		}
	}
}

func (m *concurrentSyntheticMock) exit() {
	m.active.Add(-1)
}

func (m *concurrentSyntheticMock) HealthJSON(ctx context.Context, client *humioapi.Client) (*humio.HealthResponse, error) {
	m.enter()
	defer m.exit()
	time.Sleep(m.delay)
	return m.testSyntheticMock.HealthJSON(ctx, client)
}

func (m *concurrentSyntheticMock) CreateSearchQueryJob(ctx context.Context, client *humioapi.Client, repo string, query string, window string) (string, error) {
	m.enter()
	defer m.exit()
	time.Sleep(m.delay)
	return m.testSyntheticMock.CreateSearchQueryJob(ctx, client, repo, query, window)
}

// TestReconcile_ConcurrentProbeExecution verifies that all three probes overlap
// during execution by tracking the maximum number of concurrently active probes.
func TestReconcile_ConcurrentProbeExecution(t *testing.T) {
	baseMock := newTestSyntheticMock()
	baseMock.healthResp = &humio.HealthResponse{
		Status: "OK",
		Oks:    []humio.HealthCheck{{Name: "storage", Status: "OK"}},
	}

	cMock := &concurrentSyntheticMock{
		testSyntheticMock: baseMock,
		delay:             50 * time.Millisecond,
	}

	hsm := hsmIngestMonitor("concurrent-test")
	hsm.Spec.SearchProbe = hsmSearchSpec()

	r := hsmReconcileFixture(t, baseMock, hsm)
	r.HumioClient = cMock

	result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(hsm)})
	require.NoError(t, err)
	assert.True(t, result.RequeueAfter > 0, "must requeue")

	stored := &humiov1alpha1.HumioSyntheticMonitor{}
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(hsm), stored))

	assert.NotNil(t, stored.Status.HealthProbe, "health probe status must be set")
	assert.NotNil(t, stored.Status.IngestProbe, "ingest probe status must be set")
	assert.NotNil(t, stored.Status.SearchProbe, "search probe status must be set")

	assert.True(t, stored.Status.HealthProbe.LastSuccess, "health probe must succeed")

	// The health and search calls each take 50ms. max concurrent > 1 proves they overlap.
	assert.Greater(t, cMock.maxSeen.Load(), int32(1),
		"probes must overlap: max concurrent was %d, expected > 1", cMock.maxSeen.Load())
}

// hsmBarrierMock holds every HealthJSON call until parties calls have arrived, so that many
// reconciles are inside their probes at the same time.
type hsmBarrierMock struct {
	*humio.MockClientConfig
	parties int
	all     chan struct{}

	mu      sync.Mutex
	arrived int
}

func (m *hsmBarrierMock) HealthJSON(ctx context.Context, _ *humioapi.Client) (*humio.HealthResponse, error) {
	m.mu.Lock()
	m.arrived++
	if m.arrived == m.parties {
		close(m.all)
	}
	m.mu.Unlock()
	select {
	case <-m.all:
		return &humio.HealthResponse{Status: "OK"}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// TestReconcile_ConcurrentReconcilesKeepTheirLoggers verifies that reconciles of different
// monitors can run at the same time on one reconciler: each logs with the values of its own
// request.
func TestReconcile_ConcurrentReconcilesKeepTheirLoggers(t *testing.T) {
	a, b := hsmTestMonitor(), hsmTestMonitor()
	a.Name, b.Name = "log-a", "log-b"
	b.Finalizers, b.Status.ObservedGeneration = []string{HumioFinalizer}, b.Generation
	r := hsmReconcileFixture(t, newTestSyntheticMock(), a, b)
	r.HumioClient = &hsmBarrierMock{MockClientConfig: humio.NewMockClient(), parties: 2, all: make(chan struct{})}
	logs := hsmCaptureLogs(t, r)

	var wg sync.WaitGroup
	for _, hsm := range []*humiov1alpha1.HumioSyntheticMonitor{a, b} {
		wg.Go(func() {
			_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(hsm)})
			assert.NoError(t, err)
		})
	}
	wg.Wait()

	var logged []string
	for _, entry := range logs() {
		if entry["msg"] == "health probe succeeded" {
			logged = append(logged, fmt.Sprint(entry["Request.Name"]))
		}
	}
	assert.ElementsMatch(t, []string{"log-a", "log-b"}, logged, "each reconcile must log with its own request")
}

// hsmCaptureLogs makes r log JSON through a logger that records every entry, and returns a
// function that returns the entries recorded so far.
func hsmCaptureLogs(t *testing.T, r *HumioSyntheticMonitorReconciler) func() []map[string]any {
	t.Helper()
	var mu sync.Mutex
	var lines []string
	r.BaseLogger = funcr.NewJSON(func(obj string) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, obj)
	}, funcr.Options{})
	return func() []map[string]any {
		mu.Lock()
		defer mu.Unlock()
		entries := make([]map[string]any, 0, len(lines))
		for _, line := range lines {
			var entry map[string]any
			require.NoError(t, json.Unmarshal([]byte(line), &entry))
			entries = append(entries, entry)
		}
		return entries
	}
}

// TestReconcile_ExportsAfterProbesInOrder verifies that Reconcile sends the export events
// itself once every probe has finished, in the order health, ingest, search. Only one
// goroutine then touches the export circuit breaker, so under -race this test also guards
// against the data race on Status.ExportStatus.
func TestReconcile_ExportsAfterProbesInOrder(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.healthResp = &humio.HealthResponse{
		Status: "OK",
		Oks:    []humio.HealthCheck{{Name: "storage", Status: "OK"}},
	}
	mock.ingestErr = fmt.Errorf("ingest returned HTTP 503") // Outage, not config error
	mock.createJobErr = fmt.Errorf("query job creation returned HTTP 503")
	mock.exportIngestErr = fmt.Errorf("export repo unavailable")

	// Every probe completes a cycle in this reconcile: health succeeds, ingest fails on POST
	// (outage), and search fails to create its QueryJob.
	hsm := hsmTestMonitorWithExport()
	hsm.Spec.IngestProbe = hsmIngestSpec()
	hsm.Spec.IngestProbe.IngestTokenSecretRef = &humiov1alpha1.SyntheticMonitorSecretKeyRef{
		Name: "ingest-secret",
		Key:  "token",
	}
	hsm.Spec.SearchProbe = hsmSearchSpec()
	r := hsmReconcileFixture(t, mock, hsm, hsmTestExportTokenSecret(), hsmTestIngestTokenSecret())

	_, stored := hsmReconcile(t, r, hsm)

	want := []struct {
		probeType string
		success   bool
	}{{"health", true}, {"ingest", false}, {"search", false}}
	exportCalls := hsmExportCalls(mock.ingestCalls)
	require.Len(t, exportCalls, len(want), "every completed probe cycle must be exported")
	for i, w := range want {
		var event map[string]any
		require.NoError(t, json.Unmarshal([]byte(exportCalls[i].EventID), &event))
		assert.Equal(t, w.probeType, event["probe_type"], "export %d must follow probe order", i)
		assert.Equal(t, w.success, event["success"], "export %d", i)
		assert.Equal(t, hsmTestClusterName, event["cluster"], "export %d", i)
		assert.Equal(t, hsmTestMonitorName, event["monitor"], "export %d", i)
	}
	require.NotNil(t, stored.Status.ExportStatus)
	assert.Equal(t, 3, stored.Status.ExportStatus.ConsecutiveFailures,
		"each failed export must be counted exactly once")
}

// TestResolveIngestClient_NilSecretRef_ReturnsError verifies that resolveIngestClient
// returns an error when the ingest probe is enabled but ingestTokenSecretRef is nil.
// This enforces the requirement that ingest tokens must be explicitly configured.
func TestResolveIngestClient_NilSecretRef_ReturnsError(t *testing.T) {
	mock := newTestSyntheticMock()
	hsm := hsmTestMonitor()
	hsm.Spec.IngestProbe = &humiov1alpha1.IngestProbeSpec{
		Enabled:            true,
		IntervalSeconds:    60,
		TimeoutSeconds:     10,
		VerifyDelaySeconds: 5,
		MaxVerifyRetries:   6,
		// IngestTokenSecretRef intentionally nil
	}

	r := hsmReconcileFixture(t, mock, hsm)

	adminClient := humioapi.NewClient(humioapi.Config{})
	_, err := r.resolveIngestClient(context.Background(), hsm, adminClient)

	require.Error(t, err, "must return error when ingestTokenSecretRef is nil but probe is enabled")
	assert.Contains(t, err.Error(), "ingestTokenSecretRef",
		"error must mention the missing field")
}

// TestEmitLogScaleEvent_NilExportSecretRef_SkipsExport verifies that emitLogScaleEvent
// does not attempt ingest when logScaleExport is enabled but ingestTokenSecretRef is nil.
func TestEmitLogScaleEvent_NilExportSecretRef_SkipsExport(t *testing.T) {
	mock := newTestSyntheticMock()
	hsm := hsmTestMonitor()
	hsm.Spec.LogScaleExport = &humiov1alpha1.LogScaleExportSpec{
		Enabled:        true,
		RepositoryName: hsmTestExportRepoName,
		// IngestTokenSecretRef intentionally nil
	}

	r := hsmReconcileFixture(t, mock, hsm)
	adminClient := humioapi.NewClient(humioapi.Config{})

	r.emitLogScaleEvent(context.Background(), adminClient, hsm, probeExport{probeType: "health", success: true}, "test-reconcile-id")

	assert.Empty(t, mock.ingestCalls,
		"must not attempt ingest when export ingestTokenSecretRef is nil")
}

// --- Circuit Breaker Tests (Task 8) ---

// TestTrackExportFailure_IncrementsCounter verifies that each failure increments
// ConsecutiveFailures and that 5 consecutive failures trip the circuit breaker.
func TestTrackExportFailure_IncrementsCounter(t *testing.T) {
	mock := newTestSyntheticMock()
	r := hsmTestReconciler(t, nil)
	r.HumioClient = mock

	hsm := hsmTestMonitor()

	// First failure: counter goes to 1, circuit stays closed.
	r.trackExportFailure(hsm)
	require.NotNil(t, hsm.Status.ExportStatus, "ExportStatus must be initialized")
	assert.Equal(t, 1, hsm.Status.ExportStatus.ConsecutiveFailures)
	assert.True(t, hsm.Status.ExportStatus.DisabledUntil.IsZero(),
		"circuit must not trip on first failure")

	// Failures 2-4: still below threshold.
	for i := 2; i <= 4; i++ {
		r.trackExportFailure(hsm)
		assert.Equal(t, i, hsm.Status.ExportStatus.ConsecutiveFailures)
		assert.True(t, hsm.Status.ExportStatus.DisabledUntil.IsZero(),
			"circuit must not trip at %d failures", i)
	}

	// 5th failure: circuit trips.
	r.trackExportFailure(hsm)
	assert.Equal(t, 5, hsm.Status.ExportStatus.ConsecutiveFailures)
	assert.False(t, hsm.Status.ExportStatus.DisabledUntil.IsZero(),
		"circuit must trip after 5 consecutive failures")
	assert.True(t, hsm.Status.ExportStatus.DisabledUntil.After(time.Now()),
		"DisabledUntil must be in the future")
}

// TestTrackExportSuccess_ResetsCounter verifies that a success resets the
// consecutive failure counter and clears DisabledUntil.
func TestTrackExportSuccess_ResetsCounter(t *testing.T) {
	mock := newTestSyntheticMock()
	r := hsmTestReconciler(t, nil)
	r.HumioClient = mock

	hsm := hsmTestMonitor()
	hsm.Status.ExportStatus = &humiov1alpha1.LogScaleExportStatus{
		ConsecutiveFailures: 3,
		DisabledUntil:       metav1.NewTime(time.Now().Add(5 * time.Minute)),
	}

	r.trackExportSuccess(hsm)
	assert.Equal(t, 0, hsm.Status.ExportStatus.ConsecutiveFailures)
	assert.True(t, hsm.Status.ExportStatus.DisabledUntil.IsZero(),
		"DisabledUntil must be cleared on success")
}

// TestEmitLogScaleEvent_CircuitBreakerSkips verifies that emitLogScaleEvent
// skips the export when the circuit breaker is tripped (DisabledUntil in future).
func TestEmitLogScaleEvent_CircuitBreakerSkips(t *testing.T) {
	mock := newTestSyntheticMock()
	scheme := hsmTestScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hsmTestExportTokenSecret()).Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock

	hsm := hsmTestMonitorWithExport()
	hsm.Name = "cb-skip"
	hsm.Status.ExportStatus = &humiov1alpha1.LogScaleExportStatus{
		ConsecutiveFailures: 5,
		DisabledUntil:       metav1.NewTime(time.Now().Add(5 * time.Minute)),
	}

	r.emitLogScaleEvent(context.Background(), hsmDummyClient(), hsm, probeExport{probeType: "health", success: true}, "test-reconcile-id")

	assert.Empty(t, mock.ingestCalls,
		"export must be skipped when circuit breaker is tripped")
}

// TestEmitLogScaleEvent_CircuitBreakerResumes verifies that emitLogScaleEvent
// resumes export after DisabledUntil has passed and resets the circuit on success.
func TestEmitLogScaleEvent_CircuitBreakerResumes(t *testing.T) {
	mock := newTestSyntheticMock()
	scheme := hsmTestScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hsmTestExportTokenSecret()).Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock

	hsm := hsmTestMonitorWithExport()
	hsm.Name = "cb-resume"
	hsm.Status.ExportStatus = &humiov1alpha1.LogScaleExportStatus{
		ConsecutiveFailures: 5,
		DisabledUntil:       metav1.NewTime(time.Now().Add(-1 * time.Second)), // past
	}

	r.emitLogScaleEvent(context.Background(), hsmDummyClient(), hsm, probeExport{probeType: "health", success: true}, "test-reconcile-id")

	exportCalls := hsmExportCalls(mock.ingestCalls)
	assert.Len(t, exportCalls, 1, "export must resume after DisabledUntil has passed")
	assert.Equal(t, 0, hsm.Status.ExportStatus.ConsecutiveFailures,
		"successful export must reset failure counter")
}

// --- Reconcile Budget ---

// TestReconcile_BudgetBoundsProbeCalls verifies that the reconcile budget cuts short a
// LogScale call that would otherwise run for the probe's whole timeout, and that the probe
// is still recorded: it fails through its own path, and the status write does not use the
// spent budget.
func TestReconcile_BudgetBoundsProbeCalls(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.healthBlocks = true

	hsm := hsmTestMonitor()
	hsm.Spec.HealthProbe.TimeoutSeconds = 5
	r := hsmReconcileFixture(t, mock, hsm)
	r.reconcileTimeout = 50 * time.Millisecond
	// The fake client ignores ctx. Fail status writes on a done ctx, as the API server would.
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			return c.SubResource(subResourceName).Update(ctx, obj, opts...)
		},
	})

	start := time.Now()
	_, stored := hsmReconcile(t, r, hsm)
	elapsed := time.Since(start)

	assert.Less(t, elapsed, 2*time.Second, "the budget must cut the 5s health call short")
	require.NotNil(t, stored.Status.HealthProbe)
	assert.False(t, stored.Status.HealthProbe.LastSuccess)
	assert.False(t, stored.Status.HealthProbe.LastExecutedAt.IsZero(), "the cut-short probe must be recorded")
	assert.Equal(t, humiov1alpha1.HumioSyntheticMonitorReasonProbesFailing, hsmReadyCondition(t, stored).Reason,
		"the probe reports its own failure; the budget does not override Ready")
}

// TestReconcile_SearchLimitIsNotTheReconcileBudget verifies that the search cycle gets its full
// maxDurationSeconds even when the reconcile budget is shorter, so a 60s limit can be reached
// under the 45s budget, and that a search outlasting the budget is not reported as the budget
// cutting calls short.
func TestReconcile_SearchLimitIsNotTheReconcileBudget(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.pollDelay = 150 * time.Millisecond
	mock.pollSequence = []pollEntry{{Result: hsmDoneResult(344)}}

	hsm := hsmTestMonitor()
	hsm.Spec.HealthProbe = nil
	hsm.Spec.SearchProbe = hsmSearchSpec()
	r := hsmReconcileFixture(t, mock, hsm)
	r.reconcileTimeout = 50 * time.Millisecond
	logs := hsmCaptureLogs(t, r)

	_, stored := hsmReconcile(t, r, hsm)

	assert.True(t, stored.Status.SearchProbe.LastSuccess, "a 150ms search must pass although the budget was 50ms")
	for _, entry := range logs() {
		assert.NotEqual(t, "reconcile budget exhausted, LogScale calls were cut short", entry["msg"],
			"the budget does not bound the search, so it cut nothing short")
	}
}

// TestReconcile_SearchTimeoutIsExported verifies that a search cycle that times out after the
// reconcile budget ran out is still exported, so the search SLI in LogScale counts its timeouts.
func TestReconcile_SearchTimeoutIsExported(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.pollSequence = []pollEntry{notDone(50)} // never done

	hsm := hsmTestMonitorWithExport()
	hsm.Spec.HealthProbe = nil
	hsm.Spec.SearchProbe = hsmSearchSpec()
	hsm.Spec.SearchProbe.MaxDurationSeconds = 1
	r := hsmReconcileFixture(t, mock, hsm, hsmTestExportTokenSecret())
	r.reconcileTimeout = 50 * time.Millisecond

	_, stored := hsmReconcile(t, r, hsm)

	assert.Equal(t, probeFailureTimeout, stored.Status.SearchProbe.LastFailureReason)
	exports := hsmExportCalls(mock.ingestCalls)
	require.Len(t, exports, 1, "the timed-out cycle must be exported")
	var event map[string]any
	require.NoError(t, json.Unmarshal([]byte(exports[0].EventID), &event))
	assert.Equal(t, "search", event["probe_type"])
	assert.Equal(t, false, event["success"])
}

// TestReconcile_ShutdownStopsSearchAfterBudget verifies that stopping the operator stops a
// running search even after the reconcile budget ran out, so the reconcile ends within the
// manager's graceful shutdown period rather than at maxDurationSeconds.
func TestReconcile_ShutdownStopsSearchAfterBudget(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.pollSequence = []pollEntry{notDone(50)} // never done

	hsm := hsmTestMonitor()
	hsm.Spec.HealthProbe = nil
	hsm.Spec.SearchProbe = hsmSearchSpec()
	hsm.Spec.SearchProbe.MaxDurationSeconds = 3
	r := hsmReconcileFixture(t, mock, hsm)
	r.reconcileTimeout = 50 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(150*time.Millisecond, cancel) // after the budget ran out
	start := time.Now()
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(hsm)})

	require.NoError(t, err)
	assert.Less(t, time.Since(start), 1500*time.Millisecond, "shutdown must stop the search")
	assert.Equal(t, 1, mock.deleteJobCalls, "the query job is still deleted on shutdown")
}

// TestReconcile_SearchCleanupHasItsOwnDeadline verifies that the QueryJob cleanup after a
// finished search runs with a short deadline of its own, not on a ctx without a deadline, and
// not on the cycle's deadline, which may already have passed when the search timed out.
func TestReconcile_SearchCleanupHasItsOwnDeadline(t *testing.T) {
	mock := newTestSyntheticMock()

	hsm := hsmTestMonitor()
	hsm.Spec.HealthProbe = nil
	hsm.Spec.SearchProbe = hsmSearchSpec()
	r := hsmReconcileFixture(t, mock, hsm)

	start := time.Now()
	_, stored := hsmReconcile(t, r, hsm)

	require.NotNil(t, stored.Status.SearchProbe)
	assert.True(t, stored.Status.SearchProbe.LastSuccess, "the poll reported done")
	require.Equal(t, 1, mock.deleteJobCalls, "the finished QueryJob must be deleted")
	assert.WithinDuration(t, start.Add(5*time.Second), mock.deleteDeadline, 2*time.Second,
		"the QueryJob cleanup must have its own short deadline")
}

// TestReconcile_StatusConflictKeepsTheCycle verifies that a status write that conflicts with
// another writer, here a label change, is retried on the current object. The probes have
// already counted the cycle and called LogScale, so losing the write would make the next
// reconcile run the cycle again and count it twice.
func TestReconcile_StatusConflictKeepsTheCycle(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.healthResp = &humio.HealthResponse{Status: "OK", Oks: []humio.HealthCheck{{Name: "storage", Status: "OK"}}}

	hsm := hsmTestMonitor()
	hsm.Name = "status-conflict"
	r := hsmReconcileFixture(t, mock, hsm)
	conflicts := 0
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if conflicts == 0 {
				conflicts++
				// Another writer changes the object after this reconcile read it.
				other := &humiov1alpha1.HumioSyntheticMonitor{}
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(obj), other))
				other.Labels = map[string]string{"changed-by": "another-writer"}
				require.NoError(t, c.Update(ctx, other))
			}
			return c.SubResource(subResourceName).Update(ctx, obj, opts...)
		},
	})
	successes := map[string]string{"monitor": hsm.Name, "probe_type": "health", "result": probeResultSuccess}

	_, stored := hsmReconcile(t, r, hsm)

	require.Equal(t, 1, conflicts)
	require.NotNil(t, stored.Status.HealthProbe)
	assert.True(t, stored.Status.HealthProbe.LastSuccess, "the cycle's result must be persisted")
	assert.Equal(t, "another-writer", stored.Labels["changed-by"], "the other writer's change must survive")

	// The next reconcile finds the cycle persisted and does not run it again.
	hsmReconcile(t, r, hsm)
	assert.Equal(t, 1.0, getSyntheticCounterValue(t, "humio_synthetic_probe_cycles_total", successes),
		"the cycle must be counted once")
}

// TestEmitLogScaleEvent_DoneCtxSkipsExport verifies that emitLogScaleEvent makes no export
// call once its ctx is done, as when the operator shuts down, and leaves the circuit breaker as
// it was: a shutdown says nothing about the export repository.
func TestEmitLogScaleEvent_DoneCtxSkipsExport(t *testing.T) {
	mock := newTestSyntheticMock()
	k8sClient := fake.NewClientBuilder().WithScheme(hsmTestScheme(t)).WithObjects(hsmTestExportTokenSecret()).Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock

	hsm := hsmTestMonitorWithExport()
	hsm.Status.ExportStatus = &humiov1alpha1.LogScaleExportStatus{ConsecutiveFailures: 2}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r.emitLogScaleEvent(ctx, hsmDummyClient(), hsm, probeExport{probeType: "health", success: true}, "test-reconcile-id")

	assert.Empty(t, hsmExportCalls(mock.ingestCalls), "no export call once the ctx is done")
	assert.Equal(t, 2, hsm.Status.ExportStatus.ConsecutiveFailures,
		"a skipped export must neither count as a failure nor reset the breaker")
}

// TestEmitLogScaleEvent_SecretReadUsesExportTimeout verifies that the export's 2s timeout
// also bounds the read of the export ingest token Secret.
func TestEmitLogScaleEvent_SecretReadUsesExportTimeout(t *testing.T) {
	mock := newTestSyntheticMock()
	var secretDeadline time.Time
	k8sClient := fake.NewClientBuilder().
		WithScheme(hsmTestScheme(t)).
		WithObjects(hsmTestExportTokenSecret()).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if key.Name == hsmTestExportTokenSecret().Name {
					secretDeadline, _ = ctx.Deadline()
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).
		Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock

	start := time.Now()
	r.emitLogScaleEvent(context.Background(), hsmDummyClient(), hsmTestMonitorWithExport(), probeExport{probeType: "health", success: true}, "test-reconcile-id")

	require.Len(t, hsmExportCalls(mock.ingestCalls), 1, "the export must be sent")
	assert.WithinDuration(t, start.Add(2*time.Second), secretDeadline, time.Second,
		"the Secret read must run under the export timeout")
}

// TestEmitLogScaleEvent_CachesExportClientPerMonitor verifies that the export client carries
// the export token and is cached as <monitor>/export, apart from the ingest probe's client.
func TestEmitLogScaleEvent_CachesExportClientPerMonitor(t *testing.T) {
	mock := newTestSyntheticMock()
	k8sClient := fake.NewClientBuilder().WithScheme(hsmTestScheme(t)).WithObjects(hsmTestExportTokenSecret()).Build()
	r := hsmTestReconciler(t, k8sClient)
	r.HumioClient = mock

	r.emitLogScaleEvent(context.Background(), hsmDummyClient(), hsmTestMonitorWithExport(), probeExport{probeType: "health", success: true}, "test-reconcile-id")

	require.Len(t, mock.httpClientCalls, 1)
	call := mock.httpClientCalls[0]
	assert.Equal(t, types.NamespacedName{Namespace: hsmTestNamespace, Name: hsmTestMonitorName + "/export"}, call.Request.NamespacedName)
	assert.Equal(t, "export-test-token", call.Config.Token)
}

// TestHumioSyntheticMonitorReconcile_ReadsMonitorFromAPIServer verifies that Reconcile acts on
// the monitor as stored in the API server, not on an informer cache that still holds the state
// from before the previous reconcile's status write.
func TestHumioSyntheticMonitorReconcile_ReadsMonitorFromAPIServer(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name        string
		stale       humiov1alpha1.SearchProbeStatus
		fresh       humiov1alpha1.SearchProbeStatus
		wantCreates int
	}{
		{
			// The cache still says the search is due; the API server says it just ran.
			name:  "stale due, fresh just ran",
			stale: humiov1alpha1.SearchProbeStatus{LastExecutedAt: metav1.NewTime(now.Add(-20 * time.Minute))},
			fresh: humiov1alpha1.SearchProbeStatus{LastExecutedAt: metav1.NewTime(now), LastSuccess: true},
		},
		{
			// The cache says the search just ran; the API server says it is due.
			name:        "stale just ran, fresh due",
			stale:       humiov1alpha1.SearchProbeStatus{LastExecutedAt: metav1.NewTime(now), LastSuccess: true},
			fresh:       humiov1alpha1.SearchProbeStatus{LastExecutedAt: metav1.NewTime(now.Add(-20 * time.Minute))},
			wantCreates: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := newTestSyntheticMock()
			hsm := hsmTestMonitor()
			hsm.Spec.HealthProbe = nil
			hsm.Spec.SearchProbe = hsmSearchSpec()
			hsm.Status.SearchProbe = tt.stale.DeepCopy()
			r := hsmReconcileFixture(t, mock, hsm)
			store := r.Client.(client.WithWatch)
			key := client.ObjectKeyFromObject(hsm)
			ctx := context.Background()

			// The previous reconcile wrote the fresh status, but the cache still serves the stale one.
			cached := &humiov1alpha1.HumioSyntheticMonitor{}
			require.NoError(t, store.Get(ctx, key, cached))
			fresh := cached.DeepCopy()
			fresh.Status.SearchProbe = tt.fresh.DeepCopy()
			require.NoError(t, store.Status().Update(ctx, fresh))
			r.Client = interceptor.NewClient(store, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if out, ok := obj.(*humiov1alpha1.HumioSyntheticMonitor); ok && k == key {
						cached.DeepCopyInto(out)
						return nil
					}
					return c.Get(ctx, k, obj, opts...)
				},
			})

			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})

			assert.Equal(t, tt.wantCreates, mock.createJobCalls, "query jobs created")
			require.NoError(t, err)
		})
	}
}

// TestHumioSyntheticMonitorEventFilter verifies that the controller's own status writes don't
// start a reconcile, while creation, deletion, spec changes and annotation changes still do.
func TestHumioSyntheticMonitorEventFilter(t *testing.T) {
	old := hsmTestMonitor()
	old.ResourceVersion = "1"
	updated := func(mutate func(*humiov1alpha1.HumioSyntheticMonitor)) *humiov1alpha1.HumioSyntheticMonitor {
		hsm := old.DeepCopy()
		hsm.ResourceVersion = "2"
		mutate(hsm)
		return hsm
	}
	deletedAt := metav1.Now()
	tests := []struct {
		name string
		new  *humiov1alpha1.HumioSyntheticMonitor
		want bool
	}{
		{
			name: "status only",
			new: updated(func(hsm *humiov1alpha1.HumioSyntheticMonitor) {
				hsm.Status.SearchProbe = &humiov1alpha1.SearchProbeStatus{LastDurationMs: 1500}
			}),
			want: false,
		},
		{
			name: "generation bump",
			new:  updated(func(hsm *humiov1alpha1.HumioSyntheticMonitor) { hsm.Generation++ }),
			want: true,
		},
		{
			name: "force-finalize annotation",
			new: updated(func(hsm *humiov1alpha1.HumioSyntheticMonitor) {
				hsm.Annotations = map[string]string{ForceFinalizerAnnotation: ForceFinalizerAnnotationValue}
			}),
			want: true,
		},
		{
			name: "deletion timestamp set",
			new:  updated(func(hsm *humiov1alpha1.HumioSyntheticMonitor) { hsm.DeletionTimestamp = &deletedAt }),
			want: true,
		},
	}

	filter := hsmEventFilter()

	assert.True(t, filter.Create(event.CreateEvent{Object: old}), "create")
	assert.True(t, filter.Delete(event.DeleteEvent{Object: old}), "delete")
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, filter.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: tt.new}))
		})
	}
}

// TestReconcile_InitCycleSeriesAtZero verifies that Reconcile creates the cycle counters of
// every enabled probe at 0 before any cycle ends, so Prometheus' increase() counts the first
// cycle of each result, and leaves disabled probes without series.
func TestReconcile_InitCycleSeriesAtZero(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.healthBlocks = true // no health cycle ends within the reconcile budget
	mock.pollResult = &humio.QueryJobResult{Done: false}

	hsm := hsmTestMonitor()
	hsm.Name = "init-series"
	hsm.Spec.SearchProbe = hsmSearchSpec()
	hsm.Spec.SearchProbe.MaxDurationSeconds = 1 // the search never finishes; end the cycle quickly
	r := hsmReconcileFixture(t, mock, hsm)
	r.reconcileTimeout = 50 * time.Millisecond

	hsmReconcile(t, r, hsm)

	for _, probeType := range []string{"health", "search"} {
		for _, result := range []string{probeResultSuccess, probeResultFailure} {
			labels := map[string]string{
				"namespace": hsmTestNamespace, "cluster": hsmTestClusterName, "cluster_state": "External",
				"monitor": "init-series", "probe_type": probeType, "result": result,
			}
			assert.True(t, hsmCounterExists(t, "humio_synthetic_probe_cycles_total", labels),
				"%s/%s cycle series must exist before the first cycle ends", probeType, result)
		}
	}
	assert.Zero(t, hsmSearchCycles(t, "init-series", probeResultSuccess), "no search cycle has ended")
	assert.False(t, hsmCounterExists(t, "humio_synthetic_probe_cycles_total", map[string]string{
		"monitor": "init-series", "probe_type": "ingest",
	}), "a disabled probe must not get series")
}

// hsmCounterExists reports whether a counter series of name has every label in labels.
func hsmCounterExists(t *testing.T, name string, labels map[string]string) bool {
	t.Helper()
	families, err := metrics.Registry.Gather()
	require.NoError(t, err)
	for _, mf := range families {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			if labelsInclude(m.GetLabel(), labels) {
				return true
			}
		}
	}
	return false
}

// TestReconcileHealthProbe_ExportsChecks verifies that a completed health cycle exports every
// check LogScale reported, worst status first and then by name, whether the probe passed or not.
func TestReconcileHealthProbe_ExportsChecks(t *testing.T) {
	tests := []struct {
		name        string
		resp        *humio.HealthResponse
		wantSuccess bool
		wantChecks  []exportedHealthCheck
	}{
		{
			name: "ok with a warning",
			resp: &humio.HealthResponse{
				Status:   "OK",
				Oks:      []humio.HealthCheck{{Name: "a", Status: "OK"}},
				Warnings: []humio.HealthCheck{{Name: "b", Status: "WARN", StatusMessage: "slow"}},
			},
			wantSuccess: true,
			wantChecks:  []exportedHealthCheck{{Name: "b", Status: "WARN", Message: "slow"}, {Name: "a", Status: "OK"}},
		},
		{
			name: "down",
			resp: &humio.HealthResponse{
				Status: "DOWN",
				Oks:    []humio.HealthCheck{{Name: "a", Status: "OK"}},
				Downs:  []humio.HealthCheck{{Name: "d", Status: "DOWN", StatusMessage: "broken"}},
			},
			wantChecks: []exportedHealthCheck{{Name: "d", Status: "DOWN", Message: "broken"}, {Name: "a", Status: "OK"}},
		},
		{
			name: "worst first, then by name",
			resp: &humio.HealthResponse{
				Status:   "WARN",
				Oks:      []humio.HealthCheck{{Name: "z", Status: "OK"}, {Name: "a", Status: "OK"}},
				Warnings: []humio.HealthCheck{{Name: "m", Status: "WARN"}},
			},
			wantSuccess: true,
			wantChecks:  []exportedHealthCheck{{Name: "m", Status: "WARN"}, {Name: "a", Status: "OK"}, {Name: "z", Status: "OK"}},
		},
		{
			name: "an unknown status sorts with down",
			resp: &humio.HealthResponse{
				Status: "OK",
				Oks:    []humio.HealthCheck{{Name: "a", Status: "OK"}, {Name: "w", Status: "WEIRD"}},
			},
			wantSuccess: true,
			wantChecks:  []exportedHealthCheck{{Name: "w", Status: "WEIRD"}, {Name: "a", Status: "OK"}},
		},
		{
			name:        "no checks",
			resp:        &humio.HealthResponse{Status: "OK"},
			wantSuccess: true,
			wantChecks:  []exportedHealthCheck{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := newTestSyntheticMock()
			mock.healthResp = tt.resp
			r := hsmTestReconciler(t, fake.NewClientBuilder().WithScheme(hsmTestScheme(t)).Build())
			r.HumioClient = mock
			hsm := hsmTestMonitor()
			hsm.Name = "hp-exports-checks"
			hsmCleanupMetrics(t, hsm.Name)

			result := r.reconcileHealthProbe(context.Background(), nil, hsm, "Managed", time.Now())

			require.NotNil(t, result.export)
			assert.Equal(t, tt.wantSuccess, result.export.success)
			assert.Equal(t, tt.wantChecks, result.export.checks)
		})
	}
}

// TestReconcileHealthProbe_UnreadableExportsKnownChecksDown verifies that when health-json can't be
// read, the export reports every check the monitor already knows as DOWN, as the Prometheus series
// do, and reports no checks while none are known yet.
func TestReconcileHealthProbe_UnreadableExportsKnownChecksDown(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.healthErr = fmt.Errorf("connection refused")
	r := hsmTestReconciler(t, fake.NewClientBuilder().WithScheme(hsmTestScheme(t)).Build())
	r.HumioClient = mock
	hsm := hsmTestMonitor()
	hsm.Name = "hp-unreadable-export"
	hsmCleanupMetrics(t, hsm.Name)
	now := time.Now()

	first := r.reconcileHealthProbe(context.Background(), nil, hsm, "Managed", now)
	require.NotNil(t, first.export)
	assert.Nil(t, first.export.checks, "no check is known before the first successful read")

	mock.healthResp, mock.healthErr = &humio.HealthResponse{
		Status: "OK",
		Oks:    []humio.HealthCheck{{Name: "b", Status: "OK"}, {Name: "a", Status: "OK"}},
	}, nil
	r.reconcileHealthProbe(context.Background(), nil, hsm, "Managed", now.Add(31*time.Second))

	mock.healthResp, mock.healthErr = nil, fmt.Errorf("connection refused")
	third := r.reconcileHealthProbe(context.Background(), nil, hsm, "Managed", now.Add(62*time.Second))

	require.NotNil(t, third.export)
	assert.False(t, third.export.success)
	assert.Equal(t, []exportedHealthCheck{
		{Name: "a", Status: "DOWN", Message: healthUnreadableMessage},
		{Name: "b", Status: "DOWN", Message: healthUnreadableMessage},
	}, third.export.checks)
}

// TestReconcileHealthProbe_ExportCapMatchesSeries verifies that the export lists exactly the checks
// that have a Prometheus series, so the cap on series names also caps the export.
func TestReconcileHealthProbe_ExportCapMatchesSeries(t *testing.T) {
	oks := make([]humio.HealthCheck, maxEmittedCheckNames+10)
	for i := range oks {
		oks[i] = humio.HealthCheck{Name: fmt.Sprintf("check-%02d", i), Status: "OK"}
	}
	mock := newTestSyntheticMock()
	mock.healthResp = &humio.HealthResponse{Status: "OK", Oks: oks}
	r := hsmTestReconciler(t, fake.NewClientBuilder().WithScheme(hsmTestScheme(t)).Build())
	r.HumioClient = mock
	hsm := hsmTestMonitor()
	hsm.Name = "hp-export-cap"
	hsmCleanupMetrics(t, hsm.Name)

	result := r.reconcileHealthProbe(context.Background(), nil, hsm, "Managed", time.Now())

	require.NotNil(t, result.export)
	names := make([]string, 0, len(result.export.checks))
	for _, c := range result.export.checks {
		names = append(names, c.Name)
	}
	assert.Len(t, names, maxEmittedCheckNames)
	assert.ElementsMatch(t, r.EmittedHealthChecks.get(hsmTestNamespace+"/hp-export-cap"), names)
}

// TestEmitLogScaleEvent_EncodesChecks verifies that a health export carries its checks as a JSON
// array without empty messages, and that an export without checks has no checks field.
func TestEmitLogScaleEvent_EncodesChecks(t *testing.T) {
	tests := []struct {
		name   string
		checks []exportedHealthCheck
		want   string // the checks field as JSON; "" means the field must be absent
	}{
		{
			name:   "with checks",
			checks: []exportedHealthCheck{{Name: "b", Status: "WARN", Message: "slow"}, {Name: "a", Status: "OK"}},
			want:   `[{"name":"b","status":"WARN","message":"slow"},{"name":"a","status":"OK"}]`,
		},
		{name: "without checks"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := newTestSyntheticMock()
			r := hsmTestReconciler(t, fake.NewClientBuilder().WithScheme(hsmTestScheme(t)).WithObjects(hsmTestExportTokenSecret()).Build())
			r.HumioClient = mock

			r.emitLogScaleEvent(context.Background(), hsmDummyClient(), hsmTestMonitorWithExport(),
				probeExport{probeType: probeTypeHealth, success: true, checks: tt.checks}, "test-reconcile-id")

			calls := hsmExportCalls(mock.ingestCalls)
			require.Len(t, calls, 1)
			var event map[string]json.RawMessage
			require.NoError(t, json.Unmarshal([]byte(calls[0].EventID), &event))
			got, ok := event["checks"]
			if tt.want == "" {
				assert.False(t, ok, "an export without checks must not have a checks field")
				return
			}
			require.True(t, ok, "the health export must have a checks field")
			assert.JSONEq(t, tt.want, string(got))
		})
	}
}
