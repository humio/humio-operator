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
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	cmapi "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	humioapi "github.com/humio/humio-operator/internal/api"
	"github.com/humio/humio-operator/internal/api/humiographql"
	"github.com/humio/humio-operator/internal/helpers"
	"github.com/humio/humio-operator/internal/humio"
	"github.com/humio/humio-operator/internal/kubernetes"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// HumioClusterReconciler reconciles a HumioCluster object
type HumioClusterReconciler struct {
	client.Client
	CommonConfig
	BaseLogger  logr.Logger
	Log         logr.Logger
	HumioClient humio.Client
	Namespace   string
	Recorder    record.EventRecorder

	// stalenessCounters tracks consecutive shadow read failures
	stalenessCounters *stalenessCounter

	lastEviction sync.Map
}

type ctxHumioClusterPoolFunc func(context.Context, *humiov1alpha1.HumioCluster, *HumioNodePool) error
type ctxHumioClusterFunc func(context.Context, *humiov1alpha1.HumioCluster) error

const (
	// MaximumMinReadyRequeue The maximum requeue time to set for the MinReadySeconds functionality - this is to avoid a scenario where we
	// requeue for hours into the future.
	MaximumMinReadyRequeue = time.Second * 300

	// waitingOnPodsMessage is the message that is populated as the message in the cluster status when waiting on pods
	waitingOnPodsMessage = "waiting for pods to become ready"

	humioVersionMinimumForReliableDownscaling = "1.173.0"

	fieldManagerOperatorManagedName = "humio-operator"

	// expireAfterRequeueFloor is the minimum requeue interval after an expireAfter deletion.
	expireAfterRequeueFloor = 30 * time.Second

	// expireAfterSkip* are the reason label values for ExpireAfterSkipsTotal.
	expireAfterSkipOnDeleteStrategy  = "on_delete_strategy"
	expireAfterSkipClusterNotRunning = "cluster_not_running"
	expireAfterSkipMinReadyThrottle  = "min_ready_throttle"
	expireAfterSkipWaitingOnPods     = "waiting_on_pods"
)

// +kubebuilder:rbac:groups=core.humio.com,resources=humioclusters,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=core.humio.com,resources=humioclusters/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=core.humio.com,resources=humioclusters/finalizers,verbs=update
// +kubebuilder:rbac:groups=core.humio.com,resources=humionodepools,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=core.humio.com,resources=humionodepools/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=core.humio.com,resources=humionodepools/scale,verbs=get;update;patch
// +kubebuilder:rbac:groups=core.humio.com,resources=humiodependencychecks,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=core.humio.com,resources=humiodependencychecks/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=core.humio.com,resources=humiodependencychecks/finalizers,verbs=update
// +kubebuilder:rbac:groups=core,resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups=core,resources=pods,verbs=create;delete;get;list;patch;update;watch
// +kubebuilder:rbac:groups=core,resources=pods/exec,verbs=create;delete;get;list;patch;update;watch
// +kubebuilder:rbac:groups=core,resources=services,verbs=create;delete;get;list;patch;update;watch
// +kubebuilder:rbac:groups=core,resources=services/finalizers,verbs=create;delete;get;list;patch;update;watch
// +kubebuilder:rbac:groups=core,resources=endpoints,verbs=create;delete;get;list;patch;update;watch
// +kubebuilder:rbac:groups=core,resources=persistentvolumes,verbs=create;delete;get;list;patch;update;watch
// +kubebuilder:rbac:groups=core,resources=persistentvolumeclaims,verbs=create;delete;get;list;patch;update;watch
// +kubebuilder:rbac:groups=core,resources=events,verbs=create;delete;get;list;patch;update;watch
// +kubebuilder:rbac:groups=core,resources=configmaps,verbs=create;delete;get;list;patch;update;watch
// +kubebuilder:rbac:groups=core,resources=secrets,verbs=create;delete;get;list;patch;update;watch
// +kubebuilder:rbac:groups=core,resources=serviceaccounts,verbs=create;delete;get;list;patch;update;watch
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterrolebindings,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups=networking.k8s.io,resources=ingresses,verbs=create;delete;get;list;patch;update;watch
// +kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=create;delete;get;list;patch;update;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// nolint:gocyclo
func (r *HumioClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	// when running tests, ignore resources that are not in the correct namespace
	if r.Namespace != "" {
		if r.Namespace != req.Namespace {
			return reconcile.Result{}, nil
		}
	}

	r.Log = r.BaseLogger.WithValues(
		"Request.Namespace", req.Namespace,
		"Request.Name", req.Name,
		"Request.Type", helpers.GetTypeName(r),
		"Reconcile.ID", kubernetes.RandomString(),
	)
	r.Log.Info("Reconciling HumioCluster")

	// Fetch the HumioCluster
	hc := &humiov1alpha1.HumioCluster{}
	if err := r.Get(ctx, req.NamespacedName, hc); err != nil {
		if k8serrors.IsNotFound(err) {
			// Request object not found, could have been deleted after reconcile request.
			// Owned objects are automatically garbage collected. For additional cleanup logic use finalizers.
			// Return and don't requeue
			return reconcile.Result{}, nil
		}
		// Error reading the object - requeue the request.
		return reconcile.Result{}, err
	}

	r.Log = r.Log.WithValues("Request.UID", hc.UID)
	humioNodePools := getHumioNodePoolManagers(hc)
	emptyResult := reconcile.Result{}

	// update status with observed generation
	// TODO: Look into refactoring of the use of "defer func's" to update HumioCluster.Status.
	//       Right now we use StatusWriter to update the status multiple times, and rely on RetryOnConflict to retry
	//       on conflicts which they'll be on many of the status updates.
	//       We should be able to bundle all the options together and do a single update using StatusWriter.
	//       Bundling options in a single StatusWriter.Update() should help reduce the number of conflicts.
	defer func(ctx context.Context, hc *humiov1alpha1.HumioCluster) {
		_, _ = r.updateStatus(ctx, r.Status(), hc, statusOptions().
			withObservedGeneration(hc.GetGeneration()))
	}(ctx, hc)

	duplicateEnvVars := findDuplicateEnvVars(hc.Spec.EnvironmentVariables)
	if len(duplicateEnvVars) > 0 {
		errorMsg := GetDuplicateEnvVarsErrorMessage(duplicateEnvVars)
		r.Log.Error(fmt.Errorf("%s", errorMsg), "Found duplicate environment variables")

		return r.updateStatus(ctx, r.Status(), hc, statusOptions().
			withMessage(errorMsg).
			withState(humiov1alpha1.HumioClusterStateConfigError))
	}

	// validate details in HumioCluster resource is valid
	if result, err := r.verifyHumioClusterConfigurationIsValid(ctx, hc, humioNodePools); result != emptyResult || err != nil {
		return result, err
	}

	// if the state is not set yet, we know config is valid and mark it as Running
	if hc.Status.State == "" {
		err := r.setState(ctx, humiov1alpha1.HumioClusterStateRunning, hc)
		if err != nil {
			return reconcile.Result{}, r.logErrorAndReturn(err, "unable to set cluster state")
		}
	}

	// create HumioBootstrapToken and block until we have a hashed bootstrap token
	if result, err := r.ensureHumioClusterBootstrapToken(ctx, hc); result != emptyResult || err != nil {
		if err != nil {
			_, _ = r.updateStatus(ctx, r.Status(), hc, statusOptions().
				withMessage(err.Error()).
				withState(humiov1alpha1.HumioClusterStateConfigError))
		}
		return result, err
	}

	// update status with pods and nodeCount based on podStatusList
	defer func(ctx context.Context, hc *humiov1alpha1.HumioCluster) {
		opts := statusOptions()
		podStatusList, err := r.getPodStatusList(ctx, hc, humioNodePools.Filter(NodePoolFilterHasNode))
		if err != nil {
			r.Log.Error(err, "unable to get pod status list")
		}
		_, _ = r.updateStatus(ctx, r.Status(), hc, opts.
			withPods(podStatusList).
			withNodeCount(len(podStatusList)).
			withHumioNodeCounts(r.humioNodeCountsByPool(ctx, hc, humioNodePools)))
	}(ctx, hc)

	// remove unused node pool status entries
	// TODO: This should be moved to cleanupUnusedResources, but nodePoolAllowsMaintenanceOperations fails
	//       to indicate there's a node pool status in maintenance if the node pool is no longer configured
	//       by the user. When nodePoolAllowsMaintenanceOperations is updated to properly indicate something
	//       marked as under maintenance, even if no longer a node pool specified by the user, then we should
	//       move this to cleanupUnusedResources.
	if ok, idx := r.hasNoUnusedNodePoolStatus(hc, &humioNodePools); !ok {
		r.cleanupUnusedNodePoolStatus(hc, idx)
		if result, err := r.updateStatus(ctx, r.Status(), hc, statusOptions().
			withNodePoolStatusList(hc.Status.NodePoolStatus)); err != nil {
			return result, r.logErrorAndReturn(err, "unable to set cluster state")
		}
	}

	// Arm eviction-protection PDBs before pod deletion so voluntary evictions are
	// blocked throughout the maintenance window. No-op when the feature is disabled.
	if err := r.reconcileEvictionProtectionPDBsAddOnly(ctx, hc, humioNodePools); err != nil {
		return r.updateStatus(ctx, r.Status(), hc, statusOptions().
			withMessage(err.Error()))
	}

	// ensure pods that does not run the desired version or config gets deleted and update state accordingly
	// NodePoolFilterIsConfigured excludes the phantom default pool (nodeCount=nil, no autoscaling)
	// which would otherwise fail constructPodAttachments and block reconciliation for all pools.
	for _, pool := range humioNodePools.Filter(NodePoolFilterIsConfigured) {
		if r.nodePoolAllowsMaintenanceOperations(hc, pool, humioNodePools.Items) {
			result, err := r.ensureMismatchedPodsAreDeleted(ctx, hc, pool)
			if result != emptyResult || err != nil {
				return result, err
			}
		}
	}

	// Release eviction-protection PDBs after pod deletion so voluntary evictions
	// resume only once the operator has finished the current wave of pod work.
	if err := r.reconcileEvictionProtectionPDBsRemove(ctx, hc, humioNodePools); err != nil {
		return r.updateStatus(ctx, r.Status(), hc, statusOptions().
			withMessage(err.Error()))
	}

	// Fetch pods once for use by both shadow CR cleanup and orphan detection
	humioPodList := &corev1.PodList{}
	if err := r.List(ctx, humioPodList,
		client.InNamespace(hc.Namespace),
		client.MatchingLabels(kubernetes.LabelsForHumio(hc.Name)),
	); err != nil {
		r.Log.Error(err, "failed to list pods")
		return reconcile.Result{}, err
	}
	humioPods := humioPodList.Items

	// create various k8s objects, e.g. Issuer, Certificate, ConfigMap, Ingress, Service, ServiceAccount, ClusterRole, ClusterRoleBinding
	for _, fun := range []ctxHumioClusterFunc{
		r.ensureValidCASecret,
		r.ensureValidCAIssuer,
		r.ensureHumioClusterCACertBundle,
		r.ensureHumioClusterKeystoreSecret,
		r.ensureNoIngressesIfIngressNotEnabled, // TODO: cleanupUnusedResources seems like a better place for this
		r.ensureIngress,
		func(ctx context.Context, hc *humiov1alpha1.HumioCluster) error {
			defer func() {
				if rec := recover(); rec != nil {
					r.Log.Error(fmt.Errorf("panic in shadow node pool sync: %v", rec), "recovered from panic in ensureNodePoolResources", "component", "shadow-node-pool-sync")
				}
			}()
			return r.ensureNodePoolResources(ctx, hc, humioPods)
		},
	} {
		if err := fun(ctx, hc); err != nil {
			return r.updateStatus(ctx, r.Status(), hc, statusOptions().
				withMessage(err.Error()))
		}
	}
	for _, pool := range humioNodePools.Filter(NodePoolFilterHasNode) {
		for _, fun := range []ctxHumioClusterPoolFunc{
			r.ensureService,
			r.ensurePoolHeadlessService,
			r.ensureHumioPodPermissions,
			r.ensureInitContainerPermissions,
			r.ensureHumioNodeCertificates,
			r.ensureExtraKafkaConfigsConfigMap,
			r.logExtraKafkaConfigsDeprecationInfo,
			r.ensureViewGroupPermissionsConfigMap,
			r.ensureRolePermissionsConfigMap,
			r.reconcileSinglePDB,
			r.ensureDependencyCheckResources,
		} {
			if err := fun(ctx, hc, pool); err != nil {
				return r.updateStatus(ctx, r.Status(), hc, statusOptions().
					withMessage(err.Error()))
			}
		}
	}

	// update annotations on ServiceAccount object and trigger pod restart if annotations were changed
	for _, pool := range humioNodePools.Filter(NodePoolFilterHasNode) {
		if issueRestart, err := r.ensureHumioServiceAccountAnnotations(ctx, pool); err != nil || issueRestart {
			desiredPodRevision := pool.GetDesiredPodRevision()
			if issueRestart {
				// TODO: Code seems to only try to save the updated pod revision in the same reconcile as the annotations on the ServiceAccount was updated.
				//       We should ensure that even if we don't store it in the current reconcile, we'll still properly detect it next time and retry storing this updated pod revision.
				//       Looks like a candidate for storing a ServiceAccount annotation hash in node pool status, similar to pod hash, bootstrap token hash, etc.
				//       as this way we'd both store the updated hash *and* the updated pod revision in the same k8sClient.Update() API call.
				desiredPodRevision++
			}
			_, err = r.updateStatus(ctx, r.Status(), hc, statusOptions().
				withNodePoolState(hc.Status.State, pool.GetNodePoolName(), desiredPodRevision, pool.GetDesiredPodHash(), pool.GetDesiredBootstrapTokenHash(), ""))
			if err != nil {
				return reconcile.Result{}, err
			}
			return reconcile.Result{Requeue: true}, nil //nolint:staticcheck // SA1019: Requeue is deprecated; migration to RequeueAfter tracked as follow-up
		}
	}

	// create pvcs if needed
	for _, pool := range humioNodePools.Filter(NodePoolFilterHasNode) {
		if err := r.ensurePersistentVolumeClaimsExist(ctx, hc, pool); err != nil {
			opts := statusOptions()
			if hc.Status.State != humiov1alpha1.HumioClusterStateRestarting && hc.Status.State != humiov1alpha1.HumioClusterStateUpgrading {
				opts.withNodePoolState(humiov1alpha1.HumioClusterStatePending, pool.GetNodePoolName(), pool.GetDesiredPodRevision(), pool.GetDesiredPodHash(), pool.GetDesiredBootstrapTokenHash(), pool.GetZoneUnderMaintenance())
			}
			return r.updateStatus(ctx, r.Status(), hc, opts.
				withMessage(err.Error()))
		}
	}

	// create pods if needed
	for _, pool := range humioNodePools.Filter(NodePoolFilterHasNode) {
		if r.nodePoolAllowsMaintenanceOperations(hc, pool, humioNodePools.Items) {
			if result, err := r.ensurePodsExist(ctx, hc, pool); result != emptyResult || err != nil {
				if err != nil {
					_, _ = r.updateStatus(ctx, r.Status(), hc, statusOptions().
						withMessage(err.Error()))
				}
				return result, err
			}
		}
	}

	// ensure pods that have exceeded their expireAfter duration are deleted
	var minRequeue time.Duration
	var firstExpireErr error
	for _, pool := range humioNodePools.Filter(NodePoolFilterIsConfigured) {
		if !r.nodePoolAllowsMaintenanceOperations(hc, pool, humioNodePools.Items) {
			continue
		}
		result, err := r.ensureExpiredPodsAreDeleted(ctx, hc, pool)
		if err != nil && firstExpireErr == nil {
			firstExpireErr = err
		}
		if result.RequeueAfter > 0 && (minRequeue == 0 || result.RequeueAfter < minRequeue) {
			minRequeue = result.RequeueAfter
		}
	}
	if firstExpireErr != nil {
		return reconcile.Result{}, firstExpireErr
	}

	// remove pods from configured pools scaled to zero
	//
	// Do not use Filter(NodePoolFilterHasNode) here. It excludes a pool scaled to zero, so that pool
	// would stay full. NodePoolFilterIsConfigured leaves out only the default pool that exists when
	// the spec sets neither nodeCount nor autoscaling.
	//
	// WARNING: Nothing in this loop may write HumioCluster status. Do not call updateStatus on error,
	// and do not gate the loop by nodePoolAllowsMaintenanceOperations. Both would tie scale-down to
	// other pools or restart the empty-pool reconcile storm.
	//
	// Neither call reads the flag. Removal follows the CRs: with the flag off, existing CRs stay and
	// still own the removal of their nodes (see poolIsCRManaged). Gating on the flag would stop a pool
	// that holds CRs from ever scaling down.
	for _, pool := range humioNodePools.Filter(NodePoolFilterIsConfigured) {
		if result, err := r.ensureSurplusHumioNodesDeleted(ctx, hc, pool); result != emptyResult || err != nil {
			return result, err
		}
		if result, err := r.ensureEmptyNodePoolHasNoPods(ctx, pool); result != emptyResult || err != nil {
			return result, err
		}
	}

	// patch the pods with managedFields
	for _, pool := range humioNodePools.Filter(NodePoolFilterHasNode) {
		if r.nodePoolAllowsMaintenanceOperations(hc, pool, humioNodePools.Items) {
			if result, err := r.ensurePodsPatchedWithManagedFields(ctx, pool); result != emptyResult || err != nil {
				if err != nil {
					_, _ = r.updateStatus(ctx, r.Status(), hc, statusOptions().
						withMessage(err.Error()))
				}
				return result, err
			}
		}
	}

	// wait for pods to start up
	for _, pool := range humioNodePools.Filter(NodePoolFilterHasNode) {
		if podsReady, err := r.nodePoolPodsReady(ctx, hc, pool); !podsReady || err != nil {
			msg := waitingOnPodsMessage
			if err != nil {
				msg = err.Error()
			}
			return r.updateStatus(ctx, r.Status(), hc, statusOptions().
				withState(hc.Status.State).
				withMessage(msg))
		}
	}

	// wait for license and admin token
	if len(r.currentlyConfiguredNodePoolsInMaintenance(hc, humioNodePools.Filter(NodePoolFilterHasNode))) == 0 {
		if result, err := r.ensureLicenseAndAdminToken(ctx, hc, req); result != emptyResult || err != nil {
			if err != nil {
				_, _ = r.updateStatus(ctx, r.Status(), hc, statusOptions().
					withMessage(r.logErrorAndReturn(err, "unable to ensure license is installed and admin token is created").Error()))
			}
			// Usually if we fail to get the license, that means the cluster is not up. So wait a bit longer than usual to retry
			return reconcile.Result{RequeueAfter: time.Second * 15}, nil
		}
	}

	// construct humioClient configured with the admin token
	cluster, err := helpers.NewCluster(ctx, r, hc.Name, "", hc.Namespace, helpers.UseCertManager(), true, false)
	if err != nil || cluster == nil || cluster.Config() == nil {
		return r.updateStatus(ctx, r.Status(), hc, statusOptions().
			withMessage(r.logErrorAndReturn(err, "unable to obtain humio client config").Error()).
			withState(humiov1alpha1.HumioClusterStateConfigError))
	}
	humioHttpClient := r.HumioClient.GetHumioHttpClient(cluster.Config(), req)

	// update status with version
	defer func(ctx context.Context, humioClient humio.Client, hc *humiov1alpha1.HumioCluster) {
		opts := statusOptions()
		if hc.Status.State == humiov1alpha1.HumioClusterStateRunning {
			status, err := humioClient.Status(ctx, humioHttpClient)
			if err != nil {
				r.Log.Error(err, "unable to get cluster status")
				return
			}
			_, _ = r.updateStatus(ctx, r.Status(), hc, opts.withVersion(status.Version))
		}
	}(ctx, r.HumioClient, hc)

	// downscale cluster if needed
	// Feature is only available for LogScale versions >= v1.173.0
	for _, pool := range humioNodePools.Filter(NodePoolFilterIsConfigured) {
		// Check if downscaling feature flag is enabled
		if pool.IsDownscalingFeatureEnabled() && r.nodePoolAllowsMaintenanceOperations(hc, pool, humioNodePools.Items) {
			if result, err := r.processDownscaling(ctx, hc, pool, req); result != emptyResult || err != nil {
				if err != nil {
					_, _ = r.updateStatus(ctx, r.Status(), hc, statusOptions().
						withMessage(err.Error()))
				}
				return result, err
			}
		}
	}

	// Orphan detection (runs after normal spec-driven downscaling)
	clusterHumioNodes, err := kubernetes.ListHumioNodes(ctx, r, hc.Namespace, kubernetes.LabelsForHumio(hc.Name))
	if err != nil {
		return reconcile.Result{}, r.logErrorAndReturn(err, "failed to list HumioNodes")
	}
	orphanedPools := detectOrphanedPools(hc, humioPods, clusterHumioNodes...)

	// Record newly detected orphans in status for durable tracking
	statusChanged := mergeOrphanedPoolsIntoStatus(hc, orphanedPools)

	if len(orphanedPools) > 0 {
		if statusChanged {
			r.Log.Info("orphan pool detection", "count", len(orphanedPools), "pools", orphanedPools)
		}
		for _, orphanedPoolName := range orphanedPools {
			descriptor, err := buildEphemeralDescriptor(hc, orphanedPoolName)
			if err != nil {
				r.Log.Error(err, "ephemeral descriptor validation failed, skipping pool", "pool", orphanedPoolName)
				continue
			}

			r.emptyOrphanedPool(ctx, hc, descriptor, req)
		}
	}

	// Pools in status but no longer detected = all pods gone, ready for resource cleanup
	readyPools := poolsReadyForCleanup(hc.Status.OrphanedNodePools, orphanedPools)
	for _, poolName := range readyPools {
		if hc.Spec.OperatorFeatureFlags.EnableOrphanedResourceCleanup {
			r.Log.Info("cleaning up resources for orphaned pool", "pool", poolName, "cluster", hc.Name)
			if err := r.cleanupOrphanedPoolResources(ctx, hc, poolName); err != nil {
				r.Log.Error(err, "orphaned pool resource cleanup failed, will retry next reconcile", "pool", poolName)
				continue
			}
			removePoolFromStatus(hc, poolName)
			statusChanged = true
		} else {
			r.Log.Info("orphaned pool resources may exist but cleanup is disabled (set featureFlags.enableOrphanedResourceCleanup=true to enable)", "pool", poolName, "cluster", hc.Name)
		}
	}

	// Set or clear condition based on remaining orphans and pending cleanup
	conditionChanged := r.setOrphanPoolCondition(hc, orphanedPools, humioPods, readyPools)

	if statusChanged || conditionChanged {
		if err := r.Client.Status().Update(ctx, hc); err != nil {
			return reconcile.Result{}, r.logErrorAndReturn(err, "failed to update status with orphan pool state")
		}
	}

	// clean up various k8s objects we no longer need
	if result, err := r.cleanupUnusedResources(ctx, hc, humioNodePools); result != emptyResult || err != nil {
		return result, err
	}

	// manage telemetry resources (both collection and export)
	if result, err := r.ensureTelemetryResources(ctx, hc); result != emptyResult || err != nil {
		if err != nil {
			r.Log.Error(err, "Failed to manage telemetry resources")
			// Don't fail the entire reconcile for telemetry issues, just log and continue
		}
		// If result is not empty, it means we need to requeue for telemetry management
		if result != emptyResult {
			return result, nil
		}
	}

	r.Log.Info("done reconciling")
	if minRequeue > MaximumMinReadyRequeue {
		minRequeue = MaximumMinReadyRequeue
	}
	if minRequeue > 0 {
		return reconcile.Result{RequeueAfter: minRequeue}, nil
	}
	return r.updateStatus(
		ctx,
		r.Status(),
		hc,
		statusOptions().
			withState(hc.Status.State).
			withRequeuePeriod(r.RequeuePeriod).
			withMessage(""))
}

// SetupWithManager sets up the controller with the Manager.
func (r *HumioClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// Initialize staleness counter
	r.stalenessCounters = &stalenessCounter{counts: make(map[string]int)}
	r.Recorder = mgr.GetEventRecorderFor("humiocluster-controller") //nolint:staticcheck // SA1019: GetEventRecorderFor is deprecated; migration to GetEventRecorder tracked as follow-up

	return ctrl.NewControllerManagedBy(mgr).
		For(&humiov1alpha1.HumioCluster{}).
		Named("humiocluster").
		Owns(&corev1.Pod{}).
		Owns(&corev1.Secret{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.ServiceAccount{}).
		Owns(&corev1.PersistentVolumeClaim{}).
		Owns(&corev1.ConfigMap{}).
		Owns(&policyv1.PodDisruptionBudget{}).
		Owns(&networkingv1.Ingress{}).
		Owns(&humiov1alpha1.HumioDependencyCheck{}).
		Owns(&humiov1alpha1.HumioNodePool{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		// Do not add GenerationChangedPredicate here. The batch gate waits for a joining record to turn
		// Active, and a status update from this watch is the only thing that wakes it. The predicate
		// would also drop annotation updates, such as a HumioNode clearing its replacement request.
		Owns(&humiov1alpha1.HumioNode{}).
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(
			r.findClustersReferencingConfigMap,
		), builder.WithPredicates(configMapDataChangedPredicate())).
		Complete(r)
}

// ensureDependencyCheckResources creates, updates, and garbage-collects HumioDependencyCheck CRs for a node pool.
func (r *HumioClusterReconciler) ensureDependencyCheckResources(ctx context.Context, hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool) error {
	clusterName := hc.Name
	namespace := hc.Namespace
	poolName := hnp.GetRawNodePoolName()

	matchingLabels := kubernetes.LabelsForHumioDependencyCheck(clusterName)

	existingChecks, err := kubernetes.ListHumioDependencyChecks(ctx, r, namespace, matchingLabels)
	if err != nil {
		return fmt.Errorf("failed to list HumioDependencyChecks: %w", err)
	}

	// Filter existing checks to only this pool
	var poolChecks []humiov1alpha1.HumioDependencyCheck
	for _, hdc := range existingChecks {
		if hdc.Spec.NodePoolName == poolName {
			poolChecks = append(poolChecks, hdc)
		}
	}

	// If dependency checking is disabled, delete all owned CRs for this pool
	if !hnp.DependencyCheckEnabled() {
		for idx := range poolChecks {
			r.Log.Info(fmt.Sprintf("Deleting stale HumioDependencyCheck %s (dependency checking disabled)", poolChecks[idx].Name))
			if err := r.Delete(ctx, &poolChecks[idx]); err != nil && !k8serrors.IsNotFound(err) {
				return fmt.Errorf("failed to delete HumioDependencyCheck %s: %w", poolChecks[idx].Name, err)
			}
		}
		return nil
	}

	depConfig := hnp.GetDependencyCheckConfig()

	// Warn about invalid exclude entries
	if invalidExcludes := ValidateExcludeList(depConfig.Exclude); len(invalidExcludes) > 0 {
		r.Log.Info(fmt.Sprintf("DependencyCheck config contains invalid exclude values %v (valid: kafka, s3, gcs)", invalidExcludes))
	}

	// Resolve envVarSourceData so discovery sees env vars from Secrets/ConfigMaps
	envVarSourceData, _, err := getEnvVarSource(ctx, r.Client, hnp)
	if err != nil {
		return fmt.Errorf("failed to get envVarSource for dependency check discovery: %w", err)
	}

	// Auto-discover checks using the same logic as env var builder
	discovered := discoverDependencyChecks(hnp.GetEnvironmentVariables(), envVarSourceData, depConfig.Exclude)

	// Build set of desired check types
	desiredTypes := make(map[string]discoveredCheck)
	for _, d := range discovered {
		desiredTypes[d.checkType] = d
	}

	// Build set of existing check types
	existingTypes := make(map[string]*humiov1alpha1.HumioDependencyCheck)
	for idx := range poolChecks {
		existingTypes[poolChecks[idx].Spec.CheckType] = &poolChecks[idx]
	}

	// Create missing CRs
	for checkType, dc := range desiredTypes {
		if _, exists := existingTypes[checkType]; exists {
			continue
		}

		hdcName := kubernetes.DependencyCheckName(clusterName, poolName, checkType)
		hdc := kubernetes.ConstructHumioDependencyCheck(clusterName, namespace, poolName, checkType)

		if err := controllerutil.SetControllerReference(hc, hdc, r.Scheme()); err != nil {
			return fmt.Errorf("failed to set controller reference on HumioDependencyCheck %s: %w", hdcName, err)
		}

		r.Log.Info(fmt.Sprintf("Creating HumioDependencyCheck %s (type=%s, pool=%s)", hdcName, checkType, poolName))
		if err := r.Create(ctx, hdc); err != nil {
			if k8serrors.IsAlreadyExists(err) {
				continue
			}
			return fmt.Errorf("failed to create HumioDependencyCheck %s: %w", hdcName, err)
		}

		// Update status
		hdc.Status.DiscoverySource = "auto"
		hdc.Status.ConfiguredEnvVars = dc.envVars
		hdc.Status.Conditions = []metav1.Condition{
			{
				Type:               humiov1alpha1.DependencyCheckConditionTypeConfigured,
				Status:             metav1.ConditionTrue,
				LastTransitionTime: metav1.Now(),
				Reason:             humiov1alpha1.DependencyCheckReasonConfigured,
				Message:            fmt.Sprintf("Auto-discovered %s dependency check", checkType),
			},
		}
		if err := r.Status().Update(ctx, hdc); err != nil {
			r.Log.Error(err, fmt.Sprintf("failed to update status for HumioDependencyCheck %s", hdcName))
		}
	}

	// Delete stale CRs (check type no longer discovered or now excluded)
	for checkType, hdc := range existingTypes {
		if _, desired := desiredTypes[checkType]; !desired {
			r.Log.Info(fmt.Sprintf("Deleting stale HumioDependencyCheck %s (check type %s no longer discovered)", hdc.Name, checkType))
			if err := r.Delete(ctx, hdc); err != nil && !k8serrors.IsNotFound(err) {
				return fmt.Errorf("failed to delete HumioDependencyCheck %s: %w", hdc.Name, err)
			}
		}
	}

	return nil
}

// findClustersReferencingConfigMap returns reconcile requests for all HumioClusters that reference the given ConfigMap via imageSource.configMapRef.
func (r *HumioClusterReconciler) findClustersReferencingConfigMap(ctx context.Context, obj client.Object) []reconcile.Request {
	// ConfigMaps owned by a HumioCluster are already handled by Owns(), skip them.
	for _, ref := range obj.GetOwnerReferences() {
		if ref.Kind == "HumioCluster" {
			return nil
		}
	}

	clusterList := &humiov1alpha1.HumioClusterList{}
	if err := r.List(ctx, clusterList, client.InNamespace(obj.GetNamespace())); err != nil {
		r.Log.Error(err, "failed to list HumioCluster instances while handling ConfigMap change",
			"configMapName", obj.GetName(), "namespace", obj.GetNamespace())
		return nil
	}

	var requests []reconcile.Request
	for _, cluster := range clusterList.Items {
		if referencesConfigMap(&cluster, obj.GetName()) {
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      cluster.Name,
					Namespace: cluster.Namespace,
				},
			})
		}
	}
	return requests
}

// referencesConfigMap checks whether a HumioCluster references the named ConfigMap via imageSource.configMapRef at the top-level spec or in any node pool.
func referencesConfigMap(cluster *humiov1alpha1.HumioCluster, configMapName string) bool {
	if cluster.Spec.ImageSource != nil &&
		cluster.Spec.ImageSource.ConfigMapRef != nil &&
		cluster.Spec.ImageSource.ConfigMapRef.Name == configMapName {
		return true
	}
	for _, np := range cluster.Spec.NodePools {
		if np.ImageSource != nil &&
			np.ImageSource.ConfigMapRef != nil &&
			np.ImageSource.ConfigMapRef.Name == configMapName {
			return true
		}
	}
	return false
}

// configMapDataChangedPredicate returns a predicate that only passes through Update events where the ConfigMap .Data has actually changed.
// This avoids unnecessary reconciliations from metadata-only changes.
func configMapDataChangedPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return false },
		DeleteFunc:  func(e event.DeleteEvent) bool { return false },
		GenericFunc: func(e event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldCM, ok := e.ObjectOld.(*corev1.ConfigMap)
			if !ok {
				return false
			}
			newCM, ok := e.ObjectNew.(*corev1.ConfigMap)
			if !ok {
				return false
			}
			return !equality.Semantic.DeepEqual(oldCM.Data, newCM.Data)
		},
	}
}

func (r *HumioClusterReconciler) nodePoolPodsReady(ctx context.Context, hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool) (bool, error) {
	foundPodList, err := kubernetes.ListPods(ctx, r, hnp.GetNamespace(), hnp.GetNodePoolLabels())
	if err != nil {
		return false, r.logErrorAndReturn(err, "failed to list pods")
	}
	podsStatus, err := r.getPodsStatus(ctx, hc, hnp, foundPodList)
	if err != nil {
		return false, r.logErrorAndReturn(err, "failed to get pod status")
	}
	if podsStatus.waitingOnPods() {
		r.Log.Info("waiting on pods, refusing to continue with reconciliation until all pods are ready")
		r.Log.Info(fmt.Sprintf("cluster state is %s. waitingOnPods=%v, "+
			"revisionsInSync=%v, podRevisions=%v, podDeletionTimestampSet=%v, podNames=%v, expectedRunningPods=%v, "+
			"podsReady=%v, podsNotReady=%v",
			hc.Status.State, podsStatus.waitingOnPods(), podsStatus.podRevisionCountMatchesNodeCountAndAllPodsHaveRevision(hnp.GetDesiredPodRevision()),
			podsStatus.podRevisions, podsStatus.podDeletionTimestampSet, podsStatus.podNames,
			podsStatus.nodeCount, podsStatus.readyCount, podsStatus.notReadyCount))
		return false, nil
	}
	return true, nil
}

// nodePoolAllowsMaintenanceOperations fetches which node pools that are still defined, that are marked as in
// maintenance, and returns true if hnp is present in that list.
func (r *HumioClusterReconciler) nodePoolAllowsMaintenanceOperations(hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool, hnps []*HumioNodePool) bool {
	poolsInMaintenance := r.currentlyConfiguredNodePoolsInMaintenance(hc, hnps)
	if len(poolsInMaintenance) == 0 {
		return true
	}
	for _, poolInMaintenance := range poolsInMaintenance {
		if hnp.GetNodePoolName() == poolInMaintenance.GetNodePoolName() {
			return true
		}
	}
	return false
}

// currentlyConfiguredNodePoolsInMaintenance loops through the desired node pools, and returns all node pools with state not Running
func (r *HumioClusterReconciler) currentlyConfiguredNodePoolsInMaintenance(hc *humiov1alpha1.HumioCluster, hnps []*HumioNodePool) []*HumioNodePool {
	var poolsInMaintenance []*HumioNodePool
	for _, pool := range hnps {
		for _, poolStatus := range hc.Status.NodePoolStatus {
			if poolStatus.Name == pool.GetNodePoolName() && poolStatus.State != humiov1alpha1.HumioClusterStateRunning {
				poolsInMaintenance = append(poolsInMaintenance, pool)
			}
		}
	}
	return poolsInMaintenance
}

func (r *HumioClusterReconciler) cleanupUnusedNodePoolStatus(hc *humiov1alpha1.HumioCluster, idx int) {
	r.Log.Info(fmt.Sprintf("removing node pool %s from node pool status list", hc.Status.NodePoolStatus[idx].Name))
	hc.Status.NodePoolStatus = append(hc.Status.NodePoolStatus[:idx], hc.Status.NodePoolStatus[idx+1:]...)
}

// hasNoUnusedNodePoolStatus reports whether every status entry belongs to a configured node pool,
// and the index of the first entry that does not.
//
// WARNING: Test whether the pool is configured, not its node count. Stripping the entry of a pool
// scaled to 0 makes NewHumioNodeManagerFromHumioCluster read revision 0 and an empty hash. The code
// then adds the entry again at revision 1 in every reconcile, and the wrong revision deletes the
// live pods.
//
// A configured pool keeps its entry whatever its node count. ensureEmptyNodePoolHasNoPods empties
// such a pool, or processDownscaling when the downscaling feature is on. A missing entry reads as a new
// pool, so the next pass writes status again and the reconcile repeats with no end.
func (r *HumioClusterReconciler) hasNoUnusedNodePoolStatus(hc *humiov1alpha1.HumioCluster, hnps *HumioNodePoolList) (bool, int) {
	for idx, poolStatus := range hc.Status.NodePoolStatus {
		var validPool bool
		for _, pool := range hnps.Items {
			if poolStatus.Name == pool.GetNodePoolName() && NodePoolFilterIsConfigured(pool) {
				validPool = true
			}
		}
		if !validPool {
			r.Log.Info(fmt.Sprintf("node pool %s is not valid", poolStatus.Name))
			return false, idx
		}
	}
	return true, 0
}

func (r *HumioClusterReconciler) ensureHumioClusterBootstrapToken(ctx context.Context, hc *humiov1alpha1.HumioCluster) (reconcile.Result, error) {
	r.Log.Info("ensuring humiobootstraptoken")
	hbtList, err := kubernetes.ListHumioBootstrapTokens(ctx, r.Client, hc.GetNamespace(), kubernetes.LabelsForHumioBootstrapToken(hc.GetName()))
	if err != nil {
		return reconcile.Result{}, r.logErrorAndReturn(err, "could not list HumioBootstrapToken")
	}
	if len(hbtList) > 0 {
		r.Log.Info("humiobootstraptoken already exists, checking if HumioBootstrapTokenReconciler populated it")
		if hbtList[0].Status.State == humiov1alpha1.HumioBootstrapTokenStateReady {
			return reconcile.Result{}, nil
		}
		r.Log.Info("secret not populated yet, waiting on HumioBootstrapTokenReconciler")
		return reconcile.Result{RequeueAfter: 5 * time.Second}, nil
	}

	// Check if bootstrap token auto-creation is disabled
	if !bootstrapTokenAutoCreateOrDefault(hc) {
		r.Log.Info("spec.bootstrapToken.autoCreate is false but no bootstrap token found, setting ConfigError state")
		return reconcile.Result{RequeueAfter: 5 * time.Second}, fmt.Errorf("spec.bootstrapToken.autoCreate is false but no bootstrap token found which references cluster %s", hc.Name)
	}

	hbt := kubernetes.ConstructHumioBootstrapToken(hc.GetName(), hc.GetNamespace())
	if err := controllerutil.SetControllerReference(hc, hbt, r.Scheme()); err != nil {
		return reconcile.Result{}, r.logErrorAndReturn(err, "could not set controller reference")
	}
	r.Log.Info(fmt.Sprintf("creating humiobootstraptoken %s", hbt.Name))
	err = r.Create(ctx, hbt)
	if err != nil {
		return reconcile.Result{}, r.logErrorAndReturn(err, "could not create bootstrap token resource")
	}

	return reconcile.Result{Requeue: true}, nil //nolint:staticcheck // SA1019: Requeue is deprecated; migration to RequeueAfter tracked as follow-up
}

func (r *HumioClusterReconciler) validateInitialPodSpec(hnp *HumioNodePool) error {
	if _, err := ConstructPod(hnp, "", &podAttachments{}); err != nil {
		return r.logErrorAndReturn(err, "failed to validate pod spec")
	}
	return nil
}

func (r *HumioClusterReconciler) validateNodeCount(hc *humiov1alpha1.HumioCluster, hnps []*HumioNodePool) error {
	totalNodeCount := 0
	for _, pool := range hnps {
		// Exclude phantom default pool — it has no user intent and its zero count
		// would artificially lower the total below the replication factor threshold.
		if !NodePoolFilterIsConfigured(pool) {
			continue
		}
		totalNodeCount += pool.GetNodeCount()
	}

	if totalNodeCount < NewHumioNodeManagerFromHumioCluster(hc).GetTargetReplicationFactor() {
		return r.logErrorAndReturn(fmt.Errorf("nodeCount is too low"), "node count must be equal to or greater than the target replication factor")
	}
	return nil
}

// ensureExtraKafkaConfigsConfigMap creates a configmap containing configs specified in extraKafkaConfigs which will be mounted
// into the Humio container and pointed to by Humio's configuration option EXTRA_KAFKA_CONFIGS_FILE
func (r *HumioClusterReconciler) ensureExtraKafkaConfigsConfigMap(ctx context.Context, hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool) error {
	// Skip ConfigMap creation for LogScale 1.225.0+ or when no config provided
	if !hnp.ShouldUseExtraKafkaConfigsFile() {
		return nil
	}

	extraKafkaConfigsConfigMapData := hnp.GetExtraKafkaConfigs()

	desiredConfigMap := kubernetes.ConstructExtraKafkaConfigsConfigMap(
		hnp.GetExtraKafkaConfigsConfigMapName(),
		ExtraKafkaPropertiesFilename,
		extraKafkaConfigsConfigMapData,
		hnp.GetClusterName(),
		hnp.GetNamespace(),
	)
	if err := controllerutil.SetControllerReference(hc, &desiredConfigMap, r.Scheme()); err != nil {
		return r.logErrorAndReturn(err, "could not set controller reference")
	}

	existingConfigMap, err := kubernetes.GetConfigMap(ctx, r, hnp.GetExtraKafkaConfigsConfigMapName(), hnp.GetNamespace())
	if err != nil {
		if k8serrors.IsNotFound(err) {
			r.Log.Info(fmt.Sprintf("creating configMap: %s", desiredConfigMap.Name))
			if err = r.Create(ctx, &desiredConfigMap); err != nil {
				return r.logErrorAndReturn(err, "unable to create extra kafka configs configmap")
			}
			r.Log.Info(fmt.Sprintf("successfully created extra kafka configs configmap name %s", desiredConfigMap.Name))
			humioClusterPrometheusMetrics.Counters.ConfigMapsCreated.Inc()
			return nil
		}
		return r.logErrorAndReturn(err, "unable to fetch extra kafka configs configmap")
	}

	if !equality.Semantic.DeepEqual(existingConfigMap.Data, desiredConfigMap.Data) {
		existingConfigMap.Data = desiredConfigMap.Data
		if updateErr := r.Update(ctx, &existingConfigMap); updateErr != nil {
			return fmt.Errorf("unable to update extra kafka configs configmap: %w", updateErr)
		}
	}

	return nil
}

// logExtraKafkaConfigsDeprecationInfo logs deprecation warnings and information about EXTRA_KAFKA_CONFIGS_FILE usage
func (r *HumioClusterReconciler) logExtraKafkaConfigsDeprecationInfo(ctx context.Context, hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool) error {
	if hnp.GetExtraKafkaConfigs() == "" {
		return nil
	}

	humioVersion := HumioVersionFromString(hnp.GetImage())

	// For 1.225.0+, validation already happened and would have errored in validateExtraKafkaConfigs
	// So this only logs for 1.173.0 - 1.224.x range
	if ok, _ := humioVersion.AtLeast(HumioVersionExtraKafkaConfigsDeprecated); ok {
		// Don't log if >= 1.225.0, since validateExtraKafkaConfigs would have already errored
		if ok225, _ := humioVersion.AtLeast(HumioVersionExtraKafkaConfigsRemoved); !ok225 {
			r.Log.Info("EXTRA_KAFKA_CONFIGS_FILE is deprecated, consider migrating to individual Kafka environment variables",
				"cluster", hc.Name,
				"version", humioVersion.SemVer().String(),
				"removal_version", "1.225.0")
		}
	}

	return nil
}

// setImageFromSource will check if imageSource is defined and if it is, it will update spec.Image with the image value
func (r *HumioClusterReconciler) setImageFromSource(ctx context.Context, hnp *HumioNodePool) error {
	if err := applyImageSource(ctx, r, hnp); err != nil {
		r.Log.Error(err, "failed to set imageFromSource")
		return err
	}
	return nil
}

// applyImageSource sets the pool's image from its imageSource ConfigMap, when the pool has one. It
// changes only the in-memory pool. Every reconciler that builds a pod from a pool must call it first.
// A pod built without it gets the wrong image, HumioCluster sees a pod that does not match, and the
// pod is replaced again and again.
func applyImageSource(ctx context.Context, c client.Client, hnp *HumioNodePool) error {
	source := hnp.GetImageSource()
	if source == nil {
		return nil
	}
	configMap, err := kubernetes.GetConfigMap(ctx, c, source.ConfigMapRef.Name, hnp.GetNamespace())
	if err != nil {
		return fmt.Errorf("failed to set imageFromSource: %w", err)
	}
	imageValue, ok := configMap.Data[source.ConfigMapRef.Key]
	if !ok {
		return fmt.Errorf("imageSource was set but key %s was not found for configmap %s in namespace %s",
			source.ConfigMapRef.Key, source.ConfigMapRef.Name, hnp.GetNamespace())
	}
	hnp.SetImage(imageValue)
	return nil
}

// ensureViewGroupPermissionsConfigMap creates a configmap containing configs specified in viewGroupPermissions which will be mounted
// into the Humio container and used by Humio's configuration option READ_GROUP_PERMISSIONS_FROM_FILE
func (r *HumioClusterReconciler) ensureViewGroupPermissionsConfigMap(ctx context.Context, hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool) error {
	viewGroupPermissionsConfigMapData := hnp.GetViewGroupPermissions()
	if viewGroupPermissionsConfigMapData == "" {
		return nil
	}

	desiredConfigMap := kubernetes.ConstructViewGroupPermissionsConfigMap(
		hnp.GetViewGroupPermissionsConfigMapName(),
		ViewGroupPermissionsFilename,
		viewGroupPermissionsConfigMapData,
		hc.Name,
		hc.Namespace,
	)
	if err := controllerutil.SetControllerReference(hc, &desiredConfigMap, r.Scheme()); err != nil {
		return r.logErrorAndReturn(err, "could not set controller reference")
	}

	existingConfigMap, err := kubernetes.GetConfigMap(ctx, r, hnp.GetViewGroupPermissionsConfigMapName(), hc.Namespace)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			r.Log.Info(fmt.Sprintf("creating configMap: %s", desiredConfigMap.Name))
			if err = r.Create(ctx, &desiredConfigMap); err != nil {
				return r.logErrorAndReturn(err, "unable to create view group permissions configmap")
			}
			r.Log.Info(fmt.Sprintf("successfully created view group permissions configmap name %s", desiredConfigMap.Name))
			humioClusterPrometheusMetrics.Counters.ConfigMapsCreated.Inc()
			return nil
		}
		return fmt.Errorf("unable to fetch view group permissions configmap: %w", err)
	}

	if !equality.Semantic.DeepEqual(existingConfigMap.Data, desiredConfigMap.Data) {
		existingConfigMap.Data = desiredConfigMap.Data
		if updateErr := r.Update(ctx, &existingConfigMap); updateErr != nil {
			return fmt.Errorf("unable to update view group permissions configmap: %w", updateErr)
		}
	}

	return nil
}

// ensureRolePermissionsConfigMap creates a configmap containing configs specified in rolePermissions which will be mounted
// into the Humio container and used by Humio's configuration option READ_GROUP_PERMISSIONS_FROM_FILE
func (r *HumioClusterReconciler) ensureRolePermissionsConfigMap(ctx context.Context, hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool) error {
	rolePermissionsConfigMapData := hnp.GetRolePermissions()
	if rolePermissionsConfigMapData == "" {
		return nil
	}

	desiredConfigMap := kubernetes.ConstructRolePermissionsConfigMap(
		hnp.GetRolePermissionsConfigMapName(),
		RolePermissionsFilename,
		rolePermissionsConfigMapData,
		hc.Name,
		hc.Namespace,
	)
	if err := controllerutil.SetControllerReference(hc, &desiredConfigMap, r.Scheme()); err != nil {
		return r.logErrorAndReturn(err, "could not set controller reference")
	}

	existingConfigMap, err := kubernetes.GetConfigMap(ctx, r, hnp.GetRolePermissionsConfigMapName(), hc.Namespace)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			r.Log.Info(fmt.Sprintf("creating configMap: %s", desiredConfigMap.Name))
			if createErr := r.Create(ctx, &desiredConfigMap); createErr != nil {
				return r.logErrorAndReturn(createErr, "unable to create role permissions configmap")
			}
			r.Log.Info(fmt.Sprintf("successfully created role permissions configmap name %s", desiredConfigMap.Name))
			humioClusterPrometheusMetrics.Counters.ConfigMapsCreated.Inc()
			return nil
		}
		return fmt.Errorf("unable to fetch role permissions configmap: %w", err)
	}

	if !equality.Semantic.DeepEqual(existingConfigMap.Data, desiredConfigMap.Data) {
		existingConfigMap.Data = desiredConfigMap.Data
		if updateErr := r.Update(ctx, &existingConfigMap); updateErr != nil {
			return fmt.Errorf("unable to update role permissions configmap: %w", updateErr)
		}
	}

	return nil
}

// Ensure ingress objects are deleted if ingress is disabled.
func (r *HumioClusterReconciler) ensureNoIngressesIfIngressNotEnabled(ctx context.Context, hc *humiov1alpha1.HumioCluster) error {
	if hc.Spec.Ingress.Enabled {
		return nil
	}

	foundIngressList, err := kubernetes.ListIngresses(ctx, r, hc.Namespace, kubernetes.MatchingLabelsForHumio(hc.Name))
	if err != nil {
		return r.logErrorAndReturn(err, "could not list ingress")
	}
	// if we do not have any ingress objects we have nothing to clean up
	if len(foundIngressList) == 0 {
		return nil
	}

	for idx, ingress := range foundIngressList {
		// only consider ingresses not already being deleted
		if ingress.DeletionTimestamp == nil {
			r.Log.Info(fmt.Sprintf("deleting ingress with name %s", ingress.Name))
			if err = r.Delete(ctx, &foundIngressList[idx]); err != nil {
				return r.logErrorAndReturn(err, "could not delete ingress")
			}
		}
	}
	return nil
}

func (r *HumioClusterReconciler) ensureIngress(ctx context.Context, hc *humiov1alpha1.HumioCluster) error {
	if !hc.Spec.Ingress.Enabled {
		return nil
	}
	if len(hc.Spec.NodePools) > 0 {
		return fmt.Errorf("ingress only supported if pods belong to HumioCluster.Spec.NodeCount")
	}
	if len(hc.Spec.Ingress.Controller) == 0 {
		return r.logErrorAndReturn(fmt.Errorf("ingress enabled but no controller specified"), "could not ensure ingress")
	}

	switch hc.Spec.Ingress.Controller {
	case "nginx":
		if err := r.ensureNginxIngress(ctx, hc); err != nil {
			return r.logErrorAndReturn(err, "could not ensure nginx ingress")
		}
	default:
		return r.logErrorAndReturn(fmt.Errorf("ingress controller '%s' not supported", hc.Spec.Ingress.Controller), "could not ensure ingress")
	}

	return nil
}

func (r *HumioClusterReconciler) getHumioHostnames(ctx context.Context, hc *humiov1alpha1.HumioCluster) (string, string, error) {
	var hostname string
	var esHostname string

	if hc.Spec.Hostname != "" {
		hostname = hc.Spec.Hostname
	}
	if hc.Spec.ESHostname != "" {
		esHostname = hc.Spec.ESHostname
	}

	if hc.Spec.HostnameSource.SecretKeyRef != nil {
		if hostname != "" {
			return "", "", fmt.Errorf("conflicting fields: both hostname and hostnameSource.secretKeyRef are defined")
		}

		hostnameSecret, err := kubernetes.GetSecret(ctx, r, hc.Spec.HostnameSource.SecretKeyRef.Name, hc.Namespace)
		if err != nil {
			if k8serrors.IsNotFound(err) {
				return "", "", fmt.Errorf("hostnameSource.secretKeyRef was set but no secret exists by name %s in namespace %s", hc.Spec.HostnameSource.SecretKeyRef.Name, hc.Namespace)

			}
			return "", "", fmt.Errorf("unable to get secret with name %s in namespace %s", hc.Spec.HostnameSource.SecretKeyRef.Name, hc.Namespace)
		}
		if _, ok := hostnameSecret.Data[hc.Spec.HostnameSource.SecretKeyRef.Key]; !ok {
			return "", "", fmt.Errorf("hostnameSource.secretKeyRef was found but it does not contain the key %s", hc.Spec.HostnameSource.SecretKeyRef.Key)
		}
		hostname = string(hostnameSecret.Data[hc.Spec.HostnameSource.SecretKeyRef.Key])

	}
	if hc.Spec.ESHostnameSource.SecretKeyRef != nil {
		if esHostname != "" {
			return "", "", fmt.Errorf("conflicting fields: both esHostname and esHostnameSource.secretKeyRef are defined")
		}

		esHostnameSecret, err := kubernetes.GetSecret(ctx, r, hc.Spec.ESHostnameSource.SecretKeyRef.Name, hc.Namespace)
		if err != nil {
			if k8serrors.IsNotFound(err) {
				return "", "", fmt.Errorf("esHostnameSource.secretKeyRef was set but no secret exists by name %s in namespace %s", hc.Spec.ESHostnameSource.SecretKeyRef.Name, hc.Namespace)

			}
			return "", "", fmt.Errorf("unable to get secret with name %s in namespace %s", hc.Spec.ESHostnameSource.SecretKeyRef.Name, hc.Namespace)
		}
		if _, ok := esHostnameSecret.Data[hc.Spec.ESHostnameSource.SecretKeyRef.Key]; !ok {
			return "", "", fmt.Errorf("esHostnameSource.secretKeyRef was found but it does not contain the key %s", hc.Spec.ESHostnameSource.SecretKeyRef.Key)
		}
		esHostname = string(esHostnameSecret.Data[hc.Spec.ESHostnameSource.SecretKeyRef.Key])
	}

	if hostname == "" && esHostname == "" {
		return "", "", fmt.Errorf("one of the following must be set to enable ingress: hostname, esHostname, " +
			"hostnameSource, esHostnameSource")
	}

	return hostname, esHostname, nil
}

// ensureNginxIngress creates the necessary ingress objects to expose the Humio cluster
// through NGINX ingress controller (https://kubernetes.github.io/ingress-nginx/).
func (r *HumioClusterReconciler) ensureNginxIngress(ctx context.Context, hc *humiov1alpha1.HumioCluster) error {
	r.Log.Info("ensuring ingress")

	hostname, esHostname, err := r.getHumioHostnames(ctx, hc)
	if err != nil {
		return r.logErrorAndReturn(err, "could not get hostnames for ingress resources")
	}

	// Due to ingress-ingress relying on ingress object annotations to enable/disable/adjust certain features we create multiple ingress objects.
	ingresses := []*networkingv1.Ingress{
		ConstructGeneralIngress(hc, hostname),
		ConstructStreamingQueryIngress(hc, hostname),
		ConstructIngestIngress(hc, hostname),
		ConstructESIngestIngress(hc, esHostname),
	}
	for _, desiredIngress := range ingresses {
		// After constructing ingress objects, the rule's host attribute should be set to that which is defined in
		// the humiocluster spec. If the rule host is not set, then it means the hostname or esHostname was not set in
		// the spec, so we do not create the ingress resource
		var createIngress bool
		for _, rule := range desiredIngress.Spec.Rules {
			if rule.Host != "" {
				createIngress = true
			}
		}

		existingIngress, err := kubernetes.GetIngress(ctx, r, desiredIngress.Name, hc.Namespace)
		if err != nil {
			if k8serrors.IsNotFound(err) {
				if err := controllerutil.SetControllerReference(hc, desiredIngress, r.Scheme()); err != nil {
					return r.logErrorAndReturn(err, "could not set controller reference")
				}
				if createIngress {
					r.Log.Info(fmt.Sprintf("creating ingress: %s", desiredIngress.Name))
					err = r.Create(ctx, desiredIngress)
					if err != nil {
						return r.logErrorAndReturn(err, "unable to create ingress")
					}
					r.Log.Info(fmt.Sprintf("successfully created ingress with name %s", desiredIngress.Name))
					humioClusterPrometheusMetrics.Counters.IngressesCreated.Inc()
				}
				continue
			}
		}

		if !createIngress {
			r.Log.Info(fmt.Sprintf("hostname not defined for ingress object, deleting ingress object with name %s", existingIngress.Name))
			err = r.Delete(ctx, existingIngress)
			if err != nil {
				return r.logErrorAndReturn(err, "unable to delete ingress object")
			}
			r.Log.Info(fmt.Sprintf("successfully deleted ingress %+#v", desiredIngress))
			continue
		}

		if !r.ingressesMatch(existingIngress, desiredIngress) {
			r.Log.Info(fmt.Sprintf("ingress object already exists, there is a difference between expected vs existing, updating ingress object with name %s", desiredIngress.Name))
			existingIngress.Annotations = desiredIngress.Annotations
			existingIngress.Labels = desiredIngress.Labels
			existingIngress.Spec = desiredIngress.Spec
			err = r.Update(ctx, existingIngress)
			if err != nil {
				return r.logErrorAndReturn(err, "could not update ingress")
			}
		}
	}
	return nil
}

func (r *HumioClusterReconciler) ensureHumioPodPermissions(ctx context.Context, hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool) error {
	// Do not manage these resources if the HumioServiceAccountName is supplied. This implies the service account is managed
	// outside of the operator
	if hnp.HumioServiceAccountIsSetByUser() {
		return nil
	}

	r.Log.Info("ensuring pod permissions")
	if err := r.ensureServiceAccountExists(ctx, hc, hnp, hnp.GetHumioServiceAccountName(), hnp.GetHumioServiceAccountAnnotations()); err != nil {
		return r.logErrorAndReturn(err, "unable to ensure humio service account exists")
	}

	return nil
}

func (r *HumioClusterReconciler) ensureInitContainerPermissions(ctx context.Context, hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool) error {
	if hnp.InitContainerDisabled() {
		return nil
	}

	// Only add the service account secret if the initServiceAccountName is supplied. This implies the service account,
	// cluster role and cluster role binding are managed outside of the operator, so we skip the remaining tasks.
	if hnp.InitServiceAccountIsSetByUser() {
		// We do not want to attach the init service account to the humio pod. Instead, only the init container should use this
		// service account. To do this, we can attach the service account directly to the init container as per
		// https://github.com/kubernetes/kubernetes/issues/66020#issuecomment-590413238
		if err := r.ensureServiceAccountSecretExists(ctx, hc, hnp, hnp.GetInitServiceAccountSecretName(), hnp.GetInitServiceAccountName()); err != nil {
			return r.logErrorAndReturn(err, "unable to ensure init service account secret exists for HumioCluster")
		}
		return nil
	}

	// The service account is used by the init container attached to the humio pods to get the availability zone
	// from the node on which the pod is scheduled. We cannot pre determine the zone from the controller because we cannot
	// assume that the nodes are running. Additionally, if we pre allocate the zones to the humio pods, we would be required
	// to have an autoscaling group per zone.

	if err := r.ensureServiceAccountExists(ctx, hc, hnp, hnp.GetInitServiceAccountName(), map[string]string{}); err != nil {
		return r.logErrorAndReturn(err, "unable to ensure init service account exists")
	}

	// We do not want to attach the init service account to the humio pod. Instead, only the init container should use this
	// service account. To do this, we can attach the service account directly to the init container as per
	// https://github.com/kubernetes/kubernetes/issues/66020#issuecomment-590413238
	if err := r.ensureServiceAccountSecretExists(ctx, hc, hnp, hnp.GetInitServiceAccountSecretName(), hnp.GetInitServiceAccountName()); err != nil {
		return r.logErrorAndReturn(err, "unable to ensure init service account secret exists for HumioCluster")
	}

	// This should be namespaced by the name, e.g. clustername-namespace-name
	// Required until https://github.com/kubernetes/kubernetes/issues/40610 is fixed

	if err := r.ensureInitClusterRole(ctx, hnp); err != nil {
		return r.logErrorAndReturn(err, "unable to ensure init cluster role exists")
	}

	// This should be namespaced by the name, e.g. clustername-namespace-name
	// Required until https://github.com/kubernetes/kubernetes/issues/40610 is fixed
	if err := r.ensureInitClusterRoleBinding(ctx, hnp); err != nil {
		return r.logErrorAndReturn(err, "unable to ensure init cluster role binding exists")
	}

	return nil
}

// Ensure the CA Issuer is valid/ready
func (r *HumioClusterReconciler) ensureValidCAIssuer(ctx context.Context, hc *humiov1alpha1.HumioCluster) error {
	if !helpers.TLSEnabled(hc) {
		return nil
	}

	r.Log.Info("checking for an existing valid CA Issuer")
	validCAIssuer, err := validCAIssuer(ctx, r, hc.Namespace, hc.Name)
	if err != nil && !k8serrors.IsNotFound(err) {
		return r.logErrorAndReturn(err, "could not validate CA Issuer")
	}
	if validCAIssuer {
		r.Log.Info("found valid CA Issuer")
		return nil
	}

	var existingCAIssuer cmapi.Issuer
	if err = r.Get(ctx, types.NamespacedName{
		Namespace: hc.Namespace,
		Name:      hc.Name,
	}, &existingCAIssuer); err != nil {
		if k8serrors.IsNotFound(err) {
			caIssuer := constructCAIssuer(hc)
			if err := controllerutil.SetControllerReference(hc, &caIssuer, r.Scheme()); err != nil {
				return r.logErrorAndReturn(err, "could not set controller reference")
			}
			// should only create it if it doesn't exist
			r.Log.Info(fmt.Sprintf("creating CA Issuer: %s", caIssuer.Name))
			if err = r.Create(ctx, &caIssuer); err != nil {
				return r.logErrorAndReturn(err, "could not create CA Issuer")
			}
			return nil
		}
		return r.logErrorAndReturn(err, "ccould not get CA Issuer")
	}

	return nil
}

// Ensure we have a valid CA certificate to configure intra-cluster communication.
// Because generating the CA can take a while, we do this before we start tearing down mismatching pods
func (r *HumioClusterReconciler) ensureValidCASecret(ctx context.Context, hc *humiov1alpha1.HumioCluster) error {
	if !helpers.TLSEnabled(hc) {
		return nil
	}

	r.Log.Info("checking for an existing CA secret")
	caSecretIsValid, err := validCASecret(ctx, r, hc.Namespace, getCASecretName(hc))
	if caSecretIsValid {
		r.Log.Info("found valid CA secret, nothing more to do")
		return nil
	}
	// CA secret is not valid, return if user specified their own custom CA secret
	if useExistingCA(hc) {
		return r.logErrorAndReturn(fmt.Errorf("configured to use existing CA secret, but the CA secret is invalid or got error when validating, err=%v", err), "specified CA secret invalid")
	}
	// CA secret is not valid, and should generate our own if it is not already present
	if !k8serrors.IsNotFound(err) {
		// Got error that was not due to the k8s secret not existing
		return r.logErrorAndReturn(err, "could not validate CA secret")
	}

	r.Log.Info("generating new CA certificate")
	ca, err := GenerateCACertificate()
	if err != nil {
		return r.logErrorAndReturn(err, "could not generate new CA certificate")
	}

	r.Log.Info("persisting new CA certificate")
	caSecretData := map[string][]byte{
		corev1.TLSCertKey:       ca.Certificate,
		corev1.TLSPrivateKeyKey: ca.Key,
	}
	caSecret := kubernetes.ConstructSecret(hc.Name, hc.Namespace, getCASecretName(hc), caSecretData, nil, nil)
	if err := controllerutil.SetControllerReference(hc, caSecret, r.Scheme()); err != nil {
		return r.logErrorAndReturn(err, "could not set controller reference")
	}
	r.Log.Info(fmt.Sprintf("creating CA secret: %s", caSecret.Name))
	err = r.Create(ctx, caSecret)
	if err != nil {
		return r.logErrorAndReturn(err, "could not create secret with CA")
	}

	return nil
}

func (r *HumioClusterReconciler) ensureHumioClusterKeystoreSecret(ctx context.Context, hc *humiov1alpha1.HumioCluster) error {
	if !helpers.TLSEnabled(hc) {
		return nil
	}

	existingSecret := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{
		Namespace: hc.Namespace,
		Name:      fmt.Sprintf("%s-keystore-passphrase", hc.Name),
	}, existingSecret); err != nil {
		if k8serrors.IsNotFound(err) {
			randomPass := kubernetes.RandomString()
			secretData := map[string][]byte{
				PassphraseFieldName: []byte(randomPass), // TODO: do we need separate passwords for different aspects?
			}
			secret := kubernetes.ConstructSecret(hc.Name, hc.Namespace, fmt.Sprintf("%s-keystore-passphrase", hc.Name), secretData, nil, nil)
			if err := controllerutil.SetControllerReference(hc, secret, r.Scheme()); err != nil {
				return r.logErrorAndReturn(err, "could not set controller reference")
			}
			r.Log.Info(fmt.Sprintf("creating secret: %s", secret.Name))
			if err := r.Create(ctx, secret); err != nil {
				return r.logErrorAndReturn(err, "could not create secret")
			}
			return nil
		} else {
			return r.logErrorAndReturn(err, "could not get secret")
		}
	}

	return nil
}

// Ensure we have a k8s secret holding the ca.crt
// This can be used in reverse proxies talking to Humio.
func (r *HumioClusterReconciler) ensureHumioClusterCACertBundle(ctx context.Context, hc *humiov1alpha1.HumioCluster) error {
	if !helpers.TLSEnabled(hc) {
		return nil
	}

	r.Log.Info("ensuring we have a CA cert bundle")
	existingCertificate := &cmapi.Certificate{}
	err := r.Get(ctx, types.NamespacedName{
		Namespace: hc.Namespace,
		Name:      hc.Name,
	}, existingCertificate)

	if k8serrors.IsNotFound(err) {
		r.Log.Info("CA cert bundle doesn't exist, creating it now")
		cert := constructClusterCACertificateBundle(hc)
		if err := controllerutil.SetControllerReference(hc, &cert, r.Scheme()); err != nil {
			return r.logErrorAndReturn(err, "could not set controller reference")
		}
		r.Log.Info(fmt.Sprintf("creating certificate: %s", cert.Name))
		if err := r.Create(ctx, &cert); err != nil {
			return r.logErrorAndReturn(err, "could not create certificate")
		}
		return nil
	}

	if err != nil {
		return r.logErrorAndReturn(err, "could not get certificate")
	}

	// Verify that the issued secret's CA matches the current CA keypair.
	// A pre-existing secret (e.g. from a previous HumioCluster deployment in the same namespace)
	// may contain a CA that differs from the current CA keypair. If so, delete the stale secret
	// so cert-manager re-issues it with the correct CA.
	if err := r.ensureClusterCertSecretMatchesCA(ctx, hc); err != nil {
		return err
	}

	return nil
}

func (r *HumioClusterReconciler) ensureClusterCertSecretMatchesCA(ctx context.Context, hc *humiov1alpha1.HumioCluster) error {
	caSecret, err := kubernetes.GetSecret(ctx, r, getCASecretName(hc), hc.Namespace)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		return r.logErrorAndReturn(err, "could not get CA keypair secret")
	}

	issuedSecret, err := kubernetes.GetSecret(ctx, r, hc.Name, hc.Namespace)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		return r.logErrorAndReturn(err, "could not get cluster cert secret")
	}

	return r.deleteSecretIfCAMismatch(ctx, caSecret, issuedSecret)
}

// deleteSecretIfCAMismatch compares the CA in a cert-manager issued secret against the current
// CA keypair. If they don't match, the issued secret is deleted so cert-manager re-issues it.
func (r *HumioClusterReconciler) deleteSecretIfCAMismatch(ctx context.Context, caSecret *corev1.Secret, issuedSecret *corev1.Secret) error {
	expectedCA := caSecret.Data["tls.crt"]
	actualCA := issuedSecret.Data["ca.crt"]

	if len(expectedCA) == 0 || len(actualCA) == 0 {
		return nil
	}

	if !bytes.Equal(expectedCA, actualCA) {
		r.Log.Info(fmt.Sprintf("cert secret %s has a CA that does not match the current CA keypair, deleting stale secret so cert-manager re-issues it", issuedSecret.Name))
		if err := r.Delete(ctx, issuedSecret); err != nil {
			return r.logErrorAndReturn(err, fmt.Sprintf("could not delete stale cert secret %s", issuedSecret.Name))
		}
	}

	return nil
}

func (r *HumioClusterReconciler) ensureNodeCertSecretsMatchCA(ctx context.Context, hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool) error {
	caSecret, err := kubernetes.GetSecret(ctx, r, getCASecretName(hc), hc.Namespace)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		return r.logErrorAndReturn(err, "could not get CA keypair secret")
	}

	certificates, err := kubernetes.ListCertificates(ctx, r, hnp.GetNamespace(), hnp.GetNodePoolLabels())
	if err != nil {
		return r.logErrorAndReturn(err, "could not list node certificates")
	}

	for _, cert := range certificates {
		if !strings.HasPrefix(cert.Name, fmt.Sprintf("%s-core", hnp.GetNodePoolName())) {
			continue
		}
		issuedSecret, err := kubernetes.GetSecret(ctx, r, cert.Spec.SecretName, hnp.GetNamespace())
		if err != nil {
			if k8serrors.IsNotFound(err) {
				continue
			}
			return r.logErrorAndReturn(err, fmt.Sprintf("could not get node cert secret %s", cert.Spec.SecretName))
		}
		if err := r.deleteSecretIfCAMismatch(ctx, caSecret, issuedSecret); err != nil {
			return err
		}
	}

	return nil
}

func (r *HumioClusterReconciler) ensureHumioNodeCertificates(ctx context.Context, hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool) error {
	if !hnp.TLSEnabled() {
		return nil
	}

	// Verify existing pod cert secrets have a CA matching the current CA keypair.
	if err := r.ensureNodeCertSecretsMatchCA(ctx, hc, hnp); err != nil {
		return err
	}

	existingNodeCertCount, err := r.updateNodeCertificates(ctx, hc, hnp)
	if err != nil {
		return r.logErrorAndReturn(err, "failed to get node certificate count")
	}
	for i := existingNodeCertCount; i < hnp.GetNodeCount(); i++ {
		certificate := ConstructNodeCertificate(hnp, kubernetes.RandomString())

		certificate.Annotations[CertificateHashAnnotation] = GetDesiredCertHash(hnp)
		r.Log.Info(fmt.Sprintf("creating node TLS certificate with name %s", certificate.Name))
		if err = controllerutil.SetControllerReference(hc, &certificate, r.Scheme()); err != nil {
			return r.logErrorAndReturn(err, "could not set controller reference")
		}
		r.Log.Info(fmt.Sprintf("creating node certificate: %s", certificate.Name))
		if err = r.Create(ctx, &certificate); err != nil {
			return r.logErrorAndReturn(err, "could create node certificate")
		}

		if err = r.waitForNewNodeCertificate(ctx, hc, hnp, existingNodeCertCount+1); err != nil {
			return r.logErrorAndReturn(err, "new node certificate not ready as expected")
		}
	}
	return nil
}

func (r *HumioClusterReconciler) ensureInitClusterRole(ctx context.Context, hnp *HumioNodePool) error {
	clusterRoleName := hnp.GetInitClusterRoleName()
	_, err := kubernetes.GetClusterRole(ctx, r, clusterRoleName)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			clusterRole := kubernetes.ConstructInitClusterRole(clusterRoleName, hnp.GetNodePoolLabels())
			// TODO: We cannot use controllerutil.SetControllerReference() as ClusterRole is cluster-wide and owner is namespaced.
			// We probably need another way to ensure we clean them up. Perhaps we can use finalizers?
			r.Log.Info(fmt.Sprintf("creating cluster role: %s", clusterRole.Name))
			err = r.Create(ctx, clusterRole)
			if err != nil {
				return r.logErrorAndReturn(err, "unable to create init cluster role")
			}
			r.Log.Info(fmt.Sprintf("successfully created init cluster role %s", clusterRoleName))
			humioClusterPrometheusMetrics.Counters.ClusterRolesCreated.Inc()
		}
	}
	return nil
}

func (r *HumioClusterReconciler) ensureInitClusterRoleBinding(ctx context.Context, hnp *HumioNodePool) error {
	clusterRoleBindingName := hnp.GetInitClusterRoleBindingName()
	_, err := kubernetes.GetClusterRoleBinding(ctx, r, clusterRoleBindingName)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			clusterRole := kubernetes.ConstructClusterRoleBinding(
				clusterRoleBindingName,
				hnp.GetInitClusterRoleName(),
				hnp.GetNamespace(),
				hnp.GetInitServiceAccountName(),
				hnp.GetNodePoolLabels(),
			)
			// TODO: We cannot use controllerutil.SetControllerReference() as ClusterRoleBinding is cluster-wide and owner is namespaced.
			// We probably need another way to ensure we clean them up. Perhaps we can use finalizers?
			r.Log.Info(fmt.Sprintf("creating cluster role: %s", clusterRole.Name))
			err = r.Create(ctx, clusterRole)
			if err != nil {
				return r.logErrorAndReturn(err, "unable to create init cluster role binding")
			}
			r.Log.Info(fmt.Sprintf("successfully created init cluster role binding %s", clusterRoleBindingName))
			humioClusterPrometheusMetrics.Counters.ClusterRoleBindingsCreated.Inc()
		}
	}
	return nil
}

// validateUserDefinedServiceAccountsExists confirms that the user-defined service accounts all exist as they should.
// If any of the service account names explicitly set does not exist, or that we get an error, we return an error.
// In case the user does not define any service accounts or that all user-defined service accounts already exists, we return nil.
func (r *HumioClusterReconciler) validateUserDefinedServiceAccountsExists(ctx context.Context, hc *humiov1alpha1.HumioCluster) error {
	if hc.Spec.HumioServiceAccountName != "" {
		_, err := kubernetes.GetServiceAccount(ctx, r, hc.Spec.HumioServiceAccountName, hc.Namespace)
		if err != nil {
			if k8serrors.IsNotFound(err) {
				return r.logErrorAndReturn(err, "not all referenced service accounts exists")
			}
			return r.logErrorAndReturn(err, "could not get service accounts")
		}
	}
	if hc.Spec.InitServiceAccountName != "" {
		_, err := kubernetes.GetServiceAccount(ctx, r, hc.Spec.InitServiceAccountName, hc.Namespace)
		if err != nil {
			if k8serrors.IsNotFound(err) {
				return r.logErrorAndReturn(err, "not all referenced service accounts exists")
			}
			return r.logErrorAndReturn(err, "could not get service accounts")
		}
	}
	return nil
}

func (r *HumioClusterReconciler) ensureServiceAccountExists(ctx context.Context, hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool, serviceAccountName string, serviceAccountAnnotations map[string]string) error {
	serviceAccountExists, err := r.serviceAccountExists(ctx, hnp.GetNamespace(), serviceAccountName)
	if err != nil {
		return r.logErrorAndReturn(err, fmt.Sprintf("could not check existence of service account %q", serviceAccountName))
	}
	if !serviceAccountExists {
		serviceAccount := kubernetes.ConstructServiceAccount(serviceAccountName, hnp.GetNamespace(), serviceAccountAnnotations, hnp.GetNodePoolLabels())
		if err := controllerutil.SetControllerReference(hc, serviceAccount, r.Scheme()); err != nil {
			return r.logErrorAndReturn(err, "could not set controller reference")
		}
		r.Log.Info(fmt.Sprintf("creating service account: %s", serviceAccount.Name))
		err = r.Create(ctx, serviceAccount)
		if err != nil {
			return r.logErrorAndReturn(err, fmt.Sprintf("unable to create service account %s", serviceAccount.Name))
		}
		r.Log.Info(fmt.Sprintf("successfully created service account %s", serviceAccount.Name))
		humioClusterPrometheusMetrics.Counters.ServiceAccountsCreated.Inc()
	}
	return nil
}

func (r *HumioClusterReconciler) ensureServiceAccountSecretExists(ctx context.Context, hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool, serviceAccountSecretName, serviceAccountName string) error {
	serviceAccountExists, err := r.serviceAccountExists(ctx, hnp.GetNamespace(), serviceAccountName)
	if err != nil {
		return r.logErrorAndReturn(err, fmt.Sprintf("could not check existence of service account %q", serviceAccountName))
	}
	if !serviceAccountExists {
		return r.logErrorAndReturn(err, fmt.Sprintf("service account %q must exist before the service account secret can be created", serviceAccountName))
	}

	foundServiceAccountSecretsList, err := kubernetes.ListSecrets(ctx, r, hnp.GetNamespace(), hnp.GetLabelsForSecret(serviceAccountSecretName))
	if err != nil {
		return r.logErrorAndReturn(err, "unable to list secrets")
	}

	if len(foundServiceAccountSecretsList) == 0 {
		secret := kubernetes.ConstructServiceAccountSecret(hnp.GetClusterName(), hnp.GetNamespace(), serviceAccountSecretName, serviceAccountName)
		if err := controllerutil.SetControllerReference(hc, secret, r.Scheme()); err != nil {
			return r.logErrorAndReturn(err, "could not set controller reference")
		}
		r.Log.Info(fmt.Sprintf("creating secret: %s", secret.Name))
		err = r.Create(ctx, secret)
		if err != nil {
			return r.logErrorAndReturn(err, fmt.Sprintf("unable to create service account secret %s", secret.Name))
		}
		// check that we can list the new secret
		// this is to avoid issues where the requeue is faster than kubernetes
		if err := r.waitForNewSecret(ctx, hnp, foundServiceAccountSecretsList, serviceAccountSecretName); err != nil {
			return r.logErrorAndReturn(err, "failed to validate new secret")
		}
		r.Log.Info(fmt.Sprintf("successfully created service account secret %s for service account %s", secret.Name, serviceAccountName))
		humioClusterPrometheusMetrics.Counters.ServiceAccountSecretsCreated.Inc()
	}

	return nil
}

func (r *HumioClusterReconciler) serviceAccountExists(ctx context.Context, namespace, serviceAccountName string) (bool, error) {
	if _, err := kubernetes.GetServiceAccount(ctx, r, serviceAccountName, namespace); err != nil {
		if k8serrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (r *HumioClusterReconciler) isPvcOrphaned(ctx context.Context, hnp *HumioNodePool, hc *humiov1alpha1.HumioCluster, pvc corev1.PersistentVolumeClaim) (bool, error) {
	// first check the pods
	podList, err := kubernetes.ListPods(ctx, r.Client, hnp.GetNamespace(), hnp.GetCommonClusterLabels())
	if err != nil {
		return false, r.logErrorAndReturn(err, "could not list pods")
	}
	if pod, err := findPodForPvc(podList, pvc); err != nil {
		if pod.Spec.NodeName != "" {
			_, err := kubernetes.GetNode(ctx, r.Client, pod.Spec.NodeName)
			if k8serrors.IsNotFound(err) {
				return true, nil
			} else if err != nil {
				return false, r.logErrorAndReturn(err, fmt.Sprintf("could not get node %s", pod.Spec.NodeName))
			} else {
				return false, nil
			}
		}
	}
	// if there is no pod running, check the latest pod status
	for _, podStatus := range hc.Status.PodStatus {
		if podStatus.PvcName == pvc.Name {
			if podStatus.NodeName != "" {
				_, err := kubernetes.GetNode(ctx, r.Client, podStatus.NodeName)
				if k8serrors.IsNotFound(err) {
					return true, nil
				} else if err != nil {
					return false, r.logErrorAndReturn(err, fmt.Sprintf("could not get node %s", podStatus.NodeName))
				}
			}
		}
	}

	return false, nil
}

func (r *HumioClusterReconciler) isPodAttachedToOrphanedPvc(ctx context.Context, hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool, pod corev1.Pod) (bool, error) {
	pvcList, err := pvcListForNodePool(ctx, r.Client, r.Log, hnp)
	if err != nil {
		return false, r.logErrorAndReturn(err, "failed to list pvcs")
	}
	pvc, err := FindPvcForPod(pvcList, pod)
	if err != nil {
		return true, r.logErrorAndReturn(err, "could not find pvc for pod")
	}
	pvcOrphaned, err := r.isPvcOrphaned(ctx, hnp, hc, pvc)
	if err != nil {
		return false, r.logErrorAndReturn(err, "could not check if pvc is orphaned")
	}
	return pvcOrphaned, nil
}

func (r *HumioClusterReconciler) ensureOrphanedPvcsAreDeleted(ctx context.Context, hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool) error {
	if hnp.OkToDeletePvc() {
		r.Log.Info("checking for orphaned pvcs")
		pvcList, err := kubernetes.ListPersistentVolumeClaims(ctx, r.Client, hc.Namespace, hnp.GetNodePoolLabels())
		if err != nil {
			return r.logErrorAndReturn(err, "failed to list pvcs")
		}
		for idx := range pvcList {
			pvcOrphaned, err := r.isPvcOrphaned(ctx, hnp, hc, pvcList[idx])
			if err != nil {
				return r.logErrorAndReturn(err, "could not check if pvc is orphaned")
			}
			if pvcOrphaned {
				if pvcList[idx].DeletionTimestamp == nil {
					r.Log.Info(fmt.Sprintf("node cannot be found for pvc. deleting pvc %s as "+
						"dataVolumePersistentVolumeClaimPolicy is set to %s", pvcList[idx].Name,
						humiov1alpha1.HumioPersistentVolumeReclaimTypeOnNodeDelete))
					err = r.Delete(ctx, &pvcList[idx])
					if err != nil {
						return r.logErrorAndReturn(err, fmt.Sprintf("cloud not delete pvc %s", pvcList[idx].Name))
					}
				}
			}

		}
	}
	return nil
}

func (r *HumioClusterReconciler) ensureLicenseIsValid(ctx context.Context, hc *humiov1alpha1.HumioCluster) error {
	r.Log.Info("ensuring license is valid")

	licenseSecretKeySelector := licenseSecretKeyRefOrDefault(hc)
	if licenseSecretKeySelector == nil {
		return fmt.Errorf("no license secret key selector provided")
	}

	licenseSecret, err := kubernetes.GetSecret(ctx, r, licenseSecretKeySelector.Name, hc.Namespace)
	if err != nil {
		return err
	}
	if _, ok := licenseSecret.Data[licenseSecretKeySelector.Key]; !ok {
		return r.logErrorAndReturn(fmt.Errorf("could not read the license"),
			fmt.Sprintf("key %s does not exist for secret %s", licenseSecretKeySelector.Key, licenseSecretKeySelector.Name))
	}

	licenseStr := string(licenseSecret.Data[licenseSecretKeySelector.Key])
	if _, err = humio.GetLicenseUIDFromLicenseString(licenseStr); err != nil {
		return r.logErrorAndReturn(err,
			"unable to parse license")
	}

	return nil
}

func (r *HumioClusterReconciler) ensureLicenseAndAdminToken(ctx context.Context, hc *humiov1alpha1.HumioCluster, req ctrl.Request) (reconcile.Result, error) {
	r.Log.Info("ensuring license and admin token")

	// Configure a Humio client without an API token which we can use to check the current license on the cluster
	cluster, err := helpers.NewCluster(ctx, r, hc.Name, "", hc.Namespace, helpers.UseCertManager(), false, false)
	if err != nil {
		return reconcile.Result{}, err
	}
	clientWithoutAPIToken := r.HumioClient.GetHumioHttpClient(cluster.Config(), req)

	desiredLicenseString, err := r.getDesiredLicenseString(ctx, hc)
	if err != nil {
		_, _ = r.updateStatus(ctx, r.Status(), hc, statusOptions().
			withMessage(err.Error()).
			withState(humiov1alpha1.HumioClusterStateConfigError))
		return reconcile.Result{}, err
	}

	// Confirm we can parse the license provided in the HumioCluster resource
	desiredLicenseUID, err := humio.GetLicenseUIDFromLicenseString(desiredLicenseString)
	if err != nil {
		_, _ = r.updateStatus(ctx, r.Status(), hc, statusOptions().
			withMessage(err.Error()).
			withState(humiov1alpha1.HumioClusterStateConfigError))
		return reconcile.Result{}, err
	}

	// Fetch details on currently installed license
	licenseUID, licenseExpiry, getErr := r.HumioClient.GetLicenseUIDAndExpiry(ctx, clientWithoutAPIToken, req)
	// Install initial license
	if getErr != nil {
		if errors.As(getErr, &humioapi.EntityNotFound{}) {
			if installErr := r.HumioClient.InstallLicense(ctx, clientWithoutAPIToken, req, desiredLicenseString); installErr != nil {
				return reconcile.Result{}, r.logErrorAndReturn(installErr, "could not install initial license")
			}

			r.Log.Info(fmt.Sprintf("successfully installed initial license: uid=%s expires=%s",
				licenseUID, licenseExpiry.String()))
			return reconcile.Result{Requeue: true}, nil //nolint:staticcheck // SA1019: Requeue is deprecated; migration to RequeueAfter tracked as follow-up
		}
		return ctrl.Result{}, fmt.Errorf("failed to get license: %w", getErr)
	}

	// update status with license details
	defer func(ctx context.Context, hc *humiov1alpha1.HumioCluster) {
		if licenseUID != "" {
			licenseStatus := humiov1alpha1.HumioLicenseStatus{
				Type:       "onprem",
				Expiration: licenseExpiry.String(),
			}
			_, _ = r.updateStatus(ctx, r.Status(), hc, statusOptions().
				withLicense(licenseStatus))
		}
	}(ctx, hc)

	cluster, err = helpers.NewCluster(ctx, r, hc.Name, "", hc.Namespace, helpers.UseCertManager(), false, true)
	if err != nil {
		return reconcile.Result{}, r.logErrorAndReturn(err, "could not authenticate with bootstrap token")
	}

	clientWithBootstrapToken, authErr := r.HumioClient.AuthenticateWithBootstrapToken(ctx, cluster.Config(), req)
	if authErr != nil {
		_, _ = r.updateStatus(ctx, r.Status(), hc, statusOptions().
			withMessage("bootstrap token authentication failed with both Bearer and Basic auth"))
		return reconcile.Result{}, r.logErrorAndReturn(authErr, "bootstrap token authentication failed")
	}

	if err = r.ensurePersonalAPITokenForAdminUser(ctx, clientWithBootstrapToken, req, hc); err != nil {
		return reconcile.Result{}, r.logErrorAndReturn(err, "unable to create permission tokens")
	}

	// Configure a Humio client with an API token which we can use to check the current license on the cluster
	cluster, err = helpers.NewCluster(ctx, r, hc.Name, "", hc.Namespace, helpers.UseCertManager(), true, false)
	if err != nil {
		return reconcile.Result{}, err
	}
	clientWithPersonalAPIToken := r.HumioClient.GetHumioHttpClient(cluster.Config(), req)

	if licenseUID != desiredLicenseUID {
		r.Log.Info(fmt.Sprintf("updating license because of: licenseUID(%s) != desiredLicenseUID(%s)", licenseUID, desiredLicenseUID))
		if err = r.HumioClient.InstallLicense(ctx, clientWithPersonalAPIToken, req, desiredLicenseString); err != nil {
			return reconcile.Result{}, fmt.Errorf("could not install license: %w", err)
		}
		r.Log.Info(fmt.Sprintf("successfully installed license: uid=%s", desiredLicenseUID))
		return reconcile.Result{Requeue: true}, nil //nolint:staticcheck // SA1019: Requeue is deprecated; migration to RequeueAfter tracked as follow-up
	}

	return reconcile.Result{}, nil
}

func (r *HumioClusterReconciler) ensurePersonalAPITokenForAdminUser(ctx context.Context, client *humioapi.Client, req reconcile.Request, hc *humiov1alpha1.HumioCluster) error {
	username := "admin"
	if v := EnvVarValue(mergeEnvVars(hc.Spec.CommonEnvironmentVariables, hc.Spec.EnvironmentVariables), "SINGLE_USER_USERNAME"); v != "" {
		username = v
	}
	r.Log.Info("ensuring permission tokens", "username", username)
	return r.createPersonalAPIToken(ctx, client, req, hc, username)
}

func (r *HumioClusterReconciler) ensureService(ctx context.Context, hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool) error {
	if !hnp.NodePoolServiceEnabled() {
		existingService, err := kubernetes.GetService(ctx, r, hnp.GetNodePoolName(), hnp.GetNamespace())
		if err == nil {
			for _, ws := range hc.Spec.WorkloadServices {
				if workloadTypeServiceName(hc.Name, ws.Name) == existingService.Name {
					return nil
				}
			}
			r.Log.Info(fmt.Sprintf("deleting per-pool service %s (enableNodePoolService=false)", existingService.Name))
			if err = r.Delete(ctx, existingService); err != nil {
				return r.logErrorAndReturn(err, fmt.Sprintf("could not delete per-pool service %s", existingService.Name))
			}
		}
		return nil
	}

	// If a workload service owns this name, skip per-pool service management
	for _, ws := range hc.Spec.WorkloadServices {
		if workloadTypeServiceName(hc.Name, ws.Name) == hnp.GetNodePoolName() {
			return nil
		}
	}

	r.Log.Info("ensuring service")
	existingService, err := kubernetes.GetService(ctx, r, hnp.GetNodePoolName(), hnp.GetNamespace())
	service := ConstructService(hnp)
	if k8serrors.IsNotFound(err) {
		if err := controllerutil.SetControllerReference(hc, service, r.Scheme()); err != nil {
			return r.logErrorAndReturn(err, "could not set controller reference")
		}
		r.Log.Info(fmt.Sprintf("creating service %s of type %s with Humio port %d and ES port %d", service.Name, service.Spec.Type, hnp.GetHumioServicePort(), hnp.GetHumioESServicePort()))
		if err = r.Create(ctx, service); err != nil {
			return r.logErrorAndReturn(err, "unable to create service for HumioCluster")
		}
		return nil
	}

	if servicesMatchTest, err := servicesMatch(existingService, service); !servicesMatchTest || err != nil {
		r.Log.Info(fmt.Sprintf("service %s requires update: %s", existingService.Name, err))
		updateService(existingService, service)
		if err = r.Update(ctx, existingService); err != nil {
			return r.logErrorAndReturn(err, fmt.Sprintf("could not update service %s", service.Name))
		}
	}
	return nil
}

func (r *HumioClusterReconciler) ensurePoolHeadlessService(ctx context.Context, hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool) error {
	if hnp.GetRawNodePoolName() == "" {
		return nil
	}

	serviceName := poolHeadlessServiceName(hnp.GetNodePoolName())

	// If a workload headless service owns this name, skip per-pool headless management
	for _, ws := range hc.Spec.WorkloadServices {
		if workloadTypeHeadlessServiceName(hc.Name, ws.Name) == serviceName {
			return nil
		}
	}

	if !hnp.NodePoolServiceEnabled() {
		existingService, err := kubernetes.GetService(ctx, r, serviceName, hnp.GetNamespace())
		if err == nil {
			r.Log.Info(fmt.Sprintf("deleting per-pool headless service %s (enableNodePoolService=false)", existingService.Name))
			if err = r.Delete(ctx, existingService); err != nil {
				return r.logErrorAndReturn(err, fmt.Sprintf("could not delete per-pool headless service %s", existingService.Name))
			}
		}
		return nil
	}

	r.Log.Info(fmt.Sprintf("ensuring per-pool headless service %s", serviceName))
	existingService, err := kubernetes.GetService(ctx, r, serviceName, hnp.GetNamespace())
	service := constructPoolHeadlessService(hnp)
	if k8serrors.IsNotFound(err) {
		if err := controllerutil.SetControllerReference(hc, service, r.Scheme()); err != nil {
			return r.logErrorAndReturn(err, "could not set controller reference")
		}
		if err = r.Create(ctx, service); err != nil {
			return r.logErrorAndReturn(err, fmt.Sprintf("unable to create per-pool headless service %s", serviceName))
		}
		return nil
	}
	if err != nil {
		return r.logErrorAndReturn(err, fmt.Sprintf("failed to get per-pool headless service %s", serviceName))
	}

	if servicesMatchTest, matchErr := servicesMatch(existingService, service); !servicesMatchTest || matchErr != nil {
		r.Log.Info(fmt.Sprintf("per-pool headless service %s requires update: %s", serviceName, matchErr))
		updateService(existingService, service)
		if err = r.Update(ctx, existingService); err != nil {
			return r.logErrorAndReturn(err, fmt.Sprintf("could not update per-pool headless service %s", serviceName))
		}
	}
	return nil
}

func (r *HumioClusterReconciler) ensureHeadlessServiceExists(ctx context.Context, hc *humiov1alpha1.HumioCluster) error {
	r.Log.Info("ensuring headless service")
	existingService, err := kubernetes.GetService(ctx, r, headlessServiceName(hc.Name), hc.Namespace)
	service := constructHeadlessService(hc)
	if k8serrors.IsNotFound(err) {
		if err := controllerutil.SetControllerReference(hc, service, r.Scheme()); err != nil {
			return r.logErrorAndReturn(err, "could not set controller reference")
		}
		err = r.Create(ctx, service)
		if err != nil {
			return r.logErrorAndReturn(err, "unable to create headless service for HumioCluster")
		}
		return nil
	}
	if servicesMatchTest, err := servicesMatch(existingService, service); !servicesMatchTest || err != nil {
		r.Log.Info(fmt.Sprintf("service %s requires update: %s", existingService.Name, err))
		updateService(existingService, service)
		if err = r.Update(ctx, existingService); err != nil {
			return r.logErrorAndReturn(err, fmt.Sprintf("could not update service %s", service.Name))
		}
	}
	return nil
}

func (r *HumioClusterReconciler) ensureInternalServiceExists(ctx context.Context, hc *humiov1alpha1.HumioCluster) error {
	r.Log.Info("ensuring internal service")
	existingService, err := kubernetes.GetService(ctx, r, internalServiceName(hc.Name), hc.Namespace)
	service := constructInternalService(hc)
	if k8serrors.IsNotFound(err) {
		if err := controllerutil.SetControllerReference(hc, service, r.Scheme()); err != nil {
			return r.logErrorAndReturn(err, "could not set controller reference")
		}
		err = r.Create(ctx, service)
		if err != nil {
			return r.logErrorAndReturn(err, "unable to create internal service for HumioCluster")
		}
		return nil
	}
	if servicesMatchTest, err := servicesMatch(existingService, service); !servicesMatchTest || err != nil {
		r.Log.Info(fmt.Sprintf("service %s requires update: %s", existingService.Name, err))
		updateService(existingService, service)
		if err = r.Update(ctx, existingService); err != nil {
			return r.logErrorAndReturn(err, fmt.Sprintf("could not update service %s", service.Name))
		}
	}
	return nil
}

func (r *HumioClusterReconciler) ensureWorkloadLabels(ctx context.Context, hc *humiov1alpha1.HumioCluster) error {
	if len(hc.Spec.WorkloadServices) == 0 {
		return nil
	}
	hnps := getHumioNodePoolManagers(hc)
	for _, hnp := range hnps.Items {
		if !hnp.workloadServicesEnabled {
			continue
		}
		desiredLabels := make(map[string]string)
		for _, wt := range hnp.GetWorkloadTypes() {
			desiredLabels[kubernetes.WorkloadTypeLabelPrefix+wt] = helpers.TrueStr
		}
		pods, err := kubernetes.ListPods(ctx, r, hnp.GetNamespace(), client.MatchingLabels(hnp.GetNodePoolLabels()))
		if err != nil {
			return fmt.Errorf("list pods for pool %s: %w", hnp.GetNodePoolName(), err)
		}
		for i := range pods {
			pod := &pods[i]
			if !podNeedsWorkloadLabelUpdate(pod, desiredLabels) {
				continue
			}
			patch := client.MergeFrom(pod.DeepCopy())
			if pod.Labels == nil {
				pod.Labels = make(map[string]string)
			}
			for k, v := range desiredLabels {
				pod.Labels[k] = v
			}
			for k := range pod.Labels {
				if len(k) > len(kubernetes.WorkloadTypeLabelPrefix) &&
					k[:len(kubernetes.WorkloadTypeLabelPrefix)] == kubernetes.WorkloadTypeLabelPrefix &&
					desiredLabels[k] == "" {
					delete(pod.Labels, k)
				}
			}
			if err := r.Patch(ctx, pod, patch); err != nil {
				return fmt.Errorf("patch workload labels on pod %s: %w", pod.Name, err)
			}
		}
	}
	return nil
}

func podNeedsWorkloadLabelUpdate(pod *corev1.Pod, desired map[string]string) bool {
	for k, v := range desired {
		if pod.Labels[k] != v {
			return true
		}
	}
	for k := range pod.Labels {
		if len(k) > len(kubernetes.WorkloadTypeLabelPrefix) &&
			k[:len(kubernetes.WorkloadTypeLabelPrefix)] == kubernetes.WorkloadTypeLabelPrefix &&
			desired[k] == "" {
			return true
		}
	}
	return false
}

func (r *HumioClusterReconciler) ensureWorkloadTypeServices(ctx context.Context, hc *humiov1alpha1.HumioCluster) error {
	for _, ws := range hc.Spec.WorkloadServices {
		serviceName := workloadTypeServiceName(hc.Name, ws.Name)
		r.Log.Info(fmt.Sprintf("ensuring workload-type service %s", serviceName))
		existingService, err := kubernetes.GetService(ctx, r, serviceName, hc.Namespace)
		service := constructWorkloadTypeService(hc, ws)
		if k8serrors.IsNotFound(err) {
			if err := controllerutil.SetControllerReference(hc, service, r.Scheme()); err != nil {
				return r.logErrorAndReturn(err, "could not set controller reference")
			}
			if err = r.Create(ctx, service); err != nil {
				return r.logErrorAndReturn(err, fmt.Sprintf("unable to create workload-type service %s", serviceName))
			}
			continue
		}
		if err != nil {
			return r.logErrorAndReturn(err, fmt.Sprintf("failed to get workload-type service %s", serviceName))
		}
		if existingService.Spec.Type != service.Spec.Type {
			r.Log.Info(fmt.Sprintf("workload-type service %s requires delete/recreate due to type change: %s -> %s", serviceName, existingService.Spec.Type, service.Spec.Type))
			if err = r.Delete(ctx, existingService); err != nil {
				return r.logErrorAndReturn(err, fmt.Sprintf("could not delete workload-type service %s for type change", serviceName))
			}
			if err := controllerutil.SetControllerReference(hc, service, r.Scheme()); err != nil {
				return r.logErrorAndReturn(err, "could not set controller reference")
			}
			if err = r.Create(ctx, service); err != nil {
				return r.logErrorAndReturn(err, fmt.Sprintf("unable to recreate workload-type service %s", serviceName))
			}
		} else if servicesMatchTest, matchErr := servicesMatch(existingService, service); !servicesMatchTest || matchErr != nil {
			r.Log.Info(fmt.Sprintf("workload-type service %s requires update: %s", serviceName, matchErr))
			updateService(existingService, service)
			if err = r.Update(ctx, existingService); err != nil {
				return r.logErrorAndReturn(err, fmt.Sprintf("could not update workload-type service %s", serviceName))
			}
		}
	}
	return nil
}

func (r *HumioClusterReconciler) ensureWorkloadTypeHeadlessServices(ctx context.Context, hc *humiov1alpha1.HumioCluster) error {
	for _, ws := range hc.Spec.WorkloadServices {
		serviceName := workloadTypeHeadlessServiceName(hc.Name, ws.Name)
		r.Log.Info(fmt.Sprintf("ensuring workload-type headless service %s", serviceName))
		existingService, err := kubernetes.GetService(ctx, r, serviceName, hc.Namespace)
		service := constructWorkloadTypeHeadlessService(hc, ws)
		if k8serrors.IsNotFound(err) {
			if err := controllerutil.SetControllerReference(hc, service, r.Scheme()); err != nil {
				return r.logErrorAndReturn(err, "could not set controller reference")
			}
			if err = r.Create(ctx, service); err != nil {
				return r.logErrorAndReturn(err, fmt.Sprintf("unable to create workload-type headless service %s", serviceName))
			}
			continue
		}
		if err != nil {
			return r.logErrorAndReturn(err, fmt.Sprintf("failed to get workload-type headless service %s", serviceName))
		}
		if servicesMatchTest, matchErr := servicesMatch(existingService, service); !servicesMatchTest || matchErr != nil {
			r.Log.Info(fmt.Sprintf("workload-type headless service %s requires update: %s", serviceName, matchErr))
			updateService(existingService, service)
			if err = r.Update(ctx, existingService); err != nil {
				return r.logErrorAndReturn(err, fmt.Sprintf("could not update workload-type headless service %s", serviceName))
			}
		}
	}
	return nil
}

func (r *HumioClusterReconciler) cleanupUnusedWorkloadTypeServices(ctx context.Context, hc *humiov1alpha1.HumioCluster) error {
	configuredNames := make(map[string]bool)
	for _, ws := range hc.Spec.WorkloadServices {
		configuredNames[workloadTypeServiceName(hc.Name, ws.Name)] = true
		configuredNames[workloadTypeHeadlessServiceName(hc.Name, ws.Name)] = true
	}

	serviceList := &corev1.ServiceList{}
	if err := r.List(ctx, serviceList, client.InNamespace(hc.Namespace), client.MatchingLabels(kubernetes.LabelsForHumio(hc.Name))); err != nil {
		return r.logErrorAndReturn(err, "unable to list services for workload-type cleanup")
	}

	for idx := range serviceList.Items {
		svc := &serviceList.Items[idx]
		if !hasWorkloadTypeSelector(svc) {
			continue
		}
		if configuredNames[svc.Name] {
			continue
		}
		r.Log.Info(fmt.Sprintf("deleting unused workload-type service %s", svc.Name))
		if err := r.Delete(ctx, svc); err != nil {
			return r.logErrorAndReturn(err, fmt.Sprintf("could not delete unused workload-type service %s", svc.Name))
		}
	}
	return nil
}

func hasWorkloadTypeSelector(svc *corev1.Service) bool {
	for key := range svc.Spec.Selector {
		if len(key) > len(kubernetes.WorkloadTypeLabelPrefix) && key[:len(kubernetes.WorkloadTypeLabelPrefix)] == kubernetes.WorkloadTypeLabelPrefix {
			return true
		}
	}
	return false
}

type resourceConfig struct {
	enabled bool
	list    func() ([]client.Object, error)
	get     func() (client.Object, error)
	errMsg  string
	isPod   bool // Added to identify pod resources
}

// ensureNodePoolSpecificResourcesHaveLabelWithNodePoolName updates resources that were created prior to the introduction of node pools.
// We need this because multiple resources now includes an additional label containing the name of the node pool a given resource belongs to.
func (r *HumioClusterReconciler) ensureNodePoolSpecificResourcesHaveLabelWithNodePoolName(ctx context.Context, hnp *HumioNodePool) error {
	updateLabels := func(obj client.Object, labels map[string]string, errMsg string) error {
		if _, found := obj.GetLabels()[kubernetes.NodePoolLabelName]; !found {
			obj.SetLabels(labels)
			if err := r.Update(ctx, obj); err != nil {
				return fmt.Errorf("%s: %w", errMsg, err)
			}
		}
		return nil
	}

	resources := []resourceConfig{
		{
			enabled: true,
			isPod:   true, // Mark this as pod resource
			list: func() ([]client.Object, error) {
				pods, err := kubernetes.ListPods(ctx, r.Client, hnp.GetNamespace(), hnp.GetCommonClusterLabels())
				if err != nil {
					return nil, err
				}
				result := make([]client.Object, len(pods))
				for i := range pods {
					result[i] = &pods[i]
				}
				return result, nil
			},
			errMsg: "unable to update pod",
		},
		{
			enabled: hnp.TLSEnabled(),
			list: func() ([]client.Object, error) {
				certs, err := kubernetes.ListCertificates(ctx, r.Client, hnp.GetNamespace(), hnp.GetCommonClusterLabels())
				if err != nil {
					return nil, err
				}
				result := make([]client.Object, len(certs))
				for i := range certs {
					result[i] = &certs[i]
				}
				return result, nil
			},
			errMsg: "unable to update certificate",
		},
		{
			enabled: hnp.PVCsEnabled(),
			list: func() ([]client.Object, error) {
				pvcs, err := kubernetes.ListPersistentVolumeClaims(ctx, r.Client, hnp.GetNamespace(), hnp.GetCommonClusterLabels())
				if err != nil {
					return nil, err
				}
				result := make([]client.Object, len(pvcs))
				for i := range pvcs {
					result[i] = &pvcs[i]
				}
				return result, nil
			},
			errMsg: "unable to update PVC",
		},
		{
			enabled: !hnp.HumioServiceAccountIsSetByUser(),
			get: func() (client.Object, error) {
				return kubernetes.GetServiceAccount(ctx, r.Client, hnp.GetHumioServiceAccountName(), hnp.GetNamespace())
			},
			errMsg: "unable to update Humio service account",
		},
		{
			enabled: !hnp.InitServiceAccountIsSetByUser(),
			get: func() (client.Object, error) {
				return kubernetes.GetServiceAccount(ctx, r.Client, hnp.GetInitServiceAccountName(), hnp.GetNamespace())
			},
			errMsg: "unable to update init service account",
		},
		{
			enabled: !hnp.InitServiceAccountIsSetByUser(),
			get: func() (client.Object, error) {
				return kubernetes.GetClusterRole(ctx, r.Client, hnp.GetInitClusterRoleName())
			},
			errMsg: "unable to update init cluster role",
		},
		{
			enabled: !hnp.InitServiceAccountIsSetByUser(),
			get: func() (client.Object, error) {
				return kubernetes.GetClusterRoleBinding(ctx, r.Client, hnp.GetInitClusterRoleBindingName())
			},
			errMsg: "unable to update init cluster role binding",
		},
	}

	for _, res := range resources {
		if !res.enabled {
			continue
		}

		if res.list != nil {
			objects, err := res.list()
			if err != nil {
				return fmt.Errorf("unable to list resources: %w", err)
			}
			for _, obj := range objects {
				labels := hnp.GetNodePoolLabels()
				if res.isPod {
					labels = hnp.GetPodLabels()
				}
				if err := updateLabels(obj, labels, res.errMsg); err != nil {
					return err
				}
			}
			continue
		}

		if obj, err := res.get(); err != nil {
			if !k8serrors.IsNotFound(err) {
				return fmt.Errorf("unable to get resource: %w", err)
			}
		} else if err := updateLabels(obj, hnp.GetNodePoolLabels(), res.errMsg); err != nil {
			return err
		}
	}

	return nil
}

// cleanupUnusedTLSCertificates finds all existing per-node certificates for a specific HumioCluster
// and cleans them up if we have no use for them anymore.
func (r *HumioClusterReconciler) cleanupUnusedTLSSecrets(ctx context.Context, hc *humiov1alpha1.HumioCluster) error {
	if !helpers.UseCertManager() {
		return nil
	}

	// because these secrets are created by cert-manager we cannot use our typical label selector
	foundSecretList, err := kubernetes.ListSecrets(ctx, r, hc.Namespace, client.MatchingLabels{})
	if err != nil {
		return r.logErrorAndReturn(err, "unable to list secrets")
	}
	if len(foundSecretList) == 0 {
		return nil
	}

	for idx, secret := range foundSecretList {
		if !helpers.TLSEnabled(hc) {
			if secret.Type == corev1.SecretTypeOpaque {
				if secret.Name == fmt.Sprintf("%s-%s", hc.Name, "ca-keypair") ||
					secret.Name == fmt.Sprintf("%s-%s", hc.Name, "keystore-passphrase") {
					r.Log.Info(fmt.Sprintf("TLS is not enabled for cluster, removing unused secret: %s", secret.Name))
					if err := r.Delete(ctx, &foundSecretList[idx]); err != nil {
						return r.logErrorAndReturn(err, "could not delete TLS secret")
					}
				}
			}
		}

		commonName, found := secret.Annotations[cmapi.CommonNameAnnotationKey]
		if !found || commonName != "" {
			continue
		}
		issuerKind, found := secret.Annotations[cmapi.IssuerKindAnnotationKey]
		if !found || issuerKind != cmapi.IssuerKind {
			continue
		}
		issuerName, found := secret.Annotations[cmapi.IssuerNameAnnotationKey]
		if !found || issuerName != hc.Name {
			continue
		}
		if secret.Type != corev1.SecretTypeTLS {
			continue
		}
		// only consider secrets not already being deleted
		if secret.DeletionTimestamp == nil {
			inUse := true // assume it is in use until we find out otherwise
			if !strings.HasPrefix(secret.Name, fmt.Sprintf("%s-core-", hc.Name)) {
				// this is the cluster-wide secret
				if hc.Spec.TLS != nil {
					if hc.Spec.TLS.Enabled != nil {
						if !*hc.Spec.TLS.Enabled {
							inUse = false
						}
					}
				}
			} else {
				// this is the per-node secret
				inUse, err = r.tlsCertSecretInUse(ctx, secret.Namespace, secret.Name)
				if err != nil {
					return r.logErrorAndReturn(err, "unable to determine if secret is in use")
				}
			}
			if !inUse {
				r.Log.Info(fmt.Sprintf("deleting secret %s", secret.Name))
				if err = r.Delete(ctx, &foundSecretList[idx]); err != nil {
					return r.logErrorAndReturn(err, fmt.Sprintf("could not delete secret %s", secret.Name))

				}
				return nil
			}
		}
	}

	// return empty result and no error indicating that everything was in the state we wanted it to be
	return nil
}

func (r *HumioClusterReconciler) cleanupUnusedService(ctx context.Context, hnp *HumioNodePool) error {
	var existingService corev1.Service
	err := r.Get(ctx, types.NamespacedName{
		Namespace: hnp.namespace,
		Name:      hnp.GetServiceName(),
	}, &existingService)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		return r.logErrorAndReturn(err, "could not get node pool service")
	}

	r.Log.Info(fmt.Sprintf("found existing node pool service but not pool does not have nodes. Deleting node pool service %s", existingService.Name))
	if err = r.Delete(ctx, &existingService); err != nil {
		return r.logErrorAndReturn(err, "unable to delete node pool service")
	}

	return nil
}

// cleanupUnusedCAIssuer deletes the CA Issuer for a cluster if TLS has been disabled
func (r *HumioClusterReconciler) cleanupUnusedCAIssuer(ctx context.Context, hc *humiov1alpha1.HumioCluster) error {
	if helpers.TLSEnabled(hc) {
		return nil
	}

	if !helpers.UseCertManager() {
		return nil
	}

	var existingCAIssuer cmapi.Issuer
	err := r.Get(ctx, types.NamespacedName{
		Namespace: hc.Namespace,
		Name:      hc.Name,
	}, &existingCAIssuer)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		return r.logErrorAndReturn(err, "could not get CA Issuer")
	}

	r.Log.Info("found existing CA Issuer but cluster is configured without TLS, deleting CA Issuer")
	if err = r.Delete(ctx, &existingCAIssuer); err != nil {
		return r.logErrorAndReturn(err, "unable to delete CA Issuer")
	}

	return nil
}

// cleanupUnusedTLSCertificates finds all existing per-node certificates and cleans them up if we have no matching pod for them
func (r *HumioClusterReconciler) cleanupUnusedTLSCertificates(ctx context.Context, hc *humiov1alpha1.HumioCluster) error {
	if !helpers.UseCertManager() {
		return nil
	}

	foundCertificateList, err := kubernetes.ListCertificates(ctx, r, hc.Namespace, kubernetes.MatchingLabelsForHumio(hc.Name))
	if err != nil {
		return r.logErrorAndReturn(err, "unable to list certificates")
	}
	if len(foundCertificateList) == 0 {
		return nil
	}

	for idx, certificate := range foundCertificateList {
		// only consider secrets not already being deleted
		if certificate.DeletionTimestamp == nil {
			if len(certificate.OwnerReferences) == 0 {
				continue
			}
			if certificate.OwnerReferences[0].Kind != "HumioCluster" {
				continue
			}
			inUse := true // assume it is in use until we find out otherwise
			if !strings.HasPrefix(certificate.Name, fmt.Sprintf("%s-core-", hc.Name)) {
				// this is the cluster-wide secret
				if hc.Spec.TLS != nil {
					if hc.Spec.TLS.Enabled != nil {
						if !*hc.Spec.TLS.Enabled {
							inUse = false
						}
					}
				}
			} else {
				// this is the per-node secret
				inUse, err = r.tlsCertSecretInUse(ctx, certificate.Namespace, certificate.Name)
				if err != nil {
					return r.logErrorAndReturn(err, "unable to determine if certificate is in use")
				}
			}
			if !inUse {
				r.Log.Info(fmt.Sprintf("deleting certificate %s", certificate.Name))
				if err = r.Delete(ctx, &foundCertificateList[idx]); err != nil {
					return r.logErrorAndReturn(err, fmt.Sprintf("could not delete certificate %s", certificate.Name))
				}
				return nil
			}
		}
	}

	// return empty result and no error indicating that everything was in the state we wanted it to be
	return nil
}

func (r *HumioClusterReconciler) tlsCertSecretInUse(ctx context.Context, secretNamespace, secretName string) (bool, error) {
	pod := &corev1.Pod{}
	err := r.Get(ctx, types.NamespacedName{
		Namespace: secretNamespace,
		Name:      secretName,
	}, pod)

	if k8serrors.IsNotFound(err) {
		return false, nil
	}
	return true, err
}

func (r *HumioClusterReconciler) ensureHumioServiceAccountAnnotations(ctx context.Context, hnp *HumioNodePool) (bool, error) {
	// Don't change the service account annotations if the service account is not managed by the operator
	if hnp.HumioServiceAccountIsSetByUser() {
		return false, nil
	}
	serviceAccountName := hnp.GetHumioServiceAccountName()
	serviceAccountAnnotations := hnp.GetHumioServiceAccountAnnotations()

	r.Log.Info(fmt.Sprintf("ensuring service account %s annotations", serviceAccountName))
	existingServiceAccount, err := kubernetes.GetServiceAccount(ctx, r, serviceAccountName, hnp.GetNamespace())
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return false, nil
		}
		return false, r.logErrorAndReturn(err, fmt.Sprintf("failed to get service account %s", serviceAccountName))
	}

	serviceAccount := kubernetes.ConstructServiceAccount(serviceAccountName, hnp.GetNamespace(), serviceAccountAnnotations, hnp.GetNodePoolLabels())
	serviceAccountAnnotationsString := helpers.MapToSortedString(serviceAccountAnnotations)
	existingServiceAccountAnnotationsString := helpers.MapToSortedString(existingServiceAccount.Annotations)
	if serviceAccountAnnotationsString != existingServiceAccountAnnotationsString {
		r.Log.Info(fmt.Sprintf("service account annotations do not match: annotations %s, got %s. updating service account %s",
			serviceAccountAnnotationsString, existingServiceAccountAnnotationsString, existingServiceAccount.Name))
		existingServiceAccount.Annotations = serviceAccount.Annotations
		if err = r.Update(ctx, existingServiceAccount); err != nil {
			return false, r.logErrorAndReturn(err, fmt.Sprintf("could not update service account %s", existingServiceAccount.Name))
		}

		// Trigger restart of humio to pick up the updated service account
		return true, nil

	}
	return false, nil
}

// ensureMismatchedPodsAreDeleted is used to delete pods which container spec does not match that which is desired.
// The behavior of this depends on what, if anything, was changed in the pod. If there are changes that fall under a
// rolling update, then the pod restart policy is set to PodRestartPolicyRolling and the reconciliation will continue if
// there are any pods not in a ready state. This is so replacement pods may be created.
// If there are changes that fall under a recreate update, then the pod restart policy is set to PodRestartPolicyRecreate
// and the reconciliation will requeue and the deletions will continue to be executed until all the pods have been
// removed.
//
// nolint:gocyclo
func (r *HumioClusterReconciler) ensureMismatchedPodsAreDeleted(ctx context.Context, hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool) (reconcile.Result, error) {
	r.Log.Info("ensuring mismatching pods are deleted")

	// Skip pools explicitly scaled to zero — there are no desired pods to compare against,
	// and constructPodAttachments can fail on missing secrets, blocking sibling pools.
	if hnp.humioNodeConfig.NodeCount != nil && *hnp.humioNodeConfig.NodeCount == 0 {
		return reconcile.Result{}, nil
	}

	attachments, result, err := r.constructPodAttachments(ctx, hc, hnp)
	emptyResult := reconcile.Result{}
	if result != emptyResult || err != nil {
		return result, err
	}

	// fetch list of all current pods for the node pool
	listOfAllCurrentPodsForNodePool, err := kubernetes.ListPods(ctx, r, hnp.GetNamespace(), hnp.GetNodePoolLabels())
	if err != nil {
		return reconcile.Result{}, r.logErrorAndReturn(err, "failed to list pods")
	}

	// fetch podStatus where we collect information about current pods
	podsStatus, err := r.getPodsStatus(ctx, hc, hnp, listOfAllCurrentPodsForNodePool)
	if err != nil {
		return reconcile.Result{}, r.logErrorAndReturn(err, "failed to get pod status")
	}

	podList := listOfAllCurrentPodsForNodePool
	if podsStatus.haveUnschedulablePodsOrPodsWithBadStatusConditions() {
		podList = podsStatus.podAreUnschedulableOrHaveBadStatusConditions
		// Cutting the list down to the bad pods stops the pool. Report it when one of them belongs to
		// a HumioNode. Otherwise the pool reports only that it waits on pods.
		r.warnIfReplacementWillNotStart(hc, hnp, podsStatus.podAreUnschedulableOrHaveBadStatusConditions)
	}

	// based on all pods we have, fetch compare list of all current pods with desired pods, or the pods we have prioritized to delete
	desiredLifecycleState, desiredPod, err := r.getPodDesiredLifecycleState(ctx, hnp, podList, attachments, podsStatus.foundEvictedPodsOrPodsWithOrpahanedPVCs() || podsStatus.haveUnschedulablePodsOrPodsWithBadStatusConditions())
	if err != nil {
		return reconcile.Result{}, r.logErrorAndReturn(err, "got error when getting pod desired lifecycle")
	}

	// dump the current state of things
	r.Log.Info(fmt.Sprintf("cluster state is %s. waitingOnPods=%v, ADifferenceWasDetectedAndManualDeletionsNotEnabled=%v, "+
		"revisionsInSync=%v, podRevisions=%v, podDeletionTimestampSet=%v, podNames=%v, podHumioVersions=%v, expectedRunningPods=%v, podsReady=%v, podsNotReady=%v nodePoolStatus=%v",
		hc.Status.State, podsStatus.waitingOnPods(), desiredLifecycleState.ADifferenceWasDetectedAndManualDeletionsNotEnabled(), podsStatus.podRevisionCountMatchesNodeCountAndAllPodsHaveRevision(hnp.GetDesiredPodRevision()),
		podsStatus.podRevisions, podsStatus.podDeletionTimestampSet, podsStatus.podNames, podsStatus.podImageVersions, podsStatus.nodeCount, podsStatus.readyCount, podsStatus.notReadyCount, hc.Status.NodePoolStatus))

	// when we detect changes, update status to reflect Upgrading/Restarting
	if hc.Status.State == humiov1alpha1.HumioClusterStateRunning || hc.Status.State == humiov1alpha1.HumioClusterStateConfigError {
		if desiredLifecycleState.FoundVersionDifference() {
			r.Log.Info(fmt.Sprintf("changing cluster state from %s to %s with pod revision %d for node pool %s", hc.Status.State, humiov1alpha1.HumioClusterStateUpgrading, hnp.GetDesiredPodRevision(), hnp.GetNodePoolName()))
			if result, err := r.updateStatus(ctx, r.Status(), hc, statusOptions().
				withNodePoolState(humiov1alpha1.HumioClusterStateUpgrading, hnp.GetNodePoolName(), hnp.GetDesiredPodRevision(), hnp.GetDesiredPodHash(), hnp.GetDesiredBootstrapTokenHash(), "")); err != nil {
				return result, err
			}

			return reconcile.Result{Requeue: true}, nil //nolint:staticcheck // SA1019: Requeue is deprecated; migration to RequeueAfter tracked as follow-up
		}
		if !desiredLifecycleState.FoundVersionDifference() && desiredLifecycleState.FoundConfigurationDifference() {
			r.Log.Info(fmt.Sprintf("changing cluster state from %s to %s with pod revision %d for node pool %s", hc.Status.State, humiov1alpha1.HumioClusterStateRestarting, hnp.GetDesiredPodRevision(), hnp.GetNodePoolName()))
			if result, err := r.updateStatus(ctx, r.Status(), hc, statusOptions().
				withNodePoolState(humiov1alpha1.HumioClusterStateRestarting, hnp.GetNodePoolName(), hnp.GetDesiredPodRevision(), hnp.GetDesiredPodHash(), hnp.GetDesiredBootstrapTokenHash(), "")); err != nil {
				return result, err
			}

			return reconcile.Result{Requeue: true}, nil //nolint:staticcheck // SA1019: Requeue is deprecated; migration to RequeueAfter tracked as follow-up
		}
	}

	// when no more changes are needed, update state to Running
	if hnp.GetState() != humiov1alpha1.HumioClusterStateRunning &&
		podsStatus.podRevisionCountMatchesNodeCountAndAllPodsHaveRevision(hnp.GetDesiredPodRevision()) &&
		podsStatus.notReadyCount == 0 &&
		!podsStatus.waitingOnPods() &&
		!desiredLifecycleState.FoundConfigurationDifference() &&
		!desiredLifecycleState.FoundVersionDifference() {
		r.Log.Info(fmt.Sprintf("updating cluster state as no difference was detected, updating from=%s to=%s", hnp.GetState(), humiov1alpha1.HumioClusterStateRunning))
		_, err := r.updateStatus(ctx, r.Status(), hc, statusOptions().
			withNodePoolState(humiov1alpha1.HumioClusterStateRunning, hnp.GetNodePoolName(), hnp.GetDesiredPodRevision(), hnp.GetDesiredPodHash(), hnp.GetDesiredBootstrapTokenHash(), ""))
		if err != nil {
			return reconcile.Result{}, err
		}
		return reconcile.Result{Requeue: true}, nil //nolint:staticcheck // SA1019: Requeue is deprecated; migration to RequeueAfter tracked as follow-up
	}

	// we expect an annotation for the bootstrap token to be present
	desiredBootstrapTokenHash, found := desiredPod.Annotations[BootstrapTokenHashAnnotation]
	if !found {
		return reconcile.Result{}, fmt.Errorf("desiredPod does not have the mandatory annotation %s", BootstrapTokenHashAnnotation)
	}

	// calculate desired pod hash
	podHasher := NewPodHasher(sanitizePod(hnp, desiredPod.DeepCopy()), &hnp.managedFieldsTracker)
	desiredPodHash, err := podHasher.PodHashMinusManagedFields()
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("could not calculate pod hash for pod %s", desiredPod.Name)
	}

	// save the new revision, hash and so on in one of two cases:
	// 1. the cluster is in some pod replacement state
	// 2. this is the first time we handle pods for this node pool
	if hnp.GetDesiredPodRevision() == 0 ||
		slices.Contains([]string{
			humiov1alpha1.HumioClusterStateUpgrading,
			humiov1alpha1.HumioClusterStateRestarting,
		}, hc.Status.State) {
		// if bootstrap token hash or desired pod hash differs, update node pool status with the new values
		if desiredPodHash != hnp.GetDesiredPodHash() ||
			desiredPod.Annotations[BootstrapTokenHashAnnotation] != hnp.GetDesiredBootstrapTokenHash() {
			oldRevision := hnp.GetDesiredPodRevision()
			newRevision := oldRevision + 1

			r.Log.Info(fmt.Sprintf("detected a new pod hash for nodepool=%s updating status with oldPodRevision=%d newPodRevision=%d oldPodHash=%s newPodHash=%s oldBootstrapTokenHash=%s newBootstrapTokenHash=%s clusterState=%s",
				hnp.GetNodePoolName(),
				oldRevision, newRevision,
				hnp.GetDesiredPodHash(), desiredPodHash,
				hnp.GetDesiredBootstrapTokenHash(), desiredBootstrapTokenHash,
				hc.Status.State,
			))

			_, err := r.updateStatus(ctx, r.Status(), hc, statusOptions().withNodePoolState(hc.Status.State, hnp.GetNodePoolName(), newRevision, desiredPodHash, desiredBootstrapTokenHash, ""))
			if err != nil {
				return reconcile.Result{}, err
			}
			return reconcile.Result{Requeue: true}, nil //nolint:staticcheck // SA1019: Requeue is deprecated; migration to RequeueAfter tracked as follow-up
		}
	}

	// delete evicted pods and pods attached using PVC's attached to worker nodes that no longer exists
	if podsStatus.foundEvictedPodsOrPodsWithOrpahanedPVCs() {
		r.Log.Info(fmt.Sprintf("found %d humio pods requiring deletion", len(podsStatus.podsEvictedOrUsesPVCAttachedToHostThatNoLongerExists)))

		result, stop, err := r.deleteEvictedPods(ctx, hnp, podsStatus.podsEvictedOrUsesPVCAttachedToHostThatNoLongerExists)
		if err != nil {
			return r.updateStatus(ctx, r.Status(), hc, statusOptions().withMessage(err.Error()))
		}
		if stop {
			return result, nil
		}
	}

	podsForDeletion := desiredLifecycleState.podsToBeReplaced

	// if zone awareness is enabled, we pin a zone until we're done replacing all pods in that zone,
	// this is repeated for each zone with pods that needs replacing
	if *hnp.GetUpdateStrategy().EnableZoneAwareness && !helpers.UseEnvtest() {
		if hnp.GetZoneUnderMaintenance() == "" {
			// pick a zone if we haven't already picked one
			podListForCurrentZoneWithWrongPodRevisionOrPodHash := FilterPodsExcludePodsWithPodRevisionOrPodHash(listOfAllCurrentPodsForNodePool, hnp.GetDesiredPodRevision(), hnp.GetDesiredPodHash())
			podListForCurrentZoneWithWrongPodRevisionAndNonEmptyNodeName := FilterPodsExcludePodsWithEmptyNodeName(podListForCurrentZoneWithWrongPodRevisionOrPodHash)
			r.Log.Info(fmt.Sprintf("zone awareness enabled, len(podListForCurrentZoneWithWrongPodRevisionOrPodHash)=%d len(podListForCurrentZoneWithWrongPodRevisionAndNonEmptyNodeName)=%d", len(podListForCurrentZoneWithWrongPodRevisionOrPodHash), len(podListForCurrentZoneWithWrongPodRevisionAndNonEmptyNodeName)))

			// pin the zone if we can find a non-empty zone
			for _, pod := range podListForCurrentZoneWithWrongPodRevisionAndNonEmptyNodeName {
				newZoneUnderMaintenance, err := kubernetes.GetZoneForNodeName(ctx, r, pod.Spec.NodeName)
				if err != nil {
					return reconcile.Result{}, r.logErrorAndReturn(err, "unable to fetch zone")
				}
				if newZoneUnderMaintenance != "" {
					r.Log.Info(fmt.Sprintf("zone awareness enabled, pinning zone for nodePool=%s in oldZoneUnderMaintenance=%s newZoneUnderMaintenance=%s",
						hnp.GetNodePoolName(), hnp.GetZoneUnderMaintenance(), newZoneUnderMaintenance))
					return r.updateStatus(ctx, r.Status(), hc, statusOptions().
						withNodePoolState(hnp.GetState(), hnp.GetNodePoolName(), hnp.GetDesiredPodRevision(), hnp.GetDesiredPodHash(), hnp.GetDesiredBootstrapTokenHash(), newZoneUnderMaintenance))
				}
			}
		} else {
			// clear the zone-under-maintenance marker if no more work is left in that zone
			allPodsInZoneZoneUnderMaintenanceIncludingAlreadyMarkedForDeletion, err := FilterPodsByZoneName(ctx, r, listOfAllCurrentPodsForNodePool, hnp.GetZoneUnderMaintenance())
			if err != nil {
				return reconcile.Result{}, r.logErrorAndReturn(err, "got error filtering pods by zone name")
			}
			allPodsInZoneZoneUnderMaintenanceIncludingAlreadyMarkedForDeletionWithWrongHashOrRevision := FilterPodsExcludePodsWithPodRevisionOrPodHash(allPodsInZoneZoneUnderMaintenanceIncludingAlreadyMarkedForDeletion, hnp.GetDesiredPodRevision(), hnp.GetDesiredPodHash())
			if len(allPodsInZoneZoneUnderMaintenanceIncludingAlreadyMarkedForDeletionWithWrongHashOrRevision) == 0 {
				r.Log.Info(fmt.Sprintf("zone awareness enabled, clearing zone nodePool=%s in oldZoneUnderMaintenance=%s newZoneUnderMaintenance=%s",
					hnp.GetNodePoolName(), hnp.GetZoneUnderMaintenance(), ""))
				return r.updateStatus(ctx, r.Status(), hc, statusOptions().
					withNodePoolState(hnp.GetState(), hnp.GetNodePoolName(), hnp.GetDesiredPodRevision(), hnp.GetDesiredPodHash(), hnp.GetDesiredBootstrapTokenHash(), ""))
			}
		}
	}

	// delete pods up to maxUnavailable from (filtered) pod list
	if desiredLifecycleState.ADifferenceWasDetectedAndManualDeletionsNotEnabled() {
		if hc.Status.State == humiov1alpha1.HumioClusterStateRestarting || hc.Status.State == humiov1alpha1.HumioClusterStateUpgrading {
			if podsStatus.waitingOnPods() && desiredLifecycleState.ShouldRollingRestart() {
				// If we're only "waiting on pods" because we have fewer pods than
				// nodeCount (missing pods, not unready pods), don't return here.
				// Returning would starve ensurePodsExist, which runs later in the
				// reconcile and is the only place that creates missing pods.
				// Without this, a Restarting cluster with podCount<nodeCount is
				// permanently stuck: readyCount never reaches nodeCount because
				// the missing pod is never created.
				missingPodsOnly := podsStatus.notReadyCount == 0 && podsStatus.readyCount < podsStatus.nodeCount
				r.Log.Info(fmt.Sprintf("pods %s should be deleted, but waiting because not all other pods are "+
					"ready. waitingOnPods=%v, clusterState=%s", desiredLifecycleState.namesOfPodsToBeReplaced(),
					podsStatus.waitingOnPods(), hc.Status.State),
					"podsStatus.readyCount", podsStatus.readyCount,
					"podsStatus.nodeCount", podsStatus.nodeCount,
					"podsStatus.notReadyCount", podsStatus.notReadyCount,
					"!podsStatus.haveUnschedulablePodsOrPodsWithBadStatusConditions()", !podsStatus.haveUnschedulablePodsOrPodsWithBadStatusConditions(),
					"!podsStatus.foundEvictedPodsOrPodsWithOrpahanedPVCs()", !podsStatus.foundEvictedPodsOrPodsWithOrpahanedPVCs(),
					"missingPodsOnly", missingPodsOnly,
				)
				if !missingPodsOnly {
					return r.updateStatus(ctx, r.Status(), hc, statusOptions().
						withMessage(waitingOnPodsMessage))
				}
				_, _ = r.updateStatus(ctx, r.Status(), hc, statusOptions().
					withMessage(waitingOnPodsMessage))
				// Return empty result so the main reconcile loop advances to
				// ensurePodsExist and creates the missing pods. Skip the deletion
				// loop below — we don't want to reduce pod count further while
				// already short.
				return reconcile.Result{}, nil
			}
		}

		if err := r.replaceMismatchedPods(ctx, hc, hnp, podsForDeletion, podsStatus.scaledMaxUnavailableMinusNotReadyDueToMinReadySeconds()); err != nil {
			return r.updateStatus(ctx, r.Status(), hc, statusOptions().withMessage(err.Error()))
		}
	} else {
		// OnDelete update strategy is enabled, so user must manually delete the pods
		if desiredLifecycleState.FoundVersionDifference() || desiredLifecycleState.FoundConfigurationDifference() {
			r.Log.Info(fmt.Sprintf("pods %v should be deleted because cluster restart/upgrade, but refusing due to the configured upgrade strategy",
				desiredLifecycleState.namesOfPodsToBeReplaced()))
		}
	}

	// requeue if we're upgrading all pods as once and we still detect a difference, so there's still pods left
	if hc.Status.State == humiov1alpha1.HumioClusterStateUpgrading && desiredLifecycleState.ADifferenceWasDetectedAndManualDeletionsNotEnabled() && !desiredLifecycleState.ShouldRollingRestart() {
		r.Log.Info("requeuing after 1 sec as we are upgrading cluster, have more pods to delete and we are not doing rolling restart")
		return reconcile.Result{RequeueAfter: time.Second + 1}, nil
	}

	// return empty result, which allows reconciliation to continue and create the new pods
	r.Log.Info("nothing to do")
	return reconcile.Result{}, nil
}

// deleteEvictedPods deletes the first evicted pod that no HumioNode owns, or the first pod whose disk is
// on a machine that no longer exists. It reports whether the pass must end, and with what result.
//
// The pass also ends, with an empty result, when such a pod belongs to a HumioNode. That pod switches
// off the zone filter and the wait for ready pods, so going on could ask nodes in several zones to
// replace their pods. The empty result lets the other pools go on. The stop lasts until the HumioNode
// has deleted the pod. A Pending pod whose claim does not exist stops this pool's replacements until
// somebody deletes the pod.
func (r *HumioClusterReconciler) deleteEvictedPods(ctx context.Context, hnp *HumioNodePool, pods []corev1.Pod) (reconcile.Result, bool, error) {
	leftToHumioNode := false
	// Skip a pod a HumioNode owns. Its HumioNode repairs it (see podCannotServeAgain in
	// humionode_controller.go), and two deleters would act on one pod. Skip it, do not stop: an older
	// pod further down the list would wait behind it.
	for idx := range pods {
		pod := pods[idx]
		if podIsOwnedByHumioNode(&pod) {
			r.Log.Info("leaving an evicted pod, or one whose disk is gone, to the HumioNode that "+
				"owns it. This function does not delete a pod a HumioNode manages",
				"pod", pod.Name, "nodePool", hnp.GetNodePoolName())
			leftToHumioNode = true
			continue
		}
		r.Log.Info(fmt.Sprintf("deleting pod %s", pod.Name))
		if err := r.Delete(ctx, &pod); err != nil {
			return reconcile.Result{}, true, r.logErrorAndReturn(err, fmt.Sprintf("could not delete pod %s", pod.Name))
		}
		return reconcile.Result{RequeueAfter: time.Second + 1}, true, nil
	}
	return reconcile.Result{}, leftToHumioNode, nil
}

// replaceMismatchedPods takes the first budget pods of podsForDeletion out of service. It deletes a pod
// that no HumioNode owns, and asks the owning HumioNode to replace any other pod.
func (r *HumioClusterReconciler) replaceMismatchedPods(ctx context.Context, hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool,
	podsForDeletion []corev1.Pod, budget int) error {
	// askedThisPass holds the records this pass has asked to replace their pods. grantPodReplacement
	// reads the cache, which does not show a request written a moment ago, so it counts this set as
	// well. Without it, one pass asks more nodes than the budget allows.
	askedThisPass := map[string]bool{}

	for i := 0; i < budget && i < len(podsForDeletion); i++ {
		pod := podsForDeletion[i]

		// The HumioNode that owns a pod replaces it. Do not delete it here: LogScale gets no notice,
		// and the new pod may mount the disk of another node.
		//
		// Do not filter these pods out of the list earlier. The version comparison would not see them,
		// the wanted revision would never advance, and the managed nodes would stay on the old version.
		if podIsOwnedByHumioNode(&pod) {
			// A refusal does not stop the loop, but it uses one slot of the budget. With a small budget,
			// a legacy pod further down the list waits for the next pass.
			if _, err := r.grantPodReplacement(ctx, hc, hnp, &pod, budget, askedThisPass); err != nil {
				return r.logErrorAndReturn(err, fmt.Sprintf("could not request a replacement for pod %s", pod.Name))
			}
			continue
		}

		zone := ""
		if *hnp.GetUpdateStrategy().EnableZoneAwareness && !helpers.UseEnvtest() {
			zone, _ = kubernetes.GetZoneForNodeName(ctx, r.Client, pod.Spec.NodeName)
		}
		r.Log.Info(fmt.Sprintf("deleting pod[%d] %s", i, pod.Name),
			"zone", zone,
			"budget", budget,
			"len(podsForDeletion)", len(podsForDeletion),
		)
		if err := r.Delete(ctx, &pod); err != nil {
			return r.logErrorAndReturn(err, fmt.Sprintf("could not delete pod %s", pod.Name))
		}
	}
	return nil
}

func (r *HumioClusterReconciler) ingressesMatch(ingress *networkingv1.Ingress, desiredIngress *networkingv1.Ingress) bool {
	// Kubernetes 1.18 introduced a new field, PathType. For older versions PathType is returned as nil,
	// so we explicitly set the value before comparing ingress objects.
	// When minimum supported Kubernetes version is 1.18, we can drop this.
	pathTypeImplementationSpecific := networkingv1.PathTypeImplementationSpecific
	for ruleIdx, rule := range ingress.Spec.Rules {
		for pathIdx := range rule.HTTP.Paths {
			if ingress.Spec.Rules[ruleIdx].HTTP.Paths[pathIdx].PathType == nil {
				ingress.Spec.Rules[ruleIdx].HTTP.Paths[pathIdx].PathType = &pathTypeImplementationSpecific
			}
		}
	}

	ingressDiff := cmp.Diff(ingress.Spec, desiredIngress.Spec)
	if ingressDiff != "" {
		r.Log.Info("ingress specs do not match",
			"diff", ingressDiff,
		)
		return false
	}

	ingressAnnotations := helpers.MapToSortedString(ingress.Annotations)
	desiredIngressAnnotations := helpers.MapToSortedString(desiredIngress.Annotations)
	if ingressAnnotations != desiredIngressAnnotations {
		r.Log.Info(fmt.Sprintf("ingress annotations do not match: got %s, wanted %s", ingressAnnotations, desiredIngressAnnotations))
		return false
	}
	return true
}

func (r *HumioClusterReconciler) ensurePodsExist(ctx context.Context, hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool) (reconcile.Result, error) {
	// With the flag on, HumioCluster creates HumioNode CRs and the HumioNode reconciler creates the
	// pods.
	//
	// WARNING: The flag is per cluster, so it changes every pool at once. The code below this branch
	// is the legacy path. For a pool that holds no HumioNode it must not change.
	if hc.Spec.OperatorFeatureFlags.EnableHumioNodeCRs {
		return r.ensureHumioNodesExist(ctx, hc, hnp)
	}

	// Ensure we have pods for the defined NodeCount.
	// Exclude pods that are currently being evicted --> Ensures K8s keeps track of the pods waiting for eviction and doesn't remove pods continuously
	pods, err := kubernetes.ListPods(ctx, r, hnp.GetNamespace(), hnp.GetNodePoolLabels())
	if err != nil {
		return reconcile.Result{}, r.logErrorAndReturn(err, "failed to list pods")
	}

	// Count a pool that still holds HumioNodes the way the HumioNode path counts it. With the flag off,
	// the records stay and still manage their pods. A record has no pod for a moment while it replaces
	// one, so a pod-only count is one short. This path would then build a pod that can take the claim
	// the record remembers, and the record would wait for ever.
	//
	// Take the total from the pod list above, not from countPoolNodes. The claims below are chosen
	// from that list, so the count and the claims must see the same pods.
	nodeTotal := len(pods)
	pvcClaimNamesInUse := make(map[string]struct{})
	_, liveNodes, humioNodes, err := r.countPoolNodes(ctx, hc, hnp)
	if err != nil {
		return reconcile.Result{}, r.logErrorAndReturn(err, "failed to count nodes in pool")
	}
	if len(humioNodes) > 0 {
		nodeTotal = countLegacyPods(pods) + len(liveNodes)
		pvcClaimNamesInUse = claimsRememberedBy(humioNodes, hnp.GetNodePoolName(), "")
	}

	// if there are fewer pods than specified, create pods
	if nodeTotal < hnp.GetNodeCount() {
		// Build nothing while a HumioNode of the pool has no pod. If both paths pick a free claim,
		// they can pick the same one, and two pods on one claim destroy its data. Return no Requeue:
		// it would stop the steps of every other pool. The HumioNode watch wakes this reconcile.
		if name := humioNodeWithNoPod(liveHumioNodes(humioNodes), pods); name != "" {
			r.Log.Info("not creating pods in this pool while a HumioNode builds its own pod, so that two "+
				"pods cannot take the same disk claim", "nodePool", hnp.GetNodePoolName(), "humioNode", name)
			return reconcile.Result{}, nil
		}
		var expectedPodsList []corev1.Pod

		for i := 1; i+nodeTotal <= hnp.GetNodeCount(); i++ {
			attachments, err := newPodAttachments(ctx, r.Client, r.Log, hnp, pods, pvcClaimNamesInUse)
			if err != nil {
				return reconcile.Result{RequeueAfter: time.Second * 5}, r.logErrorAndReturn(err, "failed to get pod attachments")
			}
			pod, err := createPod(ctx, r.Client, r.Log, r.Scheme(), podCreateRequest{
				owner:            hc,
				cluster:          hc,
				pool:             hnp,
				attachments:      attachments,
				newlyCreatedPods: expectedPodsList,
			})
			if err != nil {
				return reconcile.Result{RequeueAfter: time.Second * 5}, r.logErrorAndReturn(err, "unable to create pod")
			}
			expectedPodsList = append(expectedPodsList, *pod)
			humioClusterPrometheusMetrics.Counters.PodsCreated.Inc()
		}

		// check that we can list the new pods
		// this is to avoid issues where the requeue is faster than kubernetes
		if err := r.waitForNewPods(ctx, hnp, pods, expectedPodsList); err != nil {
			return reconcile.Result{}, r.logErrorAndReturn(err, "failed to validate new pod")
		}

		// We have created all pods. Requeue immediately even if the pods are not ready. We will check the readiness status on the next reconciliation.
		return reconcile.Result{Requeue: true}, nil //nolint:staticcheck // SA1019: Requeue is deprecated; migration to RequeueAfter tracked as follow-up
	}

	return reconcile.Result{}, nil
}

// humioNodeWithNoPod returns the name of the first record in humioNodes that owns none of pods, or "".
func humioNodeWithNoPod(humioNodes []humiov1alpha1.HumioNode, pods []corev1.Pod) string {
	owned := make(map[string]struct{}, len(pods))
	for idx := range pods {
		if name := pods[idx].Labels[kubernetes.HumioNodeLabelName]; name != "" {
			owned[name] = struct{}{}
		}
	}
	for idx := range humioNodes {
		if _, ok := owned[humioNodes[idx].Name]; !ok {
			return humioNodes[idx].Name
		}
	}
	return ""
}

// ensurePodsPatchedWithManagedFields patches the pod. this will not affect any change, but will populate the pod's
// managedFieldsTracker for informational purposes. one can view the managedFieldsTracker to determine which fields will
// cause humio pods to be restarted
func (r *HumioClusterReconciler) ensurePodsPatchedWithManagedFields(ctx context.Context, hnp *HumioNodePool) (reconcile.Result, error) {
	pods, err := kubernetes.ListPods(ctx, r, hnp.GetNamespace(), hnp.GetNodePoolLabels())
	if err != nil {
		return reconcile.Result{}, r.logErrorAndReturn(err, "failed to list pods")
	}

	for _, pod := range pods {
		var hasOperatorManagedField bool
		for _, managedField := range pod.GetManagedFields() {
			if managedField.Manager == fieldManagerOperatorManagedName {
				hasOperatorManagedField = true
				break
			}
		}
		if !hasOperatorManagedField {
			err = r.Patch(context.Background(), hnp.GetManagedFieldsPod(pod.Name, pod.Namespace), client.Apply, //nolint:staticcheck // SA1019: client.Apply is deprecated; migration tracked as follow-up
				&client.PatchOptions{
					FieldManager: fieldManagerOperatorManagedName,
					Force:        helpers.BoolPtr(true),
				})
			if err != nil {
				return reconcile.Result{}, r.logErrorAndReturn(err, "failed to patch new pod with managed fields")
			}
			return reconcile.Result{Requeue: true}, nil //nolint:staticcheck // SA1019: Requeue is deprecated; migration to RequeueAfter tracked as follow-up
		}

	}

	return reconcile.Result{}, nil
}

func (r *HumioClusterReconciler) processDownscaling(ctx context.Context, hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool, req ctrl.Request) (reconcile.Result, error) {
	r.Log.Info(fmt.Sprintf("processing downscaling request for humio node pool %s", hnp.GetNodePoolName()))

	podsNotMarkedForEviction, err := r.getPodsNotMarkedForEviction(ctx, hnp)
	if err != nil {
		return reconcile.Result{}, r.logErrorAndReturn(err, "failed to list pods not marked for eviction.")
	}

	labelsToMatch := hnp.GetNodePoolLabels()
	labelsToMatch[kubernetes.PodMarkedForDataEviction] = helpers.TrueStr
	podsMarkedForEviction, err := kubernetes.ListPods(ctx, r, hnp.GetNamespace(), labelsToMatch)
	if err != nil {
		return reconcile.Result{}, r.logErrorAndReturn(err, "failed to list pods marked for eviction.")
	}

	if len(podsNotMarkedForEviction) <= hnp.GetNodeCount() && len(podsMarkedForEviction) == 0 && len(hc.Status.EvictedNodeIds) == 0 {
		r.Log.Info("no downscaling work needed, skipping GraphQL calls")
		return reconcile.Result{}, nil
	}

	clusterConfig, err := helpers.NewCluster(ctx, r, hc.Name, "", hc.Namespace, helpers.UseCertManager(), true, false)
	if err != nil {
		return reconcile.Result{}, r.logErrorAndReturn(err, "could not create a cluster config for the http client.")
	}
	humioHttpClient := r.HumioClient.GetHumioHttpClient(clusterConfig.Config(), req)

	r.Log.Info("Checking for unmarked evictions.")
	err = r.handleUnmarkedEvictions(ctx, humioHttpClient, podsNotMarkedForEviction)
	if err != nil {
		return reconcile.Result{}, r.logErrorAndReturn(err, "could not process active evictions.")
	}

	r.Log.Info("Checking for lingering evicted nodes.")
	for _, vhost := range hc.Status.EvictedNodeIds {
		_, err = r.unregisterNode(ctx, hc, humioHttpClient, vhost)
		if err != nil {
			return reconcile.Result{}, err
		}
	}

	// Only one remover may act on a pool. When the pool holds HumioNode CRs, the CR path removes
	// nodes and this function must not choose one. See poolIsCRManaged.
	//
	// Keep this guard below the two steps that must still run: handleUnmarkedEvictions, and the loop
	// over hc.Status.EvictedNodeIds. Nothing else empties that cluster-wide list.
	crManaged, err := r.poolIsCRManaged(ctx, hc, hnp)
	if err != nil {
		return reconcile.Result{}, r.logErrorAndReturn(err, "failed to determine whether HumioNode CRs manage this pool")
	}
	if crManaged {
		// Clear marks the legacy path set before the guard first ran. Nothing else finishes or reverses
		// them, and a marked pod makes the pool look smaller, so the create loop builds an extra pod.
		if err := r.unmarkPodsForEviction(ctx, humioHttpClient, podsMarkedForEviction); err != nil {
			return reconcile.Result{}, err
		}
		return reconcile.Result{}, nil
	}

	if len(podsNotMarkedForEviction) > hnp.GetNodeCount() && len(podsMarkedForEviction) == 0 { // mark a single pod, to slowly reduce the node count.
		r.Log.Info("Desired pod count lower than the actual pod count. Marking for eviction.")
		err := r.markPodForEviction(ctx, hc, req, podsNotMarkedForEviction, hnp.GetNodePoolName())
		if err != nil {
			return reconcile.Result{}, err
		}
	}

	// if there are pods marked for eviction
	if len(podsMarkedForEviction) > 0 {
		// check the eviction process
		r.Log.Info("Checking eviction process.")
		successfullyUnregistered := false

		for _, pod := range podsMarkedForEviction {
			vhostStr := pod.Annotations[kubernetes.LogScaleClusterVhost]
			vhost, err := strconv.Atoi(vhostStr)
			if err != nil {
				return reconcile.Result{}, r.logErrorAndReturn(err, fmt.Sprintf("could not parse vhost from annotation %s", vhostStr))
			}
			nodeCanBeSafelyUnregistered, err := r.checkEvictionStatusForPod(ctx, humioHttpClient, vhost)
			if err != nil {
				return reconcile.Result{}, err
			}
			if nodeCanBeSafelyUnregistered {
				r.Log.Info(fmt.Sprintf("successfully evicted data from vhost %d", vhost))
				if !slices.Contains(hc.Status.EvictedNodeIds, vhost) {
					hc.Status.EvictedNodeIds = append(hc.Status.EvictedNodeIds, vhost) // keep track of the evicted node for unregistering
					err = r.Status().Update(ctx, hc)
					if err != nil {
						r.Log.Error(err, "failed to update cluster status.")
						return reconcile.Result{}, err
					}
				}
				r.Log.Info(fmt.Sprintf("removing pod %s containing vhost %d", pod.Name, vhost))
				if err := r.Delete(ctx, &pod); err != nil { // delete pod before unregistering node
					return reconcile.Result{}, r.logErrorAndReturn(err, fmt.Sprintf("failed to delete pod %s for vhost %d!", pod.Name, vhost))
				}
				humioClusterPrometheusMetrics.Counters.PodsDeleted.Inc()
				successfullyUnregistered, err = r.unregisterNode(ctx, hc, humioHttpClient, vhost)
				if err != nil {
					return reconcile.Result{}, err
				}
			}
		}
		if !successfullyUnregistered {
			// requeue eviction check for 60 seconds
			return reconcile.Result{RequeueAfter: time.Second * 60}, nil
		}
	}
	// check for pods currently being evicted ---> check the eviction status --> if evicted --> remove node --> else, requeue
	return reconcile.Result{}, nil
}

// unmarkPodsForEviction reverses an eviction mark that the legacy path set. It tells LogScale
// first, and then clears the label on the pod.
//
// It handles a pod that the legacy path marked before HumioNode CRs took over the pool. Without it,
// the legacy path would delete a pod that the CR path did not choose, or the pod would keep its
// traffic while LogScale moves its data away.
//
// The label goes back to "false", the value createPod writes. The vhost annotation stays.
func (r *HumioClusterReconciler) unmarkPodsForEviction(ctx context.Context, humioHttpClient *humioapi.Client, pods []corev1.Pod) error {
	for idx := range pods {
		pod := pods[idx]
		// Never clear a mark on a pod a HumioNode owns. That mark belongs to the Drain strategy.
		// Clearing it sends SetIsBeingEvicted(vhost, false), and LogScale stops moving the node's data
		// while the drain still waits for it.
		if podIsOwnedByHumioNode(&pod) {
			continue
		}
		vhostStr := pod.Annotations[kubernetes.LogScaleClusterVhost]
		vhost, err := strconv.Atoi(vhostStr)
		if err != nil {
			return r.logErrorAndReturn(err, fmt.Sprintf("could not parse vhost from annotation %s", vhostStr))
		}

		r.Log.Info(fmt.Sprintf("WARNING: clearing the data eviction mark on pod %s (vhost %d), because HumioNode CRs now remove the nodes of node pool %s",
			pod.Name, vhost, pod.Labels[kubernetes.NodePoolLabelName]))

		if err := r.HumioClient.SetIsBeingEvicted(ctx, humioHttpClient, vhost, false); err != nil {
			return r.logErrorAndReturn(err, fmt.Sprintf("failed to reverse data eviction for vhost %d", vhost))
		}

		pod.Labels[kubernetes.PodMarkedForDataEviction] = kubernetes.PodMarkedForDataEvictionOff
		if err := r.Update(ctx, &pod); err != nil {
			return r.logErrorAndReturn(err, fmt.Sprintf("failed to clear the eviction mark on pod %s", pod.Name))
		}
	}

	return nil
}

func (r *HumioClusterReconciler) getPodsNotMarkedForEviction(ctx context.Context, hnp *HumioNodePool) ([]corev1.Pod, error) {
	pods, err := kubernetes.ListPods(ctx, r, hnp.GetNamespace(), hnp.GetNodePoolLabels())
	if err != nil {
		return nil, r.logErrorAndReturn(err, "failed to list pods.")
	}
	var podsNotMarkedForEviction []corev1.Pod
	for _, pod := range pods {
		if val, found := pod.Labels[kubernetes.PodMarkedForDataEviction]; !found || val != helpers.TrueStr {
			podsNotMarkedForEviction = append(podsNotMarkedForEviction, pod)
		}
	}
	return podsNotMarkedForEviction, nil
}

func (r *HumioClusterReconciler) handleUnmarkedEvictions(ctx context.Context, humioHttpClient *humioapi.Client, podsInNodePool []corev1.Pod) error {
	cluster, err := r.HumioClient.GetCluster(ctx, humioHttpClient)
	if err != nil {
		return r.logErrorAndReturn(err, "failed to get humio cluster through the GraphQL API.")
	}
	getCluster := cluster.GetCluster()
	podNameToNodeIdMap := r.matchPodsToHosts(podsInNodePool, getCluster.GetNodes())
	nodesStatus, err := r.getClusterNodesStatus(ctx, humioHttpClient)
	if err != nil {
		return r.logErrorAndReturn(err, "failed to get cluster nodes using GraphQL.")
	}

	for _, pod := range podsInNodePool {
		// Do not mark a pod a HumioNode owns. The Drain strategy makes LogScale report that node as
		// evicted, and this loop would take that for a missing label and write it. Then
		// unmarkPodsForEviction would clear the label and cancel the drain's own request. The drain
		// would never finish. Keep the filter here so every caller gets it.
		if podIsOwnedByHumioNode(&pod) {
			continue
		}
		if pod.Spec.NodeName == "" {
			r.Log.Info(fmt.Sprintf("NodeName is empty for pod %s.", pod.Name))
			continue
		}
		vhost := podNameToNodeIdMap[pod.GetName()]
		marked, err := r.updateEvictionStatus(ctx, nodesStatus, pod, vhost)
		if err != nil {
			return r.logErrorAndReturn(err, fmt.Sprintf("failed to update eviction status for vhost %d", vhost))
		}
		if marked {
			r.Log.Info(fmt.Sprintf("pod %s successfully marked for data eviction.", pod.GetName()))
		}
	}
	return nil
}

func (r *HumioClusterReconciler) unregisterNode(ctx context.Context, hc *humiov1alpha1.HumioCluster, humioHttpClient *humioapi.Client, vhost int) (bool, error) {
	r.Log.Info(fmt.Sprintf("unregistering vhost %d", vhost))

	nodesStatus, err := r.getClusterNodesStatus(ctx, humioHttpClient)
	if err != nil {
		return false, r.logErrorAndReturn(err, "failed to get cluster nodes using GraphQL")
	}

	if registered := r.isNodeRegistered(nodesStatus, vhost); !registered {
		r.Log.Info(fmt.Sprintf("vhost %d is already unregistered", vhost))
		hc.Status.EvictedNodeIds = RemoveIntFromSlice(hc.Status.EvictedNodeIds, vhost) // remove unregistered node from the status list
		err := r.Status().Update(ctx, hc)
		if err != nil {
			r.Log.Error(err, "failed to update cluster status.")
			return false, err
		}
		return true, nil
	}

	if alive := r.isEvictedNodeAlive(nodesStatus, vhost); !alive { // poll check for unregistering
		rawResponse, err := r.HumioClient.UnregisterClusterNode(ctx, humioHttpClient, vhost, false)
		if err != nil {
			return false, r.logErrorAndReturn(err, fmt.Sprintf("failed to unregister vhost %d", vhost))
		}
		response := rawResponse.GetClusterUnregisterNode()
		cluster := response.GetCluster()
		nodes := cluster.GetNodes()

		for _, node := range nodes { // check if node still exists
			if node.GetId() == vhost {
				r.Log.Info(fmt.Sprintf("could not unregister vhost %d. Requeuing...", vhost))
				return false, nil
			}
		}

		hc.Status.EvictedNodeIds = RemoveIntFromSlice(hc.Status.EvictedNodeIds, vhost) // remove unregistered node from the status list
		err = r.Status().Update(ctx, hc)
		if err != nil {
			r.Log.Error(err, "failed to update cluster status.")
			return false, err
		}
		r.Log.Info(fmt.Sprintf("successfully unregistered vhost %d", vhost))
	}
	return true, nil
}

func (r *HumioClusterReconciler) isNodeRegistered(nodesStatus []humiographql.GetEvictionStatusClusterNodesClusterNode, vhost int) bool {
	for _, node := range nodesStatus {
		if node.GetId() == vhost {
			return true
		}
	}
	return false
}

func (r *HumioClusterReconciler) isEvictedNodeAlive(nodesStatus []humiographql.GetEvictionStatusClusterNodesClusterNode, vhost int) bool {
	for i := 0; i < waitForPodTimeoutSeconds; i++ {
		for _, node := range nodesStatus {
			if node.GetId() == vhost {
				reasonsNodeCannotBeSafelyUnregistered := node.GetReasonsNodeCannotBeSafelyUnregistered()
				if !reasonsNodeCannotBeSafelyUnregistered.IsAlive {
					return false
				}
			}
		}
	}

	return true
}

// errRefreshFailed marks a failed RefreshClusterManagementStats call in nodeCanBeSafelyUnregistered.
var errRefreshFailed = errors.New("the forced refresh of the cluster statistics failed")

// nodeCanBeSafelyUnregistered reports whether LogScale has finished moving vhost's data away.
//
// The legacy downscaling loop and the HumioNode drain strategy both call it, so they agree on when
// a node is safe.
//
// It reads GetEvictionStatus first, which is cheap but uses figures LogScale caches. It can report
// a node safe while that node still holds the only copy of a segment. So it asks
// RefreshClusterManagementStats, which forces a recompute, and trusts only that answer.
//
// A node missing from the list is not safe. LogScale cannot see it, so there is no evidence.
//
// It asks once and returns. The caller polls by requeueing. A loop here would block the single
// worker of the HumioNode reconciler, and so every other removal.
func nodeCanBeSafelyUnregistered(ctx context.Context, humioClient humio.Client,
	humioHttpClient *humioapi.Client, vhost int) (bool, error) {
	status, err := humioClient.GetEvictionStatus(ctx, humioHttpClient)
	if err != nil {
		return false, fmt.Errorf("reading the eviction status of vhost %d: %w", vhost, err)
	}

	cluster := status.GetCluster()
	found := false
	for _, node := range cluster.GetNodes() {
		if node.GetId() != vhost {
			continue
		}
		found = true
		reasons := node.GetReasonsNodeCannotBeSafelyUnregistered()
		if reasons.GetHasDataThatExistsOnlyOnThisNode() ||
			reasons.GetHasUnderReplicatedData() ||
			reasons.GetLeadsDigest() {
			return false, nil
		}
	}
	if !found {
		return false, nil
	}

	// The cheap read says yes. Make LogScale recompute before believing it.
	refreshed, err := humioClient.RefreshClusterManagementStats(ctx, humioHttpClient, vhost)
	if err != nil {
		return false, fmt.Errorf("refreshing the cluster statistics for vhost %d: %w: %w", vhost, errRefreshFailed, err)
	}
	stats := refreshed.GetRefreshClusterManagementStats()
	reasons := stats.GetReasonsNodeCannotBeSafelyUnregistered()
	return !reasons.GetLeadsDigest() &&
		!reasons.GetHasUnderReplicatedData() &&
		!reasons.GetHasDataThatExistsOnlyOnThisNode(), nil
}

func (r *HumioClusterReconciler) checkEvictionStatusForPod(ctx context.Context, humioHttpClient *humioapi.Client, vhost int) (bool, error) {
	// This caller polls. nodeCanBeSafelyUnregistered asks once. A failed forced refresh counts as
	// "not safe yet", and the loop asks again. Return it as an error and one failed call ends the
	// reconcile pass, which stops the downscale of a cluster with the HumioNode flag off.
	for i := 0; i < waitForPodTimeoutSeconds; i++ {
		safe, err := nodeCanBeSafelyUnregistered(ctx, r.HumioClient, humioHttpClient, vhost)
		if errors.Is(err, errRefreshFailed) {
			continue
		}
		if err != nil {
			return false, r.logErrorAndReturn(err, "could not get cluster nodes status.")
		}
		if safe {
			return true, nil
		}
	}

	return false, nil
}

// Gracefully removes a LogScale pod from the nodepool using the following steps:
//
//  1. Matches pod names to node ids
//  2. Computes the zone from which the pod will be removed base on the current node allocation
//  3. Iterates through pods and for the first one found in the specified zone, sends an eviction request to the node
//  4. Checks if the eviction has started (with a timeout of 10 seconds)
//  5. If the eviction has started, it periodically checks every 60 seconds if the eviction has been completed
//  6. When the eviction is completed and there is no more data on that node, the node is unregistered from the cluster, and the pod is removed.
func (r *HumioClusterReconciler) markPodForEviction(ctx context.Context, hc *humiov1alpha1.HumioCluster, req ctrl.Request, podsInNodePool []corev1.Pod, nodePoolName string) error {
	// GetCluster gql query returns node ID and Zone
	clusterConfig, err := helpers.NewCluster(ctx, r, hc.Name, "", hc.Namespace, helpers.UseCertManager(), true, false)
	if err != nil {
		return r.logErrorAndReturn(err, "could not create a cluster config for the http client.")
	}
	humioHttpClient := r.HumioClient.GetHumioHttpClient(clusterConfig.Config(), req)
	cluster, err := r.HumioClient.GetCluster(ctx, humioHttpClient)
	if err != nil {
		return r.logErrorAndReturn(err, "failed to get humio cluster through the GraphQL API.")
	}
	getCluster := cluster.GetCluster()
	podNameToNodeIdMap := r.matchPodsToHosts(podsInNodePool, getCluster.GetNodes())

	// Check Node Zones and gets the one with the most nodes. In case of a tie, the first zone is used
	podRemovalZone, err := r.getZoneForPodRemoval(ctx, podsInNodePool)
	if err != nil {
		return r.logErrorAndReturn(err, "failed to get pod removal zone")
	}

	for _, pod := range podsInNodePool {
		podLabel, err := r.getZoneFromPodNode(ctx, pod)
		if podLabel != podRemovalZone || err != nil {
			continue
		}
		if pod.Spec.NodeName == "" {
			r.Log.Info(fmt.Sprintf("NodeName is empty for pod %s.", pod.Name))
			continue
		}
		vhost := podNameToNodeIdMap[pod.GetName()]

		r.Log.Info(fmt.Sprintf("Marking pod %s with associated vhost %d for eviction.", pod.Name, vhost))
		err = r.HumioClient.SetIsBeingEvicted(ctx, humioHttpClient, vhost, true)
		if err != nil {
			return r.logErrorAndReturn(err, fmt.Sprintf("failed to set data eviction for vhost %d", vhost))
		}

		nodesStatus, err := r.getClusterNodesStatus(ctx, humioHttpClient)
		if err != nil {
			return r.logErrorAndReturn(err, "failed to get cluster nodes using GraphQL")
		}

		marked, err := r.updateEvictionStatus(ctx, nodesStatus, pod, vhost)
		if err != nil {
			return r.logErrorAndReturn(err, fmt.Sprintf("failed to update eviction status for vhost %d", vhost))
		}
		if marked {
			r.Log.Info(fmt.Sprintf("pod %s successfully marked for data eviction", pod.GetName()))
		}
		return nil // return after one pod is processed to ensure pods are removed one-by-one
	}

	return r.logErrorAndReturn(err, fmt.Sprintf("No pod was found to be eligible for eviction in this node pool %s", nodePoolName))
}

func (r *HumioClusterReconciler) updateEvictionStatus(ctx context.Context, nodesStatus []humiographql.GetEvictionStatusClusterNodesClusterNode, pod corev1.Pod, vhost int) (bool, error) {
	// wait for eviction status to be updated
	isBeingEvicted := false
	for i := 0; i < waitForPodTimeoutSeconds; i++ {
		for _, node := range nodesStatus {
			if node.GetId() == vhost && *node.GetIsBeingEvicted() {
				isBeingEvicted = true
				break
			}
		}

		if isBeingEvicted { // skip the waiting if marked
			break
		}
		time.Sleep(time.Second * 1)
	}

	if !isBeingEvicted {
		return false, nil
	}

	r.Log.Info(fmt.Sprintf("marking node data eviction in progress for vhost %d", vhost))
	pod.Labels[kubernetes.PodMarkedForDataEviction] = helpers.TrueStr
	pod.Annotations[kubernetes.LogScaleClusterVhost] = strconv.Itoa(vhost)
	err := r.Update(ctx, &pod)
	if err != nil {
		return false, r.logErrorAndReturn(err, fmt.Sprintf("failed to annotated pod %s as 'marked for data eviction'", pod.GetName()))
	}
	return true, nil
}

func (r *HumioClusterReconciler) getClusterNodesStatus(ctx context.Context, humioHttpClient *humioapi.Client) ([]humiographql.GetEvictionStatusClusterNodesClusterNode, error) {
	newClusterStatus, err := r.HumioClient.GetEvictionStatus(ctx, humioHttpClient)
	if err != nil {
		return nil, r.logErrorAndReturn(err, "failed to get eviction status")
	}
	getCluster := newClusterStatus.GetCluster()
	return getCluster.GetNodes(), nil
}

// Matches the set of pods in a node pool to host ids by checking the host URI and availability.
// The result is a map from pod name ---to---> node id (vhost)
func (r *HumioClusterReconciler) matchPodsToHosts(podsInNodePool []corev1.Pod, clusterNodes []humiographql.GetClusterClusterNodesClusterNode) map[string]int {
	vhostToPodMap := make(map[string]int)
	for _, pod := range podsInNodePool {
		for _, node := range clusterNodes {
			if node.GetIsAvailable() {
				podNameFromUri, err := GetPodNameFromNodeUri(node.GetUri())
				if err != nil {
					r.Log.Info(fmt.Sprintf("unable to get pod name from node uri: %s", err))
					continue
				}
				if podNameFromUri == pod.GetName() {
					vhostToPodMap[pod.GetName()] = node.GetId()
				}
			}
		}
	}
	return vhostToPodMap
}

func (r *HumioClusterReconciler) getZoneFromPodNode(ctx context.Context, pod corev1.Pod) (string, error) {
	if pod.Spec.NodeName == "" {
		return "", errors.New("pod node name is empty. Cannot properly compute Zone distribution for pods")
	}
	podNode, err := kubernetes.GetNode(ctx, r.Client, pod.Spec.NodeName)
	if err != nil || podNode == nil {
		return "", r.logErrorAndReturn(err, fmt.Sprintf("could not get Node for pod %s.", pod.Name))
	}
	return podNode.Labels[corev1.LabelTopologyZone], nil
}

func (r *HumioClusterReconciler) getZoneForPodRemoval(ctx context.Context, podsInNodePool []corev1.Pod) (string, error) {
	zoneCount := map[string]int{}
	for _, pod := range podsInNodePool {
		nodeLabel, err := r.getZoneFromPodNode(ctx, pod)
		if err != nil || nodeLabel == "" {
			return "", err
		}
		if _, ok := zoneCount[nodeLabel]; !ok {
			zoneCount[nodeLabel] = 0
		}
		zoneCount[nodeLabel]++
	}

	zoneForPodRemoval, err := GetKeyWithHighestValue(zoneCount)
	if err != nil {
		return "", errors.New("could compute find zone for pod removal")
	}
	return zoneForPodRemoval, nil
}

func (r *HumioClusterReconciler) ensurePersistentVolumeClaimsExist(ctx context.Context, hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool) error {
	if !hnp.PVCsEnabled() {
		r.Log.Info("pvcs are disabled. skipping")
		return nil
	}

	r.Log.Info("ensuring pvcs")
	foundPersistentVolumeClaims, err := kubernetes.ListPersistentVolumeClaims(ctx, r, hnp.GetNamespace(), hnp.GetNodePoolLabels())
	if err != nil {
		return r.logErrorAndReturn(err, "failed to list pvcs")
	}
	filteredPersistentVolumeClaims, err := filterSchedulablePVCs(ctx, r.Client, r.Log, foundPersistentVolumeClaims)
	if err != nil {
		return r.logErrorAndReturn(err, "failed to filter pvcs")
	}
	r.Log.Info(fmt.Sprintf("found %d pvcs", len(filteredPersistentVolumeClaims)))

	if len(filteredPersistentVolumeClaims) < hnp.GetNodeCount() {
		r.Log.Info(fmt.Sprintf("pvc count of %d is less than %d. adding more", len(filteredPersistentVolumeClaims), hnp.GetNodeCount()))
		pvc := constructPersistentVolumeClaim(hnp)
		if err := controllerutil.SetControllerReference(hc, pvc, r.Scheme()); err != nil {
			return r.logErrorAndReturn(err, "could not set controller reference")
		}
		r.Log.Info(fmt.Sprintf("creating pvc: %s", pvc.Name))
		if err = r.Create(ctx, pvc); err != nil {
			return r.logErrorAndReturn(err, "unable to create pvc")
		}
		r.Log.Info(fmt.Sprintf("successfully created pvc %s for HumioCluster %s", pvc.Name, hnp.GetNodePoolName()))
		humioClusterPrometheusMetrics.Counters.PvcsCreated.Inc()

		if err = r.waitForNewPvc(ctx, hnp, pvc); err != nil {
			return r.logErrorAndReturn(err, "unable to create pvc")
		}
		return nil
	}

	// TODO: what should happen if we have more pvcs than are expected?
	return nil
}

func (r *HumioClusterReconciler) ensureValidHumioVersion(hnp *HumioNodePool) error {
	hv := HumioVersionFromString(hnp.GetImage())
	if ok, _ := hv.AtLeast(HumioVersionMinimumSupported); !ok {
		return r.logErrorAndReturn(fmt.Errorf("unsupported Humio version: %s", hv.version.String()), fmt.Sprintf("Humio version must be at least %s", HumioVersionMinimumSupported))
	}
	return nil
}

func (r *HumioClusterReconciler) ensureValidStorageConfiguration(hnp *HumioNodePool) error {
	if hnp.GetNodeCount() <= 0 {
		return nil
	}

	errInvalidStorageConfiguration := fmt.Errorf("exactly one of dataVolumeSource and dataVolumePersistentVolumeClaimSpecTemplate must be set")

	emptyVolumeSource := corev1.VolumeSource{}
	emptyDataVolumePersistentVolumeClaimSpecTemplate := corev1.PersistentVolumeClaimSpec{}

	if reflect.DeepEqual(hnp.GetDataVolumeSource(), emptyVolumeSource) &&
		reflect.DeepEqual(hnp.GetDataVolumePersistentVolumeClaimSpecTemplateRAW(), emptyDataVolumePersistentVolumeClaimSpecTemplate) {
		return r.logErrorAndReturn(errInvalidStorageConfiguration, "no storage configuration provided")
	}

	if !reflect.DeepEqual(hnp.GetDataVolumeSource(), emptyVolumeSource) &&
		!reflect.DeepEqual(hnp.GetDataVolumePersistentVolumeClaimSpecTemplateRAW(), emptyDataVolumePersistentVolumeClaimSpecTemplate) {
		return r.logErrorAndReturn(errInvalidStorageConfiguration, "conflicting storage configuration provided")
	}

	return nil
}

func (r *HumioClusterReconciler) getDesiredLicenseString(ctx context.Context, hc *humiov1alpha1.HumioCluster) (string, error) {
	licenseSecretKeySelector := licenseSecretKeyRefOrDefault(hc)
	if licenseSecretKeySelector == nil {
		return "", fmt.Errorf("no license secret key selector provided")
	}

	licenseSecret, err := kubernetes.GetSecret(ctx, r, licenseSecretKeySelector.Name, hc.Namespace)
	if err != nil {
		return "", r.logErrorAndReturn(err, "could not get license")
	}
	if _, ok := licenseSecret.Data[licenseSecretKeySelector.Key]; !ok {
		return "", r.logErrorAndReturn(err, "could not get license")
	}

	if hc.Status.State == humiov1alpha1.HumioClusterStateConfigError {
		if _, err := r.updateStatus(ctx, r.Status(), hc, statusOptions().
			withState(humiov1alpha1.HumioClusterStateRunning)); err != nil {
			r.Log.Error(err, fmt.Sprintf("failed to set state to %s", humiov1alpha1.HumioClusterStateRunning))
		}
	}

	return string(licenseSecret.Data[licenseSecretKeySelector.Key]), nil
}

func (r *HumioClusterReconciler) verifyHumioClusterConfigurationIsValid(ctx context.Context, hc *humiov1alpha1.HumioCluster, humioNodePools HumioNodePoolList) (reconcile.Result, error) {
	for _, pool := range humioNodePools.Filter(NodePoolFilterHasNode) {
		if err := r.setImageFromSource(ctx, pool); err != nil {
			r.Log.Info(fmt.Sprintf("failed to setImageFromSource, so setting ConfigError err=%v", err))
			return r.updateStatus(ctx, r.Status(), hc, statusOptions().
				withMessage(err.Error()).
				withNodePoolState(humiov1alpha1.HumioClusterStateConfigError, pool.GetNodePoolName(), pool.GetDesiredPodRevision(), pool.GetDesiredPodHash(), pool.GetDesiredBootstrapTokenHash(), pool.GetZoneUnderMaintenance()))
		}

		// Validate extraKafkaConfigs after image resolution to ensure we have the correct version
		if err := pool.validateExtraKafkaConfigsForVersion(); err != nil {
			r.Log.Error(err, "extraKafkaConfigs validation failed", "cluster", hc.Name, "nodePool", pool.GetNodePoolName())
			return r.updateStatus(ctx, r.Status(), hc, statusOptions().
				withMessage(err.Error()).
				withNodePoolState(humiov1alpha1.HumioClusterStateConfigError, pool.GetNodePoolName(), pool.GetDesiredPodRevision(), pool.GetDesiredPodHash(), pool.GetDesiredBootstrapTokenHash(), pool.GetZoneUnderMaintenance()))
		}
		if err := r.ensureValidHumioVersion(pool); err != nil {
			r.Log.Info(fmt.Sprintf("ensureValidHumioVersion failed, so setting ConfigError err=%v", err))
			return r.updateStatus(ctx, r.Status(), hc, statusOptions().
				withMessage(err.Error()).
				withNodePoolState(humiov1alpha1.HumioClusterStateConfigError, pool.GetNodePoolName(), pool.GetDesiredPodRevision(), pool.GetDesiredPodHash(), pool.GetDesiredBootstrapTokenHash(), pool.GetZoneUnderMaintenance()))
		}
		if err := r.ensureValidStorageConfiguration(pool); err != nil {
			r.Log.Info(fmt.Sprintf("ensureValidStorageConfiguration failed, so setting ConfigError err=%v", err))
			return r.updateStatus(ctx, r.Status(), hc, statusOptions().
				withMessage(err.Error()).
				withNodePoolState(humiov1alpha1.HumioClusterStateConfigError, pool.GetNodePoolName(), pool.GetDesiredPodRevision(), pool.GetDesiredPodHash(), pool.GetDesiredBootstrapTokenHash(), pool.GetZoneUnderMaintenance()))
		}
	}

	for _, fun := range []ctxHumioClusterFunc{
		r.ensureLicenseIsValid,
		r.ensureHeadlessServiceExists,
		r.ensureInternalServiceExists,
		r.ensureWorkloadLabels,
		r.ensureWorkloadTypeServices,
		r.ensureWorkloadTypeHeadlessServices,
		r.cleanupUnusedWorkloadTypeServices,
		r.validateUserDefinedServiceAccountsExists,
	} {
		if err := fun(ctx, hc); err != nil {
			r.Log.Info(fmt.Sprintf("someFunc failed, so setting ConfigError err=%v", err))
			return r.updateStatus(ctx, r.Status(), hc, statusOptions().
				withMessage(err.Error()).
				withState(humiov1alpha1.HumioClusterStateConfigError))
		}
	}

	if len(humioNodePools.Filter(NodePoolFilterHasNode)) > 0 {
		if err := r.ensureNodePoolSpecificResourcesHaveLabelWithNodePoolName(ctx, humioNodePools.Filter(NodePoolFilterHasNode)[0]); err != nil {
			r.Log.Info(fmt.Sprintf("ensureNodePoolSpecificResourcesHaveLabelWithNodePoolName failed, so setting ConfigError err=%v", err))
			return r.updateStatus(ctx, r.Status(), hc, statusOptions().
				withMessage(err.Error()).
				withState(humiov1alpha1.HumioClusterStateConfigError))
		}
	}

	if err := r.validateNodeCount(hc, humioNodePools.Items); err != nil {
		r.Log.Info(fmt.Sprintf("validateNodeCount failed, so setting ConfigError err=%v", err))
		return r.updateStatus(ctx, r.Status(), hc, statusOptions().
			withMessage(err.Error()).
			withState(humiov1alpha1.HumioClusterStateConfigError))
	}

	for _, pool := range humioNodePools.Items {
		if err := r.validateInitialPodSpec(pool); err != nil {
			r.Log.Info(fmt.Sprintf("validateInitialPodSpec failed, so setting ConfigError err=%v", err))
			return r.updateStatus(ctx, r.Status(), hc, statusOptions().
				withMessage(err.Error()).
				withNodePoolState(humiov1alpha1.HumioClusterStateConfigError, pool.GetNodePoolName(), pool.GetDesiredPodRevision(), pool.GetDesiredPodHash(), pool.GetDesiredBootstrapTokenHash(), pool.GetZoneUnderMaintenance()))
		}
	}
	return reconcile.Result{}, nil
}

func (r *HumioClusterReconciler) cleanupUnusedResources(ctx context.Context, hc *humiov1alpha1.HumioCluster, humioNodePools HumioNodePoolList) (reconcile.Result, error) {
	for _, hnp := range humioNodePools.Items {
		if err := r.ensureOrphanedPvcsAreDeleted(ctx, hc, hnp); err != nil {
			return r.updateStatus(ctx, r.Status(), hc, statusOptions().
				withMessage(err.Error()))
		}

		if hnp.GetExtraKafkaConfigs() == "" {
			extraKafkaConfigsConfigMap, err := kubernetes.GetConfigMap(ctx, r, hnp.GetExtraKafkaConfigsConfigMapName(), hc.Namespace)
			if err == nil {
				if err = r.Delete(ctx, &extraKafkaConfigsConfigMap); err != nil {
					return r.updateStatus(ctx, r.Status(), hc, statusOptions().
						withMessage(err.Error()))
				}
			}
		}
	}

	for _, hnp := range humioNodePools.Items {
		if hnp.GetViewGroupPermissions() == "" {
			viewGroupPermissionsConfigMap, err := kubernetes.GetConfigMap(ctx, r, hnp.GetViewGroupPermissionsConfigMapName(), hc.Namespace)
			if err == nil {
				if err = r.Delete(ctx, &viewGroupPermissionsConfigMap); err != nil {
					return r.updateStatus(ctx, r.Status(), hc, statusOptions().
						withMessage(err.Error()))
				}
				break // only need to delete it once, since all node pools reference the same underlying configmap
			}
		}
	}

	for _, hnp := range humioNodePools.Items {
		if hnp.GetRolePermissions() == "" {
			rolePermissionsConfigMap, err := kubernetes.GetConfigMap(ctx, r, hnp.GetRolePermissionsConfigMapName(), hc.Namespace)
			if err == nil {
				if err = r.Delete(ctx, &rolePermissionsConfigMap); err != nil {
					return r.updateStatus(ctx, r.Status(), hc, statusOptions().
						withMessage(err.Error()))
				}
				break // only need to delete it once, since all node pools reference the same underlying configmap
			}
		}
	}

	for _, nodePool := range humioNodePools.Filter(NodePoolFilterDoesNotHaveNodes) {
		if err := r.cleanupUnusedService(ctx, nodePool); err != nil {
			return r.updateStatus(ctx, r.Status(), hc, statusOptions().
				withMessage(err.Error()))
		}
	}

	for _, fun := range []ctxHumioClusterFunc{
		r.cleanupUnusedTLSCertificates,
		r.cleanupUnusedTLSSecrets,
		r.cleanupUnusedCAIssuer,
	} {
		if err := fun(ctx, hc); err != nil {
			return r.updateStatus(ctx, r.Status(), hc, statusOptions().
				withMessage(err.Error()))
		}
	}

	return reconcile.Result{}, nil
}

func (r *HumioClusterReconciler) constructPodAttachments(ctx context.Context, hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool) (*podAttachments, reconcile.Result, error) {
	attachments := &podAttachments{}

	if hnp.DataVolumePersistentVolumeClaimSpecTemplateIsSetByUser() {
		attachments.dataVolumeSource = hnp.GetDataVolumePersistentVolumeClaimSpecTemplate("")
	}

	envVarSourceData, secretKeyIndex, err := getEnvVarSource(ctx, r.Client, hnp)
	if err != nil {
		result, _ := r.updateStatus(ctx, r.Status(), hc, statusOptions().
			withMessage(r.logErrorAndReturn(err, "got error when getting pod envVarSource").Error()).
			withState(humiov1alpha1.HumioClusterStateConfigError))
		return nil, result, err
	}
	if envVarSourceData != nil {
		attachments.envVarSourceData = envVarSourceData
	}
	attachments.secretKeyIndex = secretKeyIndex

	humioBootstrapTokens, err := kubernetes.ListHumioBootstrapTokens(ctx, r.Client, hc.GetNamespace(), kubernetes.LabelsForHumioBootstrapToken(hc.GetName()))
	if err != nil {
		return nil, reconcile.Result{}, r.logErrorAndReturn(err, "failed to get bootstrap token")
	}
	if len(humioBootstrapTokens) > 0 {
		if humioBootstrapTokens[0].Status.State == humiov1alpha1.HumioBootstrapTokenStateReady {
			attachments.bootstrapTokenSecretReference.secretReference = humioBootstrapTokens[0].Status.HashedTokenSecretKeyRef.SecretKeyRef
			bootstrapTokenHash, err := getDesiredBootstrapTokenHash(ctx, r.Client, r.Log, hc)
			if err != nil {
				return nil, reconcile.Result{}, r.logErrorAndReturn(err, "unable to find bootstrap token secret")
			}
			attachments.bootstrapTokenSecretReference.hash = bootstrapTokenHash
		}
	}

	return attachments, reconcile.Result{}, nil
}

func (r *HumioClusterReconciler) logErrorAndReturn(err error, msg string) error {
	r.Log.Error(err, msg)
	return fmt.Errorf("%s: %w", msg, err)
}

// mergeEnvVars returns a slice of environment variables.
// In case of a duplicate variable name, precedence is given to the value defined in into.
func mergeEnvVars(from, into []corev1.EnvVar) []corev1.EnvVar {
	var add bool
	if len(into) == 0 {
		return from
	}
	for _, commonVar := range from {
		for _, nodeVar := range into {
			if commonVar.Name == nodeVar.Name {
				add = false
				break
			}
			add = true
		}
		if add {
			into = append(into, commonVar)
		}
		add = false
	}
	return into
}

func getHumioNodePoolManagers(hc *humiov1alpha1.HumioCluster) HumioNodePoolList {
	var humioNodePools HumioNodePoolList
	humioNodePools.Add(NewHumioNodeManagerFromHumioCluster(hc))
	for idx := range hc.Spec.NodePools {
		humioNodePools.Add(NewHumioNodeManagerFromHumioNodePool(hc, &hc.Spec.NodePools[idx]))
	}
	return humioNodePools
}

// reconcileSinglePDB handles creation/update of a PDB for a single node pool
func (r *HumioClusterReconciler) reconcileSinglePDB(ctx context.Context, hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool) error {
	pdbSpec := hnp.GetPodDisruptionBudget()
	pdbName := hnp.GetPodDisruptionBudgetName()
	if pdbSpec == nil {
		r.Log.Info("PDB not configured by user, deleting any existing PDB", "nodePool", hnp.GetNodePoolName(), "pdb", pdbName)
		currentPDB := &policyv1.PodDisruptionBudget{}
		err := r.Get(ctx, client.ObjectKey{Name: pdbName, Namespace: hc.Namespace}, currentPDB)
		if err == nil {
			if delErr := r.Delete(ctx, currentPDB); delErr != nil {
				return fmt.Errorf("failed to delete orphaned PDB %s/%s: %w", hc.Namespace, pdbName, delErr)
			}
			r.Log.Info("deleted orphaned PDB", "pdb", pdbName)
		} else if !k8serrors.IsNotFound(err) {
			return fmt.Errorf("failed to get PDB %s/%s: %w", hc.Namespace, pdbName, err)
		}
		return nil
	}

	pods, err := kubernetes.ListPods(ctx, r, hc.Namespace, kubernetes.MatchingLabelsForHumio(hc.Name))
	if err != nil {
		return fmt.Errorf("failed to list pods: %w", err)
	}

	if len(pods) == 0 {
		r.Log.Info("no pods found, skipping PDB creation")
		return nil
	}

	desiredPDB := r.constructPDB(hc, hnp, pdbSpec)

	freezeEnabled := pdbSpec.FreezeDuringUpdate != nil && *pdbSpec.FreezeDuringUpdate

	op, err := r.createOrUpdatePDB(ctx, hc, desiredPDB)
	if err != nil {
		return err
	}

	if freezeEnabled && isFreezeState(hnp.GetState()) &&
		(op == controllerutil.OperationResultCreated || op == controllerutil.OperationResultUpdated) {
		r.Log.Info("PDB freeze activated",
			"nodePool", hnp.GetNodePoolName(),
			"minAvailable", desiredPDB.Spec.MinAvailable)
	}

	if freezeEnabled && !isFreezeState(hnp.GetState()) &&
		op == controllerutil.OperationResultUpdated {
		r.Log.Info("PDB freeze released",
			"nodePool", hnp.GetNodePoolName(),
			"minAvailable", desiredPDB.Spec.MinAvailable,
			"maxUnavailable", desiredPDB.Spec.MaxUnavailable)
	}

	return nil
}

// constructPDB creates a PodDisruptionBudget object for a given HumioCluster and HumioNodePool.
func (r *HumioClusterReconciler) constructPDB(hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool, pdbSpec *humiov1alpha1.HumioPodDisruptionBudgetSpec) *policyv1.PodDisruptionBudget {
	pdbName := hnp.GetPodDisruptionBudgetName()

	selector := &metav1.LabelSelector{
		MatchLabels: kubernetes.MatchingLabelsForHumioNodePool(hc.Name, hnp.GetNodePoolName()),
	}

	minAvail, maxUnavail := effectiveMinAvailable(
		hnp.GetState(),
		pdbSpec.MinAvailable,
		pdbSpec.MaxUnavailable,
		hnp.GetNodeCount(),
		pdbSpec.FreezeDuringUpdate,
	)

	if minAvail == nil && maxUnavail == nil {
		defaultMin := intstr.FromInt32(1)
		minAvail = &defaultMin
	}

	pdb := &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{
			Name:      pdbName,
			Namespace: hc.Namespace,
			Labels:    hnp.GetNodePoolLabels(),
		},
		Spec: policyv1.PodDisruptionBudgetSpec{
			Selector:       selector,
			MinAvailable:   minAvail,
			MaxUnavailable: maxUnavail,
		},
	}

	return pdb
}

// createOrUpdatePDB creates or updates a PodDisruptionBudget using the
// two-variable pattern. The bare lookup key receives live state from
// CreateOrUpdate; the mutate closure copies desired fields onto it.
func (r *HumioClusterReconciler) createOrUpdatePDB(ctx context.Context, hc *humiov1alpha1.HumioCluster, desired *policyv1.PodDisruptionBudget) (controllerutil.OperationResult, error) {
	existing := &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{
			Name:      desired.Name,
			Namespace: desired.Namespace,
		},
	}

	op, err := controllerutil.CreateOrUpdate(ctx, r.Client, existing, func() error {
		if err := controllerutil.SetControllerReference(hc, existing, r.Scheme()); err != nil {
			return fmt.Errorf("failed to set owner reference on PDB %s/%s: %w", existing.Namespace, existing.Name, err)
		}
		existing.Labels = desired.Labels
		existing.Annotations = desired.Annotations
		existing.Spec.Selector = desired.Spec.Selector
		existing.Spec.MinAvailable = desired.Spec.MinAvailable
		existing.Spec.MaxUnavailable = desired.Spec.MaxUnavailable
		return nil
	})
	if err != nil {
		r.Log.Error(err, "failed to create or update PDB", "pdb", desired.Name)
		return controllerutil.OperationResultNone, fmt.Errorf("failed to create or update PDB %s/%s: %w", desired.Namespace, desired.Name, err)
	}
	if op == controllerutil.OperationResultCreated || op == controllerutil.OperationResultUpdated {
		r.Log.Info("PDB reconciled",
			"pdb", desired.Name,
			"operation", string(op),
			"minAvailable", desired.Spec.MinAvailable,
			"maxUnavailable", desired.Spec.MaxUnavailable)
	}
	return op, nil
}

// findDuplicateEnvVars checks if there are duplicate environment variables in the provided list
// and returns a map of variable names to the count of their occurrences (for those with count > 1)
func findDuplicateEnvVars(envVars []corev1.EnvVar) map[string]int {
	envVarCount := make(map[string]int)
	duplicates := make(map[string]int)

	// Count occurrences of each environment variable
	for _, envVar := range envVars {
		envVarCount[envVar.Name]++
		// If we've seen this variable before, mark it as a duplicate
		if envVarCount[envVar.Name] > 1 {
			duplicates[envVar.Name] = envVarCount[envVar.Name]
		}
	}

	return duplicates
}

// GetDuplicateEnvVarsErrorMessage returns a formatted error message for duplicate environment variables
func GetDuplicateEnvVarsErrorMessage(duplicates map[string]int) string {
	if len(duplicates) == 0 {
		return ""
	}

	message := "Duplicate environment variables found in HumioCluster spec: "

	// Sort the keys to ensure consistent order
	keys := make([]string, 0, len(duplicates))
	for name := range duplicates {
		keys = append(keys, name)
	}
	sort.Strings(keys)

	for _, name := range keys {
		message += fmt.Sprintf("'%s' appears %d times, ", name, duplicates[name])
	}

	// Remove trailing comma and space
	return message[:len(message)-2]
}

// ensureTelemetryResources manages both HumioTelemetryCollection and HumioTelemetryExport resources for the cluster when telemetry is enabled
func (r *HumioClusterReconciler) ensureTelemetryResources(ctx context.Context, hc *humiov1alpha1.HumioCluster) (reconcile.Result, error) {
	emptyResult := reconcile.Result{}

	// Check if telemetry is enabled (by having HumioTelemetryConfig set)
	if hc.Spec.TelemetryConfig == nil {
		// Telemetry is disabled, ensure no telemetry resources exist
		return r.cleanupTelemetryResources(ctx, hc)
	}

	// Telemetry is enabled, ensure both collection and export resources exist
	if result, err := r.createOrUpdateTelemetryCollection(ctx, hc); result != emptyResult || err != nil {
		return result, err
	}

	if result, err := r.createOrUpdateTelemetryExport(ctx, hc); result != emptyResult || err != nil {
		return result, err
	}

	// Sync status from both resources back to HumioCluster
	return r.syncHumioTelemetryStatus(ctx, hc)
}

// cleanupTelemetryResources removes both HumioTelemetryCollection and HumioTelemetryExport resources when telemetry is disabled
func (r *HumioClusterReconciler) cleanupTelemetryResources(ctx context.Context, hc *humiov1alpha1.HumioCluster) (reconcile.Result, error) {
	collectionName := fmt.Sprintf("%s-telemetry-collection", hc.Name)
	exportName := fmt.Sprintf("%s-telemetry-export", hc.Name)

	// Clean up collection resource
	htc := &humiov1alpha1.HumioTelemetryCollection{}
	err := r.Get(ctx, types.NamespacedName{Name: collectionName, Namespace: hc.Namespace}, htc)
	if err != nil && !k8serrors.IsNotFound(err) {
		return reconcile.Result{}, fmt.Errorf("failed to get telemetry collection resource: %w", err)
	}
	if err == nil {
		r.Log.Info("Deleting HumioTelemetryCollection resource", "name", collectionName)
		if err := r.Delete(ctx, htc); err != nil && !k8serrors.IsNotFound(err) {
			return reconcile.Result{}, fmt.Errorf("failed to delete telemetry collection resource: %w", err)
		}
	}

	// Clean up export resource
	hte := &humiov1alpha1.HumioTelemetryExport{}
	err = r.Get(ctx, types.NamespacedName{Name: exportName, Namespace: hc.Namespace}, hte)
	if err != nil && !k8serrors.IsNotFound(err) {
		return reconcile.Result{}, fmt.Errorf("failed to get telemetry export resource: %w", err)
	}
	if err == nil {
		r.Log.Info("Deleting HumioTelemetryExport resource", "name", exportName)
		if err := r.Delete(ctx, hte); err != nil && !k8serrors.IsNotFound(err) {
			return reconcile.Result{}, fmt.Errorf("failed to delete telemetry export resource: %w", err)
		}
	}

	// Clear telemetry status from cluster
	if hc.Status.TelemetryStatus != nil {
		hc.Status.TelemetryStatus = nil
		return reconcile.Result{Requeue: true}, r.Status().Update(ctx, hc) //nolint:staticcheck // SA1019: Requeue is deprecated; migration to RequeueAfter tracked as follow-up
	}

	return reconcile.Result{}, nil
}

// createOrUpdateTelemetryCollection creates or updates the HumioTelemetryCollection resource
func (r *HumioClusterReconciler) createOrUpdateTelemetryCollection(ctx context.Context, hc *humiov1alpha1.HumioCluster) (reconcile.Result, error) {
	collectionName := fmt.Sprintf("%s-telemetry-collection", hc.Name)

	// Validate telemetry configuration
	if err := r.validateHumioTelemetryConfiguration(hc); err != nil {
		return reconcile.Result{}, fmt.Errorf("telemetry configuration validation failed: %w", err)
	}

	// Check if collection resource already exists
	htc := &humiov1alpha1.HumioTelemetryCollection{}
	err := r.Get(ctx, types.NamespacedName{Name: collectionName, Namespace: hc.Namespace}, htc)
	if err != nil && !k8serrors.IsNotFound(err) {
		return reconcile.Result{}, fmt.Errorf("failed to get telemetry collection resource: %w", err)
	}

	if k8serrors.IsNotFound(err) {
		// Create new collection resource
		return r.createTelemetryCollectionResource(ctx, hc, collectionName)
	}

	// Update existing collection resource if needed
	return r.updateTelemetryCollectionResource(ctx, hc, htc)
}

// createTelemetryCollectionResource creates a new HumioTelemetryCollection resource
func (r *HumioClusterReconciler) createTelemetryCollectionResource(ctx context.Context, hc *humiov1alpha1.HumioCluster, collectionName string) (reconcile.Result, error) {
	r.Log.Info("Creating HumioTelemetryCollection resource", "name", collectionName)

	// Convert HumioCluster telemetry config to HumioTelemetryCollection spec
	htc := &humiov1alpha1.HumioTelemetryCollection{
		ObjectMeta: metav1.ObjectMeta{
			Name:      collectionName,
			Namespace: hc.Namespace,
			Labels:    kubernetes.LabelsForHumio(hc.Name),
		},
		Spec: humiov1alpha1.HumioTelemetryCollectionSpec{
			ClusterIdentifier:  hc.Spec.TelemetryConfig.ClusterIdentifier,
			ManagedClusterName: hc.Name,
		},
	}

	// Convert collections
	for _, collection := range hc.Spec.TelemetryConfig.Collections {
		htc.Spec.Collections = append(htc.Spec.Collections, humiov1alpha1.CollectionConfig(collection))
	}

	// Set owner reference
	if err := controllerutil.SetControllerReference(hc, htc, r.Scheme()); err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to set owner reference on collection: %w", err)
	}

	// Create the resource
	if err := r.Create(ctx, htc); err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to create telemetry collection resource: %w", err)
	}

	r.Log.Info("Successfully created HumioTelemetryCollection resource", "name", collectionName)
	return reconcile.Result{Requeue: true}, nil //nolint:staticcheck // SA1019: Requeue is deprecated; migration to RequeueAfter tracked as follow-up
}

// updateTelemetryCollectionResource updates an existing HumioTelemetryCollection resource if needed
func (r *HumioClusterReconciler) updateTelemetryCollectionResource(ctx context.Context, hc *humiov1alpha1.HumioCluster, htc *humiov1alpha1.HumioTelemetryCollection) (reconcile.Result, error) {
	needsUpdate := false

	// Check if cluster identifier changed
	if htc.Spec.ClusterIdentifier != hc.Spec.TelemetryConfig.ClusterIdentifier {
		htc.Spec.ClusterIdentifier = hc.Spec.TelemetryConfig.ClusterIdentifier
		needsUpdate = true
	}

	// Check if collections changed
	if len(htc.Spec.Collections) != len(hc.Spec.TelemetryConfig.Collections) {
		needsUpdate = true
	} else {
		for i, collection := range hc.Spec.TelemetryConfig.Collections {
			if i >= len(htc.Spec.Collections) ||
				htc.Spec.Collections[i].Interval != collection.Interval ||
				!slices.Equal(htc.Spec.Collections[i].Include, collection.Include) {
				needsUpdate = true
				break
			}
		}
	}

	if needsUpdate {
		r.Log.Info("Updating HumioTelemetryCollection resource", "name", htc.Name)

		// Update collections
		htc.Spec.Collections = nil
		for _, collection := range hc.Spec.TelemetryConfig.Collections {
			htc.Spec.Collections = append(htc.Spec.Collections, humiov1alpha1.CollectionConfig(collection))
		}

		if err := r.Update(ctx, htc); err != nil {
			return reconcile.Result{}, fmt.Errorf("failed to update telemetry collection resource: %w", err)
		}

		r.Log.Info("Successfully updated HumioTelemetryCollection resource", "name", htc.Name)
		return reconcile.Result{Requeue: true}, nil //nolint:staticcheck // SA1019: Requeue is deprecated; migration to RequeueAfter tracked as follow-up
	}

	return reconcile.Result{}, nil
}

// createOrUpdateTelemetryExport creates or updates the HumioTelemetryExport resource
func (r *HumioClusterReconciler) createOrUpdateTelemetryExport(ctx context.Context, hc *humiov1alpha1.HumioCluster) (reconcile.Result, error) {
	exportName := fmt.Sprintf("%s-telemetry-export", hc.Name)
	collectionName := fmt.Sprintf("%s-telemetry-collection", hc.Name)

	// Check if export resource already exists
	hte := &humiov1alpha1.HumioTelemetryExport{}
	err := r.Get(ctx, types.NamespacedName{Name: exportName, Namespace: hc.Namespace}, hte)
	if err != nil && !k8serrors.IsNotFound(err) {
		return reconcile.Result{}, fmt.Errorf("failed to get telemetry export resource: %w", err)
	}

	if k8serrors.IsNotFound(err) {
		// Create new export resource
		return r.createTelemetryExportResource(ctx, hc, exportName, collectionName)
	}

	// Update existing export resource if needed
	return r.updateTelemetryExportResource(ctx, hc, hte, collectionName)
}

// createTelemetryExportResource creates a new HumioTelemetryExport resource
func (r *HumioClusterReconciler) createTelemetryExportResource(ctx context.Context, hc *humiov1alpha1.HumioCluster, exportName, collectionName string) (reconcile.Result, error) {
	r.Log.Info("Creating HumioTelemetryExport resource", "name", exportName)

	// Convert HumioCluster telemetry config to HumioTelemetryExport spec
	hte := &humiov1alpha1.HumioTelemetryExport{
		ObjectMeta: metav1.ObjectMeta{
			Name:      exportName,
			Namespace: hc.Namespace,
			Labels:    kubernetes.LabelsForHumio(hc.Name),
		},
		Spec: humiov1alpha1.HumioTelemetryExportSpec{
			RemoteReport: humiov1alpha1.HumioTelemetryRemoteReportConfig{
				URL:   hc.Spec.TelemetryConfig.RemoteReport.URL,
				Token: hc.Spec.TelemetryConfig.RemoteReport.Token,
			},
			SendCollectionErrors: func() *bool { b := true; return &b }(), // Default to true
			RegisteredCollections: []humiov1alpha1.HumioTelemetryCollectionReference{{
				Name: collectionName,
				// Namespace defaults to export's namespace (same as HumioCluster)
			}},
		},
	}

	// Set owner reference
	if err := controllerutil.SetControllerReference(hc, hte, r.Scheme()); err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to set owner reference on export: %w", err)
	}

	// Create the resource
	if err := r.Create(ctx, hte); err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to create telemetry export resource: %w", err)
	}

	r.Log.Info("Successfully created HumioTelemetryExport resource", "name", exportName)
	return reconcile.Result{Requeue: true}, nil //nolint:staticcheck // SA1019: Requeue is deprecated; migration to RequeueAfter tracked as follow-up
}

// updateTelemetryExportResource updates an existing HumioTelemetryExport resource if needed
func (r *HumioClusterReconciler) updateTelemetryExportResource(ctx context.Context, hc *humiov1alpha1.HumioCluster, hte *humiov1alpha1.HumioTelemetryExport, collectionName string) (reconcile.Result, error) {
	needsUpdate := false

	// Check if remote report config changed
	if hte.Spec.RemoteReport.URL != hc.Spec.TelemetryConfig.RemoteReport.URL {
		hte.Spec.RemoteReport.URL = hc.Spec.TelemetryConfig.RemoteReport.URL
		needsUpdate = true
	}

	// Check if token reference changed
	if hte.Spec.RemoteReport.Token.SecretKeyRef == nil ||
		hc.Spec.TelemetryConfig.RemoteReport.Token.SecretKeyRef == nil ||
		hte.Spec.RemoteReport.Token.SecretKeyRef.Name != hc.Spec.TelemetryConfig.RemoteReport.Token.SecretKeyRef.Name ||
		hte.Spec.RemoteReport.Token.SecretKeyRef.Key != hc.Spec.TelemetryConfig.RemoteReport.Token.SecretKeyRef.Key {
		hte.Spec.RemoteReport.Token = hc.Spec.TelemetryConfig.RemoteReport.Token
		needsUpdate = true
	}

	// Check if registered collections need updating (should reference the collection created by this cluster)
	expectedCollection := humiov1alpha1.HumioTelemetryCollectionReference{Name: collectionName}
	if len(hte.Spec.RegisteredCollections) != 1 || hte.Spec.RegisteredCollections[0].Name != expectedCollection.Name {
		hte.Spec.RegisteredCollections = []humiov1alpha1.HumioTelemetryCollectionReference{expectedCollection}
		needsUpdate = true
	}

	if needsUpdate {
		r.Log.Info("Updating HumioTelemetryExport resource", "name", hte.Name)

		if err := r.Update(ctx, hte); err != nil {
			return reconcile.Result{}, fmt.Errorf("failed to update telemetry export resource: %w", err)
		}

		r.Log.Info("Successfully updated HumioTelemetryExport resource", "name", hte.Name)
		return reconcile.Result{Requeue: true}, nil //nolint:staticcheck // SA1019: Requeue is deprecated; migration to RequeueAfter tracked as follow-up
	}

	return reconcile.Result{}, nil
}

// syncHumioTelemetryStatus syncs status from all related collection and export resources back to HumioCluster
func (r *HumioClusterReconciler) syncHumioTelemetryStatus(ctx context.Context, hc *humiov1alpha1.HumioCluster) (reconcile.Result, error) {
	// Query all telemetry resources for this cluster
	allCollections, relevantExports, err := r.queryTelemetryResources(ctx, hc)
	if err != nil {
		return reconcile.Result{}, err
	}

	// Initialize status if needed
	needsStatusUpdate := r.initializeTelemetryStatus(hc)

	// Build status for collections and exports
	collectionsStatus, activeCollections, latestCollectionTime := r.buildCollectionsStatus(allCollections.Items)
	exportsStatus, activeExports, latestExportTime := r.buildExportsStatus(relevantExports)

	// Clear deprecated fields if needed
	if r.clearDeprecatedFields(hc) {
		needsStatusUpdate = true
	}

	// Update list-based fields if changed
	if r.updateListBasedFields(hc, collectionsStatus, exportsStatus) {
		needsStatusUpdate = true
	}

	// Update timestamps if needed
	if r.updateTimestamps(hc, latestCollectionTime, latestExportTime) {
		needsStatusUpdate = true
	}

	// Update overall state
	if r.updateOverallState(hc, allCollections.Items, relevantExports, activeCollections, activeExports) {
		needsStatusUpdate = true
	}

	// Always update status when it's first initialized or when changes are detected
	if needsStatusUpdate {
		return reconcile.Result{Requeue: true}, r.Status().Update(ctx, hc) //nolint:staticcheck // SA1019: Requeue is deprecated; migration to RequeueAfter tracked as follow-up
	}

	return reconcile.Result{}, nil
}

func (r *HumioClusterReconciler) queryTelemetryResources(ctx context.Context, hc *humiov1alpha1.HumioCluster) (*humiov1alpha1.HumioTelemetryCollectionList, []humiov1alpha1.HumioTelemetryExport, error) {
	// Query all telemetry collections in the namespace and filter by managedClusterName
	allCollections := &humiov1alpha1.HumioTelemetryCollectionList{}
	err := r.List(ctx, allCollections, client.InNamespace(hc.Namespace))
	if err != nil {
		return nil, nil, fmt.Errorf("failed to list telemetry collections for cluster %s: %w", hc.Name, err)
	}

	// Filter collections that reference this cluster
	filteredCollections := &humiov1alpha1.HumioTelemetryCollectionList{}
	for _, collection := range allCollections.Items {
		if collection.Spec.ManagedClusterName == hc.Name {
			filteredCollections.Items = append(filteredCollections.Items, collection)
		}
	}

	// Query all telemetry exports in the namespace (we'll filter by relevant ones)
	allExports := &humiov1alpha1.HumioTelemetryExportList{}
	err = r.List(ctx, allExports, client.InNamespace(hc.Namespace))
	if err != nil {
		return nil, nil, fmt.Errorf("failed to list telemetry exports for cluster %s: %w", hc.Name, err)
	}

	// Filter exports that reference any of our collections
	collectionNames := make(map[string]bool)
	for _, collection := range filteredCollections.Items {
		collectionNames[collection.Name] = true
	}

	relevantExports := []humiov1alpha1.HumioTelemetryExport{}
	for _, export := range allExports.Items {
		for _, ref := range export.Spec.RegisteredCollections {
			if collectionNames[ref.Name] {
				relevantExports = append(relevantExports, export)
				break
			}
		}
	}

	return filteredCollections, relevantExports, nil
}

func (r *HumioClusterReconciler) initializeTelemetryStatus(hc *humiov1alpha1.HumioCluster) bool {
	if hc.Status.TelemetryStatus == nil {
		hc.Status.TelemetryStatus = &humiov1alpha1.HumioTelemetryStatus{
			Collections: []humiov1alpha1.HumioTelemetryResourceStatus{},
			Exports:     []humiov1alpha1.HumioTelemetryResourceStatus{},
			State:       humiov1alpha1.HumioTelemetryCollectionStateDisabled, // Initialize with a valid state
		}
		return true
	}
	return false
}

func (r *HumioClusterReconciler) buildCollectionsStatus(collections []humiov1alpha1.HumioTelemetryCollection) ([]humiov1alpha1.HumioTelemetryResourceStatus, int, *metav1.Time) {
	collectionsStatus := make([]humiov1alpha1.HumioTelemetryResourceStatus, 0, len(collections))
	activeCollections := 0
	var latestCollectionTime *metav1.Time

	for _, collection := range collections {
		status := humiov1alpha1.HumioTelemetryResourceStatus{
			Name:         collection.Name,
			State:        collection.Status.State,
			LastActivity: collection.Status.LastCollectionTime,
		}

		// Count errors from collection status
		if collection.Status.CollectionStatus != nil {
			for _, collectionTypeStatus := range collection.Status.CollectionStatus {
				if collectionTypeStatus.LastError != nil {
					status.ErrorCount++
					if status.LastError == "" {
						status.LastError = collectionTypeStatus.LastError.Message
					}
				}
			}
		}

		if collection.Status.State == humiov1alpha1.HumioTelemetryCollectionStateEnabled {
			activeCollections++
		}

		if collection.Status.LastCollectionTime != nil {
			if latestCollectionTime == nil || collection.Status.LastCollectionTime.After(latestCollectionTime.Time) {
				latestCollectionTime = collection.Status.LastCollectionTime
			}
		}

		collectionsStatus = append(collectionsStatus, status)
	}

	return collectionsStatus, activeCollections, latestCollectionTime
}

func (r *HumioClusterReconciler) buildExportsStatus(exports []humiov1alpha1.HumioTelemetryExport) ([]humiov1alpha1.HumioTelemetryResourceStatus, int, *metav1.Time) {
	exportsStatus := make([]humiov1alpha1.HumioTelemetryResourceStatus, 0, len(exports))
	activeExports := 0
	var latestExportTime *metav1.Time

	for _, export := range exports {
		status := humiov1alpha1.HumioTelemetryResourceStatus{
			Name:         export.Name,
			State:        export.Status.State,
			LastActivity: export.Status.LastExportTime,
			ErrorCount:   len(export.Status.ExportErrors),
		}

		if len(export.Status.ExportErrors) > 0 {
			status.LastError = export.Status.ExportErrors[len(export.Status.ExportErrors)-1].Message
		}

		if export.Status.State == humiov1alpha1.HumioTelemetryExportStateEnabled {
			activeExports++
		}

		if export.Status.LastExportTime != nil {
			if latestExportTime == nil || export.Status.LastExportTime.After(latestExportTime.Time) {
				latestExportTime = export.Status.LastExportTime
			}
		}

		exportsStatus = append(exportsStatus, status)
	}

	return exportsStatus, activeExports, latestExportTime
}

func (r *HumioClusterReconciler) clearDeprecatedFields(hc *humiov1alpha1.HumioCluster) bool {
	// Always clear deprecated single-resource fields - we now use list-based fields exclusively
	if hc.Status.TelemetryStatus.CollectionResourceName != "" ||
		hc.Status.TelemetryStatus.CollectionState != "" ||
		hc.Status.TelemetryStatus.ExportResourceName != "" ||
		hc.Status.TelemetryStatus.ExportState != "" ||
		len(hc.Status.TelemetryStatus.ExportErrors) > 0 {

		hc.Status.TelemetryStatus.CollectionResourceName = ""
		hc.Status.TelemetryStatus.CollectionState = ""
		hc.Status.TelemetryStatus.ExportResourceName = ""
		hc.Status.TelemetryStatus.ExportState = ""
		hc.Status.TelemetryStatus.ExportErrors = nil
		return true
	}
	return false
}

func (r *HumioClusterReconciler) updateListBasedFields(hc *humiov1alpha1.HumioCluster, collectionsStatus, exportsStatus []humiov1alpha1.HumioTelemetryResourceStatus) bool {
	// Always populate list-based fields for clean, comprehensive view
	if !equalCollectionsStatus(hc.Status.TelemetryStatus.Collections, collectionsStatus) ||
		!equalExportsStatus(hc.Status.TelemetryStatus.Exports, exportsStatus) {

		hc.Status.TelemetryStatus.Collections = collectionsStatus
		hc.Status.TelemetryStatus.Exports = exportsStatus
		return true
	}
	return false
}

func (r *HumioClusterReconciler) updateTimestamps(hc *humiov1alpha1.HumioCluster, latestCollectionTime, latestExportTime *metav1.Time) bool {
	needsUpdate := false

	// Update overall timestamps if we found more recent ones
	if latestCollectionTime != nil && !equalTimePointers(hc.Status.TelemetryStatus.LastCollectionTime, latestCollectionTime) {
		hc.Status.TelemetryStatus.LastCollectionTime = latestCollectionTime
		needsUpdate = true
	}
	if latestExportTime != nil && !equalTimePointers(hc.Status.TelemetryStatus.LastExportTime, latestExportTime) {
		hc.Status.TelemetryStatus.LastExportTime = latestExportTime
		needsUpdate = true
	}

	return needsUpdate
}

func (r *HumioClusterReconciler) updateOverallState(hc *humiov1alpha1.HumioCluster, collections []humiov1alpha1.HumioTelemetryCollection, exports []humiov1alpha1.HumioTelemetryExport, activeCollections, activeExports int) bool {
	// Determine overall state based on all resources
	overallState := "ConfigError"
	if len(collections) > 0 && len(exports) > 0 {
		if activeCollections > 0 && activeExports > 0 {
			overallState = "Enabled"
		} else if activeCollections == 0 && activeExports == 0 {
			overallState = humiov1alpha1.HumioTelemetryCollectionStateDisabled
		}
	} else if len(collections) == 0 && len(exports) == 0 {
		overallState = humiov1alpha1.HumioTelemetryCollectionStateDisabled
	}

	if hc.Status.TelemetryStatus.State != overallState {
		hc.Status.TelemetryStatus.State = overallState
		return true
	}
	return false
}

// Helper functions for status comparison
func equalTimePointers(a, b *metav1.Time) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.Equal(b)
}

// equalCollectionsStatus compares two slices of HumioTelemetryResourceStatus for collections
func equalCollectionsStatus(a, b []humiov1alpha1.HumioTelemetryResourceStatus) bool {
	if len(a) != len(b) {
		return false
	}

	// Create maps for comparison by name (order might be different)
	aMap := make(map[string]humiov1alpha1.HumioTelemetryResourceStatus)
	bMap := make(map[string]humiov1alpha1.HumioTelemetryResourceStatus)

	for _, item := range a {
		aMap[item.Name] = item
	}
	for _, item := range b {
		bMap[item.Name] = item
	}

	for name, aItem := range aMap {
		bItem, exists := bMap[name]
		if !exists {
			return false
		}
		if aItem.State != bItem.State ||
			aItem.ErrorCount != bItem.ErrorCount ||
			aItem.LastError != bItem.LastError ||
			!equalTimePointers(aItem.LastActivity, bItem.LastActivity) {
			return false
		}
	}

	return true
}

// equalExportsStatus compares two slices of HumioTelemetryResourceStatus for exports
func equalExportsStatus(a, b []humiov1alpha1.HumioTelemetryResourceStatus) bool {
	if len(a) != len(b) {
		return false
	}

	// Create maps for comparison by name (order might be different)
	aMap := make(map[string]humiov1alpha1.HumioTelemetryResourceStatus)
	bMap := make(map[string]humiov1alpha1.HumioTelemetryResourceStatus)

	for _, item := range a {
		aMap[item.Name] = item
	}
	for _, item := range b {
		bMap[item.Name] = item
	}

	for name, aItem := range aMap {
		bItem, exists := bMap[name]
		if !exists {
			return false
		}
		if aItem.State != bItem.State ||
			aItem.ErrorCount != bItem.ErrorCount ||
			aItem.LastError != bItem.LastError ||
			!equalTimePointers(aItem.LastActivity, bItem.LastActivity) {
			return false
		}
	}

	return true
}
func podExpireJitter(podName string, maxAge time.Duration) time.Duration {
	const maxJitterCap = time.Hour
	maxJitter := maxAge / 10
	if maxJitter > maxJitterCap {
		maxJitter = maxJitterCap
	}
	if maxJitter <= 0 {
		return 0
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(podName))
	capped := h.Sum64() >> 1
	return time.Duration(int64(capped) % int64(maxJitter)) //nolint:gosec // G115: capped ≤ math.MaxInt64 after >> 1
}

func classifyExpiredPods(foundPodList []corev1.Pod, maxAge time.Duration, now time.Time) (expired []corev1.Pod, nearestExpiry time.Duration, nearestSet bool) {
	for _, pod := range foundPodList {
		if pod.DeletionTimestamp != nil {
			continue
		}
		expiresAt := podExpiresAt(pod, maxAge)
		if now.After(expiresAt) {
			expired = append(expired, pod)
		} else {
			remaining := expiresAt.Sub(now)
			if !nearestSet || remaining < nearestExpiry {
				nearestExpiry = remaining
				nearestSet = true
			}
		}
	}
	return
}

func (r *HumioClusterReconciler) zoneFilterExpiredPods(ctx context.Context, expiredPods []corev1.Pod) ([]corev1.Pod, error) {
	if expiredPods[0].Spec.NodeName == "" {
		return nil, nil // signal: requeue needed
	}
	var filtered []corev1.Pod
	targetZoneSet := false
	targetZone := ""
	for _, pod := range expiredPods {
		if pod.Spec.NodeName == "" {
			continue
		}
		zone, err := kubernetes.GetZoneForNodeName(ctx, r, pod.Spec.NodeName)
		if err != nil {
			return nil, err
		}
		if !targetZoneSet {
			targetZone = zone
			targetZoneSet = true
		}
		if zone == targetZone {
			filtered = append(filtered, pod)
		}
	}
	return filtered, nil
}

// podExpiresAt is the single source of truth for expiry time; used by both status reporting and eviction to keep them in sync.
func podExpiresAt(pod corev1.Pod, expireAfter time.Duration) time.Time {
	return pod.CreationTimestamp.Add(expireAfter + podExpireJitter(pod.Name, expireAfter))
}

func (r *HumioClusterReconciler) ensureExpiredPodsAreDeleted(ctx context.Context, hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool) (reconcile.Result, error) {
	emptyResult := reconcile.Result{}

	// Throttle key includes namespace so same-named pools in different namespaces don't collide.
	ns := hnp.GetNamespace()
	poolName := hnp.GetNodePoolName()
	throttleKey := ns + "/" + poolName

	expireAfter := hnp.GetExpireAfter()
	if expireAfter == nil {
		r.lastEviction.Delete(throttleKey)
		NextPodExpiryTimestampSeconds.DeleteLabelValues(ns, poolName)
		return emptyResult, nil
	}

	if hnp.GetUpdateStrategy().Type == humiov1alpha1.HumioClusterUpdateStrategyOnDelete {
		r.Log.Info("skipping expireAfter: update strategy is OnDelete")
		ExpireAfterSkipsTotal.WithLabelValues(ns, poolName, expireAfterSkipOnDeleteStrategy).Inc()
		return emptyResult, nil
	}

	if hc.Status.State != humiov1alpha1.HumioClusterStateRunning {
		r.Log.Info(fmt.Sprintf("skipping expireAfter: cluster state is %s, not Running", hc.Status.State))
		ExpireAfterSkipsTotal.WithLabelValues(ns, poolName, expireAfterSkipClusterNotRunning).Inc()
		return emptyResult, nil
	}

	// Throttle entry: skip if MinReadySeconds hasn't elapsed since last delete to prevent cache-race double-deletes.
	minReady := time.Duration(hnp.GetUpdateStrategy().MinReadySeconds) * time.Second
	if v, ok := r.lastEviction.Load(throttleKey); ok {
		if wait := minReady - time.Since(v.(time.Time)); wait > 0 {
			ExpireAfterSkipsTotal.WithLabelValues(ns, poolName, expireAfterSkipMinReadyThrottle).Inc()
			return reconcile.Result{RequeueAfter: wait}, nil
		}
	}

	foundPodList, err := kubernetes.ListPods(ctx, r, ns, hnp.GetNodePoolLabels())
	if err != nil {
		return emptyResult, r.logErrorAndReturn(err, "failed to list pods for expireAfter check")
	}

	podsStatus, err := r.getPodsStatus(ctx, hc, hnp, foundPodList)
	if err != nil {
		return emptyResult, r.logErrorAndReturn(err, "failed to get pod status for expireAfter check")
	}

	// waitingOnPods() returns false when unschedulable/evicted pods exist, which would let expireAfter delete healthy pods on top of a degraded pool — gate on the stricter "all ready AND no bad-state pods" invariant instead.
	if podsStatus.readyCount < podsStatus.nodeCount ||
		podsStatus.notReadyCount > 0 ||
		podsStatus.haveUnschedulablePodsOrPodsWithBadStatusConditions() ||
		podsStatus.foundEvictedPodsOrPodsWithOrpahanedPVCs() {
		r.Log.Info("skipping expireAfter check because pool is not fully healthy",
			"readyCount", podsStatus.readyCount,
			"nodeCount", podsStatus.nodeCount,
			"notReadyCount", podsStatus.notReadyCount)
		ExpireAfterSkipsTotal.WithLabelValues(ns, poolName, expireAfterSkipWaitingOnPods).Inc()
		return emptyResult, nil
	}

	now := time.Now()
	maxAge := expireAfter.Duration
	expiredPods, nearestExpiry, nearestExpirySet := classifyExpiredPods(foundPodList, maxAge, now)

	// Update gauge every path; clear to 0 when no future expiry (active cycling or unconfigured).
	if nearestExpirySet {
		NextPodExpiryTimestampSeconds.WithLabelValues(ns, poolName).Set(float64(now.Add(nearestExpiry).Unix()))
	} else {
		NextPodExpiryTimestampSeconds.WithLabelValues(ns, poolName).Set(0)
	}

	if len(expiredPods) == 0 {
		if nearestExpirySet && nearestExpiry > 0 {
			r.Log.Info(fmt.Sprintf("no expired pods found, next expiry in %s", nearestExpiry))
			return reconcile.Result{RequeueAfter: nearestExpiry}, nil
		}
		return emptyResult, nil
	}

	// Sort by effective expiry (creation + expireAfter + jitter) so jitter doesn't flip deletion order.
	sort.Slice(expiredPods, func(i, j int) bool {
		return podExpiresAt(expiredPods[i], maxAge).Before(podExpiresAt(expiredPods[j], maxAge))
	})

	if *hnp.GetUpdateStrategy().EnableZoneAwareness && !helpers.UseEnvtest() {
		filtered, err := r.zoneFilterExpiredPods(ctx, expiredPods)
		if err != nil {
			return emptyResult, r.logErrorAndReturn(err, "unable to fetch zone for expired pod")
		}
		if filtered == nil {
			r.Log.Info("oldest expired pod has no NodeName yet, deferring zone-aware selection", "pod", expiredPods[0].Name)
			return reconcile.Result{RequeueAfter: 10 * time.Second}, nil
		}
		expiredPods = filtered
	}

	deletionBudget := podsStatus.scaledMaxUnavailableMinusNotReadyDueToMinReadySeconds()

	// Create eviction-protection PDB before deleting (isClusterStable()=true here, so add-only pass skipped it). r.Delete bypasses PDB admission.
	if hc.Spec.OperatorFeatureFlags.EnableEvictionProtectionDuringMaintenance && deletionBudget > 0 && len(expiredPods) > 0 {
		if err := r.ensureEvictionProtectionPDBExists(ctx, hc, hnp); err != nil {
			return emptyResult, r.logErrorAndReturn(err, "failed to create eviction-protection PDB before expireAfter eviction")
		}
	}

	if err := r.removeExpiredPods(ctx, hc, hnp, expiredPods, deletionBudget, maxAge, now, throttleKey); err != nil {
		return r.updateStatus(ctx, r.Status(), hc, statusOptions().withMessage(err.Error()))
	}

	// Requeue at MinReadySeconds; shorter races the controller-runtime cache
	// and lets another delete slip through before the previous one is observed.
	// Floor at expireAfterRequeueFloor so a pool configured with MinReadySeconds=0
	// still gets a follow-up scan when more pods remain expired beyond deletionBudget
	// (otherwise controller-runtime treats RequeueAfter=0 as "no requeue" and
	// progress stalls until an unrelated watch event fires).
	requeueAfter := time.Duration(hnp.GetUpdateStrategy().MinReadySeconds) * time.Second
	if requeueAfter < expireAfterRequeueFloor {
		requeueAfter = expireAfterRequeueFloor
	}
	return reconcile.Result{RequeueAfter: requeueAfter}, nil
}

// removeExpiredPods takes the first deletionBudget pods of expiredPods out of service. It deletes a
// pod that no HumioNode owns, and asks the owning HumioNode to replace any other pod.
func (r *HumioClusterReconciler) removeExpiredPods(ctx context.Context, hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool,
	expiredPods []corev1.Pod, deletionBudget int, maxAge time.Duration, now time.Time, throttleKey string) error {
	ns := hnp.GetNamespace()
	poolName := hnp.GetNodePoolName()

	// askedThisPass holds the records this pass has asked to replace their pods. The cache does not
	// show a request written a moment ago. Without this set, one pass asks more nodes than
	// deletionBudget allows.
	askedThisPass := map[string]bool{}

	for i := 0; i < deletionBudget && i < len(expiredPods); i++ {
		pod := expiredPods[i]
		podAge := now.Sub(pod.CreationTimestamp.Time)

		// The HumioNode that owns a pod replaces it. Do not delete it here: LogScale gets no notice,
		// and the new pod may mount the disk of another node. Only the action differs from the
		// delete path, so the skip gates, the throttle, the sort and the budget still apply.
		if podIsOwnedByHumioNode(&pod) {
			granted, err := r.grantPodReplacement(ctx, hc, hnp, &pod, deletionBudget, askedThisPass)
			if err != nil {
				return r.logErrorAndReturn(err, fmt.Sprintf("could not request a replacement for expired pod %s", pod.Name))
			}
			if granted {
				r.Log.Info(fmt.Sprintf("asked a HumioNode to replace expired pod %s (age=%s, expireAfter=%s)", pod.Name, podAge.Truncate(time.Second), maxAge))
				// Count it and start the throttle: a replacement takes the node out of service like a
				// deletion does.
				ExpireAfterDeletionsTotal.WithLabelValues(ns, poolName).Inc()
				r.lastEviction.Store(throttleKey, time.Now())
			}
			continue
		}

		r.Log.Info(fmt.Sprintf("deleting expired pod %s (age=%s, expireAfter=%s)", pod.Name, podAge.Truncate(time.Second), maxAge))
		if err := r.Delete(ctx, &pod); err != nil {
			return r.logErrorAndReturn(err, fmt.Sprintf("could not delete expired pod %s", pod.Name))
		}
		ExpireAfterDeletionsTotal.WithLabelValues(ns, poolName).Inc()
		r.lastEviction.Store(throttleKey, time.Now())
	}
	return nil
}
