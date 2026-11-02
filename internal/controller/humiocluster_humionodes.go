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
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	"github.com/humio/humio-operator/internal/kubernetes"
)

// ensureHumioNodesExist creates HumioNode CRs until the pool reaches its node count.
//
// The count is legacy pods plus HumioNode CRs. Counting only CRs creates a second full set beside
// the existing pods. Counting every pod and every CR counts each migrated node twice.
//
// This function does not adopt existing pods. A pool with both kinds of node is normal during
// migration. Legacy pods age out through the normal rolling update.
func (r *HumioClusterReconciler) ensureHumioNodesExist(ctx context.Context, hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool) (reconcile.Result, error) {
	currentNodes, humioNodes, _, err := r.countPoolNodes(ctx, hc, hnp)
	if err != nil {
		return reconcile.Result{}, r.logErrorAndReturn(err, "failed to count nodes in pool")
	}

	if currentNodes >= hnp.GetNodeCount() {
		return reconcile.Result{}, nil
	}

	// Create records in batches. While any live record of the pool is joining, create no new one. The
	// HumioNode watch wakes this loop when a record's phase changes.
	if joining := joiningHumioNodes(humioNodes); joining > 0 {
		r.Log.Info(fmt.Sprintf("waiting for %d HumioNode CRs of node pool %s to join before creating more",
			joining, hnp.GetNodePoolName()),
			"currentNodes", currentNodes, "nodeCount", hnp.GetNodeCount())
		return reconcile.Result{}, nil
	}
	toCreate := min(int(hnp.GetJoinBatchSize()), hnp.GetNodeCount()-currentNodes)

	r.Log.Info(fmt.Sprintf("creating %d HumioNode CRs for node pool %s", toCreate, hnp.GetNodePoolName()),
		"currentNodes", currentNodes, "existingCRs", len(humioNodes),
		"nodeCount", hnp.GetNodeCount())

	for i := 0; i < toCreate; i++ {
		hn, err := r.constructHumioNode(hc, hnp)
		if err != nil {
			return reconcile.Result{}, r.logErrorAndReturn(err, "unable to construct HumioNode")
		}
		if err := r.Create(ctx, hn); err != nil {
			return reconcile.Result{}, r.logErrorAndReturn(err, "unable to create HumioNode")
		}
	}

	// Wait until the cache shows the new CRs. A requeue that outruns the cache sees the old count and
	// creates the batch again. CR names are random, so nothing else stops the duplicates.
	// Wait for the records this pass leaves, not for the node count: a batch does not reach the node
	// count, so that wait would last its full timeout.
	if err := r.waitForNewHumioNodes(ctx, hc, hnp, len(humioNodes)+toCreate); err != nil {
		return reconcile.Result{}, r.logErrorAndReturn(err, "failed to validate new HumioNode CRs")
	}

	return reconcile.Result{Requeue: true}, nil //nolint:staticcheck // SA1019: Requeue is deprecated; migration to RequeueAfter tracked as follow-up
}

// ensureSurplusHumioNodesDeleted deletes one HumioNode CR when the pool has more nodes than it needs.
//
// WARNING: This runs for pools with a node count of zero, so its caller does not apply
// Filter(NodePoolFilterHasNode). Behind that filter, a pool scaled to zero would never shrink.
//
// WARNING: Do not write HumioCluster status here. A status write restarts the empty-pool reconcile
// storm.
//
// It removes at most one node of a pool at a time (see the terminating check below).
//
// Reconcile also calls it for a pool removed from spec.nodePools, with a temporary pool that asks for
// zero nodes (buildEphemeralDescriptor). Its CRs go one at a time, newest first. processDownscaling
// takes the legacy pods after the last CR is gone.
//
// WARNING: A rename is a remove plus an add, so a typo in a pool name drains that pool's nodes.
// Restore the pool entry before the last CR goes, and the rest are managed again.
func (r *HumioClusterReconciler) ensureSurplusHumioNodesDeleted(ctx context.Context, hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool) (reconcile.Result, error) {
	currentNodes, humioNodes, allHumioNodes, err := r.countPoolNodes(ctx, hc, hnp)
	if err != nil {
		return reconcile.Result{}, r.logErrorAndReturn(err, "failed to count nodes in pool")
	}

	wanted, stated := removalTarget(hnp)
	if !stated {
		if currentNodes > hnp.GetNodeCount() && len(humioNodes) > 0 {
			r.Log.Info(fmt.Sprintf("node pool %s states no node count to remove HumioNode CRs down to; "+
				"removing none", hnp.GetNodePoolName()),
				"currentNodes", currentNodes, "resolvedNodeCount", hnp.GetNodeCount())
		}
		return reconcile.Result{}, nil
	}

	surplus := currentNodes - wanted
	if surplus <= 0 || len(humioNodes) == 0 {
		return reconcile.Result{}, nil
	}

	// Remove one HumioNode of a pool at a time. countPoolNodes stops counting a CR when it
	// terminates, so without this check each pass sees a new surplus and starts another removal.
	// Removals in different pools are not limited.
	//
	// Return an empty result, not a requeue. The caller ends Reconcile on any other result, so a
	// drain that never ends would stop the whole cluster. The HumioNode watch wakes it again.
	if terminating := len(allHumioNodes) - len(humioNodes); terminating > 0 {
		r.Log.Info(fmt.Sprintf("node pool %s still has %d HumioNode CR(s) terminating; "+
			"deferring the remaining surplus of %d until they finish",
			hnp.GetNodePoolName(), terminating, surplus))
		return reconcile.Result{}, nil
	}

	// The same rule for a node whose HumioNode has already gone: the Immediate strategy, or finalizers
	// switched off, release the HumioNode before its pod has stopped. Wait for the pod. Without this
	// check, a scale-down of five stops five pods within seconds. With finalizers off the pod has no
	// deletion mark until the garbage collector reaches it, so count it whether it is terminating or not.
	// Count only pods of a HumioNode that is gone. A pod stuck in Terminating on a lost machine would
	// otherwise stop every scale-down of the pool.
	departing, err := r.countPodsOfRemovedHumioNodes(ctx, hnp, allHumioNodes)
	if err != nil {
		return reconcile.Result{}, r.logErrorAndReturn(err, "failed to count the pods of removed HumioNodes")
	}
	if departing > 0 {
		r.Log.Info(fmt.Sprintf("node pool %s still has %d pod(s) of removed HumioNode CRs; "+
			"deferring the remaining surplus of %d until they finish",
			hnp.GetNodePoolName(), departing, surplus))
		return reconcile.Result{}, nil
	}

	// A surplus larger than the number of CRs means the excess is legacy pods, which this
	// function does not own: nothing here may delete a pod HumioCluster created.
	if surplus > len(humioNodes) {
		r.Log.Info(fmt.Sprintf("node pool %s has a surplus of %d but only %d HumioNode CRs; "+
			"the remainder are legacy pods this path does not delete",
			hnp.GetNodePoolName(), surplus, len(humioNodes)))
		surplus = len(humioNodes)
	}

	// Delete the newest node first. It has had the least time to receive data. Sort explicitly:
	// List order is by name, which is random.
	sort.Slice(humioNodes, func(i, j int) bool {
		return humioNodes[i].CreationTimestamp.After(humioNodes[j].CreationTimestamp.Time)
	})

	// Skip a node that is replacing its pod. It has usually deleted the pod already, and a removal
	// then waits for a pod that is not there and tells LogScale nothing. Skipping one node does not
	// stop the scale-down of the others.
	//
	// Read the request annotation, not the phase: the annotation is written first, and the phase
	// misses the gap between the two writes.
	//
	// Do not skip in a pool removed from the spec. Its nodes can never finish a replacement,
	// because a HumioNode refuses to delete a pod it could not build again.
	passOverReplacing := poolIsInSpec(hc, hnp)
	replacing := 0
	candidates := make([]humiov1alpha1.HumioNode, 0, len(humioNodes))
	for idx := range humioNodes {
		if passOverReplacing && humioNodes[idx].Annotations[ReplacePodAnnotation] != "" {
			replacing++
			continue
		}
		candidates = append(candidates, humioNodes[idx])
	}
	if len(candidates) == 0 {
		// Return an empty result, as above. A finished replacement updates the HumioNode, and that
		// update wakes HumioCluster.
		r.Log.Info(fmt.Sprintf("node pool %s owes a surplus of %d, but every HumioNode in it is "+
			"replacing its pod. Waiting for one to finish",
			hnp.GetNodePoolName(), surplus), "replacing", replacing)
		return reconcile.Result{}, nil
	}
	if replacing > 0 {
		r.Log.Info(fmt.Sprintf("skipping %d HumioNode(s) of node pool %s that are replacing their pods",
			replacing, hnp.GetNodePoolName()))
	}

	target := candidates[0]
	r.Log.Info(fmt.Sprintf("deleting surplus HumioNode %s from node pool %s",
		target.Name, hnp.GetNodePoolName()),
		"currentNodes", currentNodes, "nodeCount", wanted, "surplus", surplus)

	// Use Background, not Foreground. Foreground deletes the pod at once, before the drain runs.
	// The HumioNode deletes its own pod after the drain.
	//
	// Delete only the version of the CR that this pass read. The same pass can ask this node to replace
	// its pod, and the cache does not show that request yet. Removing the node then can end its pod for
	// the replacement before the drain, and the node leaves with no handoff. On a conflict, decide again
	// on the next pass: the change that caused it wakes this reconciler.
	if err := r.Delete(ctx, &target, client.PropagationPolicy(metav1.DeletePropagationBackground),
		client.Preconditions{ResourceVersion: &target.ResourceVersion}); err != nil {
		if k8serrors.IsNotFound(err) {
			return reconcile.Result{Requeue: true}, nil //nolint:staticcheck // SA1019: Requeue is deprecated; migration to RequeueAfter tracked as follow-up
		}
		if k8serrors.IsConflict(err) {
			r.Log.Info(fmt.Sprintf("HumioNode %s of node pool %s changed since it was read; not removing it in this pass",
				target.Name, hnp.GetNodePoolName()))
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, r.logErrorAndReturn(err, "unable to delete surplus HumioNode")
	}

	return reconcile.Result{Requeue: true}, nil //nolint:staticcheck // SA1019: Requeue is deprecated; migration to RequeueAfter tracked as follow-up
}

// countPoolNodes returns the number of live nodes in the pool, and the live HumioNode CRs among them.
//
// The count is legacy pods plus live CRs. The creation path and the deletion path must use this same
// total. A CR-only count shows no surplus for a pool of 1 legacy pod and 2 CRs that must hold 2 nodes.
//
// WARNING: CRs with a DeletionTimestamp are not counted. Our finalizer keeps a terminating CR in the
// list for the whole drain. If it counted, the surplus would stay, and each pass would remove
// another CR and empty the pool. This exclusion does not limit removals to one at a time; the check
// in ensureSurplusHumioNodesDeleted does.
//
// Terminating pods are still counted. The legacy path counts them, and this total must agree with it.
func (r *HumioClusterReconciler) countPoolNodes(ctx context.Context, hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool) (total int, live []humiov1alpha1.HumioNode, all []humiov1alpha1.HumioNode, err error) {
	pods, err := kubernetes.ListPods(ctx, r, hnp.GetNamespace(), hnp.GetNodePoolLabels())
	if err != nil {
		return 0, nil, nil, fmt.Errorf("failed to list pods: %w", err)
	}

	all, err = kubernetes.ListHumioNodes(ctx, r, hnp.GetNamespace(),
		kubernetes.LabelsForHumioNode(hc.Name, hnp.GetNodePoolName()))
	if err != nil {
		return 0, nil, nil, fmt.Errorf("failed to list HumioNode CRs: %w", err)
	}

	live = liveHumioNodes(all)

	return countLegacyPods(pods) + len(live), live, all, nil
}

// countPodsOfRemovedHumioNodes counts the pods of the pool whose HumioNode is gone.
func (r *HumioClusterReconciler) countPodsOfRemovedHumioNodes(ctx context.Context, hnp *HumioNodePool, all []humiov1alpha1.HumioNode) (int, error) {
	pods, err := kubernetes.ListPods(ctx, r, hnp.GetNamespace(), hnp.GetNodePoolLabels())
	if err != nil {
		return 0, fmt.Errorf("failed to list pods: %w", err)
	}
	remaining := make(map[string]bool, len(all))
	for idx := range all {
		remaining[all[idx].Name] = true
	}
	count := 0
	for idx := range pods {
		owner := pods[idx].Labels[kubernetes.HumioNodeLabelName]
		if owner != "" && !remaining[owner] {
			count++
		}
	}
	return count, nil
}

// emptyOrphanedPool takes one step towards emptying a pool that is no longer in the spec.
//
// The pool's HumioNodes go first, one at a time, each with its own eviction strategy.
// processDownscaling stays out of a pool that holds any HumioNode, so it takes the legacy pods only
// once the last one is gone. Both results are ignored, so a removed pool never blocks the rest of
// Reconcile. The HumioNode watch wakes Reconcile when a HumioNode goes.
func (r *HumioClusterReconciler) emptyOrphanedPool(ctx context.Context, hc *humiov1alpha1.HumioCluster, descriptor *HumioNodePool, req reconcile.Request) {
	if _, err := r.ensureSurplusHumioNodesDeleted(ctx, hc, descriptor); err != nil {
		r.Log.Error(err, "orphan pool HumioNode removal failed, will retry next reconcile", "pool", descriptor.GetNodePoolName())
	}
	if _, err := r.processDownscaling(ctx, hc, descriptor, req); err != nil {
		r.Log.Error(err, "orphan pool eviction attempt failed, will retry next reconcile", "pool", descriptor.GetNodePoolName())
	}
}

// poolIsInSpec reports whether hnp is one of the pools the HumioCluster spec asks for. It is false for
// the temporary pool that empties a pool removed from the spec.
func poolIsInSpec(hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool) bool {
	for _, pool := range getHumioNodePoolManagers(hc).Items {
		if pool.GetNodePoolName() == hnp.GetNodePoolName() {
			return true
		}
	}
	return false
}

// podIsOwnedByHumioNode reports whether a HumioNode owns this pod.
//
// createPod sets HumioNodeLabelName only when a HumioNode owns the pod. GetNodePoolLabels() does not
// include it, so a pool-wide ListPods returns both kinds. Every caller must filter with this
// function. A caller that skips it can reach a pod it does not own, and delete it with no drain.
func podIsOwnedByHumioNode(pod *corev1.Pod) bool {
	_, owned := pod.Labels[kubernetes.HumioNodeLabelName]
	return owned
}

// countLegacyPods returns the number of pods not owned by a HumioNode.
func countLegacyPods(pods []corev1.Pod) int {
	var legacy int
	for idx := range pods {
		if !podIsOwnedByHumioNode(&pods[idx]) {
			legacy++
		}
	}
	return legacy
}

// removalTarget returns the node count the removal loop may remove HumioNode CRs down to, and
// whether the pool states one.
//
// Do not use GetNodeCount here. It falls back to the status count, then to autoscaling, then to
// zero. A pool with no stated count would read zero, and nodes that nobody chose to remove would go
// without eviction. The empty-pool sweep refuses the same fallback.
//
// A pool states a count when the spec sets nodeCount (zero too), or when the pool autoscales and
// its status holds the autoscaler's count.
func removalTarget(hnp *HumioNodePool) (int, bool) {
	if hnp.humioNodeConfig.NodeCount != nil {
		return int(*hnp.humioNodeConfig.NodeCount), true
	}
	if hnp.humioNodeConfig.Autoscaling != nil && hnp.statusDesiredReplicas > 0 {
		return int(hnp.statusDesiredReplicas), true
	}
	return 0, false
}

// poolIsCRManaged reports whether HumioNode CRs own the removal of nodes from this pool.
//
// Only one remover may act on a pool. Two removers that count the pool differently destroy nodes
// that nobody chose. processDownscaling checks this and stops.
//
// It asks about CRs, not about the flag. Turning the flag off keeps the CRs that exist, and turning
// it on makes no CR for pods that already run.
//
// Count terminating CRs here. A removal in progress is when the two removers disagree, and a count
// of live CRs only would read zero and let the legacy path run.
func (r *HumioClusterReconciler) poolIsCRManaged(ctx context.Context, hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool) (bool, error) {
	_, _, all, err := r.countPoolNodes(ctx, hc, hnp)
	if err != nil {
		return false, err
	}

	return len(all) > 0, nil
}

// constructHumioNode builds a HumioNode CR for one node of the given pool.
//
// It copies the pool's eviction settings onto the CR, and nothing updates them later. A removal
// that has started then ends under the rules it began with. Changing evictionStrategy or
// drainTimeoutSeconds on a pool changes only CRs created afterwards. To hurry one removal, set the
// humio.com/force-finalize annotation on that HumioNode.
func (r *HumioClusterReconciler) constructHumioNode(hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool) (*humiov1alpha1.HumioNode, error) {
	name, err := humioNodeName(hnp)
	if err != nil {
		return nil, err
	}

	hn := &humiov1alpha1.HumioNode{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: hnp.GetNamespace(),
			Labels:    kubernetes.LabelsForHumioNode(hc.Name, hnp.GetNodePoolName()),
		},
		Spec: humiov1alpha1.HumioNodeSpec{
			ClusterName: hc.Name,
			// Use the full pool name with the cluster prefix. The HumioNode reconciler matches it against
			// GetNodePoolName(). A raw suffix or an empty string leaves every node of the pool in Provisioning,
			// with no error.
			NodePoolName: hnp.GetNodePoolName(),
			// Use the accessors, not hc.Spec. A named pool inherits nothing from the top level, and
			// the accessors apply that rule.
			EvictionStrategy:    hnp.GetEvictionStrategy(),
			DrainTimeoutSeconds: hnp.GetDrainTimeoutSeconds(),
		},
	}

	if err := controllerutil.SetControllerReference(hc, hn, r.Scheme()); err != nil {
		return nil, fmt.Errorf("could not set controller reference on HumioNode: %w", err)
	}

	return hn, nil
}

// humioNodeName returns a name for a new HumioNode CR, or an error if the name is too long.
//
// The name is <poolName>-<random>, like a pod name. An ordinal needs a read-then-create race and
// implies a stable slot. Nothing keeps that promise.
//
// The length check is needed. createPod copies the name into a pod label, so the limit is the
// 63-character label value, not the 253 characters of an object name. Without the check, the pod is
// rejected later and the HumioNode requeues without end.
func humioNodeName(hnp *HumioNodePool) (string, error) {
	name := fmt.Sprintf("%s-%s", hnp.GetNodePoolName(), kubernetes.RandomString())
	if len(name) > kubernetes.MaxHumioNodeNameLength {
		return "", fmt.Errorf("HumioNode name %q is %d characters, over the %d-character limit "+
			"imposed by the pod label that carries it; shorten the cluster or node pool name",
			name, len(name), kubernetes.MaxHumioNodeNameLength)
	}
	return name, nil
}

// waitForNewHumioNodes waits until the cached client shows the expected number of live HumioNode CRs.
//
// Keep this wait. A reconcile that reads a cache without the new CRs sees the same shortfall and
// creates a second CR for each node. Names are random, so the duplicates do not collide.
//
// It counts live CRs only. A terminating CR stays listed for the whole drain and would end the wait
// before the new CR is cached.
func (r *HumioClusterReconciler) waitForNewHumioNodes(ctx context.Context, hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool, expectedNodes int) error {
	for i := 0; i < waitForPodTimeoutSeconds; i++ {
		humioNodes, err := kubernetes.ListHumioNodes(ctx, r, hnp.GetNamespace(),
			kubernetes.LabelsForHumioNode(hc.Name, hnp.GetNodePoolName()))
		if err != nil {
			return err
		}
		if len(liveHumioNodes(humioNodes)) >= expectedNodes {
			return nil
		}
		time.Sleep(time.Second * 1)
	}
	return fmt.Errorf("timed out waiting for %d live HumioNode CRs in node pool %s to become visible",
		expectedNodes, hnp.GetNodePoolName())
}

// humioNodeCountsByPool counts each pool's HumioNodes by state. A pool whose HumioNodes cannot be
// listed is left out, so its entry reads zero until the next pass.
func (r *HumioClusterReconciler) humioNodeCountsByPool(ctx context.Context, hc *humiov1alpha1.HumioCluster,
	pools HumioNodePoolList) map[string]humioNodeCounts {
	counts := make(map[string]humioNodeCounts, len(pools.Items))
	for _, hnp := range pools.Items {
		humioNodes, err := kubernetes.ListHumioNodes(ctx, r, hnp.GetNamespace(),
			kubernetes.LabelsForHumioNode(hc.Name, hnp.GetNodePoolName()))
		if err != nil {
			r.Log.Error(err, "unable to list HumioNodes to count them", "nodePool", hnp.GetNodePoolName())
			continue
		}
		counts[hnp.GetNodePoolName()] = countHumioNodesByState(humioNodes)
	}
	return counts
}

// joiningHumioNodes counts the live records that are still joining: any phase but Active, and any
// record that holds a replacement request. HumioCluster writes the request before this loop runs,
// while the record still reads Active. An empty phase counts too: the record is new.
func joiningHumioNodes(live []humiov1alpha1.HumioNode) int {
	joining := 0
	for idx := range live {
		if live[idx].Status.Phase != humiov1alpha1.HumioNodePhaseActive ||
			live[idx].Annotations[ReplacePodAnnotation] != "" {
			joining++
		}
	}
	return joining
}

// liveHumioNodes returns the CRs that are not terminating.
//
// A CR stays in List results while a finalizer holds it. Every count that decides a create or a
// delete must use this function, so the rule exists in one place.
func liveHumioNodes(humioNodes []humiov1alpha1.HumioNode) []humiov1alpha1.HumioNode {
	live := make([]humiov1alpha1.HumioNode, 0, len(humioNodes))
	for idx := range humioNodes {
		if humioNodes[idx].DeletionTimestamp == nil {
			live = append(live, humioNodes[idx])
		}
	}
	return live
}

// grantPodReplacement asks the HumioNode that owns pod to replace it, and reports whether it did.
//
// The HumioNode must replace its own pod. If this function deleted the pod, LogScale would get no
// notice, and the new pod could take the disk of another node. So it writes a request and deletes
// nothing. See ReplacePodAnnotation for why the request names a pod.
//
// It counts terminating records as well as live ones (see poolIsCRManaged).
//
// At most limit nodes of a pool are out at once. A node is out while its record holds a request. The
// caller passes the maxUnavailable budget of the pool.
//
// askedThisPass must not be nil. A grant adds the record to it. The cache does not show a request
// written a moment ago, so this function counts the set and the cache together.
//
// A record that already holds a request may overwrite it when the pod named has changed, even if the
// pool is full. Without that, a stuck replacement cannot be corrected.
//
// It refuses a record that is being removed. It waits while another record of the pool is being
// removed, because a removal and a replacement each take a node out of service.
func (r *HumioClusterReconciler) grantPodReplacement(ctx context.Context, hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool, pod *corev1.Pod,
	limit int, askedThisPass map[string]bool) (bool, error) {
	if r.nodeRoleChangeRefusesReplacement(hc, hnp, pod) {
		return false, nil
	}

	_, _, all, err := r.countPoolNodes(ctx, hc, hnp)
	if err != nil {
		return false, err
	}

	// Find the record by the pod's own label, not by a record's status.podName. That field lags
	// behind a new pod, and under TLS a pod name returns, so it can name another record's pod.
	owner := ""
	for idx := range all {
		if all[idx].Name == pod.Labels[kubernetes.HumioNodeLabelName] {
			owner = all[idx].Name
			break
		}
	}
	if owner == "" {
		// The label says a HumioNode made this pod. The record is missing or in another pool.
		// Do not delete the pod.
		r.Log.Info("WARNING: a pod belongs to a HumioNode this pool cannot find, so no replacement was "+
			"requested and the pod was NOT deleted. It stays on its old settings. Check the pod's "+
			"humio.com/humionode label against the HumioNodes of the pool",
			"pod", pod.Name, "nodePool", hnp.GetNodePoolName())
		return false, nil
	}

	for idx := range all {
		if all[idx].Name != owner && all[idx].DeletionTimestamp != nil {
			r.Log.Info("not requesting a replacement in this pool, because another node is being "+
				"removed. No replacement starts while a removal runs",
				"nodePool", hnp.GetNodePoolName(), "beingRemoved", all[idx].Name, "waitingPod", pod.Name)
			return false, nil
		}
	}

	out := map[string]bool{}
	for name := range askedThisPass {
		if name != owner {
			out[name] = true
		}
	}
	ownerHoldsRequest := false
	for idx := range all {
		holder := &all[idx]
		if holder.Annotations[ReplacePodAnnotation] == "" {
			continue
		}
		if holder.Name != owner {
			out[holder.Name] = true
			continue
		}
		if requestNamesPod(holder, pod) {
			// Already asked for this exact pod. Writing it again would be an update with no change.
			askedThisPass[owner] = true
			return true, nil
		}
		ownerHoldsRequest = true
	}

	if !ownerHoldsRequest && len(out) >= limit {
		r.Log.Info("not requesting another replacement in this pool, because the pool already has as "+
			"many nodes out as maxUnavailable allows",
			"nodePool", hnp.GetNodePoolName(), "limit", limit, "out", len(out), "waitingPod", pod.Name)
		return false, nil
	}

	granted, err := r.writeReplacementRequest(ctx, hnp, owner, pod)
	if granted {
		askedThisPass[owner] = true
	}
	return granted, err
}

// requestNamesPod reports whether hn already holds a replacement request for this pod: the same name
// and the same UID. See ReplacePodUIDAnnotation for why the name alone is not enough.
func requestNamesPod(hn *humiov1alpha1.HumioNode, pod *corev1.Pod) bool {
	return hn.Annotations[ReplacePodAnnotation] == pod.Name &&
		hn.Annotations[ReplacePodUIDAnnotation] == string(pod.UID)
}

// writeReplacementRequest sets the replacement annotation on one HumioNode, retrying on conflict.
//
// It reads the record again, because the HumioNode reconciler has usually changed it since the
// listing. It also checks the removal refusals again on the fresh copy.
func (r *HumioClusterReconciler) writeReplacementRequest(ctx context.Context, hnp *HumioNodePool, humioNodeName string, pod *corev1.Pod) (bool, error) {
	podName := pod.Name
	granted := false

	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var hn humiov1alpha1.HumioNode
		if err := r.Get(ctx, client.ObjectKey{Namespace: hnp.GetNamespace(), Name: humioNodeName}, &hn); err != nil {
			if k8serrors.IsNotFound(err) {
				return nil
			}
			return err
		}
		if hn.DeletionTimestamp != nil || hn.Status.Phase == humiov1alpha1.HumioNodePhaseRemoving {
			r.Log.Info("not requesting a replacement, because this node is being removed. Removal wins",
				"humioNode", hn.Name, "pod", podName, "phase", hn.Status.Phase)
			return nil
		}
		if hn.Annotations == nil {
			hn.Annotations = map[string]string{}
		}
		if requestNamesPod(&hn, pod) {
			granted = true
			return nil
		}

		hn.Annotations[ReplacePodAnnotation] = podName
		hn.Annotations[ReplacePodUIDAnnotation] = string(pod.UID)
		if err := r.Update(ctx, &hn); err != nil {
			return err
		}
		granted = true
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("requesting that HumioNode %s replace pod %s: %w", humioNodeName, podName, err)
	}

	if granted {
		r.Log.Info("asked a HumioNode to replace its pod, because the pod no longer matches the pool",
			"humioNode", humioNodeName, "pod", podName, "nodePool", hnp.GetNodePoolName(),
			"annotation", ReplacePodAnnotation)
	}
	return granted, nil
}

// envVarLiteral returns the value of the named variable, and whether that value can be compared.
//
// A variable that reads from a Secret or a ConfigMap has an empty Value field, the same as an unset
// one. Report it as not comparable, or the caller finds a difference that is not there.
// An absent variable is comparable: a pool with no roles set is the storage node.
func envVarLiteral(envVars []corev1.EnvVar, key string) (string, bool) {
	for _, envVar := range envVars {
		if envVar.Name == key {
			if envVar.ValueFrom != nil {
				return "", false
			}
			return envVar.Value, true
		}
	}
	return "", true
}

// envVarIsSet reports whether envVars names key.
func envVarIsSet(envVars []corev1.EnvVar, key string) bool {
	for _, envVar := range envVars {
		if envVar.Name == key {
			return true
		}
	}
	return false
}

// nodeRoleChanged compares the pool's wanted NODE_ROLES with the role a pod runs, for a pod that keeps
// its disk. A pod with no claim loses its identity file when it stops, so changed is false for it.
// known is false when either value comes from a Secret or a ConfigMap, through valueFrom or envFrom.
//
// HumioCluster asks this before it requests a replacement. The HumioNode asks again before it deletes
// the pod, because the role can change between the two.
func nodeRoleChanged(hnp *HumioNodePool, pod *corev1.Pod) (wanted, running string, changed, known bool) {
	if dataVolumeClaimName(pod) == "" {
		return "", "", false, true
	}
	humioIdx, err := kubernetes.GetContainerIndexByName(*pod, HumioContainerName)
	if err != nil {
		return "", "", false, true
	}
	wanted, wantedComparable := envVarLiteral(hnp.GetEnvironmentVariables(), EnvVarNodeRoles)
	running, runningComparable := envVarLiteral(pod.Spec.Containers[humioIdx].Env, EnvVarNodeRoles)
	// A variable that env does not set can come from envFrom, which reads a Secret or a ConfigMap.
	if !envVarIsSet(hnp.GetEnvironmentVariables(), EnvVarNodeRoles) && len(hnp.GetEnvironmentVariablesSource()) > 0 {
		wantedComparable = false
	}
	if !envVarIsSet(pod.Spec.Containers[humioIdx].Env, EnvVarNodeRoles) && len(pod.Spec.Containers[humioIdx].EnvFrom) > 0 {
		runningComparable = false
	}
	if !wantedComparable || !runningComparable {
		return wanted, running, false, false
	}
	return wanted, running, wanted != running, true
}

// nodeRoleChangeRefusesReplacement reports whether this pod must stay because the pool now wants a
// different node role.
//
// LogScale refuses to start when a node's role changes and its disk survives (HostNodeRoleChanged).
// The replacement would never start, and the old pod would already be gone. A pod with no claim
// returns as a new node, so it is not refused.
//
// The refusal stores no state. It compares the two values on every pass and lifts when they match.
//
// Pods of a mixed pool that no HumioNode owns are not protected. The old path still deletes them,
// and the Event says so.
func (r *HumioClusterReconciler) nodeRoleChangeRefusesReplacement(hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool, pod *corev1.Pod) bool {
	wanted, running, changed, known := nodeRoleChanged(hnp, pod)
	if !known {
		r.Log.Info("WARNING: cannot tell whether the node role changed, because NODE_ROLES takes its "+
			"value from a Secret or a ConfigMap. Replacing the pod anyway. If the role did change, "+
			"LogScale will refuse to start the new pod and the disk must be wiped",
			"pod", pod.Name, "nodePool", hnp.GetNodePoolName())
		return false
	}
	if !changed {
		return false
	}

	r.Log.Info("WARNING: refusing to replace a pod because the wanted node role differs from the "+
		"running one, and this pod keeps its disk. LogScale would refuse to start the replacement",
		"pod", pod.Name, "nodePool", hnp.GetNodePoolName(),
		"wantedNodeRoles", wanted, "runningNodeRoles", running,
		"claim", dataVolumeClaimName(pod))

	if r.Recorder != nil {
		r.Recorder.Event(hc, corev1.EventTypeWarning, "NodeRoleChangeRefused",
			fmt.Sprintf("Node pool %s wants NODE_ROLES %q but pod %s is running %q, and it keeps disk %s. "+
				"LogScale refuses to start a node whose role changed on a surviving disk, so this pod was NOT replaced. "+
				"Restore the old role, or unregister the node and wipe its disk. "+
				"Pods of this pool that no HumioNode owns are not protected, and a role change can still crash-loop them.",
				hnp.GetNodePoolName(), wanted, pod.Name, running, dataVolumeClaimName(pod)))
	}
	return true
}

// warnIfReplacementWillNotStart reports that a replacement pod cannot start.
//
// It changes no behaviour. The old path retries the broken node and moves no further, so the pool
// stops. Without this Event, that looks the same as a healthy slow start.
func (r *HumioClusterReconciler) warnIfReplacementWillNotStart(hc *humiov1alpha1.HumioCluster, hnp *HumioNodePool, badPods []corev1.Pod) {
	if r.Recorder == nil {
		return
	}

	var stuck []string
	for idx := range badPods {
		if podIsOwnedByHumioNode(&badPods[idx]) {
			stuck = append(stuck, fmt.Sprintf("%s (HumioNode %s)",
				badPods[idx].Name, badPods[idx].Labels[kubernetes.HumioNodeLabelName]))
		}
	}
	if len(stuck) == 0 {
		return
	}

	r.Recorder.Event(hc, corev1.EventTypeWarning, "ReplacementWillNotStart",
		fmt.Sprintf("Node pool %s has replacement pods that cannot start: %s. The pool has stopped on them "+
			"and will keep retrying the same nodes, so no other node of this pool will be replaced. "+
			"Correct the setting that broke them. Nothing rolls a setting back by itself.",
			hnp.GetNodePoolName(), strings.Join(stuck, ", ")))
}
