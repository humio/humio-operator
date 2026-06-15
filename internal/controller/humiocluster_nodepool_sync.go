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
	"math"
	"reflect"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	"github.com/humio/humio-operator/internal/kubernetes"
)

const (
	shadowNodePoolManagedBy = "humiocluster-shadow"
	mainNodePoolName        = "main"

	annotationManagedBy = "humio.com/managed-by"
	annotationCluster   = "humio.com/cluster"
)

func (r *HumioClusterReconciler) ensureNodePoolResources(ctx context.Context, hc *humiov1alpha1.HumioCluster) error {
	if hc.DeletionTimestamp != nil {
		return nil
	}

	if !hc.Spec.OperatorFeatureFlags.EnableIndependentHumioNodePools {
		return r.cleanupAllShadowNodePools(ctx, hc)
	}

	if hc.Spec.NodeCount > 0 {
		if err := r.ensureShadowNodePool(ctx, hc, mainNodePoolName, hc.Spec.HumioNodeSpec); err != nil {
			return fmt.Errorf("failed to ensure main node pool shadow resource: %w", err)
		}
	}

	for _, nodePoolSpec := range hc.Spec.NodePools {
		if err := r.ensureShadowNodePool(ctx, hc, nodePoolSpec.Name, nodePoolSpec.HumioNodeSpec); err != nil {
			return fmt.Errorf("failed to ensure shadow resource for node pool %s: %w", nodePoolSpec.Name, err)
		}
	}

	return r.cleanupOrphanedShadowNodePools(ctx, hc)
}

func (r *HumioClusterReconciler) ensureShadowNodePool(ctx context.Context, hc *humiov1alpha1.HumioCluster, poolName string, nodeSpec humiov1alpha1.HumioNodeSpec) error {
	resourceName := shadowNodePoolResourceName(hc.Name, poolName)
	nodePoolLabels := kubernetes.MatchingLabelsForHumioNodePool(hc.Name, resourceName)

	selector := &metav1.LabelSelector{
		MatchLabels: nodePoolLabels,
	}

	desired := &humiov1alpha1.HumioNodePool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      resourceName,
			Namespace: hc.Namespace,
			Labels:    kubernetes.LabelsForHumio(hc.Name),
			Annotations: map[string]string{
				annotationManagedBy: shadowNodePoolManagedBy,
				annotationCluster:   hc.Name,
			},
		},
		Spec: humiov1alpha1.HumioNodePoolSpec{
			Name:          poolName,
			ClusterName:   hc.Name,
			Selector:      selector,
			NodeCount:     int32(min(nodeSpec.NodeCount, math.MaxInt32)), // #nosec G115 -- bounded by min
			HumioNodeSpec: nodeSpec,
		},
	}

	if err := controllerutil.SetControllerReference(hc, desired, r.Scheme()); err != nil {
		return fmt.Errorf("failed to set owner reference on shadow HumioNodePool %s: %w", resourceName, err)
	}

	existing := &humiov1alpha1.HumioNodePool{}
	err := r.Get(ctx, types.NamespacedName{Name: resourceName, Namespace: hc.Namespace}, existing)

	if k8serrors.IsNotFound(err) {
		r.Log.Info("creating shadow HumioNodePool resource", "name", resourceName, "clusterName", hc.Name, "component", "shadow-node-pool-sync")
		if err := r.Create(ctx, desired); err != nil {
			return err
		}
		if err := r.ensureDesiredReplicasInClusterStatus(ctx, hc, resourceName, desired.Spec.NodeCount); err != nil {
			return fmt.Errorf("failed to set desired replicas for shadow %s: %w", resourceName, err)
		}
		return r.patchShadowNodePoolStatus(ctx, hc.Name, poolName, resourceName, hc.Namespace, selector)
	}
	if err != nil {
		return fmt.Errorf("failed to get shadow HumioNodePool %s: %w", resourceName, err)
	}

	if !isOwnedBy(existing, hc) {
		r.Log.Info("WARN: foreign HumioNodePool resource exists with same name, skipping shadow creation",
			"name", resourceName, "component", "shadow-node-pool-sync")
		return nil
	}

	if len(existing.Finalizers) > 0 {
		r.Log.Info("WARN: shadow HumioNodePool has unexpected finalizers",
			"name", resourceName,
			"component", "shadow-node-pool-sync",
			"finalizers", existing.Finalizers)
	}

	if err := r.ensureDesiredReplicasInClusterStatus(ctx, hc, resourceName, desired.Spec.NodeCount); err != nil {
		return fmt.Errorf("failed to set desired replicas for shadow %s: %w", resourceName, err)
	}

	specChanged := !reflect.DeepEqual(existing.Spec, desired.Spec)
	annotationsChanged := !reflect.DeepEqual(existing.Annotations, desired.Annotations)
	labelsChanged := !reflect.DeepEqual(existing.Labels, desired.Labels)

	if specChanged || annotationsChanged || labelsChanged {
		r.Log.Info("updating shadow HumioNodePool resource", "name", resourceName, "clusterName", hc.Name, "component", "shadow-node-pool-sync")
		existing.Spec = desired.Spec
		existing.Labels = desired.Labels
		existing.Annotations = desired.Annotations
		if err := r.Update(ctx, existing); err != nil {
			return err
		}
	}

	return r.patchShadowNodePoolStatus(ctx, hc.Name, poolName, resourceName, hc.Namespace, selector)
}

func (r *HumioClusterReconciler) cleanupAllShadowNodePools(ctx context.Context, hc *humiov1alpha1.HumioCluster) error {
	nodePoolList := &humiov1alpha1.HumioNodePoolList{}
	err := r.List(ctx, nodePoolList,
		client.InNamespace(hc.Namespace),
		client.MatchingLabels(kubernetes.LabelsForHumio(hc.Name)),
	)
	if err != nil {
		return fmt.Errorf("failed to list shadow HumioNodePool resources: %w", err)
	}

	for idx := range nodePoolList.Items {
		np := &nodePoolList.Items[idx]
		if np.Annotations[annotationManagedBy] == shadowNodePoolManagedBy {
			r.Log.Info("deleting shadow HumioNodePool resource (feature disabled)", "name", np.Name, "clusterName", hc.Name, "component", "shadow-node-pool-sync")
			if err := r.Delete(ctx, np); err != nil && !k8serrors.IsNotFound(err) {
				return fmt.Errorf("failed to delete shadow HumioNodePool %s: %w", np.Name, err)
			}
		}
	}

	return nil
}

func (r *HumioClusterReconciler) cleanupOrphanedShadowNodePools(ctx context.Context, hc *humiov1alpha1.HumioCluster) error {
	nodePoolList := &humiov1alpha1.HumioNodePoolList{}
	err := r.List(ctx, nodePoolList,
		client.InNamespace(hc.Namespace),
		client.MatchingLabels(kubernetes.LabelsForHumio(hc.Name)),
	)
	if err != nil {
		return fmt.Errorf("failed to list shadow HumioNodePool resources: %w", err)
	}

	expectedNames := make(map[string]bool)
	if hc.Spec.NodeCount > 0 {
		expectedNames[shadowNodePoolResourceName(hc.Name, mainNodePoolName)] = true
	}
	for _, np := range hc.Spec.NodePools {
		expectedNames[shadowNodePoolResourceName(hc.Name, np.Name)] = true
	}

	for idx := range nodePoolList.Items {
		np := &nodePoolList.Items[idx]
		if np.Annotations[annotationManagedBy] != shadowNodePoolManagedBy {
			continue
		}
		if !expectedNames[np.Name] {
			r.Log.Info("deleting orphaned shadow HumioNodePool resource", "name", np.Name, "clusterName", hc.Name, "component", "shadow-node-pool-sync")
			if err := r.Delete(ctx, np); err != nil && !k8serrors.IsNotFound(err) {
				return fmt.Errorf("failed to delete orphaned shadow HumioNodePool %s: %w", np.Name, err)
			}
		}
	}

	return nil
}

func shadowNodePoolResourceName(clusterName, poolName string) string {
	if poolName == mainNodePoolName {
		return clusterName
	}
	return fmt.Sprintf("%s-%s", clusterName, poolName)
}

func isOwnedBy(resource *humiov1alpha1.HumioNodePool, owner *humiov1alpha1.HumioCluster) bool {
	for _, ownerRef := range resource.OwnerReferences {
		if ownerRef.UID == owner.UID {
			return true
		}
	}
	return false
}

func (r *HumioClusterReconciler) patchShadowNodePoolStatus(ctx context.Context, clusterName, poolName, resourceName, namespace string, selector *metav1.LabelSelector) error {
	nodePool := &humiov1alpha1.HumioNodePool{}
	if err := r.Get(ctx, types.NamespacedName{Name: resourceName, Namespace: namespace}, nodePool); err != nil {
		return fmt.Errorf("failed to get shadow HumioNodePool %s: %w", resourceName, err)
	}

	podList := &corev1.PodList{}
	if err := r.List(ctx, podList, client.InNamespace(namespace), client.MatchingLabels(selector.MatchLabels)); err != nil {
		r.Log.Error(err, "failed to list pods for node pool", "nodePool", resourceName, "clusterName", clusterName, "component", "shadow-node-pool-sync")
		return nil
	}

	readyCount := int32(0)
	for _, pod := range podList.Items {
		for _, condition := range pod.Status.Conditions {
			if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
				readyCount++
				break
			}
		}
	}

	// Look up pool state from parent HumioCluster status
	state := ""
	hc := &humiov1alpha1.HumioCluster{}
	if err := r.Get(ctx, types.NamespacedName{Name: clusterName, Namespace: namespace}, hc); err == nil {
		for _, ps := range hc.Status.NodePoolStatus {
			if ps.Name == resourceName {
				state = ps.State
				break
			}
		}
	}

	selectorString := labels.Set(selector.MatchLabels).String()

	nodePool.Status.Name = poolName
	nodePool.Status.State = state
	nodePool.Status.CurrentReplicas = readyCount
	nodePool.Status.Selector = selectorString

	if err := r.Status().Update(ctx, nodePool); err != nil {
		return fmt.Errorf("failed to update status for shadow HumioNodePool %s: %w", resourceName, err)
	}

	return nil
}

func (r *HumioClusterReconciler) ensureDesiredReplicasInClusterStatus(ctx context.Context, hc *humiov1alpha1.HumioCluster, resourceName string, desiredReplicas int32) error {
	found := false
	for idx := range hc.Status.NodePoolStatus {
		if hc.Status.NodePoolStatus[idx].Name == resourceName {
			if hc.Status.NodePoolStatus[idx].DesiredReplicas == desiredReplicas {
				return nil
			}
			hc.Status.NodePoolStatus[idx].DesiredReplicas = desiredReplicas
			found = true
			break
		}
	}

	if !found {
		hc.Status.NodePoolStatus = append(hc.Status.NodePoolStatus, humiov1alpha1.HumioNodePoolStatus{
			Name:            resourceName,
			DesiredReplicas: desiredReplicas,
		})
	}

	if err := r.Status().Update(ctx, hc); err != nil {
		return fmt.Errorf("failed to update HumioCluster status with desired replicas for pool %s: %w", resourceName, err)
	}
	r.Log.Info("set desired replicas in HumioCluster status",
		"clusterName", hc.Name,
		"nodePool", resourceName,
		"desiredReplicas", desiredReplicas,
		"component", "shadow-node-pool-sync")
	return nil
}
