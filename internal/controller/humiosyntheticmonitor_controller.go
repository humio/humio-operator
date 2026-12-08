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
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	humioapi "github.com/humio/humio-operator/internal/api"
	"github.com/humio/humio-operator/internal/helpers"
	"github.com/humio/humio-operator/internal/humio"
	"github.com/humio/humio-operator/internal/kubernetes"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// maxEmittedCheckNames caps the number of unique health check names that emit
// Prometheus label cardinality to prevent unbounded growth.
const maxEmittedCheckNames = 50

// exportCircuitBreakerThreshold is the number of consecutive export failures
// required to trip the circuit breaker.
const exportCircuitBreakerThreshold = 5

// exportCircuitBreakerCooldown is how long export is disabled after the circuit trips.
const exportCircuitBreakerCooldown = 5 * time.Minute

// maxIngestClockSkew is how far @ingesttimestamp may fall before @timestamp and still be read as
// the operator's clock running ahead of the LogScale node's, recorded as zero latency. Beyond it
// LogScale stored a wrong ingest time for the event, so the cycle has no latency sample.
const maxIngestClockSkew = 5 * time.Second

// minProbeRequeue is the shortest RequeueAfter used for a probe that is already due.
// RequeueAfter must stay positive: zero with a nil error means "do not requeue".
const minProbeRequeue = time.Second

// defaultReconcileTimeout bounds the health and ingest calls of one reconcile. Each search
// cycle and each export has its own deadline. 30s is the longest probe timeout.
const defaultReconcileTimeout = 45 * time.Second

// searchQuery is the search availability query. It counts every event in the repository over
// searchWindow, as the third-party search availability test does.
const searchQuery = "count()"

// Probe cycle results, the values of the result label of SyntheticProbeCyclesTotal.
const (
	probeResultSuccess = "success"
	probeResultFailure = "failure"
)

// Probe types, the values of the probe_type label.
const (
	probeTypeHealth = "health"
	probeTypeIngest = "ingest"
	probeTypeSearch = "search"
)

// Probe failure reasons, the values of the reason label of SyntheticProbeErrorsTotal.
const (
	probeFailureError        = "error"
	probeFailureCreateError  = "create_error"
	probeFailurePollError    = "poll_error"
	probeFailureCancelled    = "cancelled"
	probeFailureQueryWarning = "query_warning"
	probeFailureTimeout      = "timeout"
	probeFailureNotFound     = "not_found"
	probeFailureConfigError  = "config_error"
	probeFailureUnhealthy    = "unhealthy"
)

// probeResult is what a probe reports back to Reconcile. Probes run concurrently, so a
// probe writes only its own status sub-struct; the export circuit breaker in
// Status.ExportStatus is shared, so a probe returns its export event instead of sending it.
type probeResult struct {
	nextDue time.Time
	// export is set when the probe completed a cycle in this reconcile.
	export *probeExport
}

// probeExport is a completed probe cycle to send to the LogScale export repository.
type probeExport struct {
	probeType string
	success   bool
	latencyMs *int64 // nil for health probes, populated for ingest/search
	// checks is set for health cycles only: every check LogScale reported (DOWN when health-json
	// couldn't be read), worst first. Nil leaves the checks field out of the event.
	checks []exportedHealthCheck
}

// exportedHealthCheck is one LogScale health check in a health export event.
type exportedHealthCheck struct {
	Name    string `json:"name"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

// healthUnreadableMessage is the message of every exported check while health-json can't be read.
const healthUnreadableMessage = "health-json could not be read"

// healthStatusRank orders statuses worst first. A status LogScale doesn't document ranks as DOWN,
// the value its gauge gets.
func healthStatusRank(status string) int {
	switch status {
	case humio.HealthStatusOK:
		return 2
	case humio.HealthStatusWarn:
		return 1
	default:
		return 0
	}
}

// sortHealthChecks orders exported checks worst status first, then by name. health-json lists
// the checks of each status in no stated order, so this keeps the event stable from cycle to
// cycle and puts the checks that need attention first.
func sortHealthChecks(checks []exportedHealthCheck) {
	slices.SortFunc(checks, func(a, b exportedHealthCheck) int {
		return cmp.Or(cmp.Compare(healthStatusRank(a.Status), healthStatusRank(b.Status)), cmp.Compare(a.Name, b.Name))
	})
}

// EmittedHealthChecks tracks which health check names have emitted Prometheus metrics per
// monitor. Shared across reconciles and protected by mutex. In-memory only; metrics reset
// on operator restart anyway.
type EmittedHealthChecks struct {
	mu     sync.RWMutex
	checks map[string][]string // key is "namespace/name"
}

func (e *EmittedHealthChecks) get(monitorKey string) []string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.checks[monitorKey]
}

func (e *EmittedHealthChecks) set(monitorKey string, checks []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.checks == nil {
		e.checks = make(map[string][]string)
	}
	e.checks[monitorKey] = checks
}

// recoverProbe, deferred in a probe goroutine, turns a panic of the probe into a failed cycle of
// that probe, reason error, so the other probes' results are still saved. controller-runtime
// recovers panics only on the goroutine that calls Reconcile, so a panic left on a probe
// goroutine would crash the operator.
func (r *HumioSyntheticMonitorReconciler) recoverProbe(hsm *humiov1alpha1.HumioSyntheticMonitor, probeType, clusterState string, now time.Time, result *probeResult) {
	v := recover()
	if v == nil {
		return
	}
	r.Log.Error(fmt.Errorf("%v", v), "probe panicked", "probe", probeType, "stack", string(debug.Stack()))

	var interval time.Duration
	var lastSuccess *bool
	var lastExecutedAt *metav1.Time
	switch probeType {
	case probeTypeHealth:
		if hsm.Status.HealthProbe == nil {
			hsm.Status.HealthProbe = &humiov1alpha1.HealthProbeStatus{}
		}
		status := hsm.Status.HealthProbe
		interval = time.Duration(hsm.Spec.HealthProbe.IntervalSeconds) * time.Second
		lastSuccess, lastExecutedAt = &status.LastSuccess, &status.LastExecutedAt
	case probeTypeIngest:
		if hsm.Status.IngestProbe == nil {
			hsm.Status.IngestProbe = &humiov1alpha1.IngestProbeStatus{}
		}
		status := hsm.Status.IngestProbe
		// The event may not have been posted, so the next cycle starts afresh.
		status.EventID, status.VerifyRetries, status.LastInvalidLatencyMs = "", 0, 0
		interval = time.Duration(hsm.Spec.IngestProbe.IntervalSeconds) * time.Second
		lastSuccess, lastExecutedAt = &status.LastSuccess, &status.LastExecutedAt
	case probeTypeSearch:
		if hsm.Status.SearchProbe == nil {
			hsm.Status.SearchProbe = &humiov1alpha1.SearchProbeStatus{}
		}
		status := hsm.Status.SearchProbe
		status.LastFailureReason = probeFailureError
		interval = time.Duration(hsm.Spec.SearchProbe.IntervalSeconds) * time.Second
		lastSuccess, lastExecutedAt = &status.LastSuccess, &status.LastExecutedAt
	default:
		return
	}
	r.failProbe(hsm.Namespace, resolveClusterName(hsm), clusterState, hsm.Name, probeType, probeFailureError, lastSuccess, lastExecutedAt)
	*result = probeResult{nextDue: now.Add(interval), export: &probeExport{probeType: probeType}}
}

// HumioSyntheticMonitorReconciler reconciles a HumioSyntheticMonitor object.
type HumioSyntheticMonitorReconciler struct {
	client.Client
	// APIReader reads the HumioSyntheticMonitor straight from the API server. The informer
	// cache can lag behind the previous reconcile's status write, and acting on stale probe
	// state repeats polls, query jobs and ingest events.
	APIReader client.Reader
	CommonConfig
	BaseLogger  logr.Logger
	Log         logr.Logger
	HumioClient humio.Client
	Namespace   string

	// reconcileTimeout overrides defaultReconcileTimeout when positive. Tests set it.
	reconcileTimeout time.Duration

	// EmittedHealthChecks tracks which health check names have emitted Prometheus metrics.
	EmittedHealthChecks *EmittedHealthChecks
}

// +kubebuilder:rbac:groups=core.humio.com,resources=humiosyntheticmonitors,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=core.humio.com,resources=humiosyntheticmonitors/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=core.humio.com,resources=humiosyntheticmonitors/finalizers,verbs=update
// The controller reads these Secrets, all from the monitor's own namespace: the ingest tokens
// named by spec.ingestProbe.ingestTokenSecretRef and spec.logScaleExport.ingestTokenSecretRef
// (SyntheticMonitorSecretKeyRef has no namespace field), and the cluster's admin API token and
// CA certificate.
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// For spec.managedRepository the controller creates a HumioRepository and a HumioIngestToken; it
// never changes or deletes them.
// +kubebuilder:rbac:groups=core.humio.com,resources=humiorepositories;humioingesttokens,verbs=get;create

// resolveClusterName returns the effective cluster name for label construction.
// It prefers the managed cluster name; falls back to the external cluster name.
func resolveClusterName(hsm *humiov1alpha1.HumioSyntheticMonitor) string {
	if hsm.Spec.ManagedClusterName != "" {
		return hsm.Spec.ManagedClusterName
	}
	return hsm.Spec.ExternalClusterName
}

// repositoryOrDefault returns override, a probe's or export's own repositoryName, when it is
// set; otherwise spec.repositoryName; and otherwise, when hsm manages its repository, the
// managed repository.
func repositoryOrDefault(override string, hsm *humiov1alpha1.HumioSyntheticMonitor) string {
	switch {
	case override != "":
		return override
	case hsm.Spec.RepositoryName != "":
		return hsm.Spec.RepositoryName
	case hsm.Spec.ManagedRepository:
		return managedObjectName(hsm)
	}
	return ""
}

// Reconcile is part of the main kubernetes reconciliation loop.
func (r *HumioSyntheticMonitorReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if r.Namespace != "" && r.Namespace != req.Namespace {
		return reconcile.Result{}, nil
	}

	// Monitors are reconciled concurrently, so each reconcile logs through its own copy of the
	// reconciler instead of setting the shared Log. The emittedHealthChecks pointer is shared.
	rc := *r
	reconcileID := kubernetes.RandomString()
	rc.Log = r.BaseLogger.WithValues("Request.Namespace", req.Namespace, "Request.Name", req.Name, "Request.Type", helpers.GetTypeName(r), "Reconcile.ID", reconcileID)
	return rc.reconcileMonitor(ctx, req, reconcileID)
}

// reconcileMonitor runs one reconcile of the monitor req names, logging with r.Log.
func (r *HumioSyntheticMonitorReconciler) reconcileMonitor(ctx context.Context, req ctrl.Request, reconcileID string) (ctrl.Result, error) {
	// reconcileCtx bounds the health and ingest calls of this reconcile. Kubernetes reads and
	// writes keep ctx, so a spent budget never loses probe results or blocks finalizer removal.
	reconcileCtx, cancel := context.WithTimeout(ctx, r.reconcileBudget())
	defer cancel()

	r.Log.Info("Reconciling HumioSyntheticMonitor")

	// Check cache first. If the monitor is not in cache (deleted or no longer in watch scope),
	// stop immediately. This prevents monitors that leave WATCH_LABEL_SELECTOR from running forever.
	if err := r.Get(ctx, req.NamespacedName, &humiov1alpha1.HumioSyntheticMonitor{}); err != nil {
		if k8serrors.IsNotFound(err) {
			return reconcile.Result{}, nil // deleted or no longer in scope
		}
		return reconcile.Result{}, err
	}

	// Read from APIReader for fresh probe state (avoids stale cache on rapid updates).
	hsm := &humiov1alpha1.HumioSyntheticMonitor{}
	if err := r.APIReader.Get(ctx, req.NamespacedName, hsm); err != nil {
		if k8serrors.IsNotFound(err) {
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, err
	}

	r.Log = r.Log.WithValues("Request.UID", hsm.UID)

	// Handle deletion using a single HumioFinalizer.
	if hsm.GetDeletionTimestamp() != nil {
		if helpers.ContainsElement(hsm.GetFinalizers(), HumioFinalizer) {
			if ShouldSkipFinalizer(r.CommonConfig, hsm) {
				r.Log.Info("Finalizer skip triggered, removing finalizer without cleanup")
				hsm.SetFinalizers(helpers.RemoveElement(hsm.GetFinalizers(), HumioFinalizer))
				if err := r.Update(ctx, hsm); err != nil {
					return reconcile.Result{}, err
				}
				return reconcile.Result{Requeue: true}, nil //nolint:staticcheck // SA1019: Requeue is deprecated; migration to RequeueAfter tracked as follow-up
			}
			r.cleanupMetrics(hsm)
			hsm.SetFinalizers(helpers.RemoveElement(hsm.GetFinalizers(), HumioFinalizer))
			if err := r.Update(ctx, hsm); err != nil {
				return reconcile.Result{}, err
			}
			return reconcile.Result{Requeue: true}, nil //nolint:staticcheck // SA1019: Requeue is deprecated; migration to RequeueAfter tracked as follow-up
		}
		return reconcile.Result{}, nil
	}

	// Add finalizer if not present.
	if !ShouldSkipFinalizer(r.CommonConfig, hsm) && !helpers.ContainsElement(hsm.GetFinalizers(), HumioFinalizer) {
		hsm.SetFinalizers(append(hsm.GetFinalizers(), HumioFinalizer))
		if err := r.Update(ctx, hsm); err != nil {
			return reconcile.Result{}, err
		}
		return reconcile.Result{Requeue: true}, nil //nolint:staticcheck // SA1019: Requeue is deprecated; migration to RequeueAfter tracked as follow-up
	}

	// A managed monitor runs the probes its spec leaves out. Only this reconcile's copy gets them:
	// from here on the object is written with Status().Update alone, so the spec stays the user's.
	ApplyManagedProbeDefaults(hsm)

	// Resolve cluster.
	cluster, err := helpers.NewCluster(ctx, r, hsm.Spec.ManagedClusterName, hsm.Spec.ExternalClusterName, hsm.Namespace, helpers.UseCertManager(), true, false)
	if err == nil && (cluster == nil || cluster.Config() == nil) {
		err = errors.New("cluster config is unavailable")
	}
	if err != nil {
		r.setReadyCondition(hsm, metav1.ConditionFalse, humiov1alpha1.HumioSyntheticMonitorReasonConfigError, fmt.Sprintf("unable to obtain humio client config: %s", err))
		if updateErr := r.updateStatus(ctx, hsm); updateErr != nil {
			return reconcile.Result{}, r.logErrorAndReturn(updateErr, "unable to set synthetic monitor condition")
		}
		// The Ready condition reports the error. Returning it would make controller-runtime
		// discard RequeueAfter and retry with its own backoff.
		r.Log.Error(err, "unable to obtain humio client config")
		return reconcile.Result{RequeueAfter: r.criticalErrorRequeue()}, nil
	}
	humioHttpClient := r.HumioClient.GetHumioHttpClient(cluster.Config(), req)

	// Create what spec.managedRepository stands in for before any probe needs it. A conflict is
	// a config error, reported like an unresolvable cluster.
	managedRepoReady, err := r.ensureManagedObjects(ctx, hsm)
	if err != nil {
		r.setReadyCondition(hsm, metav1.ConditionFalse, humiov1alpha1.HumioSyntheticMonitorReasonConfigError, fmt.Sprintf("managed repository: %s", err))
		if updateErr := r.updateStatus(ctx, hsm); updateErr != nil {
			return reconcile.Result{}, r.logErrorAndReturn(updateErr, "unable to set synthetic monitor condition")
		}
		r.Log.Error(err, "unable to ensure the managed repository and ingest token")
		return reconcile.Result{RequeueAfter: r.criticalErrorRequeue()}, nil
	}

	// Spec change detection: reset probes if generation changed.
	if hsm.Generation != hsm.Status.ObservedGeneration {
		r.Log.Info("Spec change detected, resetting all probes", "generation", hsm.Generation, "observedGeneration", hsm.Status.ObservedGeneration)
		r.resetAllProbes(hsm)
		hsm.Status.ObservedGeneration = hsm.Generation
		if err := r.updateStatus(ctx, hsm); err != nil {
			return reconcile.Result{}, r.logErrorAndReturn(err, "unable to update status after spec change")
		}
	}

	// Compute cluster state label — "Managed" when managed cluster is set, "External" otherwise.
	clusterState := "Managed"
	if hsm.Spec.ManagedClusterName == "" {
		clusterState = "External"
	}
	r.initCycleSeries(hsm, clusterState)

	// Resolve the ingest client once per reconcile. A failure is a config error: it is
	// reported on the Ready condition and fails the ingest probe when it is due.
	ingestClient, ingestConfigErr := r.resolveIngestClient(ctx, hsm, humioHttpClient)

	now := time.Now()

	// Run all probes concurrently. Each goroutine writes only its own probe status and
	// its own element of results. The search cycle has its own deadline, maxDurationSeconds,
	// so it runs on ctx rather than the reconcile budget.
	var results [3]probeResult
	var budgeted, search sync.WaitGroup
	budgeted.Go(func() {
		defer r.recoverProbe(hsm, probeTypeHealth, clusterState, now, &results[0])
		results[0] = r.reconcileHealthProbe(reconcileCtx, humioHttpClient, hsm, clusterState, now)
	})
	// A probe whose repository is the managed one waits until LogScale has it: an earlier call
	// is rejected, counted as config_error and, for search, not retried for an interval.
	budgeted.Go(func() {
		defer r.recoverProbe(hsm, probeTypeIngest, clusterState, now, &results[1])
		if waitingForManagedRepository(hsm, managedRepoReady, ingestRepositoryOverride(hsm)) {
			results[1] = probeResult{nextDue: now.Add(managedTokenWait)}
			return
		}
		results[1] = r.reconcileIngestProbe(reconcileCtx, humioHttpClient, ingestClient, ingestConfigErr, hsm, clusterState, now, reconcileID)
	})
	search.Go(func() {
		defer r.recoverProbe(hsm, probeTypeSearch, clusterState, now, &results[2])
		if waitingForManagedRepository(hsm, managedRepoReady, searchRepositoryOverride(hsm)) {
			results[2] = probeResult{nextDue: now.Add(managedTokenWait)}
			return
		}
		results[2] = r.reconcileSearchProbe(ctx, humioHttpClient, hsm, clusterState, now)
	})
	budgeted.Wait()

	// A probe whose call the budget cut short has already failed or scheduled a retry, so the
	// Ready condition is left to the probes.
	if err := reconcileCtx.Err(); errors.Is(err, context.DeadlineExceeded) {
		r.Log.Error(err, "reconcile budget exhausted, LogScale calls were cut short", "budget", r.reconcileBudget())
	}
	search.Wait()

	// Exports share the circuit breaker, so they are sent here, in a fixed order, once every
	// probe has finished. Each export has its own timeout, so a slow search does not cost the
	// SLI events of this reconcile.
	dues := make([]time.Time, 0, len(results))
	for _, result := range results {
		dues = append(dues, result.nextDue)
		if e := result.export; e != nil {
			r.emitLogScaleEvent(ctx, humioHttpClient, hsm, *e, reconcileID)
		}
	}

	r.updateReadyCondition(hsm, ingestConfigErr)
	r.reportManagedWait(hsm, managedRepoReady, ingestConfigErr)

	// Persist modified probe status before returning.
	if err := r.updateStatus(ctx, hsm); err != nil {
		return ctrl.Result{}, err
	}

	// Requeue when the earliest probe is due.
	return reconcile.Result{RequeueAfter: r.requeueAfter(dues...)}, nil
}

// maxConcurrentReconciles is how many monitors are reconciled at the same time. A search cycle
// can take up to maxDurationSeconds, and with a single worker it would delay the probes of
// every other monitor. Reconciles of one monitor never overlap.
const maxConcurrentReconciles = 4

// SetupWithManager sets up the controller with the Manager.
func (r *HumioSyntheticMonitorReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}
	if r.EmittedHealthChecks == nil {
		r.EmittedHealthChecks = &EmittedHealthChecks{}
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&humiov1alpha1.HumioSyntheticMonitor{}, builder.WithPredicates(hsmEventFilter())).
		Named("humiosyntheticmonitor").
		WithOptions(crcontroller.Options{MaxConcurrentReconciles: maxConcurrentReconciles}).
		Complete(r)
}

// hsmEventFilter returns the predicate that decides which HumioSyntheticMonitor events start a
// reconcile. Status-only updates, which are the controller's own writes, are dropped: every
// reconcile already requeues itself for its next due probe, and reconciling on its own write
// polls early and races the timer-driven reconcile.
func hsmEventFilter() predicate.Predicate {
	return predicate.Or(
		predicate.GenerationChangedPredicate{},
		predicate.AnnotationChangedPredicate{},
		predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
			return !e.ObjectOld.GetDeletionTimestamp().Equal(e.ObjectNew.GetDeletionTimestamp())
		}},
	)
}

// updateStatus writes the status of hsm. The probes have already counted their cycles and
// called LogScale, so a write that conflicts with another writer is re-applied to the current
// object: failing the reconcile would run the same cycles again and count them twice.
func (r *HumioSyntheticMonitorReconciler) updateStatus(ctx context.Context, hsm *humiov1alpha1.HumioSyntheticMonitor) error {
	first := true
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if !first {
			latest := &humiov1alpha1.HumioSyntheticMonitor{}
			if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(hsm), latest); err != nil {
				return err
			}
			// A status write replaces only the status, so the current version is all it needs.
			hsm.ResourceVersion = latest.ResourceVersion
		}
		first = false
		return r.Status().Update(ctx, hsm)
	})
}

// setReadyCondition sets the Ready condition on the in-memory object. The caller persists
// it with the next status update, so it never races with the reconcile's own writes.
func (r *HumioSyntheticMonitorReconciler) setReadyCondition(hsm *humiov1alpha1.HumioSyntheticMonitor, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&hsm.Status.Conditions, metav1.Condition{
		Type:               humiov1alpha1.HumioSyntheticMonitorConditionTypeReady,
		Status:             status,
		ObservedGeneration: hsm.Generation,
		Reason:             reason,
		Message:            message,
	})
}

// isSearchOnlyIssue returns true if search has a config error and no other probes are failing.
func isSearchOnlyIssue(status *humiov1alpha1.SearchProbeStatus, failingCount int) bool {
	if status == nil || status.LastSuccess || failingCount > 0 {
		return false
	}
	return status.LastFailureReason == probeFailureConfigError
}

// hasSearchConfigError returns true if search probe has a config error.
func hasSearchConfigError(hsm *humiov1alpha1.HumioSyntheticMonitor) bool {
	if hsm.Spec.SearchProbe == nil || !hsm.Spec.SearchProbe.Enabled {
		return false
	}
	if hsm.Status.SearchProbe == nil {
		return false
	}
	return hsm.Status.SearchProbe.LastFailureReason == probeFailureConfigError && !hsm.Status.SearchProbe.LastSuccess
}

// updateReadyCondition derives the Ready condition from the last completed cycle of each
// enabled probe. Failing probes are reported before a search config error, so a search
// config error never hides a failing health or ingest probe. A probe that
// has not completed a cycle since it was reset has no result yet; while nothing else is to
// be reported and some probes have no result, the condition is left as-is.
func (r *HumioSyntheticMonitorReconciler) updateReadyCondition(hsm *humiov1alpha1.HumioSyntheticMonitor, ingestConfigErr error) {
	// A managed token whose Secret is not written yet is a wait, reported by the caller only when
	// nothing here is worse; any other ingest client error is a configuration error.
	if ingestConfigErr != nil && !waitingForManagedToken(hsm, ingestTokenOwnRef(hsm), ingestConfigErr) {
		r.setReadyCondition(hsm, metav1.ConditionFalse, humiov1alpha1.HumioSyntheticMonitorReasonConfigError, fmt.Sprintf("ingest client resolution failed: %s", ingestConfigErr))
		return
	}

	var failing []string
	enabled, pending := 0, false
	var invalidLatencyMs int64
	var searchOnly bool
	record := func(name string, lastExecutedAt metav1.Time, lastSuccess bool) {
		enabled++
		switch {
		case lastExecutedAt.IsZero():
			pending = true
		case !lastSuccess:
			failing = append(failing, name)
		}
	}
	if spec := hsm.Spec.HealthProbe; spec != nil && spec.Enabled {
		status := hsm.Status.HealthProbe
		if status == nil {
			status = &humiov1alpha1.HealthProbeStatus{}
		}
		record(probeTypeHealth, status.LastExecutedAt, status.LastSuccess)
	}
	if spec := hsm.Spec.IngestProbe; spec != nil && spec.Enabled {
		status := hsm.Status.IngestProbe
		if status == nil {
			status = &humiov1alpha1.IngestProbeStatus{}
		}
		record(probeTypeIngest, status.LastExecutedAt, status.LastSuccess)
		invalidLatencyMs = status.LastInvalidLatencyMs
	}
	if spec := hsm.Spec.SearchProbe; spec != nil && spec.Enabled {
		status := hsm.Status.SearchProbe
		if status == nil {
			status = &humiov1alpha1.SearchProbeStatus{}
		}
		// Check before recording - len(failing) only contains health/ingest at this point
		searchOnly = isSearchOnlyIssue(status, len(failing))
		record(probeTypeSearch, status.LastExecutedAt, status.LastSuccess)
	}

	switch {
	case len(failing) > 0 && !searchOnly:
		// Report failing probes when there are non-search failures, or search failed for a reason other than config
		r.setReadyCondition(hsm, metav1.ConditionFalse, humiov1alpha1.HumioSyntheticMonitorReasonProbesFailing, fmt.Sprintf("failing probes: %s", strings.Join(failing, ", ")))
	case hasSearchConfigError(hsm):
		r.setReadyCondition(hsm, metav1.ConditionFalse, humiov1alpha1.HumioSyntheticMonitorReasonConfigError,
			fmt.Sprintf("LogScale rejected the search query job for repository %s", repositoryOrDefault(hsm.Spec.SearchProbe.RepositoryName, hsm)))
	case invalidLatencyMs != 0:
		r.setReadyCondition(hsm, metav1.ConditionFalse, humiov1alpha1.HumioSyntheticMonitorReasonIngestTimestampInvalid,
			fmt.Sprintf("LogScale stored the ingest probe event with @ingesttimestamp %s before its @timestamp; its latency was not counted",
				(-time.Duration(invalidLatencyMs)*time.Millisecond).String()))
	case pending:
		// Wait for the first result before changing the condition.
	case enabled == 0:
		r.setReadyCondition(hsm, metav1.ConditionTrue, humiov1alpha1.HumioSyntheticMonitorReasonReady, "no probes enabled")
	default:
		r.setReadyCondition(hsm, metav1.ConditionTrue, humiov1alpha1.HumioSyntheticMonitorReasonReady, "all enabled probes are healthy")
	}
}

// criticalErrorRequeue returns how long to wait before retrying after a configuration error.
// CriticalErrorRequeuePeriod is optional, and zero RequeueAfter with a nil error would never requeue.
func (r *HumioSyntheticMonitorReconciler) criticalErrorRequeue() time.Duration {
	if r.CriticalErrorRequeuePeriod > 0 {
		return r.CriticalErrorRequeuePeriod
	}
	return CriticalErrorRequeue
}

// reconcileBudget returns how long the LogScale calls of one reconcile may take in total.
func (r *HumioSyntheticMonitorReconciler) reconcileBudget() time.Duration {
	if r.reconcileTimeout > 0 {
		return r.reconcileTimeout
	}
	return defaultReconcileTimeout
}

// requeueAfter returns the time until the earliest probe due time, capped at RequeuePeriod.
// Disabled probes report a zero due time and are ignored; a probe that is already due is
// retried after minProbeRequeue.
func (r *HumioSyntheticMonitorReconciler) requeueAfter(dues ...time.Time) time.Duration {
	requeueAfter := r.RequeuePeriod
	for _, due := range dues {
		if due.IsZero() {
			continue
		}
		if d := max(time.Until(due), minProbeRequeue); requeueAfter <= 0 || d < requeueAfter {
			requeueAfter = d
		}
	}
	return requeueAfter
}

// cleanupMetrics deletes all Prometheus metric series for this CR.
func (r *HumioSyntheticMonitorReconciler) cleanupMetrics(hsm *humiov1alpha1.HumioSyntheticMonitor) {
	r.cleanupGauges(hsm)
	labels := map[string]string{
		metricLabelNamespace: hsm.Namespace,
		metricLabelMonitor:   hsm.Name,
	}
	SyntheticIngestLatency.DeletePartialMatch(labels)
	SyntheticIngestInvalidTimestampsTotal.DeletePartialMatch(labels)
	SyntheticProbeCyclesTotal.DeletePartialMatch(labels)
	SyntheticProbeErrorsTotal.DeletePartialMatch(labels)
}

// cleanupGauges deletes the gauge series for this CR. Counters and histograms accumulate
// over the SLO window, so a spec change leaves them alone; deleting them would reset the
// window's error budget.
func (r *HumioSyntheticMonitorReconciler) cleanupGauges(hsm *humiov1alpha1.HumioSyntheticMonitor) {
	labels := map[string]string{
		metricLabelNamespace: hsm.Namespace,
		metricLabelMonitor:   hsm.Name,
	}
	SyntheticHealthCheck.DeletePartialMatch(labels)
	SyntheticProbeUp.DeletePartialMatch(labels)
	SyntheticSearchProcessedEvents.DeletePartialMatch(labels)
}

// resetAllProbes discards all probe state so every enabled probe starts a fresh cycle against
// the new spec. It deletes the gauge series emitted under the old spec, whose labels (cluster,
// check names) may no longer apply. No search query job outlives the reconcile that created it,
// so there is none to delete.
func (r *HumioSyntheticMonitorReconciler) resetAllProbes(hsm *humiov1alpha1.HumioSyntheticMonitor) {
	r.cleanupGauges(hsm)

	hsm.Status.HealthProbe = nil
	hsm.Status.IngestProbe = nil
	hsm.Status.SearchProbe = nil
}

// failProbe counts a failed cycle, sets ProbeUp=0, and resets common probe status fields.
func (r *HumioSyntheticMonitorReconciler) failProbe(
	ns, clusterName, clusterState, monitor, probeType, reason string,
	lastSuccess *bool, lastExecutedAt *metav1.Time,
) {
	SyntheticProbeCyclesTotal.WithLabelValues(ns, clusterName, clusterState, monitor, probeType, probeResultFailure).Inc()
	SyntheticProbeErrorsTotal.WithLabelValues(ns, clusterName, clusterState, monitor, probeType, reason).Inc()
	SyntheticProbeUp.WithLabelValues(ns, clusterName, clusterState, monitor, probeType).Set(0)
	*lastSuccess = false
	*lastExecutedAt = metav1.Now()
}

// passProbe counts a successful cycle and sets ProbeUp=1.
func (r *HumioSyntheticMonitorReconciler) passProbe(ns, clusterName, clusterState, monitor, probeType string) {
	SyntheticProbeCyclesTotal.WithLabelValues(ns, clusterName, clusterState, monitor, probeType, probeResultSuccess).Inc()
	SyntheticProbeUp.WithLabelValues(ns, clusterName, clusterState, monitor, probeType).Set(1)
}

// initCycleSeries creates the cycle counters, and the ingest latency histogram, of every
// enabled probe at 0 before its first cycle ends. Prometheus' increase() has no earlier sample
// to compare a series' first value against, so a series that first appears at 1 would never
// count that cycle, and an availability ratio would miss the first failure of each kind.
func (r *HumioSyntheticMonitorReconciler) initCycleSeries(hsm *humiov1alpha1.HumioSyntheticMonitor, clusterState string) {
	ns, clusterName, monitor := hsm.Namespace, resolveClusterName(hsm), hsm.Name
	init := func(probeType string) {
		for _, result := range []string{probeResultSuccess, probeResultFailure} {
			SyntheticProbeCyclesTotal.WithLabelValues(ns, clusterName, clusterState, monitor, probeType, result)
		}
	}
	if spec := hsm.Spec.HealthProbe; spec != nil && spec.Enabled {
		init(probeTypeHealth)
	}
	if spec := hsm.Spec.IngestProbe; spec != nil && spec.Enabled {
		init(probeTypeIngest)
		SyntheticIngestLatency.WithLabelValues(ns, clusterName, clusterState, monitor)
		SyntheticIngestInvalidTimestampsTotal.WithLabelValues(ns, clusterName, clusterState, monitor)
	}
	if spec := hsm.Spec.SearchProbe; spec != nil && spec.Enabled {
		init(probeTypeSearch)
	}
}

// reconcileHealthProbe executes the health endpoint probe.
// Returns the next due time and, if the probe completed a cycle, the event to export.
func (r *HumioSyntheticMonitorReconciler) reconcileHealthProbe(ctx context.Context, client *humioapi.Client, hsm *humiov1alpha1.HumioSyntheticMonitor, clusterState string, now time.Time) probeResult {
	spec := hsm.Spec.HealthProbe
	if spec == nil || !spec.Enabled {
		return probeResult{}
	}

	if hsm.Status.HealthProbe == nil {
		hsm.Status.HealthProbe = &humiov1alpha1.HealthProbeStatus{}
	}
	status := hsm.Status.HealthProbe

	// Check if interval has elapsed
	if !status.LastExecutedAt.IsZero() && now.Sub(status.LastExecutedAt.Time) < time.Duration(spec.IntervalSeconds)*time.Second {
		return probeResult{nextDue: status.LastExecutedAt.Add(time.Duration(spec.IntervalSeconds) * time.Second)}
	}

	ns := hsm.Namespace
	clusterName := resolveClusterName(hsm)
	monitor := hsm.Name

	probeCtx, cancel := context.WithTimeout(ctx, time.Duration(spec.TimeoutSeconds)*time.Second)
	defer cancel()

	healthResp, err := r.HumioClient.HealthJSON(probeCtx, client)
	if err == nil && healthResp == nil {
		err = errors.New("health endpoint returned an empty response")
	}
	if err != nil {
		r.Log.Error(err, "health probe failed")
		// The checks are unknown while the endpoint cannot be read, so they report DOWN rather
		// than keep their last value, in the gauges and in the export alike.
		monitorKey := fmt.Sprintf("%s/%s", ns, monitor)
		emittedChecks := r.EmittedHealthChecks.get(monitorKey)
		// exported stays nil while no check is known, which leaves the checks field out of the event.
		var exported []exportedHealthCheck
		if len(emittedChecks) > 0 {
			exported = make([]exportedHealthCheck, 0, len(emittedChecks))
		}
		for _, checkName := range emittedChecks {
			SyntheticHealthCheck.WithLabelValues(ns, clusterName, clusterState, monitor, checkName).Set(2)
			exported = append(exported, exportedHealthCheck{Name: checkName, Status: humio.HealthStatusDown, Message: healthUnreadableMessage})
		}
		sortHealthChecks(exported)
		r.failProbe(ns, clusterName, clusterState, monitor, probeTypeHealth, probeFailureError, &status.LastSuccess, &status.LastExecutedAt)
		return probeResult{nextDue: now.Add(time.Duration(spec.IntervalSeconds) * time.Second), export: &probeExport{probeType: probeTypeHealth, checks: exported}}
	}

	checks := healthResp.AllChecks()
	status.LastCheckResults = make(map[string]string, len(checks))
	for _, check := range checks {
		status.LastCheckResults[check.Name] = check.Status
	}

	monitorKey := fmt.Sprintf("%s/%s", ns, monitor)
	emittedChecks := r.EmittedHealthChecks.get(monitorKey)

	// Delete the series of checks LogScale no longer reports, so they don't linger at their last value.
	emittedChecks = slices.DeleteFunc(emittedChecks, func(checkName string) bool {
		if _, reported := status.LastCheckResults[checkName]; reported {
			return false
		}
		SyntheticHealthCheck.DeleteLabelValues(ns, clusterName, clusterState, monitor, checkName)
		return true
	})

	// Map status string to gauge value: OK=0, WARN=1, DOWN=2
	statusToGauge := map[string]float64{humio.HealthStatusOK: 0, humio.HealthStatusWarn: 1, humio.HealthStatusDown: 2}

	// The export lists exactly the checks that get a series, so the cap below bounds it too.
	exported := make([]exportedHealthCheck, 0, len(checks))
	for _, check := range checks {
		gaugeVal, ok := statusToGauge[check.Status]
		if !ok {
			gaugeVal = 2 // unknown status treated as DOWN
		}

		// Cap Prometheus label cardinality to prevent unbounded growth.
		if !slices.Contains(emittedChecks, check.Name) {
			if len(emittedChecks) >= maxEmittedCheckNames {
				r.Log.Info("health check cardinality cap reached, skipping metric emission",
					"checkName", check.Name, "cap", maxEmittedCheckNames)
				continue
			}
			emittedChecks = append(emittedChecks, check.Name)
		}
		SyntheticHealthCheck.WithLabelValues(ns, clusterName, clusterState, monitor, check.Name).Set(gaugeVal)
		exported = append(exported, exportedHealthCheck{Name: check.Name, Status: check.Status, Message: check.StatusMessage})
	}
	sortHealthChecks(exported)

	r.EmittedHealthChecks.set(monitorKey, emittedChecks)

	// LogScale reports OK or WARN while the cluster is usable. DOWN, or a status we don't
	// recognize, fails the probe; the per-check gauges above still show which checks are down.
	if healthResp.Status != humio.HealthStatusOK && healthResp.Status != humio.HealthStatusWarn {
		r.Log.Info("health endpoint reports cluster unhealthy", "status", healthResp.Status, "statusMessage", healthResp.StatusMessage, "downChecks", len(healthResp.Downs))
		r.failProbe(ns, clusterName, clusterState, monitor, probeTypeHealth, probeFailureUnhealthy, &status.LastSuccess, &status.LastExecutedAt)
		return probeResult{nextDue: now.Add(time.Duration(spec.IntervalSeconds) * time.Second), export: &probeExport{probeType: probeTypeHealth, checks: exported}}
	}

	r.passProbe(ns, clusterName, clusterState, monitor, probeTypeHealth)
	status.LastSuccess = true
	status.LastExecutedAt = metav1.Now()
	r.Log.Info("health probe succeeded", "checks", len(checks))
	return probeResult{nextDue: now.Add(time.Duration(spec.IntervalSeconds) * time.Second), export: &probeExport{probeType: probeTypeHealth, success: true, checks: exported}}
}

// reconcileIngestProbe runs the ingest probe. Each cycle posts a synthetic event with ingestClient,
// then searches for it with client until it is found or the verify retries run out;
// status.EventID is set while the cycle waits for its event. ingestConfigErr is the error from
// resolving ingestClient; it fails the probe whenever a new cycle is due.
// Returns the next due time and, if the probe completed a cycle, the event to export.
func (r *HumioSyntheticMonitorReconciler) reconcileIngestProbe(ctx context.Context, client, ingestClient *humioapi.Client, ingestConfigErr error, hsm *humiov1alpha1.HumioSyntheticMonitor, clusterState string, now time.Time, reconcileID string) probeResult {
	spec := hsm.Spec.IngestProbe
	if spec == nil || !spec.Enabled {
		return probeResult{}
	}

	if hsm.Status.IngestProbe == nil {
		hsm.Status.IngestProbe = &humiov1alpha1.IngestProbeStatus{}
	}
	status := hsm.Status.IngestProbe

	ns := hsm.Namespace
	clusterName := resolveClusterName(hsm)
	monitor := hsm.Name
	repository := repositoryOrDefault(spec.RepositoryName, hsm)

	// failCycle ends a failed cycle. The cycle measured no latency, so an invalid latency from an
	// earlier cycle no longer applies.
	failCycle := func(reason string) probeResult {
		r.failProbe(ns, clusterName, clusterState, monitor, probeTypeIngest, reason, &status.LastSuccess, &status.LastExecutedAt)
		status.EventID, status.VerifyRetries = "", 0
		status.LastInvalidLatencyMs = 0
		return probeResult{nextDue: now.Add(time.Duration(spec.IntervalSeconds) * time.Second), export: &probeExport{probeType: probeTypeIngest}}
	}

	// skipCycle ends a cycle whose result says nothing about ingest availability, so it is not
	// counted. reason is config_error. LastSuccess is cleared and the up gauge removed, so a stale
	// pass does not keep the monitor Ready.
	skipCycle := func(reason string) probeResult {
		SyntheticProbeUp.DeleteLabelValues(ns, clusterName, clusterState, monitor, probeTypeIngest)
		SyntheticProbeErrorsTotal.WithLabelValues(ns, clusterName, clusterState, monitor, probeTypeIngest, reason).Inc()
		status.EventID, status.VerifyRetries = "", 0
		status.LastInvalidLatencyMs = 0
		status.LastSuccess = false
		status.LastExecutedAt = metav1.Now()
		return probeResult{nextDue: now.Add(time.Duration(spec.IntervalSeconds) * time.Second)}
	}

	if status.EventID == "" {
		// Check if interval has elapsed
		if !status.LastExecutedAt.IsZero() && now.Sub(status.LastExecutedAt.Time) < time.Duration(spec.IntervalSeconds)*time.Second {
			return probeResult{nextDue: status.LastExecutedAt.Add(time.Duration(spec.IntervalSeconds) * time.Second)}
		}

		if ingestConfigErr != nil {
			// The managed token's Secret appears only after LogScale has created the token. Until
			// then there is nothing to measure, so the probe waits instead of skipping a cycle,
			// and its first cycle runs as soon as the Secret is there.
			if waitingForManagedToken(hsm, ingestTokenOwnRef(hsm), ingestConfigErr) {
				r.Log.Info("waiting for the managed ingest token Secret", "secret", managedTokenSecretName(hsm))
				return probeResult{nextDue: now.Add(managedTokenWait)}
			}
			r.Log.Error(ingestConfigErr, "failed to resolve ingest client")
			return skipCycle(probeFailureConfigError)
		}

		eventID := syntheticEventID(monitor, now)

		probeCtx, cancel := context.WithTimeout(ctx, time.Duration(spec.TimeoutSeconds)*time.Second)
		defer cancel()

		if err := r.HumioClient.IngestSyntheticEvent(probeCtx, ingestClient, repository, eventID, reconcileID); err != nil {
			var rejected *humio.IngestRejectedError
			if errors.As(err, &rejected) {
				// LogScale rejects the request itself, e.g. the repository does not exist or the
				// token may not ingest to it. That is a configuration error; the ingest availability
				// it would measure is unknown.
				r.Log.Error(err, "ingest POST rejected", "repository", repository)
				return skipCycle(probeFailureConfigError)
			}
			r.Log.Error(err, "ingest POST failed")
			return failCycle(probeFailureError)
		}

		status.EventID = eventID
		status.VerifyRetries = 0
		r.Log.Info("ingest event posted", "eventID", eventID)
		return probeResult{nextDue: now.Add(time.Duration(spec.VerifyDelaySeconds) * time.Second)}
	}

	// A verify that has run for over two intervals measures nothing useful any more. An event ID
	// the probe did not create has no post time, so it is given up on as well.
	eventID := status.EventID
	if postedAt, ok := syntheticEventPostedAt(eventID); !ok || now.Sub(postedAt) > 2*time.Duration(spec.IntervalSeconds)*time.Second {
		r.Log.Info("ingest probe stale, giving up on its event", "eventID", eventID)
		// (WHY: do NOT record latency on staleness — measurement is invalid)
		return failCycle(probeFailureTimeout)
	}

	probeCtx, cancel := context.WithTimeout(ctx, time.Duration(spec.TimeoutSeconds)*time.Second)
	defer cancel()

	event, err := r.HumioClient.SearchSyntheticEvent(probeCtx, client, repository, eventID)
	if err != nil {
		r.Log.Error(err, "verify search failed", "eventID", eventID, "retry", status.VerifyRetries)
		// Count as a retry attempt
		if status.VerifyRetries >= spec.MaxVerifyRetries {
			return failCycle(probeFailureError)
		}
		status.VerifyRetries++
		return probeResult{nextDue: now.Add(time.Duration(spec.VerifyDelaySeconds) * time.Second)}
	}

	if event != nil {
		// The event is searchable, so the cycle passes ingest availability whatever its latency.
		r.passProbe(ns, clusterName, clusterState, monitor, probeTypeIngest)
		retries := status.VerifyRetries
		status.EventID, status.VerifyRetries = "", 0
		status.LastSuccess = true
		status.LastExecutedAt = metav1.Now()
		nextDue := now.Add(time.Duration(spec.IntervalSeconds) * time.Second)

		// Ingest latency is the time from the operator sending the event to LogScale receiving it,
		// @ingesttimestamp - @timestamp. Both timestamps are stored by LogScale, so when verify runs
		// and how long the search takes don't affect it.
		latency := event.IngestTimestamp.Sub(event.Timestamp)
		if latency < -maxIngestClockSkew {
			// Too far negative for clock skew: LogScale stored a wrong @ingesttimestamp (seen in
			// Kind as one stale value, 16h old, on every event for 15 minutes after a restart).
			// Recording it as zero would report a perfect latency, so the cycle gets no sample.
			SyntheticIngestInvalidTimestampsTotal.WithLabelValues(ns, clusterName, clusterState, monitor).Inc()
			status.LastLatencyMs = 0
			status.LastInvalidLatencyMs = latency.Milliseconds()
			r.Log.Info("ingest probe event has an invalid @ingesttimestamp, latency not recorded",
				"eventID", eventID, "ingestMinusTimestampMs", latency.Milliseconds(),
				"timestamp", event.Timestamp, "ingestTimestamp", event.IngestTimestamp)
			// Export without latency_ms - the probe succeeded but latency is unmeasurable
			return probeResult{nextDue: nextDue, export: &probeExport{probeType: probeTypeIngest, success: true}}
		}
		if latency < 0 {
			latency = 0 // the operator's clock is ahead of the LogScale node's
		}

		SyntheticIngestLatency.WithLabelValues(ns, clusterName, clusterState, monitor).Observe(latency.Seconds())
		status.LastLatencyMs = latency.Milliseconds()
		status.LastInvalidLatencyMs = 0
		r.Log.Info("ingest probe succeeded", "latencyMs", latency.Milliseconds(), "retries", retries)
		latencyMs := latency.Milliseconds()
		return probeResult{nextDue: nextDue, export: &probeExport{probeType: probeTypeIngest, success: true, latencyMs: &latencyMs}}
	}

	// Not found — retry or exhaust
	if status.VerifyRetries >= spec.MaxVerifyRetries {
		r.Log.Info("ingest verify retries exhausted", "eventID", eventID, "maxRetries", spec.MaxVerifyRetries)
		return failCycle(probeFailureNotFound)
	}

	status.VerifyRetries++
	r.Log.Info("ingest event not found, retrying", "eventID", eventID, "retry", status.VerifyRetries)
	return probeResult{nextDue: now.Add(time.Duration(spec.VerifyDelaySeconds) * time.Second)}
}

// syntheticEventID returns the ID of the synthetic event the ingest probe of monitor posts at
// postedAt. The ID ends in postedAt as Unix nanoseconds, which syntheticEventPostedAt reads back.
func syntheticEventID(monitor string, postedAt time.Time) string {
	return fmt.Sprintf("synthetic-monitor-%s-%d", monitor, postedAt.UnixNano())
}

// syntheticEventPostedAt returns the post time syntheticEventID put in eventID. It returns false
// if eventID does not end in one.
func syntheticEventPostedAt(eventID string) (time.Time, bool) {
	// Monitor names can contain dashes, so the post time follows the last one.
	i := strings.LastIndexByte(eventID, '-')
	if i < 0 {
		return time.Time{}, false
	}
	nanos, err := strconv.ParseInt(eventID[i+1:], 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	return time.Unix(0, nanos), true
}

// resolveIngestClient returns the appropriate *humioapi.Client for ingest.
// If ingestTokenSecretRef is set, it reads the Secret and creates a client with the ingest token.
// If the ingest probe is disabled, it returns the admin client. If the probe is enabled but
// ingestTokenSecretRef is nil, it returns an error — admin token fallback is not allowed.
func (r *HumioSyntheticMonitorReconciler) resolveIngestClient(ctx context.Context, hsm *humiov1alpha1.HumioSyntheticMonitor, adminClient *humioapi.Client) (*humioapi.Client, error) {
	spec := hsm.Spec.IngestProbe
	if spec == nil || !spec.Enabled {
		return adminClient, nil
	}
	ref := ingestTokenRef(spec.IngestTokenSecretRef, hsm)
	if ref == nil {
		return nil, fmt.Errorf("ingestTokenSecretRef is required when ingestProbe is enabled")
	}

	return r.getIngestTokenClient(ctx, hsm, ref, adminClient, "ingest")
}

// getIngestTokenClient creates a client with an ingest token from a secret reference.
// purpose ("ingest" or "export") names the client's cache entry.
func (r *HumioSyntheticMonitorReconciler) getIngestTokenClient(ctx context.Context, hsm *humiov1alpha1.HumioSyntheticMonitor, ref *humiov1alpha1.SyntheticMonitorSecretKeyRef, adminClient *humioapi.Client, purpose string) (*humioapi.Client, error) {
	secret := &corev1.Secret{}
	secretKey := types.NamespacedName{
		Namespace: hsm.Namespace,
		Name:      ref.Name,
	}

	if err := r.Get(ctx, secretKey, secret); err != nil {
		return nil, fmt.Errorf("reading ingest token secret %s: %w", ref.Name, err)
	}

	key := ref.Key
	if key == "" {
		key = "token"
	}

	tokenBytes, ok := secret.Data[key]
	if !ok {
		return nil, fmt.Errorf("key %q not found in secret %s", key, ref.Name)
	}

	token := string(tokenBytes)
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("ingest token in secret %s key %q is empty", ref.Name, key)
	}

	// NOTE: health check validation is not feasible here — ingest tokens are write-only
	// and cannot call the /api/v1/health-json endpoint. The empty-string check above is
	// the strongest pre-flight validation possible without side effects. Invalid tokens
	// are caught at first use (ingest POST returns 401/403).

	// Copy the admin client's config so all connection settings (address, TLS, dialer) carry
	// over, then swap in the ingest token, which is always sent as a bearer token.
	ingestConfig := adminClient.Config()
	ingestConfig.Token = token
	ingestConfig.UseBasicAuth = false

	// Cache the client as <monitor>/<purpose>, one entry per monitor and purpose; sharing the
	// admin client's key would make the two configs replace each other's cached client and
	// transport on every reconcile. GetHumioHttpClient rebuilds the client when the token
	// changes, so a rotated token takes effect on the next call.
	ingestReq := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: hsm.Namespace, Name: hsm.Name + "/" + purpose}}
	return r.HumioClient.GetHumioHttpClient(&ingestConfig, ingestReq), nil
}

// reconcileSearchProbe runs one search availability cycle when it is due: it creates the query
// job, polls it until LogScale reports it done, and times the whole cycle with the operator's
// clock, from creating the query job to the final poll. The cycle passes when that time is within
// maxDurationSeconds, LogScale did not cancel the query, and the result carries no query
// warnings; a poll error fails it, since a search that needs a retry is not available.
//
// The cycle blocks this probe's goroutine for up to maxDurationSeconds. ctx is not bounded by
// the reconcile budget, so the 60s limit can be reached. Other probes run in their own
// goroutines and do not affect the measured time.
// Returns the next due time and, if the probe completed a cycle, the event to export.
func (r *HumioSyntheticMonitorReconciler) reconcileSearchProbe(ctx context.Context, client *humioapi.Client, hsm *humiov1alpha1.HumioSyntheticMonitor, clusterState string, now time.Time) probeResult {
	spec := hsm.Spec.SearchProbe
	if spec == nil || !spec.Enabled {
		return probeResult{}
	}

	if hsm.Status.SearchProbe == nil {
		hsm.Status.SearchProbe = &humiov1alpha1.SearchProbeStatus{}
	}
	status := hsm.Status.SearchProbe

	ns := hsm.Namespace
	clusterName := resolveClusterName(hsm)
	monitor := hsm.Name
	repository := repositoryOrDefault(spec.RepositoryName, hsm)
	interval := time.Duration(spec.IntervalSeconds) * time.Second
	maxDuration := time.Duration(spec.MaxDurationSeconds) * time.Second

	if !status.LastExecutedAt.IsZero() && now.Sub(status.LastExecutedAt.Time) < interval {
		return probeResult{nextDue: status.LastExecutedAt.Add(interval)}
	}

	// endCycle records a counted cycle. An empty reason is a pass.
	endCycle := func(reason string) probeResult {
		status.LastFailureReason = reason
		if reason != "" {
			r.failProbe(ns, clusterName, clusterState, monitor, probeTypeSearch, reason, &status.LastSuccess, &status.LastExecutedAt)
			return probeResult{nextDue: now.Add(interval), export: &probeExport{probeType: probeTypeSearch}}
		}
		r.passProbe(ns, clusterName, clusterState, monitor, probeTypeSearch)
		status.LastSuccess = true
		status.LastExecutedAt = metav1.Now()
		latencyMs := status.LastDurationMs
		return probeResult{nextDue: now.Add(interval), export: &probeExport{probeType: probeTypeSearch, success: true, latencyMs: &latencyMs}}
	}

	// skipConfigError ends a cycle that LogScale rejected as misconfigured. Its result says nothing
	// about search availability, so it is not counted. LastSuccess is cleared and the up gauge
	// removed, so a stale pass does not keep the monitor Ready.
	skipConfigError := func() probeResult {
		SyntheticProbeUp.DeleteLabelValues(ns, clusterName, clusterState, monitor, probeTypeSearch)
		SyntheticProbeErrorsTotal.WithLabelValues(ns, clusterName, clusterState, monitor, probeTypeSearch, probeFailureConfigError).Inc()
		status.LastFailureReason = probeFailureConfigError
		status.LastSuccess = false
		status.LastExecutedAt = metav1.Now()
		return probeResult{nextDue: now.Add(interval)}
	}

	// The cycle's own deadline. ctx is not the reconcile budget, so the limit can be longer than
	// the budget; stopping the operator still cancels the cycle.
	cycleCtx, cancel := context.WithTimeout(ctx, maxDuration)
	defer cancel()

	start := time.Now()
	jobID, err := r.HumioClient.CreateSearchQueryJob(cycleCtx, client, repository, searchQuery, spec.SearchWindow)
	if err != nil {
		var rejected *humio.QueryJobRejectedError
		switch {
		case errors.As(err, &rejected):
			// LogScale rejects the request itself, e.g. the repository does not exist. That is
			// a configuration error; the search availability it would measure is unknown.
			// Throttling and a cluster-wide query block are not rejections: they fail the cycle.
			r.Log.Error(err, "search query job rejected", "repository", repository)
			return skipConfigError()
		case cycleCtx.Err() != nil:
			r.Log.Info("search query job not created in time", "maxDuration", maxDuration)
			return endCycle(probeFailureTimeout)
		}
		r.Log.Error(err, "search query job creation failed")
		return endCycle(probeFailureCreateError)
	}
	defer func() {
		// Detached from the cycle deadline, so a job that ran out of time is still deleted.
		cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cleanupCancel()
		_ = r.HumioClient.DeleteSearchQueryJob(cleanupCtx, client, repository, jobID)
	}()

	result, err := humio.WaitForQueryJob(cycleCtx, r.HumioClient, client, repository, jobID, time.Duration(spec.PollDelaySeconds)*time.Second)
	duration := time.Since(start)
	status.LastDurationMs = duration.Milliseconds()
	if err != nil {
		if cycleCtx.Err() != nil {
			r.Log.Info("search did not finish in time", "jobID", jobID, "maxDuration", maxDuration)
			return endCycle(probeFailureTimeout)
		}
		// A search that needs a retry does not count as available.
		r.Log.Error(err, "search poll failed", "jobID", jobID)
		return endCycle(probeFailurePollError)
	}

	processed := clampInt64(result.Metadata.ProcessedEvents)
	status.LastProcessedEvents = processed
	SyntheticSearchProcessedEvents.WithLabelValues(ns, clusterName, clusterState, monitor).Set(float64(processed))

	switch {
	case result.Cancelled:
		r.Log.Info("search was cancelled by LogScale", "jobID", jobID)
		return endCycle(probeFailureCancelled)
	case len(result.Warnings) > 0:
		r.Log.Info("search returned query warnings", "jobID", jobID,
			"code", result.Warnings[0].Code, "message", result.Warnings[0].Message, "warnings", len(result.Warnings))
		return endCycle(probeFailureQueryWarning)
	case duration > maxDuration:
		r.Log.Info("search took too long", "durationMs", duration.Milliseconds(), "maxDuration", maxDuration)
		return endCycle(probeFailureTimeout)
	}
	r.Log.Info("search probe succeeded", "durationMs", duration.Milliseconds(), "processedEvents", processed)
	return endCycle("")
}

// clampInt64 converts a LogScale counter to int64, saturating at math.MaxInt64.
func clampInt64(v uint64) int64 {
	if v > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(v)
}

// logErrorAndReturn logs an error and returns it wrapped with context.
func (r *HumioSyntheticMonitorReconciler) logErrorAndReturn(err error, msg string) error {
	r.Log.Error(err, msg)
	return fmt.Errorf("%s: %w", msg, err)
}

// ensureExportStatus initializes ExportStatus if nil.
func ensureExportStatus(hsm *humiov1alpha1.HumioSyntheticMonitor) {
	if hsm.Status.ExportStatus == nil {
		hsm.Status.ExportStatus = &humiov1alpha1.LogScaleExportStatus{}
	}
}

// trackExportFailure increments the consecutive failure counter and trips the
// circuit breaker after exportCircuitBreakerThreshold failures.
func (r *HumioSyntheticMonitorReconciler) trackExportFailure(hsm *humiov1alpha1.HumioSyntheticMonitor) {
	ensureExportStatus(hsm)
	hsm.Status.ExportStatus.ConsecutiveFailures++
	if hsm.Status.ExportStatus.ConsecutiveFailures >= exportCircuitBreakerThreshold {
		hsm.Status.ExportStatus.DisabledUntil = metav1.NewTime(time.Now().Add(exportCircuitBreakerCooldown))
		r.Log.Info("export circuit breaker tripped",
			"consecutiveFailures", hsm.Status.ExportStatus.ConsecutiveFailures,
			"disabledUntil", hsm.Status.ExportStatus.DisabledUntil.Time)
	}
}

// trackExportSuccess resets the circuit breaker state after a successful export.
func (r *HumioSyntheticMonitorReconciler) trackExportSuccess(hsm *humiov1alpha1.HumioSyntheticMonitor) {
	ensureExportStatus(hsm)
	hsm.Status.ExportStatus.ConsecutiveFailures = 0
	hsm.Status.ExportStatus.DisabledUntil = metav1.Time{}
}

// emitLogScaleEvent posts a probe result as a structured event to the export
// repository. Fire-and-forget: export errors are logged but do not affect probe
// status or metrics. It reads and writes the shared Status.ExportStatus,
// so it must not run concurrently with another call for hsm.
func (r *HumioSyntheticMonitorReconciler) emitLogScaleEvent(ctx context.Context, client *humioapi.Client, hsm *humiov1alpha1.HumioSyntheticMonitor, e probeExport, reconcileID string) {
	probeType := e.probeType
	if hsm.Spec.LogScaleExport == nil || !hsm.Spec.LogScaleExport.Enabled {
		return
	}

	// A done ctx means the operator is shutting down. That says nothing about the export
	// repository, so the breaker must not count it.
	if err := ctx.Err(); err != nil {
		r.Log.Info("export skipped (operator shutting down)", "error", err, "probe_type", probeType)
		return
	}

	// Circuit breaker: skip export while disabled.
	if hsm.Status.ExportStatus != nil && !hsm.Status.ExportStatus.DisabledUntil.IsZero() {
		if time.Now().Before(hsm.Status.ExportStatus.DisabledUntil.Time) {
			r.Log.Info("export skipped (circuit breaker open)",
				"disabledUntil", hsm.Status.ExportStatus.DisabledUntil.Time, "probe_type", probeType)
			return
		}
		// Half-open: cooldown has passed, allow retry.
		r.Log.Info("export circuit breaker half-open, retrying", "probe_type", probeType)
	}

	clusterName := resolveClusterName(hsm)

	// IngestSyntheticEvent stores the event as the rawstring of its payload, so the event is
	// encoded once here.
	type exportEvent struct {
		ProbeType string                `json:"probe_type"`
		Cluster   string                `json:"cluster"`
		Monitor   string                `json:"monitor"`
		Namespace string                `json:"namespace"`
		Success   bool                  `json:"success"`
		LatencyMs *int64                `json:"latency_ms,omitempty"`
		TraceID   string                `json:"trace_id"`
		Checks    []exportedHealthCheck `json:"checks,omitempty"`
	}
	event, err := json.Marshal(exportEvent{probeType, clusterName, hsm.Name, hsm.Namespace, e.success, e.latencyMs, reconcileID, e.checks})
	if err != nil {
		r.Log.Error(err, "export skipped, encoding the event failed", "probe_type", probeType)
		return
	}
	eventStr := string(event)

	exportCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	// Use ingest token client if configured; admin token fallback is not allowed for export.
	exportRef := ingestTokenRef(hsm.Spec.LogScaleExport.IngestTokenSecretRef, hsm)
	if exportRef == nil {
		r.Log.Error(fmt.Errorf("ingestTokenSecretRef is required when logScaleExport is enabled"), "export skipped", "probe_type", probeType)
		return
	}
	if client == nil {
		r.Log.Error(fmt.Errorf("admin client is nil, cannot derive export client config"), "export skipped", "probe_type", probeType)
		return
	}
	exportClient, err := r.getIngestTokenClient(exportCtx, hsm, exportRef, client, "export")
	if err != nil {
		// The managed token's Secret is written seconds after the token is created; until then
		// the export repository is not at fault, so the circuit breaker does not count it.
		if waitingForManagedToken(hsm, hsm.Spec.LogScaleExport.IngestTokenSecretRef, err) {
			r.Log.Info("export skipped, waiting for the managed ingest token Secret", "secret", exportRef.Name, "probe_type", probeType)
			return
		}
		r.Log.Info("export event failed (fire-and-forget)", "error", fmt.Errorf("resolving export ingest token: %w", err), "probe_type", probeType)
		r.trackExportFailure(hsm)
		return
	}

	exportRepository := repositoryOrDefault(hsm.Spec.LogScaleExport.RepositoryName, hsm)
	if hsm.Spec.ManagedRepository && exportRepository == managedObjectName(hsm) && hsm.Status.ManagedRepositoryCreated != exportRepository {
		r.Log.Info("export skipped, waiting for the managed repository", "repository", exportRepository, "probe_type", probeType)
		return
	}
	if err := r.HumioClient.IngestSyntheticEvent(exportCtx, exportClient, exportRepository, eventStr, reconcileID); err != nil {
		r.Log.Info("export event failed (fire-and-forget)", "error", err, "probe_type", probeType)
		r.trackExportFailure(hsm)
		return
	}
	r.Log.Info("export event succeeded", "probe_type", probeType, "success", e.success)
	r.trackExportSuccess(hsm)
}
