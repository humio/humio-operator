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

// This file holds pod-construction functions that HumioClusterReconciler and HumioNodeReconciler
// share. They take a client.Client, and a logr.Logger where they log, so neither reconciler needs
// a receiver.

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	"github.com/humio/humio-operator/internal/helpers"
	"github.com/humio/humio-operator/internal/kubernetes"
)

// podAttachments holds the cluster-derived inputs ConstructPod needs that cannot
// be computed from the node pool alone: the resolved data volume, the init
// service account secret, env-var source data, and the bootstrap token reference.
type podAttachments struct {
	dataVolumeSource              corev1.VolumeSource
	initServiceAccountSecretName  string
	envVarSourceData              *map[string]string
	secretKeyIndex                map[string]string // envVarName -> secretName, for secret-sourced keys only
	bootstrapTokenSecretReference bootstrapTokenSecret
}

type bootstrapTokenSecret struct {
	hash            string
	secretReference *corev1.SecretKeySelector
}

// getEnvVarSource returns the environment variables from the configMaps and secrets referenced by envVarSource.
// It also returns a secretKeyIndex mapping each env var key to the name of the secret it came from,
// which is used to generate valueFrom.secretKeyRef entries instead of inlining secret values.
func getEnvVarSource(ctx context.Context, c client.Client, hnp *HumioNodePool) (*map[string]string, map[string]string, error) {
	var envVarConfigMapName string
	var envVarSecretName string
	fullEnvVarKeyValues := map[string]string{}
	secretKeyIndex := map[string]string{} // envVarName -> secretName
	for _, envVarSource := range hnp.GetEnvironmentVariablesSource() {
		if envVarSource.ConfigMapRef != nil {
			envVarConfigMapName = envVarSource.ConfigMapRef.Name
			configMap, err := kubernetes.GetConfigMap(ctx, c, envVarConfigMapName, hnp.GetNamespace())
			if err != nil {
				if k8serrors.IsNotFound(err) {
					return nil, nil, fmt.Errorf("environmentVariablesSource was set but no configMap exists by name %s in namespace %s", envVarConfigMapName, hnp.GetNamespace())
				}
				return nil, nil, fmt.Errorf("unable to get configMap with name %s in namespace %s", envVarConfigMapName, hnp.GetNamespace())
			}
			for k, v := range configMap.Data {
				fullEnvVarKeyValues[k] = v
				delete(secretKeyIndex, k) // ConfigMap wins: remove stale Secret reference
			}
		}
		if envVarSource.SecretRef != nil {
			envVarSecretName = envVarSource.SecretRef.Name
			secret, err := kubernetes.GetSecret(ctx, c, envVarSecretName, hnp.GetNamespace())
			if err != nil {
				if k8serrors.IsNotFound(err) {
					return nil, nil, fmt.Errorf("environmentVariablesSource was set but no secret exists by name %s in namespace %s", envVarSecretName, hnp.GetNamespace())
				}
				return nil, nil, fmt.Errorf("unable to get secret with name %s in namespace %s", envVarSecretName, hnp.GetNamespace())
			}
			for k, v := range secret.Data {
				fullEnvVarKeyValues[k] = string(v)
				secretKeyIndex[k] = envVarSecretName
			}
		}
	}
	if len(fullEnvVarKeyValues) == 0 {
		return nil, nil, nil
	}
	return &fullEnvVarKeyValues, secretKeyIndex, nil
}

func getInitServiceAccountSecretName(ctx context.Context, c client.Client, hnp *HumioNodePool) (string, error) {
	foundInitServiceAccountSecretsList, err := kubernetes.ListSecrets(ctx, c, hnp.GetNamespace(), hnp.GetLabelsForSecret(hnp.GetInitServiceAccountSecretName()))
	if err != nil {
		return "", err
	}
	if len(foundInitServiceAccountSecretsList) == 0 {
		return "", nil
	}
	if len(foundInitServiceAccountSecretsList) > 1 {
		var secretNames []string
		for _, secret := range foundInitServiceAccountSecretsList {
			secretNames = append(secretNames, secret.Name)
		}
		return "", fmt.Errorf("found more than one init service account secret: %s", strings.Join(secretNames, ", "))
	}
	return foundInitServiceAccountSecretsList[0].Name, nil
}

func filterSchedulablePVCs(ctx context.Context, c client.Client, log logr.Logger, persistentVolumeClaims []corev1.PersistentVolumeClaim) ([]corev1.PersistentVolumeClaim, error) {
	// Ensure the PVCs are bound to nodes that are actually schedulable in the case of local PVs
	schedulablePVCs := make([]corev1.PersistentVolumeClaim, 0)
	for _, pvc := range persistentVolumeClaims {
		if pvc.DeletionTimestamp != nil {
			continue
		}
		//Unbound PVCs are schedulable
		if pvc.Status.Phase == corev1.ClaimPending {
			schedulablePVCs = append(schedulablePVCs, pvc)
			continue
		}
		pv, err := kubernetes.GetPersistentVolume(ctx, c, pvc.Spec.VolumeName)
		if err != nil {
			return nil, logErrorAndReturn(log, err, fmt.Sprintf("failed to get persistent volume %s", pvc.Spec.VolumeName))
		}
		if pv.Spec.Local == nil {
			schedulablePVCs = append(schedulablePVCs, pvc)
			continue
		}
		nodeName := ""
		if pv.Spec.NodeAffinity != nil && len(pv.Spec.NodeAffinity.Required.NodeSelectorTerms) > 0 &&
			len(pv.Spec.NodeAffinity.Required.NodeSelectorTerms[0].MatchExpressions) > 0 &&
			len(pv.Spec.NodeAffinity.Required.NodeSelectorTerms[0].MatchExpressions[0].Values) > 0 {
			nodeName = pv.Spec.NodeAffinity.Required.NodeSelectorTerms[0].MatchExpressions[0].Values[0]
		}

		if nodeName == "" {
			return nil, fmt.Errorf("node name not found in PV spec")
		}

		node, err := kubernetes.GetNode(ctx, c, nodeName)
		if err != nil {
			return nil, logErrorAndReturn(log, err, fmt.Sprintf("failed to get node %s", nodeName))
		}
		if node.Spec.Unschedulable {
			log.Info("PVC bound to unschedulable node skipping",
				"pvc", pvc.Name,
				"node", node.Name)
			continue
		}
		schedulablePVCs = append(schedulablePVCs, pvc)
	}
	return schedulablePVCs, nil
}

// pvcListForNodePool returns the schedulable PVCs of the node pool, or an empty list when the pool
// does not use PVCs.
func pvcListForNodePool(ctx context.Context, c client.Client, log logr.Logger, hnp *HumioNodePool) ([]corev1.PersistentVolumeClaim, error) {
	var pvcList []corev1.PersistentVolumeClaim
	if hnp.PVCsEnabled() {
		foundPvcList, err := kubernetes.ListPersistentVolumeClaims(ctx, c, hnp.GetNamespace(), hnp.GetNodePoolLabels())
		if err != nil {
			return pvcList, err
		}
		pvcList, err = filterSchedulablePVCs(ctx, c, log, foundPvcList)
		if err != nil {
			return nil, err
		}
	}
	return pvcList, nil
}

func getDesiredBootstrapTokenHash(ctx context.Context, c client.Client, log logr.Logger, hc *humiov1alpha1.HumioCluster) (string, error) {
	humioBootstrapTokens, err := kubernetes.ListHumioBootstrapTokens(ctx, c, hc.GetNamespace(), kubernetes.LabelsForHumioBootstrapToken(hc.GetName()))
	if err != nil {
		return "", err
	}

	if len(humioBootstrapTokens) == 0 {
		return "", fmt.Errorf("could not find bootstrap token matching labels %+v: %w", kubernetes.LabelsForHumioBootstrapToken(hc.GetName()), err)
	}

	if len(humioBootstrapTokens) > 1 {
		var tokenNames []string
		for _, token := range humioBootstrapTokens {
			tokenNames = append(tokenNames, token.Name)
		}
		log.Error(fmt.Errorf("multiple bootstrap tokens found"), fmt.Sprintf("found multiple bootstrap tokens (%v) with managedClusterName '%s'. Using the first token '%s'. Please remove duplicate bootstrap tokens or update their managedClusterName to reference different clusters", tokenNames, hc.GetName(), humioBootstrapTokens[0].Name))
	}

	if humioBootstrapTokens[0].Status.State != humiov1alpha1.HumioBootstrapTokenStateReady {
		return "", fmt.Errorf("bootstrap token not ready. status=%s", humioBootstrapTokens[0].Status.State)
	}

	existingSecret := &corev1.Secret{}
	if err := c.Get(ctx, types.NamespacedName{
		Namespace: hc.GetNamespace(),
		Name:      humioBootstrapTokens[0].Status.HashedTokenSecretKeyRef.SecretKeyRef.Name,
	}, existingSecret); err != nil {
		return "", fmt.Errorf("failed to get bootstrap token secret %s: %w",
			humioBootstrapTokens[0].Status.HashedTokenSecretKeyRef.SecretKeyRef.Name, err)
	}

	if ok := string(existingSecret.Data[humioBootstrapTokens[0].Status.HashedTokenSecretKeyRef.SecretKeyRef.Key]); ok != "" {
		return helpers.AsSHA256(string(existingSecret.Data[humioBootstrapTokens[0].Status.HashedTokenSecretKeyRef.SecretKeyRef.Key])), nil
	}
	return "", fmt.Errorf("bootstrap token %s does not have a value for key %s", humioBootstrapTokens[0].Name, humioBootstrapTokens[0].Status.HashedTokenSecretKeyRef.SecretKeyRef.Key)
}

func newPodAttachments(ctx context.Context, c client.Client, log logr.Logger, hnp *HumioNodePool, foundPodList []corev1.Pod, pvcClaimNamesInUse map[string]struct{}) (*podAttachments, error) {
	pvcList, err := pvcListForNodePool(ctx, c, log, hnp)
	if err != nil {
		return &podAttachments{}, fmt.Errorf("problem getting pvc list: %w", err)
	}
	log.Info(fmt.Sprintf("attempting to get volume source, pvc count is %d, pod count is %d", len(pvcList), len(foundPodList)))
	volumeSource, err := findAvailableVolumeSourceForPod(hnp, foundPodList, pvcList, pvcClaimNamesInUse)
	if err != nil {
		return &podAttachments{}, fmt.Errorf("unable to construct data volume source for HumioCluster: %w", err)
	}
	if volumeSource.PersistentVolumeClaim != nil {
		pvcClaimNamesInUse[volumeSource.PersistentVolumeClaim.ClaimName] = struct{}{}
	}

	envVarSourceData, secretKeyIndex, err := getEnvVarSource(ctx, c, hnp)
	if err != nil {
		return &podAttachments{}, fmt.Errorf("unable to create Pod for HumioCluster: %w", err)
	}

	key := types.NamespacedName{
		Name:      hnp.GetClusterName(),
		Namespace: hnp.GetNamespace(),
	}
	hbt := &humiov1alpha1.HumioBootstrapToken{}
	err = c.Get(ctx, key, hbt)
	if err != nil {
		return &podAttachments{}, fmt.Errorf("unable to create Pod for HumioCluster. could not find HumioBootstrapToken: %w", err)
	}

	if hbt.Status.HashedTokenSecretKeyRef.SecretKeyRef == nil {
		return &podAttachments{}, fmt.Errorf("unable to create Pod for HumioCluster: %w", fmt.Errorf("bootstraptoken %s does not contain a status for the hashed token secret reference", hnp.GetBootstrapTokenName()))
	}

	if hnp.InitContainerDisabled() {
		return &podAttachments{
			dataVolumeSource: volumeSource,
			envVarSourceData: envVarSourceData,
			secretKeyIndex:   secretKeyIndex,
			bootstrapTokenSecretReference: bootstrapTokenSecret{
				secretReference: hbt.Status.HashedTokenSecretKeyRef.SecretKeyRef,
			},
		}, nil
	}

	initSASecretName, err := getInitServiceAccountSecretName(ctx, c, hnp)
	if err != nil {
		return &podAttachments{}, fmt.Errorf("unable get init service account secret for HumioCluster: %w", err)
	}
	if initSASecretName == "" {
		return &podAttachments{}, errors.New("unable to create Pod for HumioCluster: the init service account secret does not exist")
	}

	return &podAttachments{
		dataVolumeSource:             volumeSource,
		initServiceAccountSecretName: initSASecretName,
		envVarSourceData:             envVarSourceData,
		secretKeyIndex:               secretKeyIndex,
		bootstrapTokenSecretReference: bootstrapTokenSecret{
			secretReference: hbt.Status.HashedTokenSecretKeyRef.SecretKeyRef,
		},
	}, nil
}

// podCreateRequest holds the inputs of createPod. Owner and cluster are the same value when
// HumioClusterReconciler creates the pod, so positional arguments are easy to swap.
type podCreateRequest struct {
	// owner receives the controller reference on the pod: the HumioCluster, or the HumioNode when
	// HumioNodeReconciler creates the pod.
	owner metav1.Object

	// cluster resolves the bootstrap token hash. Required even when owner is a HumioNode.
	cluster *humiov1alpha1.HumioCluster

	pool        *HumioNodePool
	attachments *podAttachments

	// newlyCreatedPods are the pods created earlier in this reconcile. Pod name generation uses them to
	// avoid names that the cache does not show yet.
	newlyCreatedPods []corev1.Pod

	// extraLabels are applied after ConstructPod. ConstructPod computes the pod hash, so a label added
	// later does not start a rolling restart of existing HumioCluster pods.
	//
	// HumioNodeReconciler passes {HumioNodeLabelName: <CR name>}. createPod generates the pod name, so
	// the name cannot come from the CR. waitForOwnedPod finds the pod by this label. Without it,
	// createOwnedPod times out.
	extraLabels map[string]string

	// joinReadinessGate adds the humio.com/joined readiness gate. Set it only when the operator may
	// patch pods/status: a gate nothing can set keeps the pod out of traffic for ever. It is added
	// after ConstructPod, like extraLabels.
	joinReadinessGate bool
}

// applyPodCreateAdditions adds what must not change the pod hash: extraLabels and the readiness gate.
func applyPodCreateAdditions(pod *corev1.Pod, req podCreateRequest) {
	for k, v := range req.extraLabels {
		pod.Labels[k] = v
	}
	if req.joinReadinessGate {
		pod.Spec.ReadinessGates = append(pod.Spec.ReadinessGates,
			corev1.PodReadinessGate{ConditionType: HumioNodeJoinedPodCondition})
	}
}

// createPod constructs and creates a single LogScale pod for the node pool in req.
func createPod(ctx context.Context, c client.Client, log logr.Logger, scheme *runtime.Scheme, req podCreateRequest) (*corev1.Pod, error) {
	hnp := req.pool
	attachments := req.attachments

	podNameAndCertHash, err := findHumioNodeNameAndCertHash(ctx, c, hnp, req.newlyCreatedPods)
	if err != nil {
		return &corev1.Pod{}, logErrorAndReturn(log, err, "unable to find pod name")
	}

	bootstrapTokenHash, err := getDesiredBootstrapTokenHash(ctx, c, log, req.cluster)
	if err != nil {
		return &corev1.Pod{}, logErrorAndReturn(log, err, "unable to find bootstrap token secret")
	}
	attachments.bootstrapTokenSecretReference.hash = bootstrapTokenHash

	pod, err := ConstructPod(hnp, podNameAndCertHash.podName, attachments)
	if err != nil {
		return &corev1.Pod{}, logErrorAndReturn(log, err, "unable to construct pod")
	}

	if err := controllerutil.SetControllerReference(req.owner, pod, scheme); err != nil {
		return &corev1.Pod{}, logErrorAndReturn(log, err, "could not set controller reference")
	}
	log.Info(fmt.Sprintf("pod %s will use attachments %+v", pod.Name, attachments))
	if hnp.TLSEnabled() {
		pod.Annotations[CertificateHashAnnotation] = podNameAndCertHash.certificateHash
	}
	pod.Labels[kubernetes.PodMarkedForDataEviction] = kubernetes.PodMarkedForDataEvictionOff

	applyPodCreateAdditions(pod, req)

	log.Info(fmt.Sprintf("creating pod %s with podRevision=%d and podHash=%s and managedFieldsTracker=%v",
		pod.Name, hnp.GetDesiredPodRevision(), hnp.GetDesiredPodHash(), pod.GetManagedFields()))

	err = c.Create(ctx, pod)
	if err != nil {
		return &corev1.Pod{}, err
	}

	log.Info(fmt.Sprintf("successfully created pod %s with revision %d", pod.Name, hnp.GetDesiredPodRevision()))
	return pod, nil
}
