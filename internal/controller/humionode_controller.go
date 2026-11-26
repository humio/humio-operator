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
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"

	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	humioapi "github.com/humio/humio-operator/internal/api"
	"github.com/humio/humio-operator/internal/api/humiographql"
	"github.com/humio/humio-operator/internal/helpers"
	"github.com/humio/humio-operator/internal/humio"
	"github.com/humio/humio-operator/internal/kubernetes"
)

// HumioNodeReconciler reconciles a single HumioNode object.
type HumioNodeReconciler struct {
	client.Client
	CommonConfig
	BaseLogger logr.Logger
	Log        logr.Logger
	// HumioClient talks to LogScale. The Drain strategy uses it to mark a node for eviction and to read
	// whether the node has handed its data off. Set it at every construction site. A nil value panics
	// on the first Drain removal.
	HumioClient humio.Client
	// nodeNumberAskedAt holds, by pod UID, when each pod was last asked for its node number.
	nodeNumberAskedAt sync.Map
	// APIReader reads from the API server and skips the cache. Only one decision uses it: that a
	// remembered disk claim is gone. The cache can miss a claim that exists, and acting on that miss
	// puts the node on a new disk and loses its data. SetupWithManager sets it.
	APIReader client.Reader
	// Recorder writes Events on the HumioNode. SetupWithManager sets it. It is nil under a fake client.
	Recorder record.EventRecorder
	// podStatusPatchAllowed is the last answer to "may the operator patch pods/status". It limits the
	// log line to a change of the answer.
	podStatusPatchAllowed *bool
	// askNodeNumber asks a pod for its LogScale node number. Nil means askPodForNodeNumber.
	askNodeNumber func(ctx context.Context, hn *humiov1alpha1.HumioNode, pod *corev1.Pod) (int32, error)
}

// HumioNodeJoinedPodCondition is the readiness gate on a pod a HumioNode builds. The pod gets traffic
// only after the HumioNode sets this condition true, which it does when the node has joined.
const HumioNodeJoinedPodCondition corev1.PodConditionType = "humio.com/joined"

// +kubebuilder:rbac:groups=core.humio.com,resources=humionodes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=core.humio.com,resources=humionodes/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=core.humio.com,resources=humionodes/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups="",resources=pods/status,verbs=patch

// Reconcile ensures the pod owned by this HumioNode exists and reports phase.
func (r *HumioNodeReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	r.Log = r.BaseLogger.WithValues("Request.Namespace", req.Namespace, "Request.Name", req.Name, "Request.Type", helpers.GetTypeName(r), "Reconcile.ID", kubernetes.RandomString())
	r.Log.Info("Reconciling HumioNode")

	var hn humiov1alpha1.HumioNode
	if err := r.Get(ctx, req.NamespacedName, &hn); err != nil {
		if k8serrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// The lifecycle finalizer, and the branch the eviction strategies hang from.
	//
	// Test DeletionTimestamp first. It routes a terminating CR to reconcileDeletion. Without it nothing
	// releases the finalizer, and the CR stays in Terminating.
	if hn.DeletionTimestamp.IsZero() {
		// Check --enable-finalizers here as well as in reconcileDeletion. Without this check every new CR
		// gets the finalizer, and no pod in the cluster can be deleted.
		if !ShouldSkipFinalizer(r.CommonConfig, &hn) && !helpers.ContainsElement(hn.GetFinalizers(), HumioNodeFinalizer) {
			r.Log.Info("adding lifecycle finalizer", "finalizer", HumioNodeFinalizer)
			hn.SetFinalizers(append(hn.GetFinalizers(), HumioNodeFinalizer))
			if err := r.Update(ctx, &hn); err != nil {
				return ctrl.Result{}, fmt.Errorf("adding finalizer to HumioNode %s: %w", hn.Name, err)
			}
			// Return. The Update changed the local copy, and the pod work below must not use it.
			return ctrl.Result{Requeue: true}, nil //nolint:staticcheck // SA1019: Requeue is deprecated; migration to RequeueAfter tracked as follow-up
		}
	} else {
		return r.reconcileDeletion(ctx, &hn)
	}

	pod, err := r.findOwnedPod(ctx, &hn)
	if err != nil {
		return ctrl.Result{}, err
	}

	// Remember the claim before anything below can delete the pod. If the claim is forgotten, the
	// next pod can take another claim and come back as a new LogScale node with no data.
	if err := r.rememberClaim(ctx, &hn, pod); err != nil {
		return ctrl.Result{}, err
	}

	// A replacement granted to this node. See ReplacePodAnnotation.
	//
	// Tell LogScale nothing here. A pod that keeps its disk comes back as the same node, and a graceful
	// shutdown makes LogScale hold its data. An eviction mark would switch that off.
	grantedPodName := hn.Annotations[ReplacePodAnnotation]
	if grantedPodName != "" {
		if result, stop, err := r.replaceGrantedPod(ctx, &hn, pod, grantedPodName); stop {
			return result, err
		}
	}

	// Repair a pod that can never serve again. HumioCluster's clean-up loop does not touch a pod that a
	// HumioNode owns. Without this step the node stays in Provisioning and the pool is one node short.
	// The repair does not wait for the pool's maxUnavailable limit, because the pod is already down.
	if pod != nil && pod.DeletionTimestamp == nil {
		reason, err := r.podCannotServeAgain(ctx, pod)
		if err != nil {
			return ctrl.Result{}, err
		}
		if reason != "" {
			r.Log.Info("WARNING: deleting this node's pod so that a new one is built, because the pod "+
				"can never serve again", "humioNode", hn.Name, "pod", pod.Name, "reason", reason)
			if err := r.deleteOwnedPod(ctx, &hn); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: r.RequeuePeriod}, nil
		}
	}

	if pod == nil {
		// Forget the gone pod, and store that, before the next pod is built. With TLS a new pod can take
		// the name of the gone pod. The stored name then equals the new name, so setStatusPodName
		// resets nothing, and the new pod inherits the old join and node number. Storing first also
		// covers a stop between the pod create and its status write.
		if hn.Status.PodName != "" {
			if err := r.updateStatus(ctx, &hn, humiov1alpha1.HumioNodePhaseProvisioning, "",
				hn.Status.VolumeClaimName); err != nil {
				return ctrl.Result{}, err
			}
		}
		pod, err = r.createOwnedPod(ctx, &hn)
		if err != nil {
			// The usual causes (bootstrap token not hashed yet, no PVC to schedule) clear without help.
			// The error requeues with backoff; a RequeueAfter beside it is ignored.
			return ctrl.Result{}, err
		}
		if pod == nil {
			// No pod, no error: the HumioCluster or the node pool is missing, so there is nothing
			// to build from yet. See createOwnedPod. Report Provisioning and requeue. Keep the claim, so
			// that a pool that comes back gives this node its own disk.
			if err := r.updateStatus(ctx, &hn, humiov1alpha1.HumioNodePhaseProvisioning, "",
				hn.Status.VolumeClaimName); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: r.RequeuePeriod}, nil
		}
	}

	// Store the pod name first. A new name resets the Joined condition. The join below must see that
	// reset, or the old pod's join carries over to the new pod.
	setStatusPodName(&hn, pod.Name)
	phase, joinWait, err := r.reconcileJoin(ctx, &hn, pod)
	if err != nil {
		return ctrl.Result{}, err
	}
	r.learnNodeID(ctx, &hn, pod)

	if released, err := r.releaseFinishedReplacement(ctx, &hn, pod, phase, grantedPodName); err != nil || released {
		// Return rather than write status from a local copy the Update has just changed.
		return ctrl.Result{Requeue: released}, err //nolint:staticcheck // SA1019: Requeue is deprecated; migration to RequeueAfter tracked as follow-up
	}

	if err := r.updateStatus(ctx, &hn, phase, pod.Name, dataVolumeClaimName(pod)); err != nil {
		return ctrl.Result{}, err
	}

	requeueAfter := r.RequeuePeriod
	if joinWait > 0 && (requeueAfter == 0 || joinWait < requeueAfter) {
		requeueAfter = joinWait
	}
	return ctrl.Result{RequeueAfter: requeueAfter}, nil
}

// releaseFinishedReplacement ends this node's replacement, and reports whether it did. Reconcile must
// then return at once, because the Update here has changed the local copy.
//
// A replacement that never finishes keeps the annotation and uses one slot of the pool.
// Remove the annotation by hand to end it.
func (r *HumioNodeReconciler) releaseFinishedReplacement(ctx context.Context, hn *humiov1alpha1.HumioNode,
	pod *corev1.Pod, phase humiov1alpha1.HumioNodePhase, grantedPodName string) (bool, error) {
	if !replacementIsFinished(hn, pod, phase, grantedPodName) {
		return false, nil
	}
	r.Log.Info("replacement is ready, so this node releases the pool",
		"humioNode", hn.Name, "replacedPod", grantedPodName, "newPod", pod.Name)
	delete(hn.Annotations, ReplacePodAnnotation)
	delete(hn.Annotations, ReplacePodUIDAnnotation)
	if err := r.Update(ctx, hn); err != nil {
		return false, fmt.Errorf("clearing the replacement request on HumioNode %s: %w", hn.Name, err)
	}
	return true, nil
}

// replacementIsFinished reports whether this node's granted replacement is over: the old pod is gone,
// and the new pod is Active and Ready.
//
// Active is not enough: it comes when the join condition is written, and the kubelet marks the pod
// Ready a few seconds later. Release in that gap and the next node of the pool is taken down while
// this one is still out of the Service.
func replacementIsFinished(hn *humiov1alpha1.HumioNode, pod *corev1.Pod, phase humiov1alpha1.HumioNodePhase,
	grantedPodName string) bool {
	return grantedPodName != "" &&
		replacedPodIsGone(hn, pod, grantedPodName) &&
		phase == humiov1alpha1.HumioNodePhaseActive &&
		podReady(pod)
}

// rememberClaim stores the claim the pod mounts, when the record holds no claim name yet.
func (r *HumioNodeReconciler) rememberClaim(ctx context.Context, hn *humiov1alpha1.HumioNode, pod *corev1.Pod) error {
	if pod == nil || hn.Status.VolumeClaimName != "" {
		return nil
	}
	claim := dataVolumeClaimName(pod)
	if claim == "" {
		return nil
	}
	return r.updateStatus(ctx, hn, hn.Status.Phase, hn.Status.PodName, claim)
}

// replaceGrantedPod carries out the replacement named in ReplacePodAnnotation. It returns stop as
// true when Reconcile must return result and err at once.
func (r *HumioNodeReconciler) replaceGrantedPod(ctx context.Context, hn *humiov1alpha1.HumioNode, pod *corev1.Pod,
	grantedPodName string) (result ctrl.Result, stop bool, err error) {
	grantedPodExists, err := r.requestedPodExists(ctx, hn, grantedPodName)
	if err != nil {
		return ctrl.Result{}, true, err
	}

	if grantedPodExists {
		if pod == nil || pod.Name != grantedPodName {
			// The request names a pod this node does not own. Delete nothing: that would end another node's
			// pod with no drain.
			r.Log.Info("WARNING: ignoring a replacement request, because it names a pod this node "+
				"does not own. No pod is deleted. Check which node owns that pod",
				"humioNode", hn.Name, "requestedPod", grantedPodName, "ownedPod", podNameOrNone(pod),
				"annotation", ReplacePodAnnotation)
			return ctrl.Result{RequeueAfter: r.RequeuePeriod}, true, nil
		}

		// The pod has the requested name, but it is the replacement this node built. See replacedPodIsGone.
		if replacedPodIsGone(hn, pod, grantedPodName) {
			return ctrl.Result{}, false, nil
		}

		// Do not delete a pod this node could not build again. The pool must still be in the cluster spec,
		// because a pod is built from the pool. A removed or renamed pool would leave this node with no
		// pod. The cluster must not be going away: a new pod only slows the deletion of the namespace.
		rebuildable, reason, err := r.canRebuildOwnPod(ctx, hn)
		if err != nil {
			return ctrl.Result{}, true, err
		}
		if !rebuildable {
			r.Log.Info("WARNING: refusing to replace this node's pod, because the pod could not be "+
				"rebuilt afterwards. The pod is left running on its old settings, which is the "+
				"recoverable outcome",
				"humioNode", hn.Name, "pod", pod.Name, "reason", reason)
			return ctrl.Result{RequeueAfter: r.RequeuePeriod}, true, nil
		}

		// The pool's node role can change after HumioCluster asked for this replacement. LogScale
		// refuses to start a node whose role changed on a surviving disk, so ask again here, while
		// the pod still exists to compare with.
		refused, err := r.nodeRoleChangeRefusesReplacement(ctx, hn, pod)
		if err != nil {
			return ctrl.Result{}, true, err
		}
		if refused {
			return ctrl.Result{RequeueAfter: r.RequeuePeriod}, true, nil
		}

		// Write this pod's UID into a request that has none, before the delete. Otherwise the next pod,
		// which can have this name, reads as the pod to replace.
		if hn.Annotations[ReplacePodUIDAnnotation] == "" {
			hn.Annotations[ReplacePodUIDAnnotation] = string(pod.UID)
			if err := r.Update(ctx, hn); err != nil {
				return ctrl.Result{}, true, fmt.Errorf("writing the pod UID into the replacement request on HumioNode %s: %w", hn.Name, err)
			}
		}

		// Write the phase before the delete. A restart between the two then finds the usual
		// mid-replacement state: pod gone, annotation set.
		if err := r.updateStatus(ctx, hn, humiov1alpha1.HumioNodePhaseReplacing, pod.Name,
			hn.Status.VolumeClaimName); err != nil {
			return ctrl.Result{}, true, err
		}
		r.Log.Info("replacing this node's pod, because its settings or its age no longer match "+
			"the pool", "humioNode", hn.Name, "pod", pod.Name)
		if err := r.deleteOwnedPod(ctx, hn); err != nil {
			return ctrl.Result{}, true, err
		}
		// Requeue. Do not build the replacement now. The old pod keeps its disk for its whole grace
		// period, and a replacement built now is refused that claim.
		return ctrl.Result{RequeueAfter: r.RequeuePeriod}, true, nil
	}

	// The granted pod has gone. Check now whether LogScale held its data. The host record still has
	// that pod's address, and the replacement overwrites it later.
	if pod == nil && hn.Status.PodName == grantedPodName {
		r.warnIfDataIsNotHeld(ctx, hn, grantedPodName)
		// Clear the departed pod's name so this check runs once. The rebuild can wait minutes while another
		// pod holds the claim, and the check would repeat its LogScale call and warning on each pass.
		if err := r.updateStatus(ctx, hn, hn.Status.Phase, "", hn.Status.VolumeClaimName); err != nil {
			return ctrl.Result{}, true, err
		}
	}
	return ctrl.Result{}, false, nil
}

// replacedPodIsGone reports whether pod is no longer the pod the replacement request names. It compares
// the UID in the request (ReplacePodUIDAnnotation), and the name only for a request with no UID.
func replacedPodIsGone(hn *humiov1alpha1.HumioNode, pod *corev1.Pod, grantedPodName string) bool {
	if uid := hn.Annotations[ReplacePodUIDAnnotation]; uid != "" {
		return string(pod.UID) != uid
	}
	return pod.Name != grantedPodName
}

// reconcileDeletion runs the node's eviction strategy, then releases the lifecycle finalizer.
// Wait with a requeue and never sleep. MaxConcurrentReconciles is 1 (see SetupWithManager), so a
// sleeping wait on a pod that will not terminate stalls every other HumioNode. waitForOwnedPod
// sleeps. Do not copy it into a drain.
func (r *HumioNodeReconciler) reconcileDeletion(ctx context.Context, hn *humiov1alpha1.HumioNode) (ctrl.Result, error) {
	if !helpers.ContainsElement(hn.GetFinalizers(), HumioNodeFinalizer) {
		// Our finalizer is not present, so there is nothing to do. Adding anything back would strand the
		// CR in Terminating.
		return ctrl.Result{}, nil
	}

	// Check the escapes first, before any strategy. They free a CR whose drain cannot finish, for
	// example when LogScale is unreachable. ShouldSkipFinalizer covers the humio.com/force-finalize
	// annotation and the global --enable-finalizers switch. The global switch must work here too, so a
	// CR that got its finalizer before the flag was turned off can still be released.
	if ShouldSkipFinalizer(r.CommonConfig, hn) {
		r.Log.Info("WARNING: finalizers are skipped for this HumioNode — either the "+
			"humio.com/force-finalize annotation is set or --enable-finalizers is false — so the "+
			"eviction strategy is SKIPPED and the finalizer is released now. LogScale is not told "+
			"that this node left, so it keeps a ghost node entry until somebody unregisters it by hand",
			"humioNode", hn.Name, "evictionStrategy", hn.Spec.EvictionStrategy,
			"forceFinalizeAnnotation", ShouldForceFinalize(hn))
		return r.releaseFinalizer(ctx, hn)
	}

	if hn.Spec.EvictionStrategy == humiov1alpha1.HumioNodeEvictionStrategyDrainTimeout {
		return r.reconcileDrainTimeout(ctx, hn)
	}

	if hn.Spec.EvictionStrategy == humiov1alpha1.HumioNodeEvictionStrategyDrain {
		return r.reconcileDrain(ctx, hn)
	}

	// Immediate, and every unrecognised value, for the reason given on GetEvictionStrategy. An empty
	// value comes from a CR stored before the field existed, or one that skipped admission.
	r.Log.Info("HumioNode marked for deletion", "evictionStrategy", hn.Spec.EvictionStrategy)

	if err := r.deleteOwnedPod(ctx, hn); err != nil {
		return ctrl.Result{}, err
	}

	// Release in the same reconcile, and do not wait for the pod to go. Only DrainTimeout waits.
	return r.releaseFinalizer(ctx, hn)
}

// humioHttpClient builds a LogScale API client from the HumioCluster that owns this node.
// The credentials are on the cluster. If the cluster is missing, the caller must requeue with the
// error. It must not treat the node as drained.
func (r *HumioNodeReconciler) humioHttpClient(ctx context.Context, hn *humiov1alpha1.HumioNode) (*humioapi.Client, error) {
	clusterConfig, err := helpers.NewCluster(ctx, r, hn.Spec.ClusterName, "", hn.Namespace,
		helpers.UseCertManager(), true, false)
	if err != nil {
		return nil, fmt.Errorf("building a cluster config for HumioCluster %s: %w", hn.Spec.ClusterName, err)
	}
	return r.HumioClient.GetHumioHttpClient(clusterConfig.Config(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: hn.Namespace, Name: hn.Name},
	}), nil
}

// drainRecheckInterval is how often to ask LogScale whether the handoff has finished.
// The value is fixed and is not CommonConfig.RequeuePeriod, which can be zero. Zero means "do not come
// back", so the drain would stall.
const drainRecheckInterval = time.Second * 15

// reconcileDrain removes a node only after LogScale reports that its data has moved away.
// Every step resumes after an operator restart.
//
// Store the phase before the delete. Once the pod is gone, only the stored phase shows that the
// handoff finished. Unregister before the release. The CR vanishes with its last finalizer, so a
// failed unregister would have nothing to retry from. Wait with a requeue and never block, because
// MaxConcurrentReconciles is 1.
//
// The wait has no time limit. A node that holds the only copy of a segment never reports itself
// safe. Use DrainTimeout for a guaranteed end.
func (r *HumioNodeReconciler) reconcileDrain(ctx context.Context, hn *humiov1alpha1.HumioNode) (ctrl.Result, error) {
	// Check for a teardown first, before the pod check and any LogScale call. The wait has no time
	// limit, and Kubernetes cannot delete a namespace while a finalizer is held. Without this check a
	// namespace deletion hangs. Send nothing to LogScale: it is going away too, and a call to a dead
	// address waits, fails and requeues.
	terminating, err := r.owningClusterIsTerminating(ctx, hn)
	if err != nil {
		return ctrl.Result{}, err
	}
	if terminating {
		r.Log.Info("WARNING: the HumioCluster that owns this node is being deleted, so the drain is "+
			"SKIPPED and the pod is removed at once. LogScale is not told that this node left, and it "+
			"is not asked to move the node's data away, because the whole cluster is going",
			"humioNode", hn.Name, "cluster", hn.Spec.ClusterName, "nodeId", hn.Status.NodeID)
		if err := r.deleteOwnedPod(ctx, hn); err != nil {
			return ctrl.Result{}, err
		}
		return r.releaseFinalizer(ctx, hn)
	}

	pod, err := r.findOwnedPod(ctx, hn)
	if err != nil {
		return ctrl.Result{}, err
	}

	// The pod is gone. What that means depends on the stored phase.
	if pod == nil {
		if hn.Status.Phase == humiov1alpha1.HumioNodePhaseUnregistering {
			// The node reported itself safe before the pod went, so the handoff finished. Tell
			// LogScale the node has left, and only then let the CR go.
			if err := r.unregisterNode(ctx, hn); err != nil {
				return ctrl.Result{}, err
			}
			return r.releaseFinalizer(ctx, hn)
		}

		// The node never reported itself safe, so somebody removed the pod during the handoff. The handoff
		// cannot finish, so end the wait.
		//
		// Do not unregister here. The node may hold the only copy of a segment, and an unregister tells
		// LogScale that the data is gone. A node left in the list can be removed by hand later.
		//
		// Leave the eviction mark in place. A dead marked node holds nothing away from the live nodes, and
		// clearing the mark puts it back into placement decisions.
		//
		// The listed node costs little. It counts in LogScale's "too much of the cluster is down" check and
		// in a missing-node metric. LogScale removes it by itself only if the node is ephemeral, after about
		// two hours. The warning below names the node, because somebody must unregister it by hand.
		r.Log.Info("WARNING: the pod disappeared before LogScale reported this node safe to remove, "+
			"so the drain cannot finish. Releasing the finalizer WITHOUT unregistering, because the "+
			"node may hold the only copy of some data. LogScale still lists this node and somebody "+
			"must unregister it by hand",
			"humioNode", hn.Name, "nodeId", hn.Status.NodeID, "phase", hn.Status.Phase)
		return r.releaseFinalizer(ctx, hn)
	}

	// The pod is leaving and the node was safe, so there is nothing to decide. Wait for it.
	//
	// Without this branch the drain spins. A terminating pod emits many status updates, and each one
	// would ask LogScale again, write the phase again and send the delete again, with conflicting
	// status writes.
	//
	// The phase is written before the delete, so a failed delete or a restart can leave this phase with
	// a live pod. Waiting for that pod would wait for ever, so send the delete again. deleteOwnedPod
	// does nothing to a pod that is already terminating.
	if hn.Status.Phase == humiov1alpha1.HumioNodePhaseUnregistering {
		if pod.DeletionTimestamp == nil {
			r.Log.Info("the pod is not terminating although the handoff finished, so deleting it again",
				"pod", pod.Name, "nodeId", hn.Status.NodeID)
			if err := r.deleteOwnedPod(ctx, hn); err != nil {
				return ctrl.Result{}, err
			}
		}
		r.Log.Info("waiting for the pod to finish terminating before unregistering the node",
			"pod", pod.Name, "nodeId", hn.Status.NodeID)
		return ctrl.Result{RequeueAfter: podTerminationRecheckInterval}, nil
	}

	if hn.Status.NodeID == 0 {
		return r.drainWithNoNodeNumber(ctx, hn, pod)
	}
	nodeID := hn.Status.NodeID

	if err := r.markRemoving(ctx, hn); err != nil {
		return ctrl.Result{}, err
	}

	httpClient, err := r.humioHttpClient(ctx, hn)
	if err != nil {
		return ctrl.Result{}, err
	}

	// Ask LogScale whether the node is marked. Do not read it from drainStartedAt. markRemoving stores
	// that before the mark is sent, so a failed call leaves a stamp for a mark that never arrived. The
	// safety check does not ask about the mark, so a node whose data also exists elsewhere would read
	// as safe and lose its pod with no handoff.
	marked, err := nodeIsMarkedForEviction(ctx, r.HumioClient, httpClient, int(nodeID))
	if err != nil {
		return ctrl.Result{}, err
	}
	if !marked {
		r.Log.Info("asking LogScale to move this node's data away", "nodeId", nodeID, "pod", pod.Name)
		if err := r.HumioClient.SetIsBeingEvicted(ctx, httpClient, int(nodeID), true); err != nil {
			return ctrl.Result{}, fmt.Errorf("marking node %d for eviction: %w", nodeID, err)
		}
	}

	safe, err := nodeCanBeSafelyUnregistered(ctx, r.HumioClient, httpClient, int(nodeID))
	if err != nil {
		return ctrl.Result{}, err
	}
	if !safe {
		r.Log.Info("the handoff is not finished, so the pod keeps serving traffic",
			"nodeId", nodeID, "pod", pod.Name)
		return ctrl.Result{RequeueAfter: drainRecheckInterval}, nil
	}

	// Store the phase before the delete. See the doc comment.
	hn.Status.Phase = humiov1alpha1.HumioNodePhaseUnregistering
	if err := r.Status().Update(ctx, hn); err != nil {
		return ctrl.Result{}, fmt.Errorf("recording that HumioNode %s finished its handoff: %w", hn.Name, err)
	}

	r.Log.Info("LogScale reports this node safe to remove, so deleting its pod",
		"nodeId", nodeID, "pod", pod.Name)
	if err := r.deleteOwnedPod(ctx, hn); err != nil {
		return ctrl.Result{}, err
	}

	// Come back to unregister once the pod is observed gone, through the branch at the top.
	return ctrl.Result{RequeueAfter: podTerminationRecheckInterval}, nil
}

// drainWithNoNodeNumber handles a removal whose node number is not known. It uses only the number
// the pod reported. It never matches the pod name in LogScale's node list, because that list shows
// EXTERNAL_URL, which a user may set to any form.
//
// The pod is asked once more. If it still gives no number, the drain is skipped only for a node that
// can hold no data. The pod never answered anyone: LogScale opens its HTTP port only after the node
// registered. The record holds no replacement request, because a replacement pod runs on the old
// node's disk. And status.joinedAt is unset, because a record that had a joined node may have rebuilt
// its pod on that node's disk. Otherwise the removal waits.
//
// A skip deletes the pod and releases the finalizer. It sends no eviction mark and no unregister.
func (r *HumioNodeReconciler) drainWithNoNodeNumber(ctx context.Context, hn *humiov1alpha1.HumioNode,
	pod *corev1.Pod) (ctrl.Result, error) {
	before := hn.Status.DeepCopy()
	r.learnNodeID(ctx, hn, pod)
	if !equality.Semantic.DeepEqual(before, &hn.Status) {
		if err := r.Status().Update(ctx, hn); err != nil {
			return ctrl.Result{}, fmt.Errorf("storing the node number of HumioNode %s: %w", hn.Name, err)
		}
	}
	if hn.Status.NodeID != 0 {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}

	reason := nodeIdentifiedReason(hn)
	if reason == humiov1alpha1.HumioNodeIdentifiedReasonNotAnswered &&
		hn.Annotations[ReplacePodAnnotation] == "" && !joinedOnce(hn) {
		r.Log.Info("WARNING: removing this node with NO drain, because its pod never answered anyone, so "+
			"it is taken to hold no data. LogScale is not told; if the node registered, it stays listed",
			"humioNode", hn.Name, "pod", pod.Name)
		if err := r.deleteOwnedPod(ctx, hn); err != nil {
			return ctrl.Result{}, err
		}
		return r.releaseFinalizer(ctx, hn)
	}

	r.Log.Info("WARNING: the drain waits, because the LogScale node number of this pod is unknown. "+
		"The pod may hold data. To remove the node with no drain, set the annotation "+
		"humio.com/force-finalize: \"true\" on the HumioNode",
		"humioNode", hn.Name, "pod", pod.Name, "reason", reason,
		"replacementRequested", hn.Annotations[ReplacePodAnnotation] != "", "hadAJoinedNode", joinedOnce(hn))
	return ctrl.Result{RequeueAfter: drainRecheckInterval}, nil
}

// joinedOnce reports whether this record ever had a pod that was ready. A record from an operator that
// wrote no joinedAt has a stored phase Active instead, and Active always meant that.
func joinedOnce(hn *humiov1alpha1.HumioNode) bool {
	return hn.Status.JoinedAt != nil || hn.Status.Phase == humiov1alpha1.HumioNodePhaseActive
}

// nodeIsMarkedForEviction reports whether LogScale holds the eviction mark for this node.
//
// A node LogScale does not list reads as marked. There is nothing to send the mark to, and the safety
// check reports such a node as not safe, so the drain waits instead of deleting the pod.
func nodeIsMarkedForEviction(ctx context.Context, humioClient humio.Client, humioHttpClient *humioapi.Client,
	vhost int) (bool, error) {
	status, err := humioClient.GetEvictionStatus(ctx, humioHttpClient)
	if err != nil {
		return false, fmt.Errorf("reading whether node %d is marked for eviction: %w", vhost, err)
	}
	cluster := status.GetCluster()
	for _, node := range cluster.GetNodes() {
		if node.GetId() == vhost {
			return node.GetIsBeingEvicted() != nil && *node.GetIsBeingEvicted(), nil
		}
	}
	return true, nil
}

// owningClusterIsTerminating reports whether the HumioCluster that owns this node is being deleted.
// A cluster that is already gone counts as terminating: its own finalizers cleared first. Treating
// that as "not terminating" would make every remaining node wait for a LogScale that no longer exists.
func (r *HumioNodeReconciler) owningClusterIsTerminating(ctx context.Context, hn *humiov1alpha1.HumioNode) (bool, error) {
	var hc humiov1alpha1.HumioCluster
	err := r.Get(ctx, client.ObjectKey{Namespace: hn.Namespace, Name: hn.Spec.ClusterName}, &hc)
	if k8serrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("getting HumioCluster %s: %w", hn.Spec.ClusterName, err)
	}
	return hc.DeletionTimestamp != nil, nil
}

// unregisterNode tells LogScale that this node has left the cluster.
// Do not use the HumioClusterReconciler method of the same purpose. It reads and writes
// hc.Status.EvictedNodeIds, a list shared by the whole cluster, and two nodes leaving at once would
// corrupt it.
//
// A node LogScale no longer lists counts as unregistered, so a retry after a partial failure
// succeeds.
func (r *HumioNodeReconciler) unregisterNode(ctx context.Context, hn *humiov1alpha1.HumioNode) error {
	if hn.Status.NodeID == 0 {
		// Nothing to unregister: the ID was never resolved, so no eviction was ever requested.
		return nil
	}
	vhost := int(hn.Status.NodeID)

	httpClient, err := r.humioHttpClient(ctx, hn)
	if err != nil {
		return err
	}

	// A node LogScale no longer lists has already left. A retry reaches this state when the unregister
	// worked and the finalizer release did not. The call then fails with "could not be found", and the
	// retry would never end.
	//
	// Read the list. Do not match the error text, because LogScale can change its wording. If the node
	// vanishes between this read and the call below, the next pass finds it absent.
	cluster, err := r.HumioClient.GetCluster(ctx, httpClient)
	if err != nil {
		return fmt.Errorf("reading the LogScale node list before unregistering node %d: %w", vhost, err)
	}
	listed := false
	clusterNodes := cluster.GetCluster()
	for _, node := range clusterNodes.GetNodes() {
		if node.GetId() == vhost {
			listed = true
			break
		}
	}
	if !listed {
		r.Log.Info("LogScale no longer lists this node, so it has already left the cluster",
			"nodeId", vhost)
		return nil
	}

	r.Log.Info("unregistering the node from the LogScale cluster", "nodeId", vhost)
	response, err := r.HumioClient.UnregisterClusterNode(ctx, httpClient, vhost, false)
	if err != nil {
		return fmt.Errorf("unregistering node %d: %w", vhost, err)
	}

	// Confirm from the echoed node list, not from the absence of an error. The finalizer is released
	// next, so a silent failure gets no second chance.
	unregistered := response.GetClusterUnregisterNode()
	remaining := unregistered.GetCluster()
	for _, node := range remaining.GetNodes() {
		if node.GetId() == vhost {
			return fmt.Errorf("LogScale still lists node %d after unregistering it", vhost)
		}
	}
	return nil
}

// podTerminationRecheckInterval is how often to look again while a deleted pod finishes terminating.
// The value is short and fixed. It is not CommonConfig.RequeuePeriod, which can be zero, and zero
// means "do not requeue".
const podTerminationRecheckInterval = time.Second * 5

// reconcileDrainTimeout waits a bounded time, then deletes the pod and releases the finalizer.
// This gives orderly timing, not a partition handoff. It tells LogScale nothing, so the removal is
// still abrupt from LogScale's side. The wait always ends, unlike Drain, which can wait for ever on
// a node that holds the only copy of some data.
func (r *HumioNodeReconciler) reconcileDrainTimeout(ctx context.Context, hn *humiov1alpha1.HumioNode) (ctrl.Result, error) {
	// A cluster deletion does not wait for the timeout. Moving data protects nothing when every node goes.
	terminating, err := r.owningClusterIsTerminating(ctx, hn)
	if err != nil {
		return ctrl.Result{}, err
	}
	if terminating {
		r.Log.Info("the HumioCluster that owns this node is being deleted, so the drain timeout is "+
			"SKIPPED and the pod is removed at once", "humioNode", hn.Name, "cluster", hn.Spec.ClusterName)
		if err := r.deleteOwnedPod(ctx, hn); err != nil {
			return ctrl.Result{}, err
		}
		return r.releaseFinalizer(ctx, hn)
	}

	if err := r.markRemoving(ctx, hn); err != nil {
		return ctrl.Result{}, err
	}

	pod, err := r.findOwnedPod(ctx, hn)
	if err != nil {
		return ctrl.Result{}, err
	}

	// Check the pod before the elapsed time. With no pod, release at once: there is nothing to delete,
	// and a person's `kubectl delete pod` would otherwise cost the full timeout. This branch also ends
	// the normal path.
	//
	// This shortcut is safe only because DrainTimeout tells LogScale nothing. A strategy that drives a
	// LogScale eviction must not copy it. A deleted pod does not show that the data moved, and an
	// unregister would say that data it still holds is gone.
	if pod == nil {
		r.Log.Info("the pod is already gone, so the wait has nothing left to do")
		return r.releaseFinalizer(ctx, hn)
	}

	elapsed := time.Since(hn.Status.DrainStartedAt.Time) // time since the wait began
	timeout := drainTimeout(hn)

	if elapsed < timeout {
		remaining := timeout - elapsed
		r.Log.Info("waiting for the drain timeout before deleting the pod",
			"pod", pod.Name, "elapsedSeconds", int(elapsed.Seconds()),
			"timeoutSeconds", int(timeout.Seconds()))
		// Requeue for the time that remains, not r.RequeuePeriod, which would poll again and again for
		// nothing.
		return ctrl.Result{RequeueAfter: remaining}, nil
	}

	if pod.DeletionTimestamp == nil {
		r.Log.Info("the drain timeout expired, deleting the pod",
			"pod", pod.Name, "timeoutSeconds", int(timeout.Seconds()))
		if err := r.deleteOwnedPod(ctx, hn); err != nil {
			return ctrl.Result{}, err
		}
	}

	// Release the finalizer only after a later reconcile sees the pod gone (the pod == nil branch).
	// Releasing now would remove the CR while its pod still runs, and the CR is the only record of the
	// removal. deleteOwnedPod sends no second Delete to a terminating pod, so this requeue settles.
	return ctrl.Result{RequeueAfter: podTerminationRecheckInterval}, nil
}

// drainTimeout returns the wait bound for this HumioNode.
// It falls back to the CRD default when the value is 0 or less, as GetDrainTimeoutSeconds does. A
// CR that skipped admission has 0 for "unset". Reading 0 as "expire at once" would turn DrainTimeout
// into Immediate.
func drainTimeout(hn *humiov1alpha1.HumioNode) time.Duration {
	seconds := hn.Spec.DrainTimeoutSeconds
	if seconds <= 0 {
		seconds = humiov1alpha1.DefaultDrainTimeoutSeconds
	}
	return time.Duration(seconds) * time.Second
}

// markRemoving sets phase Removing and sets DrainStartedAt once.
//
// Keep the nil check. A new stamp on each reconcile resets the elapsed time, so the timeout is never
// reached. The stamp is in status, so the wait survives an operator restart.
func (r *HumioNodeReconciler) markRemoving(ctx context.Context, hn *humiov1alpha1.HumioNode) error {
	if hn.Status.Phase == humiov1alpha1.HumioNodePhaseRemoving && hn.Status.DrainStartedAt != nil {
		return nil
	}

	hn.Status.Phase = humiov1alpha1.HumioNodePhaseRemoving
	if hn.Status.DrainStartedAt == nil {
		now := metav1.Now()
		hn.Status.DrainStartedAt = &now
		r.Log.Info("starting the eviction wait", "drainStartedAt", now.Format(time.RFC3339))
	}

	if err := r.Status().Update(ctx, hn); err != nil {
		return fmt.Errorf("marking HumioNode %s as Removing: %w", hn.Name, err)
	}
	return nil
}

// deleteOwnedPod deletes this HumioNode's pod, if it has one that is not already terminating.
// The reconciler deletes the pod itself and does not leave it to the owner-reference cascade. The
// cascade fires when the CR is deleted, which is the start of a drain.
func (r *HumioNodeReconciler) deleteOwnedPod(ctx context.Context, hn *humiov1alpha1.HumioNode) error {
	pod, err := r.findOwnedPod(ctx, hn)
	if err != nil {
		return err
	}
	if pod == nil {
		// Nothing to delete. A person may have removed it, or it was never created.
		return nil
	}
	if pod.DeletionTimestamp != nil {
		// Already terminating. A second Delete is noise and stops the reconcile settling.
		return nil
	}

	r.Log.Info("deleting the pod owned by this HumioNode", "pod", pod.Name)
	if err := r.Delete(ctx, pod); err != nil && !k8serrors.IsNotFound(err) {
		return fmt.Errorf("deleting pod %s for HumioNode %s: %w", pod.Name, hn.Name, err)
	}
	return nil
}

// releaseFinalizer removes the lifecycle finalizer, which lets Kubernetes collect the CR.
func (r *HumioNodeReconciler) releaseFinalizer(ctx context.Context, hn *humiov1alpha1.HumioNode) (ctrl.Result, error) {
	r.Log.Info("releasing the lifecycle finalizer", "finalizer", HumioNodeFinalizer)
	hn.SetFinalizers(helpers.RemoveElement(hn.GetFinalizers(), HumioNodeFinalizer))
	if err := r.Update(ctx, hn); err != nil {
		return ctrl.Result{}, fmt.Errorf("removing finalizer from HumioNode %s: %w", hn.Name, err)
	}
	return ctrl.Result{}, nil
}

// findOwnedPod returns the pod this HumioNode owns, or nil if it has none yet.
//
// The label narrows the list, and the owner reference UID decides ownership. Check both: a
// HumioNode that is deleted and created again under the same name can match the old pod, which is
// about to disappear.
//
// Do not look the pod up by name or by status.podName. The name is not known before createPod, and
// a crash before the status write would hide the pod from the next reconcile.
func (r *HumioNodeReconciler) findOwnedPod(ctx context.Context, hn *humiov1alpha1.HumioNode) (*corev1.Pod, error) {
	pods, err := kubernetes.ListPods(ctx, r.Client, hn.Namespace,
		client.MatchingLabels{kubernetes.HumioNodeLabelName: hn.Name})
	if err != nil {
		return nil, fmt.Errorf("listing pods for HumioNode %s: %w", hn.Name, err)
	}

	for idx := range pods {
		for _, ref := range pods[idx].OwnerReferences {
			if ref.UID == hn.UID {
				return &pods[idx], nil
			}
		}
	}
	return nil, nil
}

// createOwnedPod creates the pod for this HumioNode and returns it once the cache shows it.
//
// It returns (nil, nil) when the HumioCluster does not exist, or when no node pool matches
// hn.Spec.NodePoolName. The caller waits and tries again.
func (r *HumioNodeReconciler) createOwnedPod(ctx context.Context, hn *humiov1alpha1.HumioNode) (*corev1.Pod, error) {
	var hc humiov1alpha1.HumioCluster
	if err := r.Get(ctx, client.ObjectKey{Namespace: hn.Namespace, Name: hn.Spec.ClusterName}, &hc); err != nil {
		if k8serrors.IsNotFound(err) {
			r.Log.Info("the HumioCluster this HumioNode names does not exist; not creating a pod",
				"clusterName", hn.Spec.ClusterName)
			return nil, nil
		}
		return nil, fmt.Errorf("getting HumioCluster %s: %w", hn.Spec.ClusterName, err)
	}

	hnp := r.resolveNodePool(&hc, hn.Spec.NodePoolName)
	if hnp == nil {
		// The pool may not exist yet, or NodePoolName may hold a suffix and not the full name.
		r.Log.Info("no node pool matches this HumioNode; not creating a pod",
			"nodePoolName", hn.Spec.NodePoolName, "clusterName", hn.Spec.ClusterName)
		return nil, nil
	}
	if err := applyImageSource(ctx, r.Client, hnp); err != nil {
		return nil, fmt.Errorf("resolving the image of pool %s: %w", hnp.GetNodePoolName(), err)
	}

	existingPods, err := kubernetes.ListPods(ctx, r.Client, hnp.GetNamespace(), hnp.GetNodePoolLabels())
	if err != nil {
		return nil, fmt.Errorf("listing existing pods in pool %s: %w", hnp.GetNodePoolName(), err)
	}

	// A node that mounted a claim before must mount that claim again. Resolve it before
	// newPodAttachments, which searches for any free claim. If the remembered claim is held and no other
	// is free, that search fails first and reports the wrong reason.
	// See api/v1alpha1/humionode_types.go, status.volumeClaimName.
	rememberedVolumeSource := corev1.VolumeSource{}
	if hn.Status.VolumeClaimName != "" && hnp.PVCsEnabled() {
		rememberedVolumeSource, err = r.requireRememberedClaim(ctx, hnp, hn, existingPods)
		if err != nil {
			return nil, err
		}
	}

	// A free claim must not be one that another node of this pool remembers. See
	// claimsRememberedByOtherNodes.
	claimsHeld, err := r.claimsRememberedByOtherNodes(ctx, hn)
	if err != nil {
		return nil, err
	}
	attachments, err := newPodAttachments(ctx, r.Client, r.Log, hnp, existingPods, claimsHeld)
	if err != nil {
		return nil, fmt.Errorf("getting pod attachments: %w", err)
	}

	// The search returns any free claim. On a replacement it can return another node's claim, and then
	// two nodes share one disk and corrupt its data. Overwrite its choice with the claim this node held.
	if rememberedVolumeSource.PersistentVolumeClaim != nil {
		attachments.dataVolumeSource = rememberedVolumeSource
	}

	gated := r.mayPatchPodStatus(ctx, hn.Namespace)
	pod, err := createPod(ctx, r.Client, r.Log, r.Scheme(), podCreateRequest{
		owner:       hn,
		cluster:     &hc,
		pool:        hnp,
		attachments: attachments,
		// Without this label findOwnedPod cannot find the pod, so waitForOwnedPod below
		// times out and this function fails.
		extraLabels:       map[string]string{kubernetes.HumioNodeLabelName: hn.Name},
		joinReadinessGate: gated,
	})
	if err != nil {
		return nil, fmt.Errorf("creating pod for HumioNode %s: %w", hn.Name, err)
	}
	r.Log.Info("created pod for HumioNode", "pod", pod.Name, "nodePool", hnp.GetNodePoolName())
	if !gated && r.Recorder != nil {
		r.Recorder.Eventf(hn, corev1.EventTypeWarning, "JoinGateDisabled",
			"Pod %s was built without the %s readiness gate, because the operator may not patch "+
				"pods/status. The pod gets traffic before its join strategy is met. Grant the permission; "+
				"the next pod built gets the gate.", pod.Name, HumioNodeJoinedPodCondition)
	}

	return r.waitForOwnedPod(ctx, hn)
}

// waitForOwnedPod waits until the cached client shows the new pod.
//
// Without it, a requeue that is faster than the cache sees no pod and creates a second one. The
// random pod name means nothing stops the duplicate.
func (r *HumioNodeReconciler) waitForOwnedPod(ctx context.Context, hn *humiov1alpha1.HumioNode) (*corev1.Pod, error) {
	for i := 0; i < waitForPodTimeoutSeconds; i++ {
		pod, err := r.findOwnedPod(ctx, hn)
		if err != nil {
			return nil, err
		}
		if pod != nil {
			return pod, nil
		}
		time.Sleep(time.Second * 1)
	}
	return nil, fmt.Errorf("timed out waiting for the created pod of HumioNode %s to become visible", hn.Name)
}

// resolveNodePool returns the pool whose full name equals nodePoolName.
//
// The full name is the cluster-prefixed one. For the default pool it is the cluster name. A suffix
// match would leave every default-pool node in Provisioning.
func (r *HumioNodeReconciler) resolveNodePool(hc *humiov1alpha1.HumioCluster, nodePoolName string) *HumioNodePool {
	for _, hnp := range getHumioNodePoolManagers(hc).Items {
		if hnp.GetNodePoolName() == nodePoolName {
			return hnp
		}
	}
	return nil
}

// canRebuildOwnPod reports whether this node could build a pod again after it deletes one. It names
// the reason when it could not.
//
// A deleted pod cannot come back. This node can rebuild only while its pool is in the cluster spec
// and the cluster is not being deleted. Either can change between two reconciles. If it could not
// rebuild, the old pod stays running, and that is the outcome somebody can recover from: put the pool
// back and the node is managed again.
func (r *HumioNodeReconciler) canRebuildOwnPod(ctx context.Context, hn *humiov1alpha1.HumioNode) (bool, string, error) {
	var hc humiov1alpha1.HumioCluster
	if err := r.Get(ctx, client.ObjectKey{Namespace: hn.Namespace, Name: hn.Spec.ClusterName}, &hc); err != nil {
		if k8serrors.IsNotFound(err) {
			return false, "the owning HumioCluster no longer exists", nil
		}
		return false, "", fmt.Errorf("getting HumioCluster %s: %w", hn.Spec.ClusterName, err)
	}

	if hc.DeletionTimestamp != nil {
		return false, "the owning HumioCluster is being deleted", nil
	}

	if r.resolveNodePool(&hc, hn.Spec.NodePoolName) == nil {
		return false, fmt.Sprintf("node pool %s is no longer in the HumioCluster spec", hn.Spec.NodePoolName), nil
	}

	return true, "", nil
}

// nodeRoleChangeRefusesReplacement reports whether this node must keep its pod, because the pool now
// wants a different node role and the pod keeps its disk. It writes a Warning Event when it refuses.
//
// The refusal stores nothing. It lifts by itself once somebody restores the old role, and the node
// then replaces its pod as it was asked to.
func (r *HumioNodeReconciler) nodeRoleChangeRefusesReplacement(ctx context.Context, hn *humiov1alpha1.HumioNode,
	pod *corev1.Pod) (bool, error) {
	var hc humiov1alpha1.HumioCluster
	if err := r.Get(ctx, client.ObjectKey{Namespace: hn.Namespace, Name: hn.Spec.ClusterName}, &hc); err != nil {
		return false, fmt.Errorf("getting HumioCluster %s: %w", hn.Spec.ClusterName, err)
	}
	hnp := r.resolveNodePool(&hc, hn.Spec.NodePoolName)
	if hnp == nil {
		return false, nil
	}
	wanted, running, changed, _ := nodeRoleChanged(hnp, pod)
	if !changed {
		return false, nil
	}

	message := fmt.Sprintf("Node pool %s now wants NODE_ROLES %q, but pod %s runs %q and keeps disk %s. "+
		"LogScale refuses to start a node whose role changed on a surviving disk, so this node did NOT "+
		"replace its pod. Restore the old role, or unregister the node and wipe its disk.",
		hnp.GetNodePoolName(), wanted, pod.Name, running, dataVolumeClaimName(pod))
	r.Log.Info("WARNING: "+message, "humioNode", hn.Name)
	if r.Recorder != nil {
		r.Recorder.Event(hn, corev1.EventTypeWarning, "NodeRoleChangeRefused", message)
	}
	return true, nil
}

// requestedPodExists reports whether the pod that the replacement request names is still in the API,
// whatever owns it.
//
// A pod that is terminating counts as existing. It still holds its disk, and the node whose data is on
// that disk must wait for it.
//
// When the request carries a UID, a pod with that name and another UID does not count. With TLS a new
// pod of another node can take the name of the pod this node replaced. If that pod counted, this node
// would never build its own pod again.
func (r *HumioNodeReconciler) requestedPodExists(ctx context.Context, hn *humiov1alpha1.HumioNode, name string) (bool, error) {
	var pod corev1.Pod
	err := r.Get(ctx, client.ObjectKey{Namespace: hn.Namespace, Name: name}, &pod)
	if err == nil {
		uid := hn.Annotations[ReplacePodUIDAnnotation]
		return uid == "" || string(pod.UID) == uid, nil
	}
	if k8serrors.IsNotFound(err) {
		return false, nil
	}
	return false, fmt.Errorf("reading pod %s: %w", name, err)
}

// podNameOrNone names a pod for a log line, and says "none" rather than "" when there is no pod.
func podNameOrNone(pod *corev1.Pod) string {
	if pod == nil {
		return "none"
	}
	return pod.Name
}

// warnIfDataIsNotHeld warns when LogScale was not asked to hold the departed pod's data.
//
// A graceful shutdown asks the cluster to treat the node as alive for a few minutes, so nothing moves
// its segments during the restart. The request is lost when the grace period ends before LogScale
// finishes replicating, when somebody deletes the pod with no grace period, or when the worker node dies.
//
// Keep this read. Without it a failed request looks like a successful one. It only reads: an eviction
// mark would make LogScale skip the request this function looks for. It warns and returns, because
// failing the reconcile would block a healthy replacement.
func (r *HumioNodeReconciler) warnIfDataIsNotHeld(ctx context.Context, hn *humiov1alpha1.HumioNode, departedPodName string) {
	if hn.Status.NodeID == 0 {
		r.Log.Info("the LogScale node number of the replaced pod is unknown, so whether LogScale holds "+
			"its data is not checked", "humioNode", hn.Name, "pod", departedPodName)
		return
	}
	httpClient, err := r.humioHttpClient(ctx, hn)
	if err != nil {
		r.Log.Info("WARNING: could not reach LogScale to check whether this node's data is held, so "+
			"whether its segments may move is unknown", "humioNode", hn.Name, "error", err.Error())
		return
	}

	cluster, err := r.HumioClient.GetCluster(ctx, httpClient)
	if err != nil {
		r.Log.Info("WARNING: could not read the LogScale node list to check whether this node's data "+
			"is held, so whether its segments may move is unknown",
			"humioNode", hn.Name, "error", err.Error())
		return
	}

	clusterNodes := cluster.GetCluster()
	for _, node := range clusterNodes.GetNodes() {
		if node.GetId() != int(hn.Status.NodeID) {
			continue
		}
		if node.GetConsideredAliveUntil() != nil {
			r.Log.Info("LogScale is holding this node's data while it restarts",
				"humioNode", hn.Name, "pod", departedPodName, "nodeId", node.GetId(),
				"heldUntil", node.GetConsideredAliveUntil().String())
			return
		}

		r.Log.Info("WARNING: LogScale was NOT asked to hold this node's data, so it may start moving "+
			"the node's segments to other nodes while the replacement starts. The replacement keeps the "+
			"same disk and the same node identity, so no data is lost, but the cluster may do a lot of "+
			"unnecessary work. Common causes: the pod took longer to shut down than its grace period "+
			"allows, or it was killed rather than asked to stop",
			"humioNode", hn.Name, "pod", departedPodName, "nodeId", node.GetId(),
			"gracefulShutdownProtectionEnabled", r.gracefulShutdownProtectionState(ctx, httpClient, hn))
		return
	}

	// Not a fault on its own. LogScale drops a node it has been told to unregister, and a node that
	// never registered was never there to protect.
	r.Log.Info("LogScale lists no node for the pod that was replaced, so there was nothing to hold",
		"humioNode", hn.Name, "pod", departedPodName)
}

// gracefulShutdownProtectionState reports, as text for a log line, whether LogScale's
// graceful-shutdown protection is on.
//
// The protection is a preview feature. With it off, LogScale never records the request that
// warnIfDataIsNotHeld looks for, and the warning would blame the grace period wrongly. It is read
// only when the protection is already missing. It never enables the flag: that is the decision of
// the cluster owner.
func (r *HumioNodeReconciler) gracefulShutdownProtectionState(ctx context.Context, httpClient *humioapi.Client, hn *humiov1alpha1.HumioNode) string {
	flag := &humiov1alpha1.HumioFeatureFlag{
		Spec: humiov1alpha1.HumioFeatureFlagSpec{
			ManagedClusterName: hn.Spec.ClusterName,
			Name:               string(humiographql.FeatureFlagSetconsideredaliveuntilongracefulshutdown),
		},
	}

	enabled, err := r.HumioClient.IsFeatureFlagEnabled(ctx, httpClient, flag)
	if err != nil {
		// The client reports a disabled flag and an unknown flag the same way, with an error. Both mean
		// the protection is not in force, so report the state rather than the difference.
		return fmt.Sprintf("no (%s)", err.Error())
	}
	if enabled {
		return "yes"
	}
	return "no"
}

// requireRememberedClaim returns the volume source for the claim named in status.volumeClaimName.
// It never substitutes another claim. LogScale keeps a node's identity in a file on its disk, so a
// pod with a different disk is a different node and loses its data. If the claim belongs to a node
// that comes back, two pods mount one claim and corrupt the data.
//
// It returns an error when a pod still mounts the claim, or when the claim is not in the cache yet.
// The caller then requeues. A terminating pod counts as a holder, because it still has the disk
// attached.
func (r *HumioNodeReconciler) requireRememberedClaim(ctx context.Context, hnp *HumioNodePool, hn *humiov1alpha1.HumioNode, poolPods []corev1.Pod) (corev1.VolumeSource, error) {
	claimName := hn.Status.VolumeClaimName

	for idx := range poolPods {
		if dataVolumeClaimName(&poolPods[idx]) != claimName {
			continue
		}
		// Name the holder in the message. It can be this node's own pod while it terminates, and the reader
		// must know whether to wait or to act.
		r.Log.Info("WARNING: this node cannot rebuild its pod yet, because another pod still mounts "+
			"the disk it must reuse. Waiting for that pod to go. This node will NOT take a different "+
			"disk: doing so would lose its data, and could put two nodes on one disk",
			"humioNode", hn.Name, "claim", claimName, "heldBy", poolPods[idx].Name,
			"holderIsTerminating", poolPods[idx].DeletionTimestamp != nil)
		return corev1.VolumeSource{}, fmt.Errorf("claim %s of HumioNode %s is still mounted by pod %s",
			claimName, hn.Name, poolPods[idx].Name)
	}

	pvcList, err := pvcListForNodePool(ctx, r.Client, r.Log, hnp)
	if err != nil {
		return corev1.VolumeSource{}, fmt.Errorf("listing claims of pool %s: %w", hnp.GetNodePoolName(), err)
	}
	for idx := range pvcList {
		if pvcList[idx].Name != claimName {
			continue
		}
		if pvcList[idx].DeletionTimestamp != nil {
			// A pod built on a claim that is going can never start. Wait until the claim has gone.
			r.Log.Info("this node cannot rebuild its pod yet, because the disk it must reuse is being "+
				"deleted. Waiting until it has gone", "humioNode", hn.Name, "claim", claimName)
			return corev1.VolumeSource{}, fmt.Errorf("claim %s of HumioNode %s is being deleted", claimName, hn.Name)
		}
		return hnp.GetDataVolumePersistentVolumeClaimSpecTemplate(claimName), nil
	}

	// The cache says the claim is gone. Ask the API server before believing it. The cache can miss a
	// claim that exists, and a new disk would lose this node's data.
	var claim corev1.PersistentVolumeClaim
	err = r.APIReader.Get(ctx, client.ObjectKey{Namespace: hn.Namespace, Name: claimName}, &claim)
	if err == nil {
		return corev1.VolumeSource{}, fmt.Errorf("claim %s of HumioNode %s is not in the cache yet", claimName, hn.Name)
	}
	if !k8serrors.IsNotFound(err) {
		return corev1.VolumeSource{}, fmt.Errorf("reading claim %s of HumioNode %s: %w", claimName, hn.Name, err)
	}

	// The claim is gone for good, with its data. Take a free claim. The node returns as a new LogScale
	// node with no data.
	//
	// Forget the claim now. The build can still fail and retry, and a node that remembers the claim
	// would ask the API server and write this Event on every retry.
	//
	// Log before the status write and write the Event after it. A stop between the two then still leaves
	// a log line about the old node that needs a manual unregister, and a failed write does not repeat
	// the Event.
	message := fmt.Sprintf("The disk claim %s that this node used no longer exists, so its pod is rebuilt "+
		"on a new disk. It returns as a NEW LogScale node with no data. Its data comes back from bucket "+
		"storage and from other nodes' copies. LogScale still lists the old node as dead. Unregister it by "+
		"hand, unless the pool uses ephemeral disks or an ingest-only role", claimName)
	r.Log.Info("WARNING: "+message, "humioNode", hn.Name, "claim", claimName, "nodePool", hnp.GetNodePoolName())
	if err := r.updateStatus(ctx, hn, hn.Status.Phase, hn.Status.PodName, ""); err != nil {
		return corev1.VolumeSource{}, fmt.Errorf("forgetting lost claim %s of HumioNode %s: %w", claimName, hn.Name, err)
	}
	if r.Recorder != nil {
		r.Recorder.Event(hn, corev1.EventTypeWarning, "VolumeClaimLost", message)
	}
	return corev1.VolumeSource{}, nil
}

// updateStatus writes phase, podName and volumeClaimName, with any condition changed on hn. It skips
// the API call when nothing changed.
func (r *HumioNodeReconciler) updateStatus(ctx context.Context, hn *humiov1alpha1.HumioNode, phase humiov1alpha1.HumioNodePhase, podName string, volumeClaimName string) error {
	stored := &humiov1alpha1.HumioNode{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(hn), stored); err != nil {
		return fmt.Errorf("reading HumioNode %s before its status write: %w", hn.Name, err)
	}
	setStatusPodName(hn, podName)
	hn.Status.Phase = phase
	hn.Status.VolumeClaimName = volumeClaimName
	if equality.Semantic.DeepEqual(stored.Status, hn.Status) {
		return nil
	}
	return r.Status().Update(ctx, hn)
}

// setStatusPodName stores podName. A new name sets Joined back to false in the same status write, so
// a join never belongs to an earlier pod. Under TLS a new pod can reuse the name of a gone pod, so
// Reconcile stores an empty name when the pod has gone, before it builds the next one.
func setStatusPodName(hn *humiov1alpha1.HumioNode, podName string) {
	if hn.Status.PodName == podName {
		return
	}
	hn.Status.PodName = podName
	setJoinedCondition(hn, metav1.ConditionFalse, humiov1alpha1.HumioNodeJoinedReasonJoining,
		"the current pod has not met the pool's join strategy yet")
	hn.Status.NodeID = 0
	setNodeIdentifiedCondition(hn, metav1.ConditionFalse, humiov1alpha1.HumioNodeIdentifiedReasonNotAnswered,
		"the current pod has not answered yet")
}

func setNodeIdentifiedCondition(hn *humiov1alpha1.HumioNode, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&hn.Status.Conditions, metav1.Condition{
		Type:    humiov1alpha1.HumioNodeConditionNodeIdentified,
		Status:  status,
		Reason:  reason,
		Message: message,
	})
}

// nodeIdentifiedReason returns the NodeIdentified reason, or NotAnswered when there is no condition.
func nodeIdentifiedReason(hn *humiov1alpha1.HumioNode) string {
	if cond := meta.FindStatusCondition(hn.Status.Conditions, humiov1alpha1.HumioNodeConditionNodeIdentified); cond != nil {
		return cond.Reason
	}
	return humiov1alpha1.HumioNodeIdentifiedReasonNotAnswered
}

// serverHeaderNodeNumber reads the node number from a LogScale Server header,
// "Humio-<version> (<number>, <role>)".
var serverHeaderNodeNumber = regexp.MustCompile(`\((\d+),`)

// nodeNumberFromServerHeader returns the node number in a LogScale Server header, or 0 when it holds
// none.
func nodeNumberFromServerHeader(header string) int32 {
	match := serverHeaderNodeNumber.FindStringSubmatch(header)
	if match == nil {
		return 0
	}
	number, err := strconv.ParseInt(match[1], 10, 32)
	if err != nil || number <= 0 {
		return 0
	}
	return int32(number)
}

// learnNodeID stores the LogScale node number of the current pod, asked from the pod itself.
//
// It asks only a pod that has answered somebody: its containers are ready, or ready once, as the
// kubelet's probe calls the same endpoint. LogScale opens its HTTP port only after the node has
// registered, so an answer proves registration. With a readiness probe that is not an HTTP or TCP
// check on the LogScale port, a running humio container counts as answered: that is the safe side.
//
// A pod that answered but cannot be reached is Unreachable, and one NodeNotReachable Event says so.
// Such a pod may hold data, so its removal waits. A pod that never answered is NotAnswered. A known
// number is never asked for again, and a failed call never writes one.
func (r *HumioNodeReconciler) learnNodeID(ctx context.Context, hn *humiov1alpha1.HumioNode, pod *corev1.Pod) {
	if hn.Status.NodeID != 0 {
		return
	}
	previousReason := nodeIdentifiedReason(hn)
	if previousReason != humiov1alpha1.HumioNodeIdentifiedReasonUnreachable && !podHasAnswered(hn, pod) {
		setNodeIdentifiedCondition(hn, metav1.ConditionFalse, humiov1alpha1.HumioNodeIdentifiedReasonNotAnswered,
			"the current pod has not answered yet")
		return
	}
	// Ask an unreachable pod less often. A failed call can take the whole request timeout, and this
	// reconciler has one worker, so a call on every pass slows every drain, replacement and new pod.
	// The time is kept in memory, so after an operator restart the pod is asked at once.
	if last, asked := r.nodeNumberAskedAt.Load(pod.UID); asked &&
		previousReason == humiov1alpha1.HumioNodeIdentifiedReasonUnreachable &&
		time.Since(last.(time.Time)) < unreachablePodRetryInterval {
		return
	}
	r.nodeNumberAskedAt.Store(pod.UID, time.Now())
	ask := r.askNodeNumber
	if ask == nil {
		ask = r.askPodForNodeNumber
	}
	number, err := ask(ctx, hn, pod)
	if err == nil {
		hn.Status.NodeID = number
		setNodeIdentifiedCondition(hn, metav1.ConditionTrue, humiov1alpha1.HumioNodeIdentifiedReasonLearned,
			fmt.Sprintf("pod %s reports LogScale node %d", pod.Name, number))
		r.Log.Info("learned the LogScale node number from the pod", "pod", pod.Name, "nodeId", number)
		return
	}
	message := fmt.Sprintf("pod %s has answered its readiness probe, but the operator cannot reach it on "+
		"port %d to learn its LogScale node number: %s", pod.Name, HumioPort, err.Error())
	setNodeIdentifiedCondition(hn, metav1.ConditionFalse, humiov1alpha1.HumioNodeIdentifiedReasonUnreachable, message)
	if previousReason != humiov1alpha1.HumioNodeIdentifiedReasonUnreachable && r.Recorder != nil {
		r.Recorder.Event(hn, corev1.EventTypeWarning, "NodeNotReachable", message+". A removal of this node "+
			"waits until the number is known. Check that no NetworkPolicy blocks the operator from the pod, "+
			"and, with TLS, that the pod's certificate is signed by the cluster CA.")
	}
}

// podHasAnswered reports whether the kubelet has seen this pod answer.
func podHasAnswered(hn *humiov1alpha1.HumioNode, pod *corev1.Pod) bool {
	if meta.IsStatusConditionTrue(hn.Status.Conditions, humiov1alpha1.HumioNodeConditionJoined) {
		return true
	}
	for _, container := range pod.Spec.Containers {
		if container.Name != HumioContainerName {
			continue
		}
		if probeOnLogScalePort(container.ReadinessProbe) {
			if ready, _ := containersReady(pod); ready {
				return true
			}
			// A passed startup probe on the LogScale port is an answer too. Kubernetes keeps it for as
			// long as the container runs, so it still counts when the pod is not ready now.
			return probeOnLogScalePort(container.StartupProbe) && containerStarted(pod, HumioContainerName)
		}
		for _, status := range pod.Status.ContainerStatuses {
			if status.Name == HumioContainerName && (status.State.Running != nil || status.RestartCount > 0) {
				return true
			}
		}
	}
	return false
}

// probeOnLogScalePort reports whether probe calls the LogScale port, over HTTP or TCP.
func probeOnLogScalePort(probe *corev1.Probe) bool {
	return probe != nil &&
		((probe.HTTPGet != nil && probe.HTTPGet.Port.IntValue() == HumioPort) ||
			(probe.TCPSocket != nil && probe.TCPSocket.Port.IntValue() == HumioPort))
}

// containerStarted reports whether the kubelet marks the named container as started.
func containerStarted(pod *corev1.Pod, name string) bool {
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == name && status.Started != nil && *status.Started {
			return true
		}
	}
	return false
}

// unreachablePodRetryInterval is how long a record waits before it calls an unreachable pod again.
const unreachablePodRetryInterval = time.Minute

// nodeNumberRequestTimeout bounds the call to a pod. The HumioNode reconciler runs one worker, so a
// call that hangs stops every other HumioNode.
const nodeNumberRequestTimeout = 3 * time.Second

// askPodForNodeNumber calls the pod's is-node-up endpoint through its headless DNS name and reads the
// node number from the Server header. The endpoint needs no login. With TLS it trusts the cluster CA,
// as the operator's other LogScale calls do.
func (r *HumioNodeReconciler) askPodForNodeNumber(ctx context.Context, hn *humiov1alpha1.HumioNode, pod *corev1.Pod) (int32, error) {
	var hc humiov1alpha1.HumioCluster
	if err := r.Get(ctx, client.ObjectKey{Namespace: hn.Namespace, Name: hn.Spec.ClusterName}, &hc); err != nil {
		return 0, fmt.Errorf("getting HumioCluster %s: %w", hn.Spec.ClusterName, err)
	}
	transport := &http.Transport{}
	scheme := strings.ToLower(string(corev1.URISchemeHTTP))
	if helpers.TLSEnabled(&hc) {
		scheme = strings.ToLower(string(corev1.URISchemeHTTPS))
		clusterConfig, err := helpers.NewCluster(ctx, r, hn.Spec.ClusterName, "", hn.Namespace,
			helpers.UseCertManager(), false, false)
		if err != nil {
			return 0, fmt.Errorf("reading the CA of HumioCluster %s: %w", hn.Spec.ClusterName, err)
		}
		roots := x509.NewCertPool()
		roots.AppendCertsFromPEM([]byte(clusterConfig.Config().CACertificatePEM))
		transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	}
	url := fmt.Sprintf("%s://%s.%s.%s:%d/api/v1/is-node-up", scheme, pod.Name,
		headlessServiceName(hn.Spec.ClusterName), pod.Namespace, HumioPort)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	response, err := (&http.Client{Timeout: nodeNumberRequestTimeout, Transport: transport}).Do(request)
	if err != nil {
		return 0, err
	}
	_ = response.Body.Close()
	header := response.Header.Get("Server")
	if number := nodeNumberFromServerHeader(header); number > 0 {
		return number, nil
	}
	return 0, fmt.Errorf("the Server header %q of %s holds no node number", header, url)
}

func setJoinedCondition(hn *humiov1alpha1.HumioNode, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&hn.Status.Conditions, metav1.Condition{
		Type:    humiov1alpha1.HumioNodeConditionJoined,
		Status:  status,
		Reason:  reason,
		Message: message,
	})
}

// dataVolumeClaimName returns the claim the pod mounts for its data volume. It returns "" when the
// pod mounts no claim, which is what a pool using emptyDir does.
//
// The name is read from the live pod rather than recorded when the pod is built. So a node created
// before status.volumeClaimName existed records its claim on its next reconcile, and no migration
// step is needed.
func dataVolumeClaimName(pod *corev1.Pod) string {
	for _, volume := range pod.Spec.Volumes {
		if volume.Name == HumioDataVolumeName && volume.PersistentVolumeClaim != nil {
			return volume.PersistentVolumeClaim.ClaimName
		}
	}
	return ""
}

// joinSettings returns the join strategy and timeout of this node's pool. It reads them from the pool
// each time, so a change reaches every node that has not joined yet. A pool that cannot be found
// gives PodReady.
//
// It returns any other read error. A fallback to PodReady would end a Timeout join at once, and a join
// is never undone.
func (r *HumioNodeReconciler) joinSettings(ctx context.Context, hn *humiov1alpha1.HumioNode) (string, int32, error) {
	var hc humiov1alpha1.HumioCluster
	if err := r.Get(ctx, client.ObjectKey{Namespace: hn.Namespace, Name: hn.Spec.ClusterName}, &hc); err != nil {
		if k8serrors.IsNotFound(err) {
			return humiov1alpha1.HumioNodeJoinStrategyPodReady, 0, nil
		}
		return "", 0, fmt.Errorf("reading the join strategy of HumioNode %s: %w", hn.Name, err)
	}
	hnp := r.resolveNodePool(&hc, hn.Spec.NodePoolName)
	if hnp == nil {
		return humiov1alpha1.HumioNodeJoinStrategyPodReady, 0, nil
	}
	return hnp.GetJoinStrategy(), hnp.GetJoinTimeoutSeconds(), nil
}

// reconcileJoin decides the node's phase from its join strategy, and writes the pod's readiness mark
// when the node has joined. It returns the phase and how long to wait before the strategy can be met.
//
// The operator never writes the mark false. After the join, the pod's readiness follows its
// containers alone.
func (r *HumioNodeReconciler) reconcileJoin(ctx context.Context, hn *humiov1alpha1.HumioNode,
	pod *corev1.Pod) (humiov1alpha1.HumioNodePhase, time.Duration, error) {
	phase, wait, err := r.joinAndMark(ctx, hn, pod)
	if phase == humiov1alpha1.HumioNodePhaseActive && hn.Status.JoinedAt == nil {
		now := metav1.Now()
		hn.Status.JoinedAt = &now
	}
	return phase, wait, err
}

func (r *HumioNodeReconciler) joinAndMark(ctx context.Context, hn *humiov1alpha1.HumioNode,
	pod *corev1.Pod) (humiov1alpha1.HumioNodePhase, time.Duration, error) {
	previousReason := ""
	var previous metav1.Condition
	if joined := meta.FindStatusCondition(hn.Status.Conditions, humiov1alpha1.HumioNodeConditionJoined); joined != nil {
		previousReason = joined.Reason
		previous = *joined
	}
	strategy, joinTimeoutSeconds, err := r.joinSettings(ctx, hn)
	if err != nil {
		return "", 0, err
	}
	phase, wait := joinPhase(hn, pod, strategy, joinTimeoutSeconds, time.Now())
	if !meta.IsStatusConditionTrue(hn.Status.Conditions, humiov1alpha1.HumioNodeConditionJoined) {
		r.warnIfNotJoining(ctx, hn, pod, strategy, joinTimeoutSeconds, previousReason)
		return phase, wait, nil
	}
	if !podHasJoinGate(pod) || podJoinedMarkIsSet(pod) {
		return phase, wait, nil
	}

	err = r.writePodJoinedMark(ctx, pod)
	if err == nil {
		return phase, wait, nil
	}
	if !k8serrors.IsForbidden(err) {
		return "", 0, fmt.Errorf("writing the %s condition on pod %s: %w", HumioNodeJoinedPodCondition, pod.Name, err)
	}
	// Still refused: put back the condition as it was. joinPhase set it true in memory. Setting it
	// false again would change the transition time, so every pass would write the status and wake the
	// next pass.
	if previousReason == humiov1alpha1.HumioNodeJoinedReasonGateNotWritable {
		meta.SetStatusCondition(&hn.Status.Conditions, previous)
		return humiov1alpha1.HumioNodePhaseProvisioning, 0, nil
	}
	setJoinedCondition(hn, metav1.ConditionFalse, humiov1alpha1.HumioNodeJoinedReasonGateNotWritable,
		fmt.Sprintf("pod %s has met its join strategy, but the operator may not patch pods/status", pod.Name))
	if r.Recorder != nil {
		r.Recorder.Eventf(hn, corev1.EventTypeWarning, "JoinGateNotWritable",
			"Pod %s has met its join strategy, but the operator may not patch pods/status, so the pod "+
				"stays out of traffic. Grant \"patch\" on \"pods/status\"; the pod then joins by itself.", pod.Name)
	}
	return humiov1alpha1.HumioNodePhaseProvisioning, 0, nil
}

// defaultNotJoiningThreshold is the start time of the default startup probe, 120 failures 5 s apart.
const defaultNotJoiningThreshold = 10 * time.Minute

// warnIfNotJoining marks a node whose pod is older than its start threshold and has not joined. It
// writes one Warning Event on the node and one on its HumioCluster. The Joined condition records the
// warning, so no later pass or restart repeats it. A new pod sets the reason back to Joining.
//
// The node keeps the scale-up of its pool stopped. A wrong setting hits every node alike, so
// stopping after one batch leaves a few broken pods, not all of them.
func (r *HumioNodeReconciler) warnIfNotJoining(ctx context.Context, hn *humiov1alpha1.HumioNode, pod *corev1.Pod,
	strategy string, timeoutSeconds int32, previousReason string) {
	threshold := notJoiningThreshold(pod, strategy, timeoutSeconds)
	if previousReason == humiov1alpha1.HumioNodeJoinedReasonGateNotWritable ||
		pod.CreationTimestamp.IsZero() || time.Since(pod.CreationTimestamp.Time) < threshold {
		return
	}
	message := fmt.Sprintf("pod %s has not joined %s after it was created", pod.Name, threshold)
	if reason := podErrorReason(pod); reason != "" {
		message += ", and reports " + reason
	}
	setJoinedCondition(hn, metav1.ConditionFalse, humiov1alpha1.HumioNodeJoinedReasonNotJoining, message)
	if previousReason == humiov1alpha1.HumioNodeJoinedReasonNotJoining || r.Recorder == nil {
		return
	}
	text := fmt.Sprintf("HumioNode %s: %s. New nodes of pool %s are not created until it joins. Fix the "+
		"cause, or lower nodeCount to remove the node.", hn.Name, message, hn.Spec.NodePoolName)
	r.Recorder.Event(hn, corev1.EventTypeWarning, "NodeNotJoining", text)
	var hc humiov1alpha1.HumioCluster
	if err := r.Get(ctx, client.ObjectKey{Namespace: hn.Namespace, Name: hn.Spec.ClusterName}, &hc); err == nil {
		r.Recorder.Event(&hc, corev1.EventTypeWarning, "NodeNotJoining", text)
	}
}

// notJoiningThreshold returns how long a pod may take to join before it is reported. It reads the
// startup probe of the live pod, because Kubernetes fills in the probe defaults when it stores the pod.
// It ignores the probe timeout and the image pull: the value is a hint, not a deadline.
func notJoiningThreshold(pod *corev1.Pod, strategy string, timeoutSeconds int32) time.Duration {
	threshold := defaultNotJoiningThreshold
	for _, container := range pod.Spec.Containers {
		if container.Name == HumioContainerName && container.StartupProbe != nil {
			probe := container.StartupProbe
			if start := time.Duration(probe.InitialDelaySeconds+probe.FailureThreshold*probe.PeriodSeconds) *
				time.Second; start > 0 {
				threshold = start
			}
		}
	}
	if strategy == humiov1alpha1.HumioNodeJoinStrategyTimeout {
		threshold += time.Duration(timeoutSeconds) * time.Second
	}
	return threshold
}

// podErrorReason returns the reason the humio container waits or last stopped, or why the pod is not
// scheduled. It returns "" when the pod reports none.
func podErrorReason(pod *corev1.Pod) string {
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name != HumioContainerName {
			continue
		}
		if status.State.Waiting != nil && status.State.Waiting.Reason != "" {
			return status.State.Waiting.Reason
		}
		if status.LastTerminationState.Terminated != nil {
			return status.LastTerminationState.Terminated.Reason
		}
	}
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodScheduled && cond.Status == corev1.ConditionFalse {
			return cond.Reason
		}
	}
	return ""
}

func podHasJoinGate(pod *corev1.Pod) bool {
	for _, gate := range pod.Spec.ReadinessGates {
		if gate.ConditionType == HumioNodeJoinedPodCondition {
			return true
		}
	}
	return false
}

func podJoinedMarkIsSet(pod *corev1.Pod) bool {
	for _, cond := range pod.Status.Conditions {
		if cond.Type == HumioNodeJoinedPodCondition {
			return cond.Status == corev1.ConditionTrue
		}
	}
	return false
}

// writePodJoinedMark sets the pod's humio.com/joined condition true. It sends a strategic merge patch,
// which merges pod conditions by type, so the kubelet's own conditions are left alone.
func (r *HumioNodeReconciler) writePodJoinedMark(ctx context.Context, pod *corev1.Pod) error {
	patched := pod.DeepCopy()
	patched.Status.Conditions = append(patched.Status.Conditions, corev1.PodCondition{
		Type:               HumioNodeJoinedPodCondition,
		Status:             corev1.ConditionTrue,
		LastTransitionTime: metav1.Now(),
		Reason:             humiov1alpha1.HumioNodeJoinedReasonJoined,
	})
	return r.Status().Patch(ctx, patched, client.StrategicMergeFrom(pod))
}

// mayPatchPodStatus asks the API server whether the operator may patch pods/status. It asks before
// each pod is built, because a readiness gate can only be added when the pod is created. A gate the
// operator cannot set keeps the pod out of traffic for ever, so a refused or failed check builds the
// pod with no gate.
func (r *HumioNodeReconciler) mayPatchPodStatus(ctx context.Context, namespace string) bool {
	review := &authorizationv1.SelfSubjectAccessReview{Spec: authorizationv1.SelfSubjectAccessReviewSpec{
		ResourceAttributes: &authorizationv1.ResourceAttributes{
			Namespace: namespace, Verb: "patch", Resource: "pods", Subresource: "status",
		},
	}}
	allowed := false
	if err := r.Create(ctx, review); err != nil {
		r.Log.Error(err, "could not ask whether the operator may patch pods/status, so the pod is built "+
			"without the readiness gate")
	} else {
		allowed = review.Status.Allowed
	}

	last := r.podStatusPatchAllowed
	r.podStatusPatchAllowed = &allowed
	switch {
	case !allowed && (last == nil || *last):
		r.Log.Info("WARNING: the operator may not patch pods/status, so new HumioNode pods are built " +
			"WITHOUT the humio.com/joined readiness gate. They get traffic as soon as their containers are " +
			"ready, and the join strategy only paces scale-ups and upgrades. To fix it, grant \"patch\" on " +
			"\"pods/status\" to the operator's service account (the chart from this release does). New pods " +
			"get the gate as soon as the permission exists; pods already built keep no gate until they are " +
			"replaced.")
	case allowed && last != nil && !*last:
		r.Log.Info("the operator may patch pods/status again, so new HumioNode pods get the " +
			"humio.com/joined readiness gate.")
	}
	return allowed
}

// joinPhase returns the node's phase, and how long to wait before the join strategy can be met.
//
// The strategy applies only until the current pod has joined once. After that the node is Active
// whenever its containers are ready. Otherwise one short readiness drop would put a long-serving node
// out of Active for the whole timeout.
//
// It reads ContainersReady, not Ready. With a readiness gate, Ready waits for this decision. The
// countdown starts at the last ContainersReady change, so a restart of the operator resumes it.
func joinPhase(hn *humiov1alpha1.HumioNode, pod *corev1.Pod, strategy string, timeoutSeconds int32,
	now time.Time) (humiov1alpha1.HumioNodePhase, time.Duration) {
	ready, readySince := containersReady(pod)
	if !meta.IsStatusConditionTrue(hn.Status.Conditions, humiov1alpha1.HumioNodeConditionJoined) {
		if !ready {
			return humiov1alpha1.HumioNodePhaseProvisioning, 0
		}
		if strategy == humiov1alpha1.HumioNodeJoinStrategyTimeout {
			if remaining := time.Duration(timeoutSeconds)*time.Second - now.Sub(readySince); remaining > 0 {
				return humiov1alpha1.HumioNodePhaseProvisioning, remaining
			}
		}
		setJoinedCondition(hn, metav1.ConditionTrue, humiov1alpha1.HumioNodeJoinedReasonJoined,
			"the current pod has met the pool's join strategy")
	}
	if !ready {
		return humiov1alpha1.HumioNodePhaseProvisioning, 0
	}
	return humiov1alpha1.HumioNodePhaseActive, 0
}

func containersReady(pod *corev1.Pod) (bool, time.Time) {
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.ContainersReady {
			return cond.Status == corev1.ConditionTrue, cond.LastTransitionTime.Time
		}
	}
	return false, time.Time{}
}

// podReady reports whether the kubelet counts the pod Ready. With the join gate, Ready comes after the
// humio.com/joined condition, so it can lag the Active phase by a few seconds.
func podReady(pod *corev1.Pod) bool {
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodReady {
			return cond.Status == corev1.ConditionTrue
		}
	}
	return false
}

// podCannotServeAgain returns why this pod can never serve again, or "" when it still can.
//
//   - The pod is in a terminal phase. The kubelet evicts a pod under memory or disk pressure by
//     stopping it and leaving the object in phase Failed. Kubernetes removes such objects only when
//     there are very many, so in practice the object stays.
//   - The pod is Pending and its claim is being deleted. That happens when the claim's disk was on a
//     machine that no longer exists: HumioCluster deletes such claims when the pool's claim policy is
//     OnNodeDelete. pvc-protection keeps the claim while this pod refers to it, so the pod must go first.
//
// A Running pod whose claim is being deleted is not repaired. It still serves, and pvc-protection keeps
// its disk until it stops.
func (r *HumioNodeReconciler) podCannotServeAgain(ctx context.Context, pod *corev1.Pod) (string, error) {
	if pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded {
		return fmt.Sprintf("the pod stopped for good (phase %s, reason %q)", pod.Status.Phase, pod.Status.Reason), nil
	}
	if pod.Status.Phase != corev1.PodPending {
		return "", nil
	}
	claimName := dataVolumeClaimName(pod)
	if claimName == "" {
		return "", nil
	}
	var claim corev1.PersistentVolumeClaim
	err := r.Get(ctx, client.ObjectKey{Namespace: pod.Namespace, Name: claimName}, &claim)
	if k8serrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading claim %s of pod %s: %w", claimName, pod.Name, err)
	}
	if claim.DeletionTimestamp != nil {
		return fmt.Sprintf("the pod waits on claim %s, which is being deleted", claimName), nil
	}
	return "", nil
}

// claimsRememberedByOtherNodes returns the claims that other HumioNodes of this pool remember. See
// claimsRememberedBy.
func (r *HumioNodeReconciler) claimsRememberedByOtherNodes(ctx context.Context,
	hn *humiov1alpha1.HumioNode) (map[string]struct{}, error) {
	var nodes humiov1alpha1.HumioNodeList
	if err := r.List(ctx, &nodes, client.InNamespace(hn.Namespace)); err != nil {
		return nil, fmt.Errorf("listing HumioNodes of pool %s: %w", hn.Spec.NodePoolName, err)
	}
	return claimsRememberedBy(nodes.Items, hn.Spec.NodePoolName, hn.Name), nil
}

// claimsRememberedBy returns the claims that the HumioNodes of a pool remember, leaving out the node
// named exclude. Pass "" to leave out none.
//
// Nothing may build a pod on one of these as a free claim. A node that replaces its pod leaves its
// claim unmounted for a while, so it looks free. A pod that takes it boots with that node's identity,
// and the node then waits for its claim for ever. A terminating node counts too, because its pod may
// still come back.
//
// HumioNodes and the old pod creation path both call this. Write the rule here only.
func claimsRememberedBy(nodes []humiov1alpha1.HumioNode, nodePoolName, exclude string) map[string]struct{} {
	held := map[string]struct{}{}
	for idx := range nodes {
		other := &nodes[idx]
		if other.Name == exclude || other.Spec.NodePoolName != nodePoolName ||
			other.Status.VolumeClaimName == "" {
			continue
		}
		held[other.Status.VolumeClaimName] = struct{}{}
	}
	return held
}

// SetupWithManager registers the HumioNode controller.
//
// WARNING: Keep MaxConcurrentReconciles at 1. createOwnedPod picks its own PVC from the pods it
// can see. Two reconciles at the same time see the same pods and claim the same PVC. Set the value
// here, and do not rely on the library default. Move PVC selection to HumioCluster before you
// raise it.
func (r *HumioNodeReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.Recorder = mgr.GetEventRecorderFor("humionode-controller") //nolint:staticcheck // SA1019: GetEventRecorderFor is deprecated; migration to GetEventRecorder tracked as follow-up
	r.APIReader = mgr.GetAPIReader()
	return ctrl.NewControllerManagedBy(mgr).
		For(&humiov1alpha1.HumioNode{}).
		Named("humionode").
		Owns(&corev1.Pod{}).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Complete(r)
}
